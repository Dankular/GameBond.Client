package main

import (
	"time"

	"golang.org/x/sys/windows"
)

// processCPU is the CPU time (user plus kernel) this process has used so far; 0 when Windows will not say.
func processCPU() time.Duration {
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(windows.CurrentProcess(), &created, &exited, &kernel, &user); err != nil {
		return 0
	}
	ticks := func(f windows.Filetime) int64 { return int64(f.HighDateTime)<<32 | int64(f.LowDateTime) } // 100 ns units
	return time.Duration(ticks(kernel)+ticks(user)) * 100
}
