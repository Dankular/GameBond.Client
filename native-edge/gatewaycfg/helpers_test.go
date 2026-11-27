package gatewaycfg

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func validCfg() *Config {
	return &Config{
		Version: 1,
		Firewall: &Firewall{
			Defaults: FirewallDefaults{Input: "accept", Forward: "accept", Output: "accept"},
			Zones: []Zone{
				{Name: "lan", NICs: []string{"lan"}, Input: "accept", Forward: "accept"},
				{Name: "wan", NICs: []string{"bond"}, Input: "drop", Forward: "drop", Masq: true, MSSClamp: true},
			},
			Forwardings: []Forwarding{{Src: "lan", Dest: "wan"}},
			Rules: []Rule{
				{ID: "r1", Name: "web", Enabled: true, Src: "lan", Dest: "wan", Proto: "tcp", DestPort: "80,443,8000-8100", Target: "accept"},
				{ID: "r2", Name: "block", Enabled: true, Src: "lan", Dest: "lan", Proto: "any", SrcMAC: "c0:15:1b:b2:80:ac", Target: "drop"},
			},
			PortForwards: []PortForward{{ID: "pf1", Name: "game", Enabled: true, SrcZone: "wan", Proto: "tcp", SrcDPort: "3074", DestIP: "10.78.0.10", DestPort: "3074"}},
			NAT:          []NATRule{{ID: "n1", Name: "masq", Enabled: true, Type: "masquerade", SrcZone: "lan", DestZone: "wan"}},
		},
		DNS: &DNS{LocalDomain: "lan", Upstreams: []string{"1.1.1.1", "8.8.8.8"}, Records: []DNSRecord{
			{ID: "d1", Name: "ps5.lan", Type: "A", Value: "10.78.0.10", TTL: 300},
			{ID: "d2", Name: "console.lan", Type: "CNAME", Value: "ps5.lan", TTL: 300},
		}},
		DHCP: &DHCP{RangeStart: "10.78.0.100", RangeEnd: "10.78.0.249", LeaseSeconds: 86400, Leases: []StaticLease{{MAC: "c0:15:1b:b2:80:ac", IP: "10.78.0.10", Name: "PS5"}}},
	}
}

type fakeApplier struct {
	name string
	log  *callLog

	mu       sync.Mutex
	failFn   func(c *Config) error // optional: error to return for a given config
	block    chan struct{}         // optional: Apply waits for this to close
	entered  chan struct{}         // optional: signalled when Apply starts
	applied  []int64               // revisions applied, in order
	vErrs    []ValidationError
	counters map[string]Counter
}

type callLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *callLog) add(s string) { l.mu.Lock(); l.calls = append(l.calls, s); l.mu.Unlock() }
func (l *callLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.calls...)
}

func (f *fakeApplier) Name() string { return f.name }
func (f *fakeApplier) Validate(*Config) []ValidationError {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.vErrs
}
func (f *fakeApplier) Apply(ctx context.Context, c *Config) error {
	if f.entered != nil {
		select {
		case f.entered <- struct{}{}:
		default:
		}
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.log != nil {
		f.log.add(fmt.Sprintf("%s:%d", f.name, c.Revision))
	}
	if f.failFn != nil {
		if err := f.failFn(c); err != nil {
			return err
		}
	}
	f.applied = append(f.applied, c.Revision)
	return nil
}
func (f *fakeApplier) Status() map[string]any { return map[string]any{"rules": len(f.applied)} }
func (f *fakeApplier) Counters() map[string]Counter {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.counters
}
func (f *fakeApplier) lastApplied() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.applied) == 0 {
		return -1
	}
	return f.applied[len(f.applied)-1]
}

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}
type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

func newClock() *fakeClock { return &fakeClock{now: time.Unix(1795600000, 0)} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}
func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

// Advance moves time forward and runs due timers synchronously.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakeTimer
	for _, t := range c.timers {
		if !t.stopped && !t.fired && !t.at.After(c.now) {
			t.fired = true
			due = append(due, t)
		}
	}
	c.mu.Unlock()
	for _, t := range due {
		t.f()
	}
}

type fixture struct {
	t     *testing.T
	m     *Manager
	clk   *fakeClock
	log   *callLog
	dns   *fakeApplier
	dhcp  *fakeApplier
	fw    *fakeApplier
	dir   string
	logs  []string
	logMu sync.Mutex
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureDir(t, t.TempDir())
}

func newFixtureDir(t *testing.T, dir string) *fixture {
	t.Helper()
	l := &callLog{}
	fx := &fixture{t: t, clk: newClock(), log: l, dir: dir,
		dns: &fakeApplier{name: "dns", log: l}, dhcp: &fakeApplier{name: "dhcp", log: l}, fw: &fakeApplier{name: "firewall", log: l}}
	// Deliberately pass the appliers out of order: the manager must order them dns, dhcp, firewall.
	fx.m = NewManager(dir, fx.fw, fx.dns, fx.dhcp)
	fx.m.SetClock(fx.clk)
	fx.m.SetLogger(func(f string, a ...any) {
		fx.logMu.Lock()
		fx.logs = append(fx.logs, fmt.Sprintf(f, a...))
		fx.logMu.Unlock()
	})
	d := validCfg()
	d.Note = "defaults"
	fx.m.SetDefaults(d)
	return fx
}

func (fx *fixture) recover() {
	fx.t.Helper()
	if err := fx.m.Recover(); err != nil {
		fx.t.Fatalf("recover: %v", err)
	}
}

func (fx *fixture) logged(sub string) bool {
	fx.logMu.Lock()
	defer fx.logMu.Unlock()
	for _, l := range fx.logs {
		if containsFold(l, sub) {
			return true
		}
	}
	return false
}

func containsFold(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexFold(s, sub) >= 0)
}

func indexFold(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if equalFold(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

func equalFold(a, b string) bool {
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 32
		}
		if y >= 'A' && y <= 'Z' {
			y += 32
		}
		if x != y {
			return false
		}
	}
	return true
}

var errBoom = errors.New("boom")
