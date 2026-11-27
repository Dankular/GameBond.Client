package segstate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// PushConfig is l2_bridge.segment_state_push. The pusher is off unless URL is set.
type PushConfig struct {
	URL       string
	TokenFile string
	Interval  time.Duration
}

// Pusher PUTs the segment document to the control plane on every revision change and every
// interval. It runs on its own goroutine, never touches the data path, and a failing control plane
// only costs retries with backoff.
type Pusher struct {
	cfg   PushConfig
	store *Store
	http  *http.Client
	logf  func(format string, args ...any)

	// backoff bounds (tests shorten them)
	MinBackoff, MaxBackoff time.Duration

	kick chan struct{}

	mu       sync.Mutex
	ok, fail uint64
	lastErr  string
	lastRev  int64
	handled  int64 // newest revision that succeeded or was refused as stale
}

// NewPusher creates the pusher and subscribes it to store revisions.
func NewPusher(cfg PushConfig, store *Store, client *http.Client, logf func(string, ...any)) *Pusher {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 60 * time.Second
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	p := &Pusher{cfg: cfg, store: store, http: client, logf: logf, MinBackoff: time.Second, MaxBackoff: time.Minute, kick: make(chan struct{}, 1)}
	store.OnChange(func(Document) {
		select { // never block the store
		case p.kick <- struct{}{}:
		default:
		}
	})
	return p
}

// Stats is the status view.
func (p *Pusher) Stats() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{"url": p.cfg.URL, "pushes_ok": p.ok, "pushes_failed": p.fail, "last_error": p.lastErr, "last_revision": p.lastRev}
}

// Endpoint is the full PUT URL for a segment.
func (p *Pusher) Endpoint(segmentID string) string {
	return strings.TrimRight(p.cfg.URL, "/") + "/v1/segments/" + url.PathEscape(segmentID) + "/state"
}

// Run pushes until ctx ends.
func (p *Pusher) Run(ctx context.Context) {
	tick := time.NewTicker(p.cfg.Interval)
	defer tick.Stop()
	p.deliver(ctx, true) // the first document goes out at start when one exists
	for {
		force := false
		select {
		case <-ctx.Done():
			return
		case <-p.kick:
		case <-tick.C:
			force = true // the interval re-sends the current revision as a heartbeat
		}
		p.deliver(ctx, force)
	}
}

// deliver pushes the latest document, retrying with backoff until it succeeds or ctx ends. Each
// attempt re-reads the document, so a retry carries the newest revision.
func (p *Pusher) deliver(ctx context.Context, force bool) {
	backoff := p.MinBackoff
	for ctx.Err() == nil {
		doc := p.store.Snapshot()
		if doc.Revision == 0 {
			return // nothing declared yet
		}
		p.mu.Lock()
		already := !force && doc.Revision == p.handled
		p.mu.Unlock()
		if already {
			return // a kick for a revision that already went out
		}
		err := p.push(ctx, doc)
		p.mu.Lock()
		if err == nil {
			p.ok++
			p.lastErr, p.lastRev, p.handled = "", doc.Revision, doc.Revision
			p.mu.Unlock()
			return
		}
		p.fail++
		p.lastErr = err.Error()
		p.mu.Unlock()
		if _, stale := err.(staleError); stale {
			p.mu.Lock()
			p.handled = doc.Revision // do not re-send this revision on a duplicate kick
			p.mu.Unlock()
			p.logf("segment-state push: control plane holds a newer revision than %d, not retrying", doc.Revision)
			return
		}
		p.logf("segment-state push failed (retry in %s): %v", backoff, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > p.MaxBackoff {
			backoff = p.MaxBackoff
		}
	}
}

type staleError struct{ code int }

func (e staleError) Error() string {
	return fmt.Sprintf("control plane answered %d (stale revision)", e.code)
}

func (p *Pusher) push(ctx context.Context, doc Document) error {
	body, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, p.Endpoint(doc.SegmentID), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.cfg.TokenFile != "" {
		token, err := os.ReadFile(p.cfg.TokenFile)
		if err != nil {
			return fmt.Errorf("token file: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	switch {
	case resp.StatusCode/100 == 2:
		return nil
	case resp.StatusCode == http.StatusConflict:
		return staleError{resp.StatusCode}
	}
	return fmt.Errorf("control plane answered %s", resp.Status)
}
