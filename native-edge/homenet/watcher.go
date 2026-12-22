package homenet

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// Device is one piece of infrastructure HomeNet knows (router, gateway, dish, powerline unit, light).
type Device struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Vendor  string `json:"vendor,omitempty"`
	Model   string `json:"model,omitempty"`
	State   string `json:"state"`
	AgeS    any    `json:"age_seconds,omitempty"`
	Address string `json:"-"`
}

// Snapshot is the cached picture. Every field is read from HomeNet; nothing here is inferred.
type Snapshot struct {
	At        time.Time        `json:"at"`
	Up        bool             `json:"up"`
	Problem   string           `json:"problem,omitempty"`
	Devices   []Device         `json:"devices"`
	Clients   []EndDevice      `json:"clients,omitempty"`
	Proposals []map[string]any `json:"proposals,omitempty"` // changes agents asked for that wait for a person
	Overview  map[string]any   `json:"overview,omitempty"`
	Alerts    []map[string]any `json:"alerts,omitempty"`
	Unhealthy []string         `json:"unhealthy,omitempty"` // devices whose management breaker is open
}

// Watcher polls HomeNet in its own goroutine so nothing that reads the snapshot ever waits on the network.
type Watcher struct {
	c     *Client
	every time.Duration
	mu    sync.RWMutex
	snap  Snapshot
}

// retryWhileDown is how often an unreachable HomeNet is retried.
const retryWhileDown = 2 * time.Second

func NewWatcher(c *Client, every time.Duration) *Watcher {
	if every <= 0 {
		every = 30 * time.Second
	}
	return &Watcher{c: c, every: every}
}

func (w *Watcher) Client() *Client { return w.c }

// Snapshot is the last picture (a copy of the header; slices are not mutated after publication).
func (w *Watcher) Snapshot() Snapshot {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.snap
}

// Run polls until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	for {
		w.poll(ctx)
		wait := w.every
		if !w.Snapshot().Up && wait > retryWhileDown {
			wait = retryWhileDown // HomeNet is on its way up with the client: look again soon, not in half a minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (w *Watcher) poll(ctx context.Context) {
	s := Snapshot{At: time.Now()}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	txt, err := w.c.Call(cctx, "list_devices", nil)
	if err != nil {
		s.Problem = err.Error()
		w.set(s)
		return
	}
	s.Up = true
	_ = json.Unmarshal([]byte(txt), &s.Devices)
	sort.Slice(s.Devices, func(i, j int) bool { return s.Devices[i].ID < s.Devices[j].ID })
	if cl, err := w.c.Call(cctx, "list_clients", map[string]any{"limit": 300}); err == nil {
		s.Clients = parseClients(cl) // nil only when the answer could not be read
	}
	if s.Clients == nil { // a failed or slow call is "unknown", never "HomeNet has no clients": keep the last good list
		s.Clients = w.Snapshot().Clients
	}
	if p, err := w.c.Call(cctx, "list_proposals", map[string]any{"status": "pending"}); err == nil {
		var doc struct {
			Proposals []map[string]any `json:"proposals"`
		}
		if json.Unmarshal([]byte(p), &doc) == nil {
			s.Proposals = doc.Proposals
		}
	}
	if ov, err := w.c.Call(cctx, "homenet_overview", nil); err == nil {
		_ = json.Unmarshal([]byte(ov), &s.Overview)
		if a, ok := s.Overview["active_alerts"].([]any); ok {
			for _, x := range a {
				if m, ok := x.(map[string]any); ok {
					s.Alerts = append(s.Alerts, m)
				}
			}
		}
	}
	if h, err := w.c.Call(cctx, "device_health", nil); err == nil {
		var doc struct {
			Devices map[string]struct {
				State string `json:"state"`
			} `json:"devices"`
		}
		if json.Unmarshal([]byte(h), &doc) == nil {
			for id, d := range doc.Devices {
				if d.State == "open" {
					s.Unhealthy = append(s.Unhealthy, id)
				}
			}
			sort.Strings(s.Unhealthy)
		}
	}
	w.set(s)
}

func (w *Watcher) set(s Snapshot) {
	w.mu.Lock()
	w.snap = s
	w.mu.Unlock()
}

// Inject replaces the snapshot; for tests of the code that reads it.
func (w *Watcher) Inject(s Snapshot) { w.set(s) }

// parseClients accepts the tool's answer as a bare list or as an object holding one.
func parseClients(txt string) []EndDevice {
	list := []EndDevice{}
	if json.Unmarshal([]byte(txt), &list) == nil && list != nil {
		return list
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal([]byte(txt), &doc) == nil {
		for _, k := range []string{"clients", "items", "devices"} {
			if raw, ok := doc[k]; ok && json.Unmarshal(raw, &list) == nil {
				return list
			}
		}
	}
	return nil
}
