//go:build !windows

package main

import "errors"

func adapterRxPackets(string) (uint64, bool) { return 0, false }

func cycleBridgeAdapter(string) error { return errors.New("not supported") }
