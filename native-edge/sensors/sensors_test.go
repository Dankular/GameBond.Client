package sensors

import (
	"strings"
	"testing"
	"time"

	"gamebond.local/nativeedge/netstate"
)

type rig struct {
	m          *Manager
	e          *netstate.Engine
	now        time.Time
	seq        float64
	events     []any
	never      float64
	neverOther float64
	lost       float64
}

func newRig() *rig {
	e := netstate.New()
	return &rig{m: NewManager(e), e: e, now: time.Unix(1_800_000_000, 0)}
}

func (r *rig) journal(kind string, slot int, cause string, downMS float64) {
	r.seq++
	m := map[string]any{"seq": r.seq, "kind": kind, "slot": float64(slot)}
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

func (r *rig) step(n int) {
	for i := 0; i < n; i++ {
		r.now = r.now.Add(time.Second)
		doc := map[string]any{
			"state":         "running",
			"exit":          map[string]any{"active": "e1", "servers": []any{map[string]any{"address": "e1", "state": "active", "failures": 0.0}}},
			"internet_ping": map[string]any{"results": []any{map[string]any{"ok": true, "ms": 30.0}}},
			"loss_causes": map[string]any{
				"upload":   map[string]any{"frames_lost_on_wire": r.lost, "unrecoverable": 0.0},
				"download": map[string]any{"never_arrived": r.never + r.neverOther, "never_arrived_tcp": r.never, "never_arrived_udp": 0.0},
				"local":    map[string]any{"loop_stalls": 0.0},
			},
			"transport": map[string]any{
				"paths": []any{
					map[string]any{"slot": 0.0, "name": "Ethernet", "rtt_ms": 50.0, "rtt_jitter_ms": 5.0, "bfd": map[string]any{"state": "up"}},
					map[string]any{"slot": 1.0, "name": "WiFi", "rtt_ms": 20.0, "rtt_jitter_ms": 0.3, "bfd": map[string]any{"state": "up"}},
				},
				"queue":   map[string]any{"Expired": 0.0},
				"outages": map[string]any{"events": append([]any(nil), r.events...)},
			},
		}
		r.e.Observe(doc, r.now)
		r.m.Observe(doc, r.now)
	}
}

func claims(ev []Evidence) string {
	var s []string
	for _, e := range ev {
		s = append(s, e.Sensor+"/"+e.Kind+":"+e.Level.String())
	}
	return strings.Join(s, " ")
}

func TestAnAbsorbedFailureIsInfoAndEarnsADigestNotAlarm(t *testing.T) {
	r := newRig()
	r.step(40)
	for i := 0; i < 4; i++ {
		r.journal("link_down", 0, "peer_not_hearing_us", 0)
		r.step(1)
		r.journal("link_up", 0, "", 500)
		r.step(30)
	}
	ev := r.m.Board.Query(Filter{Sensor: "link"})
	got := claims(ev)
	if !strings.Contains(got, "link/failure:info") || !strings.Contains(got, "link/recovery:info") || strings.Contains(got, "concerning") {
		t.Fatal("an absorbed failure must be routine:", got)
	}
	if !strings.Contains(got, "link/reliability") {
		t.Fatal("no rolling reliability statement:", got)
	}
	ins := r.m.Insights(r.now)
	if len(ins) != 1 || ins[0].Key != "digest" || !strings.Contains(ins[0].Text, "all absorbed") || ins[0].Level != Info {
		t.Fatal("want one calm digest", ins)
	}
	if again := r.m.Insights(r.now.Add(time.Minute)); len(again) != 0 {
		t.Fatal("a steady situation was repeated", again)
	}
}

func TestLossForGoodIsConcerningAndAsksForAFollowup(t *testing.T) {
	r := newRig()
	r.step(30)
	r.never += 6
	r.step(12)
	if got := claims(r.m.Board.Query(Filter{Sensor: "loss"})); !strings.Contains(got, "loss/lost_for_good:concerning") {
		t.Fatal(got)
	}
	ins := r.m.Insights(r.now)
	var found *Insight
	for i := range ins {
		if ins[i].Key == "not_absorbed" {
			found = &ins[i]
		}
	}
	if found == nil || found.Level != Concerning || found.Followup == nil || found.Followup.After != 5*time.Minute {
		t.Fatal("not flagged as unabsorbed with a follow-up", ins)
	}
}

func TestCoveredLossIsNotAProblem(t *testing.T) {
	r := newRig()
	r.step(30)
	r.lost += 120
	r.step(12)
	got := claims(r.m.Board.Query(Filter{Sensor: "loss"}))
	if !strings.Contains(got, "covered_loss:info") || strings.Contains(got, "concerning") {
		t.Fatal(got)
	}
}

func TestBothLinesFailingWithAStallBlamesTheHost(t *testing.T) {
	r := newRig()
	r.step(30)
	r.journal("process_stall", -1, "", 800)
	r.journal("link_down", 0, "silence", 0)
	r.journal("link_down", 1, "silence", 0)
	r.step(2)
	r.journal("link_up", 0, "", 900)
	r.journal("link_up", 1, "", 900)
	r.step(5)
	var key string
	for _, in := range r.m.Insights(r.now) {
		key += in.Key + " "
	}
	if !strings.Contains(key, "common_cause_host") {
		t.Fatal("host cause not drawn:", key, claims(r.m.Board.Query(Filter{})))
	}
}

func TestBoardFoldsRepeatsAndKeepsLevelRises(t *testing.T) {
	b := NewBoard()
	now := time.Unix(1_800_000_000, 0)
	b.Add(Evidence{At: now, Sensor: "s", Subject: "x", Kind: "k", Level: Info, Claim: "a"})
	b.Add(Evidence{At: now.Add(time.Second), Sensor: "s", Subject: "x", Kind: "k", Level: Info, Claim: "a"})
	b.Add(Evidence{At: now.Add(2 * time.Second), Sensor: "s", Subject: "x", Kind: "k", Level: Concerning, Claim: "a"})
	ev := b.Query(Filter{})
	if len(ev) != 2 || ev[0].Count != 2 || ev[1].Level != Concerning {
		t.Fatal("fold", ev)
	}
	if top := b.Top(now, 5); len(top) != 1 || top[0].Level != Concerning {
		t.Fatal("top", top)
	}
}

func TestEverySensorHasAScopeAndNoWriteTools(t *testing.T) {
	m := NewManager(netstate.New())
	for _, s := range m.Sensors() {
		if len(s.Tools()) == 0 || s.Role() == "" || !strings.Contains(s.Prompt(), "FINDING:") {
			t.Fatal("sensor not fully described:", s.Name())
		}
		for _, tool := range s.Tools() {
			if strings.Contains(tool, "followup") || strings.Contains(tool, "record") {
				t.Fatal("a sensor may not change agent state:", s.Name(), tool)
			}
		}
	}
}

func TestOtherProtocolLossIsNotConcerning(t *testing.T) {
	r := newRig()
	r.step(30)
	r.neverOther += 56
	r.step(12)
	got := claims(r.m.Board.Query(Filter{Sensor: "loss"}))
	if !strings.Contains(got, "lost_other_protocols:info") || strings.Contains(got, "concerning") {
		t.Fatal(got)
	}
	for _, in := range r.m.Insights(r.now) {
		if in.Key == "not_absorbed" {
			t.Fatal("other-protocol loss must not raise a not-absorbed insight")
		}
	}
}
