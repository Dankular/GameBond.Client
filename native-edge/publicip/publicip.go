// Package publicip finds the public IPv4 address each uplink ("line") reaches the internet as, by
// asking a what-is-my-IP endpoint through a TCP socket pinned to that line's adapter and source
// address. It never touches the bonded tunnel: the probe is an ordinary short HTTPS request on the
// physical line, made off the data path on its own goroutine.
package publicip

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"gamebond.local/nativeedge/uplink"
)

// DefaultURL is Cloudflare's trace endpoint addressed by IP, so no DNS lookup (which could leave
// through another line) is involved. Its response contains an "ip=<address>" line.
const DefaultURL = "https://1.1.1.1/cdn-cgi/trace"

// Info is one line's last result.
type Info struct {
	IP        string `json:"ip,omitempty"`
	Checked   int64  `json:"checked,omitempty"` // unix seconds of the last successful lookup
	Error     string `json:"error,omitempty"`   // last failure, cleared on success
	LocalAddr string `json:"local_addr,omitempty"`
}

// Prober keeps one Info per slot.
type Prober struct {
	URL      string        // default DefaultURL
	Interval time.Duration // re-check period for a healthy answer, default 5 min
	Timeout  time.Duration // per request, default 6 s
	Logf     func(format string, args ...any)

	mu    sync.Mutex
	specs []uplink.Spec
	avail []bool
	info  []Info
	tried []time.Time // last attempt per slot
	seen  []uplink.Spec
	wake  chan struct{}
	// fetch is replaced in tests.
	fetch func(ctx context.Context, spec uplink.Spec) (netip.Addr, error)
}

// New returns a Prober for n slots.
func New(n int) *Prober {
	return &Prober{
		Interval: 5 * time.Minute, specs: make([]uplink.Spec, n), avail: make([]bool, n), info: make([]Info, n),
		tried: make([]time.Time, n), seen: make([]uplink.Spec, n), wake: make(chan struct{}, 1),
	}
}

// SetSpecs records the current uplink specs (call it at start and after every adapter change). A
// slot whose spec changed is re-probed right away.
func (p *Prober) SetSpecs(specs []uplink.Spec, avail []bool) {
	p.mu.Lock()
	for i := range p.specs {
		if i < len(specs) {
			p.specs[i] = specs[i]
		}
		p.avail[i] = avail == nil || (i < len(avail) && avail[i])
	}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Snapshot returns a copy of the per-slot results.
func (p *Prober) Snapshot() []Info {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Info(nil), p.info...)
}

// Run probes until ctx ends.
func (p *Prober) Run(ctx context.Context) {
	if p.Interval <= 0 {
		p.Interval = 5 * time.Minute
	}
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		p.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-p.wake:
		}
	}
}

func (p *Prober) pass(ctx context.Context) {
	p.mu.Lock()
	n := len(p.specs)
	p.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		p.mu.Lock()
		spec, avail := p.specs[i], p.avail[i]
		changed := spec != p.seen[i]
		age := time.Since(p.tried[i])
		ok := p.info[i].Error == "" && p.info[i].IP != ""
		due := changed || (ok && age >= p.Interval) || (!ok && age >= 20*time.Second)
		if !avail || !spec.Addr.IsValid() || spec.Addr.IsUnspecified() {
			p.info[i] = Info{Error: "line is not available"}
			p.seen[i] = spec
			due = false
		}
		if due {
			p.tried[i], p.seen[i] = time.Now(), spec
		}
		p.mu.Unlock()
		if !due {
			continue
		}
		wg.Add(1)
		go func(i int, spec uplink.Spec) {
			defer wg.Done()
			addr, err := p.lookup(ctx, spec)
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.specs[i] != spec { // adapter changed while we asked: the answer is for the old line
				p.seen[i] = uplink.Spec{}
				return
			}
			if err != nil {
				p.info[i].Error, p.info[i].LocalAddr = err.Error(), spec.Addr.String()
				if p.Logf != nil && p.info[i].IP == "" {
					p.Logf("publicip: line %d: %v", i, err)
				}
				return
			}
			if p.Logf != nil && p.info[i].IP != addr.String() {
				p.Logf("publicip: line %d (%s) is %s", i, spec.Addr, addr)
			}
			p.info[i] = Info{IP: addr.String(), Checked: time.Now().Unix(), LocalAddr: spec.Addr.String()}
		}(i, spec)
	}
	wg.Wait()
}

func (p *Prober) lookup(ctx context.Context, spec uplink.Spec) (netip.Addr, error) {
	if p.fetch != nil {
		return p.fetch(ctx, spec)
	}
	if spec.Virtual != "" {
		return netip.Addr{}, fmt.Errorf("no public-IP probe on a PPPoE line (see the session address in pppoe status)")
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	url := p.URL
	if url == "" {
		url = DefaultURL
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: spec.Addr.AsSlice()}, Control: uplink.Control(spec)}
	tr := &http.Transport{
		DialContext:       d.DialContext,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true,
		Proxy:             nil, // a proxy would hide which line the request left on
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return netip.Addr{}, err
	}
	resp, err := (&http.Client{Transport: tr, Timeout: timeout}).Do(req)
	if err != nil {
		return netip.Addr{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return netip.Addr{}, fmt.Errorf("lookup returned HTTP %d", resp.StatusCode)
	}
	return parseTrace(bufio.NewScanner(http.MaxBytesReader(nil, resp.Body, 8192)))
}

// parseTrace reads the "ip=" line of a trace body, or a bare address.
func parseTrace(sc *bufio.Scanner) (netip.Addr, error) {
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if v, ok := strings.CutPrefix(line, "ip="); ok {
			line = v
		}
		if a, err := netip.ParseAddr(line); err == nil {
			return a.Unmap(), nil
		}
	}
	return netip.Addr{}, fmt.Errorf("no ip address in the lookup response")
}
