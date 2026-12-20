package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHangDetectorNeedsTwoStaleReadings(t *testing.T) {
	d := &hangDetector{after: 6 * time.Second}
	t0 := time.Unix(1000, 0)
	beat := t0
	// The watchdog checks once a second.
	for s := 1; s <= 5; s++ {
		if d.check(t0.Add(time.Duration(s)*time.Second), beat) {
			t.Fatalf("a beat only %d s old must not be a hang", s)
		}
	}
	if d.check(t0.Add(6*time.Second), beat) {
		t.Fatal("one stale reading must not trigger: the loop may just have been descheduled")
	}
	if !d.check(t0.Add(7*time.Second), beat) {
		t.Fatal("two consecutive stale readings must be reported as a hang")
	}
}

func TestHangDetectorResetsWhenTheLoopMovesAgain(t *testing.T) {
	d := &hangDetector{after: 6 * time.Second}
	t0 := time.Unix(1000, 0)
	d.check(t0.Add(7*time.Second), t0)
	if d.check(t0.Add(8*time.Second), t0.Add(7500*time.Millisecond)) {
		t.Fatal("a beat that moved must clear the strike")
	}
	if d.check(t0.Add(9*time.Second), t0) {
		t.Fatal("the strike count must have been cleared, so one stale reading is not enough")
	}
}

func TestHangDetectorIgnoresASleepingMachine(t *testing.T) {
	d := &hangDetector{after: 6 * time.Second}
	t0 := time.Unix(1000, 0)
	d.check(t0.Add(time.Second), t0)
	// The machine slept for a minute: the watchdog's own check is 60 s late, and the loop has not run yet.
	if d.check(t0.Add(61*time.Second), t0) {
		t.Fatal("a check that was itself delayed (suspend/resume) must not count against the loop")
	}
	if d.check(t0.Add(62*time.Second), t0) {
		t.Fatal("the first reading after a pause must start from zero strikes")
	}
}

func TestHangDetectorIgnoresBeforeTheLoopStarts(t *testing.T) {
	d := &hangDetector{after: time.Second}
	for i := 0; i < 5; i++ {
		if d.check(time.Unix(1000+int64(i), 0), time.Time{}) {
			t.Fatal("no beat yet means the loop has not started, not that it hangs")
		}
	}
}

func TestHangDumpHasEveryGoroutineAndCountsRecentOnes(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	path, err := writeHangDump(dir, now, now.Add(-10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	s := string(b)
	if !strings.Contains(s, "engine loop blocked") || !strings.Contains(s, "goroutine ") || !strings.Contains(s, "TestHangDump") {
		t.Fatalf("dump must name the stall and carry full goroutine stacks, got:\n%.400s", s)
	}
	if n := recentHangDumps(dir, now, 10*time.Minute); n != 1 {
		t.Fatalf("one fresh dump, counted %d", n)
	}
	old := now.Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if n := recentHangDumps(dir, now, 10*time.Minute); n != 0 {
		t.Fatalf("an hour-old dump must not count, counted %d", n)
	}
}

func TestHangWatchDumpsRecoversAndExitsOnAFrozenLoop(t *testing.T) {
	dir := t.TempDir()
	frozen := time.Now().Add(-time.Minute)
	var recovered atomic.Int32
	exited := make(chan int, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startHangWatch(ctx, dir, func() time.Time { return frozen }, func(string, ...any) {},
		func() error { recovered.Add(1); return nil }, func(code int) { exited <- code })
	select {
	case code := <-exited:
		if code != 70 || recovered.Load() != 1 {
			t.Fatalf("exit %d, recoveries %d", code, recovered.Load())
		}
	case <-time.After(6 * time.Second):
		t.Fatal("a frozen loop was not detected")
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "hang-*.txt")); len(m) != 1 {
		t.Fatalf("expected one dump, found %v", m)
	}
}

func TestHangWatchStaysQuietWhileTheLoopBeats(t *testing.T) {
	dir := t.TempDir()
	exited := make(chan int, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startHangWatch(ctx, dir, time.Now, func(string, ...any) {}, func() error { return nil }, func(code int) { exited <- code })
	select {
	case <-exited:
		t.Fatal("a beating loop must never be restarted")
	case <-time.After(3500 * time.Millisecond):
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "hang-*.txt")); len(m) != 0 {
		t.Fatalf("no dump expected, found %v", m)
	}
}

func TestHangWatchStopsRestartingAfterRepeatedHangs(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < hangRecoverMax; i++ {
		p := filepath.Join(dir, "hang-2026010"+string(rune('1'+i))+"-000000.txt")
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var recovered atomic.Int32
	exited := make(chan int, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startHangWatch(ctx, dir, func() time.Time { return time.Now().Add(-time.Minute) }, func(string, ...any) {},
		func() error { recovered.Add(1); return nil }, func(code int) { exited <- code })
	select {
	case <-exited:
		t.Fatal("after repeated hangs the client must stay up for a human, not restart in a loop")
	case <-time.After(3500 * time.Millisecond):
	}
	if recovered.Load() != 0 {
		t.Fatalf("no recovery expected, got %d", recovered.Load())
	}
}

func TestWatchBeatCoversStuckDelivery(t *testing.T) {
	now := time.Now()
	loop := now.Add(-time.Millisecond) // the engine loop is healthy
	if got := watchBeat(loop, time.Time{}); !got.Equal(loop) {
		t.Fatalf("idle delivery must leave the loop beat alone: %v", got)
	}
	stuck := now.Add(-20 * time.Second)
	if got := watchBeat(loop, stuck); !got.Equal(stuck) {
		t.Fatalf("a Deliver stuck for 20 s must be the beat the watchdog sees: %v", got)
	}
	det := &hangDetector{after: hangAfter}
	if det.check(now, watchBeat(loop, stuck)) || !det.check(now.Add(time.Second), watchBeat(loop, stuck)) {
		t.Fatal("two stale readings of a stuck delivery must trip the detector")
	}
	// A Deliver that began a moment ago is normal and must not trip anything.
	det = &hangDetector{after: hangAfter}
	if det.check(now, watchBeat(loop, now.Add(-50*time.Millisecond))) || det.check(now.Add(time.Second), watchBeat(loop, now.Add(-50*time.Millisecond))) {
		t.Fatal("a fresh Deliver call is not a hang")
	}
	// Before the loop has ever beaten, the delivery start is not hidden by the zero loop beat.
	if got := watchBeat(time.Time{}, stuck); !got.Equal(stuck) {
		t.Fatalf("zero loop beat must not mask a stuck delivery: %v", got)
	}
}

func TestOlderNonZero(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Minute)
	if got := olderNonZero(time.Time{}, time.Time{}); !got.IsZero() {
		t.Fatal("two zero times must stay zero")
	}
	if got := olderNonZero(now, time.Time{}); !got.Equal(now) {
		t.Fatal("a zero second time must be ignored")
	}
	if got := olderNonZero(time.Time{}, old); !got.Equal(old) {
		t.Fatal("a zero first time must be ignored")
	}
	if got := olderNonZero(now, old); !got.Equal(old) {
		t.Fatal("the older time wins")
	}
}
