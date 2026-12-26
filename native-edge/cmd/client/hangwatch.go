package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"time"
)

// The engine loop wakes every millisecond. Twice the client has frozen with its process alive, its status file
// stale and the LAN without Internet, and nothing was left to show where. The hang watchdog watches the loop's
// heartbeat: when it stops for hangAfter it writes every goroutine's stack to .runtime/hang-<time>.txt (the
// evidence), starts a detached helper that runs `desktopctl ensure` and `connect` once this process is gone,
// and exits, so the tunnel comes back in seconds without anyone disconnecting it by hand.
const (
	hangAfter       = 6 * time.Second // the loop is considered blocked after this long without a pass
	hangCheckEvery  = time.Second
	hangPauseGap    = 2 * time.Second // a check this late means the machine slept: not the loop's fault
	hangRecoverMax  = 3               // recoveries allowed per hangRecoverSpan; past it only the dump is written
	hangRecoverSpan = 10 * time.Minute
)

// hangDetector turns heartbeat readings into a verdict. It needs two consecutive stale readings, and it forgets
// everything when its own checks were delayed (suspend/resume, a stopped debugger), so a sleeping machine does
// not look like a frozen loop.
type hangDetector struct {
	after     time.Duration
	lastCheck time.Time
	strikes   int
}

func (d *hangDetector) check(now, beat time.Time) bool {
	if !d.lastCheck.IsZero() && now.Sub(d.lastCheck) > hangPauseGap {
		d.strikes = 0
		d.lastCheck = now
		return false
	}
	d.lastCheck = now
	if beat.IsZero() || now.Sub(beat) < d.after {
		d.strikes = 0
		return false
	}
	d.strikes++
	return d.strikes >= 2
}

// recentHangDumps counts hang dumps written within span, so a client that hangs again at once is not restarted
// forever.
func recentHangDumps(dir string, now time.Time, span time.Duration) int {
	matches, _ := filepath.Glob(filepath.Join(dir, "hang-*.txt"))
	n := 0
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && now.Sub(st.ModTime()) < span {
			n++
		}
	}
	return n
}

func writeHangDump(dir string, now, beat time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "hang-"+now.Format("20060102-150405")+".txt")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fmt.Fprintf(f, "engine loop blocked (or a Deliver call or a write to the stack is stuck: the beat is the oldest of the three): last pass %s (%s ago); dumped %s; pid %d\n\n", beat.Format(time.RFC3339Nano),
		now.Sub(beat).Round(time.Millisecond), now.Format(time.RFC3339Nano), os.Getpid())
	return path, pprof.Lookup("goroutine").WriteTo(f, 2)
}

const (
	// stackWriteStall is how long a write to the stack may stay blocked before the session is ended.
	stackWriteStall = 3 * time.Second
	// teardownLimit is how long ending a session may take before the client restarts itself.
	teardownLimit = 10 * time.Second
)

// guardTeardown restarts the client if done is not closed within teardownLimit. It runs outside the session's
// context on purpose: the session's own watchdog stops when that context ends.
func guardTeardown(done <-chan struct{}, dir string, logf func(string, ...any)) {
	select {
	case <-done:
		return
	case <-time.After(teardownLimit):
	}
	now := time.Now()
	if path, err := writeHangDump(dir, now, now.Add(-teardownLimit)); err == nil {
		logf("session teardown stuck for %s; goroutines in %s; restarting the client", teardownLimit, path)
	}
	if err := spawnRecovery(); err != nil {
		logf("restart helper failed: %v", err)
	}
	os.Exit(70)
}

// olderNonZero returns the older of two times, ignoring a zero time (nothing in progress).
func olderNonZero(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// watchBeat is the heartbeat the watchdog judges: the engine loop's last pass, or, while a Deliver call is in
// progress, the moment that call began if it is older. Delivery runs on one goroutine for the whole inbound side, so
// a Deliver stuck in a blocking write freezes the LAN and the PC's internet while the loop still answers BFD and keeps
// the status file fresh (2026-12-19 21:38: four minutes of total outage that no watchdog saw).
func watchBeat(loop, deliver time.Time) time.Time {
	if deliver.IsZero() || (!loop.IsZero() && loop.Before(deliver)) {
		return loop
	}
	return deliver
}

// startHangWatch runs until ctx ends. beat reports the engine loop's last pass; exit ends the process.
func startHangWatch(ctx context.Context, runtimeDir string, beat func() time.Time, logf func(string, ...any), recoverFn func() error, exit func(int)) {
	det := &hangDetector{after: hangAfter}
	go sampleStalls(ctx, runtimeDir, beat, logf)
	go sampleCPUSpikes(ctx, runtimeDir, logf)
	go func() {
		tick := time.NewTicker(hangCheckEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				last := beat()
				if !det.check(now, last) {
					continue
				}
				recent := recentHangDumps(runtimeDir, now, hangRecoverSpan)
				path, err := writeHangDump(runtimeDir, now, last)
				if err != nil {
					logf(`{"status":"hang_dump_failed","error":%q}`, err.Error())
				}
				if recent >= hangRecoverMax {
					logf(`{"status":"hang_detected","dump":%q,"recovery":"skipped: %d hangs in %s"}`, path, recent, hangRecoverSpan)
					return // leave it up for a human: one dump, no restart loop
				}
				logf(`{"status":"hang_detected","dump":%q,"stalled_ms":%d,"recovery":"restart"}`, path, now.Sub(last).Milliseconds())
				if err := recoverFn(); err != nil {
					logf(`{"status":"hang_recovery_failed","error":%q}`, err.Error())
					det.strikes = 0
					continue
				}
				exit(70)
				return
			}
		}
	}()
}
