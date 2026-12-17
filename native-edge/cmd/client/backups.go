package main

import (
	"fmt"
	"net/netip"
)

// parseLastResort reads exit_last_resort: exit addresses used only when no other exit is ready. An address that
// is not a configured exit is harmless, so only the syntax is checked.
func parseLastResort(list []string) ([]netip.Addr, error) {
	var out []netip.Addr
	for _, s := range list {
		a, err := netip.ParseAddr(s)
		if err != nil || !a.Is4() {
			return nil, fmt.Errorf("exit_last_resort: %q is not an IPv4 address", s)
		}
		out = append(out, a)
	}
	return out, nil
}
