//go:build windows

package main

import (
	"testing"
	"time"
)

func TestAdapterManagerEnablesThenCyclesWithRateLimits(t *testing.T) {
	var enables, cycles int
	clock := time.Unix(1000, 0)
	m := newAdapterManager()
	m.now = func() time.Time { return clock }
	m.enable = func(string) error { enables++; return nil }
	m.cycle = func(string) error { cycles++; return nil }

	if got := m.Observe("Ethernet 4", true); got != "adapter_enabled" || enables != 1 {
		t.Fatalf("disabled adapter: %q enables=%d", got, enables)
	}
	clock = clock.Add(5 * time.Second)
	if got := m.Observe("Ethernet 4", true); got != "" || enables != 1 {
		t.Fatalf("enable must be rate limited: %q enables=%d", got, enables)
	}
	clock = clock.Add(30 * time.Second)
	if m.Observe("Ethernet 4", true); enables != 2 {
		t.Fatalf("enable should retry after the gap, enables=%d", enables)
	}
	// Enabled but no link: cycle only after it has been down long enough, once per cycleEvery.
	clock = clock.Add(60 * time.Second)
	if got := m.Observe("Ethernet 4", false); got != "adapter_cycled" || cycles != 1 {
		t.Fatalf("stuck link should cycle: %q cycles=%d", got, cycles)
	}
	clock = clock.Add(60 * time.Second)
	if m.Observe("Ethernet 4", false); cycles != 1 {
		t.Fatalf("cycle must be rate limited, cycles=%d", cycles)
	}
	m.Up()
	clock = clock.Add(11 * time.Minute)
	if m.Observe("Ethernet 4", false); cycles != 1 {
		t.Fatalf("a fresh outage must wait cycleAfter before cycling, cycles=%d", cycles)
	}
}
