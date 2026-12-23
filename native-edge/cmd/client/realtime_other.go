//go:build !windows

package main

func tuneProcess() {}

// boostLoopThread has nothing to do off Windows.
func boostLoopThread() func() { return nil }
