package adapterwatch

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"gamebond.local/nativeedge/uplink"
)

func TestInventoryFollowsIdentityFromOfflineToNewAddressAndIndex(t *testing.T) {
	slots := []Slot{{Spec: uplink.Spec{Addr: a, InterfaceIndex: 11}, Identity: "{FIRST}"}, {Spec: uplink.Spec{Addr: netip.IPv4Unspecified(), InterfaceIndex: 12}, Identity: "{SECOND}"}}
	lookup := func(netip.Addr) (int, string, error) { return 0, "", errors.New("address not present") }
	rows := []uplink.Adapter{{ID: "{first}", Index: 11, Up: true, Addresses: []string{a.String()}, Gateway: "192.168.1.1"}, {ID: "{second}", Index: 12}}
	specs, avail := PlanInventory(slots, rows, lookup)
	if !avail[0] || avail[1] || specs[1].InterfaceIndex != 12 {
		t.Fatal(specs, avail)
	}
	rows[1] = uplink.Adapter{ID: "{second}", Index: 47, Up: true, Addresses: []string{"10.0.0.9"}, Gateway: "10.0.0.1"}
	specs, avail = PlanInventory(slots, rows, lookup)
	if !avail[0] || !avail[1] || specs[1].Addr.String() != "10.0.0.9" || specs[1].InterfaceIndex != 47 {
		t.Fatal(specs, avail)
	}
	// An unrelated adapter with the old index/address must not claim the slot.
	rows[1].ID = "{unrelated}"
	_, avail = PlanInventory(slots, rows, lookup)
	if avail[1] {
		t.Fatal("followed a different adapter")
	}
	rows[1].ID = "{second}"
	rows = append(rows, rows[1])
	_, avail = PlanInventory(slots, rows, lookup)
	if avail[1] {
		t.Fatal("ambiguous identity accepted")
	}
	rows = rows[:2]
	rows[1].Gateway = ""
	_, avail = PlanInventory(slots, rows, lookup)
	if avail[1] {
		t.Fatal("adapter without gateway used")
	}
}

func TestInventoryPollRetriesDiscoveryAndUpdate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var queries, updates atomic.Int32
	var up atomic.Bool
	observed := make(chan bool, 8)
	inventory := func() ([]uplink.Adapter, error) {
		if queries.Add(1) == 1 {
			return nil, errors.New("temporary discovery failure")
		}
		return []uplink.Adapter{{ID: "{one}", Index: 11, Up: up.Load(), Addresses: []string{a.String()}, Gateway: "192.168.1.1"}}, nil
	}
	lookup := func(netip.Addr) (int, string, error) { return 0, "", errors.New("not present") }
	update := func(_ []uplink.Spec, avail []bool) error {
		if updates.Add(1) == 1 {
			return errors.New("temporary bind failure")
		}
		observed <- avail[0]
		return nil
	}
	done := make(chan struct{})
	go func() {
		RunInventory(ctx, 10*time.Millisecond, []Slot{{Identity: "{one}", Spec: uplink.Spec{Addr: a}}}, inventory, lookup, update, nil)
		close(done)
	}()
	wait := func(want bool) {
		t.Helper()
		select {
		case got := <-observed:
			if got != want {
				t.Fatalf("available=%v want %v", got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("no inventory update")
		}
	}
	wait(false)
	up.Store(true)
	wait(true)
	cancel()
	<-done
	if updates.Load() != 3 {
		t.Fatal("unchanged inventory caused updates", updates.Load())
	}
}

// Three lines: removing the middle adapter parks only its slot and adding it back (new index
// and address) returns it to the same slot, so per-slot policy never moves to another line.
func TestInventoryThreeLinesKeepSlotsWhenAnAdapterLeavesAndReturns(t *testing.T) {
	slots := []Slot{
		{Spec: uplink.Spec{Addr: netip.IPv4Unspecified(), InterfaceIndex: 11}, Identity: "{ONE}"},
		{Spec: uplink.Spec{Addr: netip.IPv4Unspecified(), InterfaceIndex: 12}, Identity: "{TWO}"},
		{Spec: uplink.Spec{Addr: netip.IPv4Unspecified(), InterfaceIndex: 13}, Identity: "{THREE}"},
	}
	lookup := func(netip.Addr) (int, string, error) { return 0, "", errors.New("not present") }
	row := func(id string, idx int, ip string) uplink.Adapter {
		return uplink.Adapter{ID: id, Index: idx, Up: true, Addresses: []string{ip}, Gateway: "10.0.0.1"}
	}
	rows := []uplink.Adapter{row("{one}", 11, "10.0.1.2"), row("{two}", 12, "10.0.2.2"), row("{three}", 13, "10.0.3.2")}
	specs, avail := PlanInventory(slots, rows, lookup)
	if len(specs) != 3 || !avail[0] || !avail[1] || !avail[2] || specs[2].Addr.String() != "10.0.3.2" {
		t.Fatal(specs, avail)
	}
	specs, avail = PlanInventory(slots, []uplink.Adapter{rows[0], rows[2]}, lookup)
	if len(specs) != 3 || !avail[0] || avail[1] || !avail[2] || specs[2].Addr.String() != "10.0.3.2" || specs[2].InterfaceIndex != 13 {
		t.Fatal("removal moved another slot", specs, avail)
	}
	specs, avail = PlanInventory(slots, []uplink.Adapter{rows[2], row("{two}", 40, "10.0.9.9"), rows[0]}, lookup)
	if !avail[0] || !avail[1] || !avail[2] || specs[1].Addr.String() != "10.0.9.9" || specs[1].InterfaceIndex != 40 || specs[2].InterfaceIndex != 13 {
		t.Fatal("return changed slots", specs, avail)
	}
}
