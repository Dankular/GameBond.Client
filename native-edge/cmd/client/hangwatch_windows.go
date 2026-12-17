//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const (
	createNewProcessGroup  = 0x00000200
	createNoWindow         = 0x08000000
	createBreakawayFromJob = 0x01000000
	recoveryDelayPingCount = 4 // about 3 s: the wedged process is gone and its single-instance lock released
	desktopctlNextToClient = "gamebond-desktopctl.exe"
)

// spawnRecovery starts a detached helper that waits for this process to exit and then runs `desktopctl ensure`
// and `desktopctl connect` from the working directory (the project root, where the client was started), the same
// two steps install-client.ps1 uses to bring the tunnel up. It is elevated like this process, so the LAN bridge
// can enable promiscuous mode.
func spawnRecovery() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctl := filepath.Join(filepath.Dir(exe), desktopctlNextToClient)
	if _, err := os.Stat(ctl); err != nil {
		return fmt.Errorf("desktopctl not found next to the client: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	// cmd /s strips the outer quotes, so the inner quoted paths (they contain spaces) survive intact.
	line := fmt.Sprintf(`cmd.exe /d /s /c "ping -n %d 127.0.0.1 >nul & "%s" ensure >nul & "%s" connect >nul"`, recoveryDelayPingCount, ctl, ctl)
	var lastErr error
	// Break away from this process's job object when it allows it, so the helper outlives us.
	for _, flags := range []uint32{createNewProcessGroup | createNoWindow | createBreakawayFromJob, createNewProcessGroup | createNoWindow} {
		cmd := exec.Command("cmd.exe")
		cmd.Dir = cwd
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line, CreationFlags: flags}
		if lastErr = cmd.Start(); lastErr == nil {
			return cmd.Process.Release()
		}
	}
	return lastErr
}
