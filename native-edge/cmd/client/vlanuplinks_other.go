//go:build !windows

package main

import (
	"context"
	"errors"
)

// startVLANUplinks is Windows-only: on Linux, create real 802.1Q sub-interfaces (ip link add ... type vlan).
func startVLANUplinks(ctx context.Context, c *vlanUplinksConfig, out func(map[string]any)) error {
	return errors.New("vlan_uplinks is only implemented on Windows; on Linux use 802.1Q sub-interfaces and list them in interface_names")
}
