package main

import (
	"testing"
	"time"

	"gamebond.local/nativeedge/dishwatch"
)

func TestNoteOutagesSeedsThenAnnouncesOnlyNewOnes(t *testing.T) {
	var d dishState
	old := []dishwatch.Outage{{Cause: 6, StartNS: 100, Duration: time.Second}, {Cause: 13, StartNS: 200, Duration: 15 * time.Second}}
	if got := d.noteOutages(old); len(got) != 0 {
		t.Fatalf("history before start announced: %+v", got)
	}
	if got := d.noteOutages(old); len(got) != 0 {
		t.Fatalf("repeat announced: %+v", got)
	}
	next := append(append([]dishwatch.Outage(nil), old...), dishwatch.Outage{Cause: 7, StartNS: 300, Duration: 600 * time.Millisecond, Switched: true})
	got := d.noteOutages(next)
	if len(got) != 1 || got[0].Cause != 7 || d.newOutages["no_downlink"] != 1 || d.lastOutage == nil || d.lastOutage.StartNS != 300 {
		t.Fatalf("%+v %+v", got, d.newOutages)
	}
	if got := d.noteOutages(next); len(got) != 0 {
		t.Fatalf("announced twice: %+v", got)
	}
}
