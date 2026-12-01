package desktopruntime

import (
	"errors"
	"golang.org/x/sys/windows"
	"os"
	"os/exec"
	"syscall"
)

func hideSupervisor(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
}

// requireElevated refuses to launch the client supervisor from a non-administrator process: the LAN bridge
// needs promiscuous mode, which Windows only grants to an elevated process. GAMEBOND_ALLOW_UNELEVATED=1
// skips the check for tests and non-LAN development, the same switch the client itself honours.
func requireElevated() error {
	if os.Getenv("GAMEBOND_ALLOW_UNELEVATED") == "1" || windows.GetCurrentProcessToken().IsElevated() {
		return nil
	}
	return errors.New("refusing to start the GameBond client: this shell is not elevated (Administrator); start it with tools/install-client.ps1 or tools/elevate.ps1")
}
