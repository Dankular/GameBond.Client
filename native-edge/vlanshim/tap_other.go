//go:build !windows

package vlanshim

import (
	"errors"

	"gamebond.local/nativeedge/lan"
)

var errTAPUnsupported = errors.New("vlanshim: TAP adapters are only implemented on Windows")

// OpenTAP is not available off Windows (Linux uses real VLAN sub-interfaces instead).
func OpenTAP(name string) (lan.FrameIO, error) { return nil, errTAPUnsupported }

// EnsureTAP is not available off Windows.
func EnsureTAP(name string) error { return errTAPUnsupported }
