package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"time"
)

// The hang watchdog only acts after six seconds. The stalls that drop the bond are far shorter (150 to 400 ms:
// "the client process did not run" in the outage log), so nothing recorded where the loop was while it stood
// still. The sampler watches the same heartbeat every 15 ms and, when it is more than stallSampleAfter old, writes
// every goroutine's stack to .runtime/stall-<time>.txt while the stall is still going. It never acts on the stall,
// is rate limited, and keeps only the newest stallSampleKeep files.
const (
	stallSampleEvery = 15 * time.Millisecond
	stallSampleAfter = 120 * time.Millisecond
	stallSampleGap   = 20 * time.Second // at most one dump per gap
	stallSampleKeep  = 30
)

// stallDue reports whether a heartbeat this old, with the last dump this long ago, warrants a dump now.
func stallDue(now, beat, lastDump time.Time) bool {
	if beat.IsZero() || now.Sub(beat) < stallSampleAfter {
		return false
	}
	return lastDump.IsZero() || now.Sub(lastDump) >= stallSampleGap
}

func writeStallDump(dir string, now, beat time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "stall-"+now.Format("20060102-150405.000")+".txt")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fmt.Fprintf(f, "heartbeat is %s old at %s (pid %d): the engine loop, or a Deliver call, has not finished a pass\n\n",
		now.Sub(beat).Round(time.Millisecond), now.Format(time.RFC3339Nano), os.Getpid())
	return path, pprof.Lookup("goroutine").WriteTo(f, 2)
}

// pruneStallDumps removes all but the newest keep stall dumps.
func pruneStallDumps(dir string, keep int) {
	matches, _ := filepath.Glob(filepath.Join(dir, "stall-*.txt"))
	if len(matches) <= keep {
		return
	}
	sort.Strings(matches) // the name carries the time, so oldest sorts first
	for _, m := range matches[:len(matches)-keep] {
		os.Remove(m)
	}
}

func sampleStalls(ctx context.Context, dir string, beat func() time.Time, logf func(string, ...any)) {
	tick := time.NewTicker(stallSampleEvery)
	defer tick.Stop()
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			b := beat()
			if !stallDue(now, b, last) {
				continue
			}
			last = now
			path, err := writeStallDump(dir, now, b)
			if err != nil {
				logf(`{"status":"stall_dump_failed","error":%q}`, err.Error())
				continue
			}
			pruneStallDumps(dir, stallSampleKeep)
			logf(`{"status":"stall_sampled","stalled_ms":%d,"dump":%q}`, now.Sub(b).Milliseconds(), path)
		}
	}
}
