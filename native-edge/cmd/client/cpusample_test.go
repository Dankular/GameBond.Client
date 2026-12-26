package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCPUSpikeDue(t *testing.T) {
	now := time.Now()
	if cpuSpikeDue(0.3, now, time.Time{}) {
		t.Fatal("0.3 of a core is normal")
	}
	if !cpuSpikeDue(1.5, now, time.Time{}) {
		t.Fatal("1.5 cores is a spike")
	}
	if cpuSpikeDue(1.5, now, now.Add(-10*time.Second)) {
		t.Fatal("profiles are rate limited")
	}
	if !cpuSpikeDue(1.5, now, now.Add(-time.Hour)) {
		t.Fatal("an old profile must not block a new one")
	}
}

func TestProcessCPUGrowsWithWork(t *testing.T) {
	before := processCPU()
	deadline := time.Now().Add(150 * time.Millisecond)
	for x := 0; time.Now().Before(deadline); x++ {
		_ = x * x
	}
	if after := processCPU(); after <= before {
		t.Fatalf("process CPU did not grow: %v -> %v", before, after)
	}
}

func TestCPUProfileWrittenAndPruned(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for i := 0; i < 4; i++ {
		path, err := writeCPUProfile(context.Background(), dir, now.Add(time.Duration(i)*time.Second), 20*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path); err != nil || info.Size() == 0 {
			t.Fatalf("profile %s missing or empty: %v", path, err)
		}
	}
	pruneByPattern(dir, "cpu-*.pprof", 2)
	if got, _ := filepath.Glob(filepath.Join(dir, "cpu-*.pprof")); len(got) != 2 {
		t.Fatalf("kept %d profiles, want 2", len(got))
	}
}
