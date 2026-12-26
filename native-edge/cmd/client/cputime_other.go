//go:build !windows

package main

import (
	"syscall"
	"time"
)

// processCPU is the CPU time (user plus system) this process has used so far; 0 when the OS will not say.
func processCPU() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
