package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"time"
)

// The client's CPU is small most of the time and spikes with traffic; an average profile taken on a quiet minute shows
// nothing, and a person cannot be present at the spike. The sampler reads the process's own CPU time every second and,
// when it used more than cpuSpikeCores of a core over that second, records a cpuSpikeProfile CPU profile to
// .runtime/cpu-<time>.pprof (open with `go tool pprof <client exe> <file>`). It never acts on the spike, is rate
// limited, and keeps only the newest cpuSpikeKeep files.
const (
	cpuSpikeEvery   = time.Second
	cpuSpikeCores   = 0.8
	cpuSpikeProfile = 6 * time.Second
	cpuSpikeGap     = 2 * time.Minute // at most one profile per gap
	cpuSpikeKeep    = 20
)

// cpuSpikeDue reports whether this much CPU over the last second, with the last profile this long ago, warrants a
// profile now.
func cpuSpikeDue(cores float64, now, lastProfile time.Time) bool {
	if cores < cpuSpikeCores {
		return false
	}
	return lastProfile.IsZero() || now.Sub(lastProfile) >= cpuSpikeGap
}

// pruneByPattern removes all but the newest keep files matching pattern in dir; the name carries the time, so the
// oldest sorts first.
func pruneByPattern(dir, pattern string, keep int) {
	matches, _ := filepath.Glob(filepath.Join(dir, pattern))
	if len(matches) <= keep {
		return
	}
	sort.Strings(matches)
	for _, m := range matches[:len(matches)-keep] {
		os.Remove(m)
	}
}

// writeCPUProfile records a CPU profile of length d to dir and returns its path. It fails when another CPU profile is
// already running.
func writeCPUProfile(ctx context.Context, dir string, now time.Time, d time.Duration) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "cpu-"+now.Format("20060102-150405.000")+".pprof")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := pprof.StartCPUProfile(f); err != nil {
		os.Remove(path)
		return "", err
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
	pprof.StopCPUProfile()
	return path, nil
}

func sampleCPUSpikes(ctx context.Context, dir string, logf func(string, ...any)) {
	tick := time.NewTicker(cpuSpikeEvery)
	defer tick.Stop()
	prevCPU, prevAt := processCPU(), time.Now()
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			cpu := processCPU()
			cores := float64(cpu-prevCPU) / float64(now.Sub(prevAt))
			prevCPU, prevAt = cpu, now
			if !cpuSpikeDue(cores, now, last) {
				continue
			}
			last = now
			path, err := writeCPUProfile(ctx, dir, now, cpuSpikeProfile)
			if err != nil {
				logf(`{"status":"cpu_profile_failed","error":%q}`, err.Error())
			} else {
				pruneByPattern(dir, "cpu-*.pprof", cpuSpikeKeep)
				logf(`{"status":"cpu_spike_sampled","cores":%.2f,"profile":%q}`, cores, path)
			}
			prevCPU, prevAt = processCPU(), time.Now() // the profile's own seconds are not a new spike
		}
	}
}
