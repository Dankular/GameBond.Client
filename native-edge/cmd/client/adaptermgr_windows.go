//go:build windows

package main

import (
	"errors"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The client owns the bridge adapter's driver state. A USB Ethernet adapter that is administratively disabled, or one
// whose driver has wedged (link will not come up although the cable is in), takes the whole LAN bridge down, and
// until now somebody had to notice and fix it by hand. adapterManager re-enables a disabled adapter and, when the
// link stays down for long enough with the adapter enabled, cycles it once to reset the driver. Both actions are
// rate limited so a genuinely unplugged cable is not toggled forever.

var (
	modIphlpapi          = windows.NewLazySystemDLL("iphlpapi.dll")
	procGuidToLuid       = modIphlpapi.NewProc("ConvertInterfaceGuidToLuid")
	procLuidToAlias      = modIphlpapi.NewProc("ConvertInterfaceLuidToAlias")
	errAdapterNotPresent = errors.New("adapter is not present")
)

// adapterAlias resolves an adapter GUID to its Windows name, which works for disabled adapters as well.
func adapterAlias(guid string) (string, error) {
	g, err := windows.GUIDFromString("{" + strings.Trim(guid, "{} ") + "}")
	if err != nil {
		return "", err
	}
	var luid uint64
	if r, _, _ := procGuidToLuid.Call(uintptr(unsafe.Pointer(&g)), uintptr(unsafe.Pointer(&luid))); r != 0 {
		return "", errAdapterNotPresent
	}
	buf := make([]uint16, 257)
	if r, _, _ := procLuidToAlias.Call(uintptr(unsafe.Pointer(&luid)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))); r != 0 {
		return "", errAdapterNotPresent
	}
	return windows.UTF16ToString(buf), nil
}

func netshAdmin(alias, state string) error {
	cmd := exec.Command("netsh", "interface", "set", "interface", "name="+alias, "admin="+state)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd.Run()
}

type adapterManager struct {
	mu          sync.Mutex
	downSince   time.Time
	lastEnable  time.Time
	lastCycle   time.Time
	enableEvery time.Duration // minimum gap between enable attempts
	cycleAfter  time.Duration // link must stay down this long, adapter enabled, before a cycle
	cycleEvery  time.Duration // minimum gap between cycles
	enable      func(alias string) error
	cycle       func(alias string) error
	now         func() time.Time
}

func newAdapterManager() *adapterManager {
	return &adapterManager{
		enableEvery: 20 * time.Second, cycleAfter: 45 * time.Second, cycleEvery: 10 * time.Minute,
		enable: func(a string) error { return netshAdmin(a, "enabled") },
		cycle: func(a string) error {
			if err := netshAdmin(a, "disabled"); err != nil {
				return err
			}
			time.Sleep(2 * time.Second)
			return netshAdmin(a, "enabled")
		},
		now: time.Now,
	}
}

// Observe is called each time the watcher sees the adapter not up. disabled is true when Windows reports it
// administratively disabled or absent from the active table. It returns what it did, for the journal.
func (m *adapterManager) Observe(alias string, disabled bool) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if m.downSince.IsZero() {
		m.downSince = now
	}
	if disabled {
		if now.Sub(m.lastEnable) < m.enableEvery {
			return ""
		}
		m.lastEnable = now
		if err := m.enable(alias); err != nil {
			return "adapter_enable_failed: " + err.Error()
		}
		return "adapter_enabled"
	}
	if now.Sub(m.downSince) >= m.cycleAfter && now.Sub(m.lastCycle) >= m.cycleEvery {
		m.lastCycle = now
		if err := m.cycle(alias); err != nil {
			return "adapter_cycle_failed: " + err.Error()
		}
		m.downSince = now
		return "adapter_cycled"
	}
	return ""
}

// Up clears the down timer.
func (m *adapterManager) Up() { m.mu.Lock(); m.downSince = time.Time{}; m.mu.Unlock() }
