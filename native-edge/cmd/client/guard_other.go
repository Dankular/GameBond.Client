//go:build !windows

package main

// enforceStartupGuards is a no-op off Windows: the single-instance and elevation requirements
// are about the Windows LAN bridge and its adapters.
func enforceStartupGuards() error { return nil }
