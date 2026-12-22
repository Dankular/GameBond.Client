package netstate

import (
	"strings"
	"testing"
	"time"
)

type rig struct {
	t      *testing.T
	e      *Engine
	now    time.Time
	seq    float64
	events []any
	rtt    [2]float64
	jit    [2]float64
	down   [2]bool
	lost   float64
	exp    float64
	never  float64
	stalls float64
	ping   int
	exit   string
}

func newRig(t *testing.T) *rig {
	return &rig{t: t, e: New(), now: time.Unix(1_800_000_000, 0), rtt: [2]float64{55, 22}, jit: [2]float64{5, 0.3}, ping: 3, exit: "62.0.0.1"}
}

func (r *rig) journal(kind string, slot int, cause string, downMS float64) {
	r.seq++
	m := map[string]any{"seq": r.seq, "kind": kind, "slot": float64(slot), "at_ms": float64(r.now.UnixMilli())}
	if cause != "" {
		m["cause"] = cause
	}
	if downMS > 0 {
		m["down_ms"] = downMS
	}
	r.events = append(r.events, m)
	if len(r.events) > 40 {
		r.events = r.events[1:]
	}
}

func (r *rig) doc() map[string]any {
	paths := []any{}
	for i := 0; i < 2; i++ {
		st := "up"
		if r.down[i] {
			st = "down"
		}
		paths = append(paths, map[string]any{"slot": float64(i), "name": []string{"Ethernet", "WiFi 2"}[i], "rtt_ms": r.rtt[i], "rtt_jitter_ms": r.jit[i], "bfd": map[string]any{"state": st}})
	}
	pings := []any{}
	for i := 0; i < 3; i++ {
		pings = append(pings, map[string]any{"ok": i < r.ping, "ms": 30.0})
	}
	return map[string]any{
		"state":         "running",
		"exit":          map[string]any{"active": r.exit, "servers": []any{map[string]any{"address": "62.0.0.1", "state": "active", "failures": 0.0}}},
		"internet_ping": map[string]any{"results": pings},
		"loss_causes": map[string]any{
			"upload":   map[string]any{"frames_lost_on_wire": r.lost},
			"download": map[string]any{"never_arrived": r.never, "never_arrived_tcp": r.never, "never_arrived_udp": 0.0},
			"local":    map[string]any{"loop_stalls": r.stalls},
		},
		"transport": map[string]any{"paths": paths, "queue": map[string]any{"Expired": r.exp}, "outages": map[string]any{"events": append([]any(nil), r.events...)}},
	}
}

func (r *rig) step(n int) {
	for i := 0; i < n; i++ {
		r.now = r.now.Add(time.Second)
		r.e.Observe(r.doc(), r.now)
	}
}

func kinds(in *Incident) string {
	var k []string
	for _, e := range in.Events {
		k = append(k, e.Kind)
	}
	return strings.Join(k, ",")
}

func hasFault(in *Incident, part string) *Hypothesis {
	for i := range in.Hypotheses {
		if strings.Contains(in.Hypotheses[i].Fault, part) {
			return &in.Hypotheses[i]
		}
	}
	return nil
}

func TestACalmConnectionOpensNoIncident(t *testing.T) {
	r := newRig(t)
	r.step(120)
	if len(r.e.Incidents(10)) != 0 {
		t.Fatal("an incident opened on a quiet connection")
	}
	if st := r.e.State(); len(st.Lines) != 2 || st.Lines[0].State != "up" || st.Lines[0].RTTBase < 50 {
		t.Fatal("state or baseline wrong", st.Lines[0])
	}
}

func TestAPeriodicSingleLineFaultIsNamedAndTheIncidentCloses(t *testing.T) {
	r := newRig(t)
	sub := r.e.Subscribe()
	r.step(60)
	for i := 0; i < 5; i++ { // line 0 drops for 300 ms every 30 s
		r.journal("link_down", 0, "peer_not_hearing_us", 0)
		r.step(1)
		r.journal("link_up", 0, "", 300)
		r.step(29)
	}
	r.step(120) // quiet: the incident ends
	ins := r.e.Incidents(5)
	if len(ins) != 1 || ins[0].Open() {
		t.Fatalf("want one closed incident, got %d", len(ins))
	}
	in := ins[0]
	if hasFault(in, "Line 0's own access path") == nil && hasFault(in, "upload-path loss on that line") == nil {
		t.Fatal("single-line fault not named", in.Hypotheses)
	}
	found := false
	for _, h := range in.Hypotheses {
		for _, ev := range h.Evidence {
			found = found || strings.Contains(ev, "repeat about every 30s")
		}
	}
	if !found {
		t.Fatal("the 30 s period was not found", in.Hypotheses)
	}
	if a := in.Stats["absorption"].(map[string]any); a["verdict"] != "absorbed" || a["line_failures"] != 5 {
		t.Fatal("five single-line failures with the other line up must read as absorbed", a)
	}
	var opened, closed bool
	for len(sub) > 0 {
		switch (<-sub).Kind {
		case NoticeOpened:
			opened = true
		case NoticeClosed:
			closed = true
		}
	}
	if !opened || !closed {
		t.Fatal("subscribers were not told", opened, closed)
	}
}

func TestBothLinesDownWithAStallBlamesThisMachine(t *testing.T) {
	r := newRig(t)
	r.step(60)
	r.journal("process_stall", -1, "", 900)
	r.journal("link_down", 0, "silence", 0)
	r.journal("link_down", 1, "silence", 0)
	r.step(1)
	r.journal("link_up", 0, "", 400)
	r.journal("link_up", 1, "", 400)
	r.step(60)
	in := r.e.Incidents(1)[0]
	h := hasFault(in, "This PC or the client process stalled")
	if h == nil || h.Confidence != "high" {
		t.Fatal("the stall was not blamed", in.Hypotheses)
	}
}

func TestBothLinesDownTogetherWithoutAStallPointsAtTheExit(t *testing.T) {
	r := newRig(t)
	r.step(60)
	for i := 0; i < 3; i++ {
		r.journal("link_down", 0, "silence", 0)
		r.journal("link_down", 1, "silence", 0)
		r.step(1)
		r.journal("link_up", 0, "", 1000)
		r.journal("link_up", 1, "", 1000)
		r.step(10)
	}
	r.step(60)
	in := r.e.Incidents(1)[0]
	if hasFault(in, "common to both lines") == nil {
		t.Fatal("common cause not named", in.Hypotheses)
	}
	if hasFault(in, "This PC") != nil {
		t.Fatal("blamed the PC with no stall", in.Hypotheses)
	}
}

func TestLossAndLatencyWithoutFailuresIsCongestion(t *testing.T) {
	r := newRig(t)
	r.step(60)
	for i := 0; i < 8; i++ {
		r.rtt[1], r.jit[1] = 140, 30
		r.lost += 400
		r.step(1)
	}
	r.rtt[1], r.jit[1] = 22, 0.3
	r.step(90)
	in := r.e.Incidents(1)[0]
	if !strings.Contains(kinds(in), LossBurst) || !strings.Contains(kinds(in), LatencySpike) {
		t.Fatal("burst and spike not seen", kinds(in))
	}
	if hasFault(in, "Congestion") == nil {
		t.Fatal("congestion not named", in.Hypotheses)
	}
}

func TestAReturnWithinTheMergeWindowReopensTheSameIncident(t *testing.T) {
	r := newRig(t)
	r.step(60)
	r.journal("link_down", 1, "silence", 0)
	r.step(1)
	r.journal("link_up", 1, "", 500)
	r.step(31) // closes: quiet for 30 s
	if n := len(r.e.Incidents(5)); n != 1 || r.e.Incidents(1)[0].Open() {
		t.Fatal("want one closed incident", n)
	}
	r.journal("link_down", 1, "silence", 0)
	r.step(1)
	if ins := r.e.Incidents(5); len(ins) != 1 || !ins[0].Open() {
		t.Fatal("the return did not reopen the incident", len(ins))
	}
}

func TestCounterRestartsAreNotBursts(t *testing.T) {
	r := newRig(t)
	r.lost, r.exp = 5_000_000, 900_000
	r.step(30)
	r.lost, r.exp = 10, 2 // the client restarted
	r.step(30)
	if len(r.e.Incidents(5)) != 0 {
		t.Fatal("a counter reset produced an incident")
	}
}

func TestNeverArrivedAndExitSwitchAreEvents(t *testing.T) {
	r := newRig(t)
	r.step(40)
	r.never += 3
	r.exit = "138.0.0.2"
	r.step(1)
	r.step(60)
	in := r.e.Incidents(1)[0]
	if !strings.Contains(kinds(in), NeverArrived) || !strings.Contains(kinds(in), ExitSwitched) {
		t.Fatal("events missing", kinds(in))
	}
}

func TestInternetLostWhileLinesAreUp(t *testing.T) {
	r := newRig(t)
	r.step(40)
	r.ping = 0
	r.step(4)
	r.ping = 3
	r.step(60)
	in := r.e.Incidents(1)[0]
	if a := in.Stats["absorption"].(map[string]any); a["verdict"] != "failed" {
		t.Fatal("internet loss must read as not absorbed", a)
	}
	if in.Severity != Critical || !strings.Contains(kinds(in), InternetLost) || !strings.Contains(kinds(in), InternetBack) {
		t.Fatal("internet loss not tracked", in.Severity, kinds(in))
	}
}

func TestPeriodDetection(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	var ts []time.Time
	for i := 0; i < 6; i++ {
		ts = append(ts, base.Add(time.Duration(i)*30*time.Second+time.Duration(i%2)*time.Second))
	}
	if p, ok := periodic(ts); !ok || p < 28*time.Second || p > 32*time.Second {
		t.Fatal("regular events not found", p, ok)
	}
	irregular := []time.Time{base, base.Add(7 * time.Second), base.Add(50 * time.Second), base.Add(53 * time.Second), base.Add(140 * time.Second)}
	if _, ok := periodic(irregular); ok {
		t.Fatal("irregular events called periodic")
	}
}

func TestOtherProtocolLossDoesNotMakeAnIncidentPartial(t *testing.T) {
	in := &Incident{Events: []Event{{Kind: LinkDown, Line: 0}, {Kind: LinkUp, Line: 0, At: time.Unix(1_800_000_001, 0), Detail: map[string]any{"down_ms": 337.0}}}}
	a := absorption(in, map[string]any{"download_never_arrived": 56.0, "download_never_arrived_tcp_udp": 0.0})
	if a["verdict"] != "absorbed" || a["other_protocol_packets_lost"] != 56.0 || a["packets_lost_for_good"] != 0.0 {
		t.Fatal("56 non-TCP/UDP packets must not turn an absorbed failure into a partial one", a)
	}
	if !strings.Contains(strings.Join(a["reasons"].([]string), " "), "other protocols") {
		t.Fatal("the other-protocol loss must still be stated", a["reasons"])
	}
	b := absorption(in, map[string]any{"download_never_arrived": 56.0, "download_never_arrived_tcp_udp": 3.0})
	if b["verdict"] != "partial" {
		t.Fatal("TCP/UDP loss is partial", b)
	}
}
