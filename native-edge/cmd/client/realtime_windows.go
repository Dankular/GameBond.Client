package main

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// tuneProcess asks Windows for a 1 ms timer tick (the default is 15.6 ms, which is the
// size of the stalls and clumps a sleeping loop produces) and a high priority, so a game or a build running on
// the same machine cannot hold the packet loop off a core: the whole LAN's traffic and DNS pass through it.
func tuneProcess() {
	if winmm := syscall.NewLazyDLL("winmm.dll"); winmm.NewProc("timeBeginPeriod").Find() == nil {
		winmm.NewProc("timeBeginPeriod").Call(1)
	}
	windows.SetPriorityClass(windows.CurrentProcess(), windows.HIGH_PRIORITY_CLASS)
}
