package main

import (
	"testing"

	"github.com/Dankular/GameBond.Core/bond"
	"gamebond.local/nativeedge/client"
)

func TestLossCausesSeparateDamagedFramesFromIntactOnes(t *testing.T) {
	var s client.Snapshot
	s.Receiver.MalformedBy[bond.MalformedShort] = 3
	s.Receiver.MalformedBy[bond.MalformedAuth] = 2
	s.Receiver.MalformedBy[bond.MalformedFECRebuild] = 40
	s.Receiver.MalformedSample[bond.MalformedFECRebuild] = "n=1 len=90"
	s.Paths = []bond.PathSnapshot{{Local: 0, Refused: map[string]uint64{"fec_rebuild_invalid": 40}}, {Local: 1, Refused: map[string]uint64{"truncated": 3}}, {Local: 2}}
	r := lossCauses(s)["refused"].(map[string]any)
	if r["damaged_in_flight"].(uint64) != 5 || r["arrived_intact"].(uint64) != 40 {
		t.Fatalf("damaged %v intact %v", r["damaged_in_flight"], r["arrived_intact"])
	}
	k := r["kinds"].(map[string]any)["fec_rebuild_invalid"].(map[string]any)
	if k["count"].(uint64) != 40 || k["damaged_in_flight"].(bool) || k["sample"].(string) == "" {
		t.Fatalf("fec_rebuild_invalid %v", k)
	}
	lines := r["by_line"].(map[string]any)
	if len(lines) != 2 || lines["0"].(map[string]uint64)["fec_rebuild_invalid"] != 40 || lines["1"].(map[string]uint64)["truncated"] != 3 {
		t.Fatalf("by_line %v", lines)
	}
}

// The upload total is counted once: the widget adds its parts (expired, not repairable, attempts used) only for display.
func TestLossCausesUploadTotalIsNotMislabelled(t *testing.T) {
	var s client.Snapshot
	s.Sender.SackUnrecoverable, s.Sender.SackExhausted = 125, 125
	up := lossCauses(s)["upload"].(map[string]any)
	if _, old := up["unrecoverable_no_cache"]; old {
		t.Fatal("the total is still published under the no_cache name")
	}
	if up["unrecoverable"].(uint64) != 125 || up["unrecoverable_attempts_used"].(uint64) != 125 {
		t.Fatalf("%v", up)
	}
}
