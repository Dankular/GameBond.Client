package main

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestSecondInstanceIsRefused(t *testing.T) {
	t.Setenv("GAMEBOND_ALLOW_UNELEVATED", "1")
	// A private lock name: the real one is held by the live client on this machine.
	oldName := instanceMutexName
	instanceMutexName = fmt.Sprintf(`Local\GameBondTest%d`, os.Getpid())
	t.Cleanup(func() { instanceMutexName = oldName })
	old := instanceHandle
	t.Cleanup(func() {
		if instanceHandle != 0 && instanceHandle != old {
			windows.CloseHandle(instanceHandle)
		}
		instanceHandle = old
	})
	if err := enforceStartupGuards(); err != nil {
		t.Fatalf("first instance must start: %v", err)
	}
	// The supervisor restarts session() in this same process: the owner must be let back in, or a single failed session
	// leaves a zombie client that can never reconnect.
	for i := 0; i < 3; i++ {
		if err := enforceStartupGuards(); err != nil {
			t.Fatalf("restart %d of the owning process was refused: %v", i+1, err)
		}
	}
	// A different process does not hold instanceHandle; pretend to be one.
	owned := instanceHandle
	instanceHandle = 0
	err := enforceStartupGuards()
	instanceHandle = owned
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("a second process must be refused, got %v", err)
	}
}

func TestUnelevatedClientIsRefused(t *testing.T) {
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("test process is elevated")
	}
	t.Setenv("GAMEBOND_ALLOW_UNELEVATED", "")
	err := enforceStartupGuards()
	if err == nil || !strings.Contains(err.Error(), "elevated") {
		t.Fatalf("an unelevated client must refuse to start, got %v", err)
	}
	if instanceHandle != 0 {
		t.Fatal("a refused client must not hold the instance lock")
	}
}
