package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Dankular/GameBond.Core/bond"
)

// gridOffsetMS is where the recorded drops land in each 15 s period (link_down is logged ~9.0 s into it).
const gridOffsetMS = 8970

func TestGridWindowEdges(t *testing.T) {
	base := time.UnixMilli(1796781060000 - 1796781060000%15000)
	at := base.Add(gridOffsetMS * time.Millisecond)
	if on, _ := gridWindow(at, 15000, gridOffsetMS, 700, 1800); !on {
		t.Error("drop is outside the window")
	}
	if on, _ := gridWindow(at.Add(-800*time.Millisecond), 15000, gridOffsetMS, 700, 1800); on {
		t.Error("window opens too early")
	}
	if on, _ := gridWindow(at.Add(2*time.Second), 15000, gridOffsetMS, 700, 1800); on {
		t.Error("window stays open too long")
	}
	if on, _ := gridWindow(base, 0, 0, 0, 0); on {
		t.Error("period 0 is off")
	}
}

// Replays the recorded outage journal and reports how much of it the grid window would have covered.
func TestGridWindowAgainstRecordedOutageJournal(t *testing.T) {
	dir := filepath.Join("..", "..", "..", ".runtime", "outages")
	if _, err := os.Stat(dir); err != nil {
		t.Skip("no outage journal on this machine")
	}
	events, err := bond.ReadOutageLog(dir, 100000, nil)
	if err != nil {
		t.Fatal(err)
	}
	var total, hit int
	for _, e := range events {
		if e.Kind != "link_down" || e.Cause != "silence" || e.Slot != 0 {
			continue
		}
		total++
		if on, _ := gridWindow(time.UnixMilli(e.AtMS), 15000, gridOffsetMS, 700, 1800); on {
			hit++
		}
	}
	if total < 10 {
		t.Skipf("only %d recorded drops", total)
	}
	t.Logf("window covers %d of %d recorded drops (%.0f%% against a 17%% base rate)", hit, total, 100*float64(hit)/float64(total))
	// Measured on 267 drops over two hours: the phase is close to uniform, so a fixed 15 s grid is not supported
	// by the data (an earlier 41-drop sample looked like 68%, which was a small-sample artefact). The feature stays
	// opt-in (grid_seconds 0) and this test only reports coverage.
	if float64(hit)/float64(total) >= 0.4 {
		t.Logf("grid hypothesis holds on this journal")
	}
}
