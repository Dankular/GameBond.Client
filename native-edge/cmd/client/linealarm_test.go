package main

import "testing"

func TestLineWatchRaisesSingleAndNoLine(t *testing.T) {
	var w lineWatch
	names := []string{"Ethernet", "WiFi 2"}
	for i := 0; i < 20; i++ {
		if a := w.observe(names, []bool{true, true}); len(a) != 0 {
			t.Fatalf("alarm with both lines healthy: %v", a)
		}
	}
	for i := 1; i < lineAlarmTicks; i++ {
		if a := w.observe(names, []bool{true, false}); len(a) != 0 {
			t.Fatalf("alarm after only %d ticks on one line: %v", i, a)
		}
	}
	a := w.observe(names, []bool{true, false})
	if len(a) != 1 || a[0].Kind != "single_line" {
		t.Fatalf("want single_line, got %v", a)
	}
	for i := 0; i < noLineAlarmTicks-1; i++ {
		w.observe(names, []bool{false, false})
	}
	a = w.observe(names, []bool{false, false})
	if len(a) != 1 || a[0].Kind != "no_line" {
		t.Fatalf("want no_line, got %v", a)
	}
	if a := w.observe(names, []bool{true, true}); len(a) != 0 {
		t.Fatalf("alarm did not clear: %v", a)
	}
}

func TestLineWatchIgnoresSingleLineSetups(t *testing.T) {
	var w lineWatch
	for i := 0; i < 30; i++ {
		if a := w.observe([]string{"Ethernet"}, []bool{false}); len(a) != 0 {
			t.Fatalf("a one-line setup cannot lose redundancy: %v", a)
		}
	}
}
