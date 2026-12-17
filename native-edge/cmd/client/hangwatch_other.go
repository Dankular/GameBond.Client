//go:build !windows

package main

import "errors"

// spawnRecovery has no helper off Windows: the hang is dumped and the process is left to its service manager.
func spawnRecovery() error { return errors.New("no restart helper on this platform") }
