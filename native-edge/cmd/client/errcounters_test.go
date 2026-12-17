package main

import (
	"testing"

	"gamebond.local/nativeedge/client"
	"gamebond.local/nativeedge/errhist"
	"github.com/Dankular/GameBond.Core/bond"
)

// Every counter the mapping produces must be a kind the history knows, or its errors would be dropped silently.
func TestErrorCountersUseKnownKinds(t *testing.T) {
	known := map[string]bool{}
	for _, k := range errhist.Kinds {
		known[k.Key] = true
	}
	for _, k := range errhist.Recoveries {
		known[k.Key] = true
	}
	for key := range errorCounters(client.Snapshot{}, 1, true) {
		if !known[key] {
			t.Errorf("%q is not an errhist kind", key)
		}
	}
}

func TestErrorCountersValues(t *testing.T) {
	var s client.Snapshot
	s.Sender.SocketErrors, s.Reorder.Lost, s.Receiver.ReplayTooOld, s.Receiver.ReplayTooFar, s.Loop.DeliverDropped = 3, 5, 2, 4, 9
	c := errorCounters(s, 11, true)
	if c["socket_send_errors"] != 3 || c["never_arrived"] != 5 || c["replay_rejected"] != 6 || c["delivery_queue_full"] != 9 || c["os_udp_receive_errors"] != 11 {
		t.Fatalf("%v", c)
	}
	if _, ok := errorCounters(s, 0, false)["os_udp_receive_errors"]; ok {
		t.Fatal("an unavailable OS counter must be left out, not reported as zero")
	}
}

func TestLinkHealthBySlot(t *testing.T) {
	s := client.Snapshot{Paths: []bond.PathSnapshot{{Local: 0, Healthy: true}, {Local: 2, Healthy: false}}}
	if h := linkHealth(s); !h[0] || h[2] || len(h) != 2 {
		t.Fatalf("%v", h)
	}
}

func TestRecoveryCountersAndLinkCounts(t *testing.T) {
	var s client.Snapshot
	s.Sender.RepairCopies, s.Sender.SackResent, s.Sender.ParitySent, s.Receiver.FECRecovered, s.Sender.FailoverReplayed, s.Sender.FastReroutes = 1, 2, 3, 4, 5, 6
	c := errorCounters(s, 0, false)
	if c["repair_sent"] != 1 || c["resent_at_once"] != 2 || c["parity_sent"] != 3 || c["parity_recovered"] != 4 || c["failover_replayed"] != 5 || c["fast_reroutes"] != 6 {
		t.Fatalf("%v", c)
	}
	s.Paths = []bond.PathSnapshot{{Healthy: true}, {Healthy: false}, {Healthy: true}}
	if total, healthy := linkCounts(s); total != 3 || healthy != 2 {
		t.Fatalf("%d/%d", healthy, total)
	}
}

// The history must never see the counter fall: a late packet that fills an old hole used to look like a reset
// and added the whole total again (about 1,200 became 43,000 in an hour).
func TestLostMeterIsMonotonicWhenLatePacketsFillHoles(t *testing.T) {
	var m lostMeter
	if got := m.step(100, 40); got != 60 {
		t.Fatalf("seed: %d", got)
	}
	prev := uint64(60)
	// Skipped grows by 5 while 8 late packets fill older holes (net -3): Lost would fall 60 -> 57.
	got := m.step(105, 48)
	if got < prev {
		t.Fatalf("meter fell from %d to %d", prev, got)
	}
	if got != 60 {
		t.Fatalf("net-negative interval must add nothing, got %d", got)
	}
	if got = m.step(110, 48); got != 65 {
		t.Fatalf("5 new holes unfilled: want 65, got %d", got)
	}
	// Feeding it through the tracker must not produce a spike when the raw Lost would have fallen.
	tr := errhist.New()
	tr.Observe(map[string]uint64{"never_arrived": m.step(110, 48)})
	tr.Observe(map[string]uint64{"never_arrived": m.step(111, 60)})
	var sum uint64
	for _, k := range tr.View()["kinds"].([]map[string]any) {
		if k["key"] == "never_arrived" {
			sum, _ = k["session"].(uint64)
		}
	}
	if sum > 10 {
		t.Fatalf("history saw %d new errors for a quiet interval", sum)
	}
}
