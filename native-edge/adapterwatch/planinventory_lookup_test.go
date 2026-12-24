package adapterwatch

import (
	"errors"
	"net/netip"
	"testing"

	"gamebond.local/nativeedge/uplink"
)

// A slot with a stable identity is resolved from the inventory, so the address lookup (a full adapter
// enumeration per call) must not run for it; a slot without one still uses it.
func TestPlanInventoryLooksUpOnlySlotsWithoutIdentity(t *testing.T) {
	withID := Slot{Spec: uplink.Spec{Addr: netip.MustParseAddr("192.168.0.37")}, Identity: "{AAAA}"}
	bare := Slot{Spec: uplink.Spec{Addr: netip.MustParseAddr("192.168.2.101")}}
	var asked []netip.Addr
	lookup := func(a netip.Addr) (int, string, error) {
		asked = append(asked, a)
		return 7, "WiFi", nil
	}
	adapters := []uplink.Adapter{{ID: "{AAAA}", Index: 4, Up: true, Gateway: "192.168.0.1", Addresses: []string{"192.168.0.37"}}}
	specs, avail := PlanInventory([]Slot{withID, bare}, adapters, lookup)
	if len(asked) != 1 || asked[0] != bare.Spec.Addr {
		t.Fatalf("lookup ran for %v, want only %v", asked, bare.Spec.Addr)
	}
	if !avail[0] || specs[0].InterfaceIndex != 4 {
		t.Fatalf("identity slot not resolved from the inventory: %+v avail=%v", specs[0], avail[0])
	}
	if !avail[1] || specs[1].InterfaceIndex != 7 {
		t.Fatalf("address slot not resolved by lookup: %+v avail=%v", specs[1], avail[1])
	}
}

func TestPlanInventoryNeverLooksUpWhenEverySlotHasIdentity(t *testing.T) {
	lookup := func(netip.Addr) (int, string, error) { return 0, "", errors.New("lookup must not run") }
	slots := []Slot{{Spec: uplink.Spec{Addr: netip.MustParseAddr("10.0.0.2")}, Identity: "{A}"}}
	specs, avail := PlanInventory(slots, nil, lookup)
	if avail[0] || specs[0].Addr != slots[0].Spec.Addr {
		t.Fatalf("an identity absent from the inventory must be unavailable and keep its spec: %+v %v", specs[0], avail[0])
	}
}
