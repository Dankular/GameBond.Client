package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// instanceMutexName is machine-wide on purpose: two clients on one machine fight over the same
// adapters, the same virtual MACs and the same exit sessions, so there is never a reason for a second.
var instanceMutexName = `Global\GameBondNativeClient` // a var only so tests can use a private name

var instanceHandle windows.Handle

// enforceStartupGuards refuses to run a second client and refuses to run unelevated. An unelevated
// client cannot put the LAN adapter into promiscuous mode, so every device behind the bridge loses
// DHCP and unicast while the tunnel itself still looks healthy; failing loudly at start is better.
// GAMEBOND_ALLOW_UNELEVATED=1 skips only the elevation check (for tests and non-LAN development).
func enforceStartupGuards() error {
	if os.Getenv("GAMEBOND_ALLOW_UNELEVATED") != "1" && !windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("the GameBond client must run elevated (Administrator): the LAN bridge needs promiscuous mode. Start it with tools\\install-client.ps1 or tools\\elevate.ps1")
	}
	name, err := windows.UTF16PtrFromString(instanceMutexName)
	if err != nil {
		return err
	}
	h, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// Already exists (or exists under a process we cannot open): another instance is running.
		if h != 0 {
			windows.CloseHandle(h)
		}
		return errors.New("another GameBond client is already running on this machine")
	}
	if err != nil {
		return fmt.Errorf("instance lock: %w", err)
	}
	instanceHandle = h // held until the process exits
	return nil
}
