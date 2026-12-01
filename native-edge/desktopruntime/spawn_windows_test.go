package desktopruntime

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestRequireElevatedRefusesAnUnelevatedShell(t *testing.T) {
	t.Setenv("GAMEBOND_ALLOW_UNELEVATED", "")
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("running elevated")
	}
	if err := requireElevated(); err == nil {
		t.Fatal("an unelevated shell was allowed to start the supervisor")
	}
	t.Setenv("GAMEBOND_ALLOW_UNELEVATED", "1")
	if err := requireElevated(); err != nil {
		t.Fatalf("the development override was refused: %v", err)
	}
}
