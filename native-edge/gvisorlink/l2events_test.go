package gvisorlink

import (
	"testing"
	"time"
)

func TestDeviceEventsRecordChangesAfterBaseline(t *testing.T) {
	var e deviceEvents
	t0 := time.Unix(1000, 0)
	mac := "aa:bb:cc:dd:ee:01"

	e.observe(t0, map[string]*Device{mac: {State: "online", IP: "10.0.0.2"}})
	if n := len(e.list(mac)); n != 0 {
		t.Fatalf("baseline build must not record events, got %d", n)
	}

	e.observe(t0.Add(time.Second), map[string]*Device{mac: {State: "idle", IP: "10.0.0.3"}, "aa:bb:cc:dd:ee:02": {State: "online"}})
	got := e.list(mac)
	if len(got) != 2 {
		t.Fatalf("want a state and an ip event, got %v", got)
	}
	if n := len(e.list("aa:bb:cc:dd:ee:02")); n != 1 {
		t.Fatalf("a new device should record one appeared event, got %d", n)
	}

	e.observe(t0.Add(2*time.Second), map[string]*Device{mac: {State: "idle", IP: "10.0.0.3"}})
	if n := len(e.list(mac)); n != 2 {
		t.Fatalf("an unchanged build must add nothing, got %d events", n)
	}
}

func TestDeviceEventsAreBounded(t *testing.T) {
	var e deviceEvents
	mac := "aa:bb:cc:dd:ee:01"
	e.observe(time.Unix(1, 0), map[string]*Device{mac: {State: "online"}})
	for i := 0; i < maxEventsPerDevice*3; i++ {
		state := "idle"
		if i%2 == 1 {
			state = "online"
		}
		e.observe(time.Unix(int64(2+i), 0), map[string]*Device{mac: {State: state}})
	}
	if n := len(e.list(mac)); n != maxEventsPerDevice {
		t.Fatalf("ring must cap at %d, got %d", maxEventsPerDevice, n)
	}
}
