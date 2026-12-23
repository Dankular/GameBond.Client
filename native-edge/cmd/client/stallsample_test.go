package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStallDue(t *testing.T) {
	now := time.Now()
	if stallDue(now, now.Add(-50*time.Millisecond), time.Time{}) {
		t.Fatal("a 50 ms old beat is normal")
	}
	if !stallDue(now, now.Add(-200*time.Millisecond), time.Time{}) {
		t.Fatal("a 200 ms old beat is a stall")
	}
	if stallDue(now, now.Add(-200*time.Millisecond), now.Add(-time.Second)) {
		t.Fatal("dumps are rate limited")
	}
	if !stallDue(now, now.Add(-200*time.Millisecond), now.Add(-time.Minute)) {
		t.Fatal("an old dump must not block a new one")
	}
	if stallDue(now, time.Time{}, time.Time{}) {
		t.Fatal("no beat yet is not a stall")
	}
}

func TestStallDumpWrittenAndPruned(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for i := 0; i < 5; i++ {
		if _, err := writeStallDump(dir, now.Add(time.Duration(i)*time.Second), now); err != nil {
			t.Fatal(err)
		}
	}
	pruneStallDumps(dir, 2)
	got, _ := filepath.Glob(filepath.Join(dir, "stall-*.txt"))
	if len(got) != 2 {
		t.Fatalf("kept %d dumps, want 2", len(got))
	}
	b, _ := os.ReadFile(got[0])
	if len(b) < 100 {
		t.Fatal("dump is empty")
	}
}
