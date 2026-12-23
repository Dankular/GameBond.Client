package main

import (
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// tuneProcess asks Windows for a 1 ms timer tick (the default is 15.6 ms, which is the
// size of the stalls and clumps a sleeping loop produces) and a priority above
// ordinary desktop work, so another process cannot hold the packet loop off a core.
func tuneProcess() {
	if winmm := syscall.NewLazyDLL("winmm.dll"); winmm.NewProc("timeBeginPeriod").Find() == nil {
		winmm.NewProc("timeBeginPeriod").Call(1)
	}
	windows.SetPriorityClass(windows.CurrentProcess(), windows.ABOVE_NORMAL_PRIORITY_CLASS)
	optOutOfPowerThrottling()
}

// processPowerThrottlingState is PROCESS_POWER_THROTTLING_STATE.
type processPowerThrottlingState struct{ Version, ControlMask, StateMask uint32 }

const (
	processPowerThrottling                  = 4 // ProcessPowerThrottling in PROCESS_INFORMATION_CLASS
	processPowerThrottlingCurrentVersion    = 1
	processPowerThrottlingExecutionSpeed    = 0x1 // EcoQoS: lower clock and core class for "background" processes
	processPowerThrottlingIgnoreTimerResolution = 0x4 // Windows 11 stops honouring timeBeginPeriod for such processes
)

// optOutOfPowerThrottling turns off both Windows power-throttling behaviours for this process. Without it Windows may
// run the packet loop in an efficiency class and ignore its 1 ms timer request, which looks like the process not
// running for 100 ms or more. A failure (an older Windows has no such call) is ignored.
func optOutOfPowerThrottling() {
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("SetProcessInformation")
	if proc.Find() != nil {
		return
	}
	st := processPowerThrottlingState{
		Version:     processPowerThrottlingCurrentVersion,
		ControlMask: processPowerThrottlingExecutionSpeed | processPowerThrottlingIgnoreTimerResolution,
		StateMask:   0, // controlled, and set to "not throttled"
	}
	proc.Call(uintptr(windows.CurrentProcess()), processPowerThrottling, uintptr(unsafe.Pointer(&st)), unsafe.Sizeof(st))
}

// boostLoopThread pins the engine loop to one OS thread and raises that thread above the process's other threads, so
// the loop is not queued behind this process's own helper threads or other normal work when a core is contended.
// The returned func undoes both.
func boostLoopThread() func() {
	runtime.LockOSThread()
	k32 := windows.NewLazySystemDLL("kernel32.dll")
	getPri, setPri, curThread := k32.NewProc("GetThreadPriority"), k32.NewProc("SetThreadPriority"), k32.NewProc("GetCurrentThread")
	if getPri.Find() != nil || setPri.Find() != nil || curThread.Find() != nil {
		return runtime.UnlockOSThread
	}
	th, _, _ := curThread.Call() // a pseudo handle for this thread
	const priorityHighest, errorReturn = 2, 0x7fffffff
	old, _, _ := getPri.Call(th)
	changed := false
	if old != errorReturn {
		r, _, _ := setPri.Call(th, priorityHighest)
		changed = r != 0
	}
	return func() {
		if changed {
			setPri.Call(th, old)
		}
		runtime.UnlockOSThread()
	}
}
