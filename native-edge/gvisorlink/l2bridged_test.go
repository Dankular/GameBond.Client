package gvisorlink

import (
	"net/netip"
	"testing"
	"time"
)

// The devolo joins the Wi-Fi as a client, so it answers ARP for its own address and for the devices behind it from its
// station address. None of that is a conflict; a genuinely stolen address still is.
func TestAWifiBridgeAnsweringForItselfAndItsClientsIsNotAConflict(t *testing.T) {
	m := &model{
		devices: map[string]*Device{"e8:bf:e1:a4:b0:3c": {MAC: "e8:bf:e1:a4:b0:3c"}},
		proxies: map[string]bool{"8e:fc:a6:30:4f:07": true, "8e:fc:a6:30:4f:06": true},
		resv:    []reservation{{mac: "88:fc:a6:30:4f:08", ip: "10.78.0.100"}},
		leases:  []leaseRow{{mac: "e8:bf:e1:a4:b0:3c", ip: "10.78.0.105"}},
		neigh: []neighborRow{
			{nic: "lan", ip: netip.MustParseAddr("10.78.0.100"), mac: "8e:fc:a6:30:4f:07", state: "reachable"},
			{nic: "lan", ip: netip.MustParseAddr("10.78.0.105"), mac: "8e:fc:a6:30:4f:07", state: "reachable"},
		},
	}
	m.findConflicts()
	if len(m.conflicts) != 0 {
		t.Fatal("a known Wi-Fi bridge is not a conflict:", m.conflicts)
	}
	if len(m.bridged) != 2 {
		t.Fatal("both addresses are explained:", m.bridged)
	}
	if m.devices["e8:bf:e1:a4:b0:3c"].Via != "8e:fc:a6:30:4f:07" {
		t.Fatal("the device behind the bridge says so")
	}
	_ = time.Now
}

func TestAnUnknownMACAnsweringForALeasedAddressIsStillAConflict(t *testing.T) {
	m := &model{
		devices: map[string]*Device{},
		proxies: map[string]bool{"8e:fc:a6:30:4f:07": true},
		leases:  []leaseRow{{mac: "e8:bf:e1:a4:b0:3c", ip: "10.78.0.105"}},
		neigh:   []neighborRow{{nic: "lan", ip: netip.MustParseAddr("10.78.0.105"), mac: "de:ad:be:ef:00:01", state: "reachable"}},
	}
	m.findConflicts()
	kinds := map[string]bool{}
	for _, c := range m.conflicts {
		kinds[c.Kind] = true
	}
	if !kinds["duplicate_ip"] {
		t.Fatal("a stranger taking a leased address is a conflict:", m.conflicts)
	}
}

func TestOldOfflineEntriesLeaveTheListButReservationsAndLeasesStay(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	old := now.Add(-30 * time.Hour).Unix()
	cases := []struct {
		d    Device
		gone bool
	}{
		{Device{State: "offline", Kind: "dynamic", LastSeen: old}, true},
		{Device{State: "offline", Kind: "unknown", LastSeen: 0}, true},
		{Device{State: "offline", Kind: "reserved", LastSeen: old}, false},
		{Device{State: "offline", Kind: "dynamic", LastSeen: old, LeaseExpires: now.Add(time.Hour).Unix()}, false},
		{Device{State: "offline", Kind: "dynamic", LastSeen: now.Add(-2 * time.Hour).Unix()}, false},
		{Device{State: "online", Kind: "dynamic", LastSeen: now.Unix()}, false},
	}
	for i, c := range cases {
		if got := forgettable(&c.d, now); got != c.gone {
			t.Fatalf("case %d: forgettable=%v want %v", i, got, c.gone)
		}
	}
}
