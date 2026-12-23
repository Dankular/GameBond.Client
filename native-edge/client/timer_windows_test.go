package client

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The client binary asks Windows for a 1 ms timer and opts out of power throttling at start (cmd/client
// realtime_windows.go). A test process does neither, and on Windows 11 a process that has not asked sleeps in 15.6 ms
// steps whatever the system-wide resolution is, so the pacing tests would measure the old timer ceiling instead of the
// production behaviour. This gives the test process the same timer the client runs with.
func init() {
	if winmm := syscall.NewLazyDLL("winmm.dll"); winmm.NewProc("timeBeginPeriod").Find() == nil {
		winmm.NewProc("timeBeginPeriod").Call(1)
	}
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("SetProcessInformation")
	if proc.Find() != nil {
		return
	}
	st := struct{ Version, ControlMask, StateMask uint32 }{1, 0x1 | 0x4, 0}
	proc.Call(uintptr(windows.CurrentProcess()), 4, uintptr(unsafe.Pointer(&st)), unsafe.Sizeof(st))
}
