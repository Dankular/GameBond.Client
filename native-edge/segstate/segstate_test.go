package segstate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func testConfig() Config {
	return Config{
		DHCP:         DHCP{RangeStart: "10.78.0.100", RangeEnd: "10.78.0.249", LeaseSeconds: 86400, Gateway: "10.78.0.1", MTU: 1400},
		DNSUpstreams: []string{"1.1.1.1", "8.8.8.8"},
		Reservations: []Reservation{{MAC: "02:11:22:33:44:55", IP: "10.78.0.50", Name: "ps5"}},
	}
}

func TestWireFormatV1(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	s := Open("", "home-lan", clk.now)
	s.SetConfig(testConfig())
	s.Lease("9E:B8:14:E2:7D:98", "10.78.0.101", "laptop", clk.now().Add(24*time.Hour), false)
	s.Seen("9e:b8:14:e2:7d:98", "l2-bridge")
	s.Flush()
	data, err := json.Marshal(s.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	var generic map[string]any
	if err := json.Unmarshal(data, &generic); err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]any) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		return out
	}
	want := map[string]bool{"version": true, "segment_id": true, "revision": true, "updated_at": true, "dhcp": true, "dns": true, "reservations": true, "devices": true}
	for _, k := range keys(generic) {
		if !want[k] {
			t.Errorf("unexpected top-level key %q", k)
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Errorf("missing keys %v", want)
	}
	if generic["version"].(float64) != 1 || generic["segment_id"] != "home-lan" || generic["updated_at"] != "2026-11-25T12:00:00Z" {
		t.Fatalf("header %v", generic)
	}
	dhcp := generic["dhcp"].(map[string]any)
	for _, k := range []string{"range_start", "range_end", "lease_seconds", "gateway", "mtu"} {
		if _, ok := dhcp[k]; !ok {
			t.Errorf("dhcp.%s missing", k)
		}
	}
	devs := generic["devices"].([]any)
	var laptop map[string]any
	for _, d := range devs {
		if d.(map[string]any)["mac"] == "9e:b8:14:e2:7d:98" {
			laptop = d.(map[string]any)
		}
	}
	for _, k := range []string{"mac", "ip", "name", "kind", "lease_expires", "last_seen", "port"} {
		if _, ok := laptop[k]; !ok {
			t.Errorf("device.%s missing: %v", k, laptop)
		}
	}
	if laptop["kind"] != "dynamic" || laptop["lease_expires"] != "2026-11-26T12:00:00Z" || laptop["port"] != "l2-bridge" {
		t.Fatalf("laptop %v", laptop)
	}
	// An empty segment still serialises lists as arrays, not null.
	empty, _ := json.Marshal(Open("", "x", nil).Snapshot())
	var e map[string]any
	_ = json.Unmarshal(empty, &e)
	if e["devices"] == nil || e["reservations"] == nil || e["dns"].(map[string]any)["upstreams"] == nil {
		t.Fatalf("null list in %s", empty)
	}
}

func TestRevisionIsMonotonicEvenWithAFrozenOrBackwardsClock(t *testing.T) {
	clk := &fakeClock{t: time.UnixMilli(1_000_000)}
	s := Open("", "home-lan", clk.now)
	var revs []int64
	s.OnChange(func(d Document) { revs = append(revs, d.Revision) })

	s.SetConfig(testConfig())
	s.Flush()
	s.Seen("aa:aa:aa:aa:aa:01", "p") // same millisecond
	s.Flush()
	clk.set(time.UnixMilli(500)) // clock steps back
	s.Seen("aa:aa:aa:aa:aa:02", "p")
	s.Flush()
	clk.set(time.UnixMilli(2_000_000))
	s.Seen("aa:aa:aa:aa:aa:03", "p")
	s.Flush()
	if len(revs) != 4 {
		t.Fatalf("revisions %v", revs)
	}
	for i := 1; i < len(revs); i++ {
		if revs[i] <= revs[i-1] {
			t.Fatalf("revision went %v", revs)
		}
	}
	if revs[0] != 1_000_000 || revs[3] != 2_000_000 {
		t.Fatalf("revision must be unix ms when the clock allows: %v", revs)
	}
	if s.Flush() {
		t.Fatal("no change, no revision")
	}
}

func TestRevisionBumpsOnDeviceLeaseAndReservationChangeOnly(t *testing.T) {
	clk := &fakeClock{t: time.UnixMilli(1_000_000)}
	s := Open("", "home-lan", clk.now)
	s.SetConfig(testConfig())
	s.Flush()
	base := s.Snapshot().Revision

	clk.set(clk.now().Add(time.Second))
	s.SetConfig(testConfig()) // identical
	s.Seen("aa:aa:aa:aa:aa:01", "p")
	if !s.Flush() || s.Snapshot().Revision <= base {
		t.Fatal("a new device must bump the revision")
	}
	rev := s.Snapshot().Revision
	clk.set(clk.now().Add(time.Second))
	s.Seen("aa:aa:aa:aa:aa:01", "p") // only last_seen moves
	if s.Flush() {
		t.Fatal("refreshing last_seen alone must not create a revision")
	}
	exp := clk.now().Add(time.Hour)
	s.Lease("aa:aa:aa:aa:aa:01", "10.78.0.100", "", exp, false)
	if !s.Flush() {
		t.Fatal("a lease must bump the revision")
	}
	s.Lease("aa:aa:aa:aa:aa:01", "10.78.0.100", "", exp, false) // same lease
	if s.Flush() {
		t.Fatal("an unchanged lease must not bump the revision")
	}
	cfg := testConfig()
	cfg.Reservations = append(cfg.Reservations, Reservation{MAC: "02:11:22:33:44:66", IP: "10.78.0.51", Name: "archer"})
	s.SetConfig(cfg)
	if !s.Flush() || s.Snapshot().Revision <= rev {
		t.Fatal("a reservation change must bump the revision")
	}
	s.Release("aa:aa:aa:aa:aa:01")
	if !s.Flush() {
		t.Fatal("a release must bump the revision")
	}
}

func TestReservedDeviceKeepsItsNameAndKind(t *testing.T) {
	s := Open("", "home-lan", nil)
	s.SetConfig(testConfig())
	s.Lease("02:11:22:33:44:55", "10.78.0.50", "PS5-hostname", time.Now().Add(time.Hour), true)
	s.Flush()
	for _, d := range s.Snapshot().Devices {
		if d.MAC == "02:11:22:33:44:55" && (d.Kind != KindReserved || d.Name != "ps5" || d.IP != "10.78.0.50") {
			t.Fatalf("reserved device %+v", d)
		}
	}
}

func TestPersistenceRoundTripAndRevisionFloor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "segment-state.json")
	clk := &fakeClock{t: time.UnixMilli(5_000_000)}
	s := Open(path, "home-lan", clk.now)
	s.SetConfig(testConfig())
	s.Lease("9e:b8:14:e2:7d:98", "10.78.0.101", "laptop", clk.now().Add(time.Hour), false)
	s.Seen("9e:b8:14:e2:7d:98", "l2-bridge")
	s.Flush()
	want := s.Snapshot()

	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip differs:\n got %+v\nwant %+v", got, want)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("atomic write left stray files: %v", entries)
	}

	// A restart with a clock that is behind the file still never goes backwards.
	clk2 := &fakeClock{t: time.UnixMilli(1_000)}
	s2 := Open(path, "home-lan", clk2.now)
	if len(s2.Snapshot().Devices) != len(want.Devices) {
		t.Fatalf("devices not restored: %+v", s2.Snapshot().Devices)
	}
	s2.Seen("bb:bb:bb:bb:bb:01", "p")
	s2.Flush()
	if s2.Snapshot().Revision <= want.Revision {
		t.Fatalf("revision %d did not stay above the persisted %d", s2.Snapshot().Revision, want.Revision)
	}
	// Another segment's file is ignored.
	if other := Open(path, "other-lan", clk2.now); len(other.Snapshot().Devices) != 0 {
		t.Fatal("a different segment_id must not inherit the file")
	}
	// Garbage is ignored, not fatal.
	if err := os.WriteFile(path, []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if bad := Open(path, "home-lan", nil); bad.Snapshot().Revision != 0 {
		t.Fatal("corrupt file must start empty")
	}
}

func TestRunDebouncesABurstIntoOneRevision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	s := Open(path, "home-lan", nil)
	s.SetDebounce(60 * time.Millisecond)
	var n atomic.Int32
	got := make(chan Document, 8)
	s.OnChange(func(d Document) { n.Add(1); got <- d })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	for i := 0; i < 5; i++ {
		s.Seen("aa:aa:aa:aa:aa:0"+string(rune('1'+i)), "p")
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case d := <-got:
		if len(d.Devices) != 5 {
			t.Fatalf("burst should be one revision with all devices, got %d", len(d.Devices))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no flush")
	}
	time.Sleep(150 * time.Millisecond)
	if n.Load() != 1 {
		t.Fatalf("expected one revision for the burst, got %d", n.Load())
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("not persisted: %v", err)
	}
}

func TestPruneForgetsOnlyStaleDynamicDevices(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := Open("", "home-lan", clk.now)
	s.SetConfig(testConfig())
	s.Lease("aa:aa:aa:aa:aa:01", "10.78.0.100", "", clk.now().Add(time.Hour), false)
	s.Seen("aa:aa:aa:aa:aa:02", "p")
	s.Flush()
	clk.set(clk.now().Add(48 * time.Hour))
	s.Prune(24 * time.Hour)
	macs := map[string]bool{}
	for _, d := range s.Snapshot().Devices {
		macs[d.MAC] = true
	}
	if macs["aa:aa:aa:aa:aa:01"] || macs["aa:aa:aa:aa:aa:02"] || !macs["02:11:22:33:44:55"] {
		t.Fatalf("prune result %v", macs)
	}
}

// ---- pusher ----

type fakeControlPlane struct {
	mu      sync.Mutex
	status  []int // responses in order; the last repeats
	calls   int
	bodies  []Document
	auth    []string
	paths   []string
	methods []string
}

func (f *fakeControlPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var d Document
	_ = json.NewDecoder(r.Body).Decode(&d)
	f.mu.Lock()
	code := f.status[min(f.calls, len(f.status)-1)]
	f.calls++
	f.bodies = append(f.bodies, d)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.paths = append(f.paths, r.URL.Path)
	f.methods = append(f.methods, r.Method)
	f.mu.Unlock()
	w.WriteHeader(code)
}

func (f *fakeControlPlane) snapshot() (calls int, bodies []Document, auth, paths, methods []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, append([]Document{}, f.bodies...), append([]string{}, f.auth...), append([]string{}, f.paths...), append([]string{}, f.methods...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func tokenFile(t *testing.T, token string) string {
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPusherPutsEveryRevisionWithBearerToken(t *testing.T) {
	cp := &fakeControlPlane{status: []int{200}}
	srv := httptest.NewServer(cp)
	defer srv.Close()
	s := Open("", "home-lan", nil)
	p := NewPusher(PushConfig{URL: srv.URL + "/", TokenFile: tokenFile(t, "s3cret"), Interval: time.Hour}, s, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)

	s.SetConfig(testConfig())
	s.Flush()
	waitFor(t, "first push", func() bool { c, _, _, _, _ := cp.snapshot(); return c >= 1 })
	s.Seen("aa:aa:aa:aa:aa:01", "p")
	s.Flush()
	waitFor(t, "second push", func() bool { c, _, _, _, _ := cp.snapshot(); return c >= 2 })

	_, bodies, auth, paths, methods := cp.snapshot()
	if methods[0] != http.MethodPut || paths[0] != "/v1/segments/home-lan/state" || auth[0] != "Bearer s3cret" {
		t.Fatalf("request %v %v %v", methods[0], paths[0], auth[0])
	}
	if bodies[0].Revision == 0 || bodies[len(bodies)-1].Revision <= bodies[0].Revision || len(bodies[len(bodies)-1].Devices) != 2 {
		t.Fatalf("bodies %+v", bodies)
	}
	waitFor(t, "stats", func() bool { return p.Stats()["pushes_ok"].(uint64) >= 2 })
}

func TestPusherRetriesWithBackoffAndNeverBlocksTheStore(t *testing.T) {
	cp := &fakeControlPlane{status: []int{500, 503, 200}}
	srv := httptest.NewServer(cp)
	defer srv.Close()
	s := Open("", "home-lan", nil)
	var logs atomic.Int32
	p := NewPusher(PushConfig{URL: srv.URL, TokenFile: tokenFile(t, "t"), Interval: time.Hour}, s, nil, func(string, ...any) { logs.Add(1) })
	p.MinBackoff, p.MaxBackoff = 10*time.Millisecond, 40*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)

	s.SetConfig(testConfig())
	done := make(chan struct{})
	go func() { s.Flush(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Flush blocked on the pusher")
	}
	waitFor(t, "three attempts", func() bool { c, _, _, _, _ := cp.snapshot(); return c == 3 })
	waitFor(t, "success recorded", func() bool { return p.Stats()["pushes_ok"].(uint64) == 1 })
	if p.Stats()["pushes_failed"].(uint64) != 2 || logs.Load() < 2 {
		t.Fatalf("failures must be counted and logged: %v logs=%d", p.Stats(), logs.Load())
	}
	// Each retry carried the same (latest) revision.
	_, bodies, _, _, _ := cp.snapshot()
	if bodies[0].Revision != bodies[2].Revision {
		t.Fatalf("bodies %+v", bodies)
	}
}

func TestPusherSurvivesAnUnreachableControlPlane(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens any more
	s := Open("", "home-lan", nil)
	p := NewPusher(PushConfig{URL: url, Interval: time.Hour}, s, &http.Client{Timeout: 200 * time.Millisecond}, nil)
	p.MinBackoff, p.MaxBackoff = 10*time.Millisecond, 20*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	go p.Run(ctx)
	s.SetConfig(testConfig())
	start := time.Now()
	s.Flush()
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("store blocked while the control plane was down")
	}
	waitFor(t, "failures", func() bool { return p.Stats()["pushes_failed"].(uint64) >= 2 })
	cancel()
}

func TestPusherPushesOnInterval(t *testing.T) {
	cp := &fakeControlPlane{status: []int{204}}
	srv := httptest.NewServer(cp)
	defer srv.Close()
	s := Open("", "home-lan", nil)
	s.SetConfig(testConfig())
	s.Flush()
	p := NewPusher(PushConfig{URL: srv.URL, Interval: 30 * time.Millisecond}, s, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	waitFor(t, "three pushes without any further change", func() bool { c, _, _, _, _ := cp.snapshot(); return c >= 3 })
	_, bodies, auth, _, _ := cp.snapshot()
	if bodies[0].Revision != bodies[2].Revision || auth[0] != "" {
		t.Fatalf("interval pushes must repeat the same revision, no auth when no token file: %v", auth)
	}
}

func TestPusherDoesNotRetryAStaleRevision(t *testing.T) {
	cp := &fakeControlPlane{status: []int{409}}
	srv := httptest.NewServer(cp)
	defer srv.Close()
	s := Open("", "home-lan", nil)
	p := NewPusher(PushConfig{URL: srv.URL, Interval: time.Hour}, s, nil, nil)
	p.MinBackoff = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)
	s.SetConfig(testConfig())
	s.Flush()
	waitFor(t, "one attempt", func() bool { c, _, _, _, _ := cp.snapshot(); return c >= 1 })
	time.Sleep(100 * time.Millisecond)
	if c, _, _, _, _ := cp.snapshot(); c != 1 {
		t.Fatalf("a 409 must not be retried in a loop, got %d calls", c)
	}
}
