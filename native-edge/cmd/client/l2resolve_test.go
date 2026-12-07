package main

import (
	"errors"
	"strings"
	"testing"
)

func adapters() []adapterInfo {
	return []adapterInfo{
		{ID: "{AAA}", Alias: "Ethernet", Description: "Realtek PCIe GbE", MAC: "aa:bb:cc:00:00:01", Up: true, HasGateway: true},
		{ID: "{BBB}", Alias: "Ethernet 5", Description: "ASIX AX88179 USB 3.0 to Gigabit Ethernet Adapter", MAC: "00:11:22:33:44:55", Up: true},
		{ID: "{CCC}", Alias: "WiFi 2", Description: "Realtek 8832BU Wireless", MAC: "aa:bb:cc:00:00:03", Up: true, HasGateway: true},
	}
}

func TestPickAdapterByDescription(t *testing.T) {
	got, err := pickAdapter(adapters(), adapterMatch{Description: "asix"}, nil)
	if err != nil || got.ID != "{BBB}" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestPickAdapterByMACAnySeparator(t *testing.T) {
	got, err := pickAdapter(adapters(), adapterMatch{MAC: "00-11-22-33-44-55"}, nil)
	if err != nil || got.ID != "{BBB}" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestPickAdapterNeverTakesAnUplink(t *testing.T) {
	// "Realtek" matches two adapters, but both carry a default route: neither may be bridged.
	if _, err := pickAdapter(adapters(), adapterMatch{Description: "realtek"}, nil); !errors.Is(err, errNoAdapterMatch) {
		t.Fatalf("an uplink was a candidate: %v", err)
	}
}

func TestPickAdapterHonoursExclude(t *testing.T) {
	_, err := pickAdapter(adapters(), adapterMatch{Description: "asix"}, map[string]bool{"bbb": true})
	if !errors.Is(err, errNoAdapterMatch) {
		t.Fatalf("an excluded adapter was chosen: %v", err)
	}
}

func TestPickAdapterPrefersTheOneThatIsUp(t *testing.T) {
	list := []adapterInfo{
		{ID: "{OLD}", Alias: "Ethernet 4", Description: "ASIX AX88179", Up: false},
		{ID: "{NEW}", Alias: "Ethernet 5", Description: "ASIX AX88179", Up: true},
	}
	got, err := pickAdapter(list, adapterMatch{Description: "asix"}, nil)
	if err != nil || got.ID != "{NEW}" {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestPickAdapterRefusesToGuess(t *testing.T) {
	list := []adapterInfo{
		{ID: "{ONE}", Alias: "Ethernet 4", Description: "ASIX AX88179", Up: true},
		{ID: "{TWO}", Alias: "Ethernet 5", Description: "ASIX AX88179", Up: true},
	}
	_, err := pickAdapter(list, adapterMatch{Description: "asix"}, nil)
	if err == nil || !strings.Contains(err.Error(), "2 adapters match") {
		t.Fatalf("an ambiguous match was resolved: %v", err)
	}
}

func resolver(id string, m adapterMatch, list []adapterInfo) *bridgeAdapter {
	b := &bridgeAdapter{match: m, exclude: map[string]bool{}, list: func() ([]adapterInfo, error) { return list, nil }}
	b.id.Store(id)
	return b
}

func TestHealKeepsAnAdapterThatStillExists(t *testing.T) {
	b := resolver("{BBB}", adapterMatch{Description: "asix"}, adapters())
	if _, _, changed, err := b.heal(); changed || err != nil || b.ID() != "{BBB}" {
		t.Fatalf("rebound a healthy adapter: changed=%v err=%v id=%s", changed, err, b.ID())
	}
}

func TestHealKeepsAnAdapterThatIsOnlyDown(t *testing.T) {
	list := adapters()
	list[1].Up = false
	b := resolver("{BBB}", adapterMatch{Description: "asix"}, list)
	if _, _, changed, _ := b.heal(); changed {
		t.Fatal("a down adapter is being repaired elsewhere; it must not be replaced")
	}
}

func TestHealRebindsWhenTheGUIDIsGone(t *testing.T) {
	// The replaced adapter: the configured GUID no longer exists, a new ASIX is present.
	list := []adapterInfo{
		{ID: "{AAA}", Alias: "Ethernet", Description: "Realtek PCIe GbE", Up: true, HasGateway: true},
		{ID: "{NEW}", Alias: "Ethernet 5", Description: "ASIX AX88179", Up: true},
	}
	b := resolver("{OLD}", adapterMatch{Description: "asix"}, list)
	to, from, changed, err := b.heal()
	if err != nil || !changed || to.ID != "{NEW}" || from != "{OLD}" || b.ID() != "{NEW}" {
		t.Fatalf("to=%+v from=%s changed=%v err=%v id=%s", to, from, changed, err, b.ID())
	}
	// Idempotent: the next pass finds the new adapter present and leaves it.
	if _, _, changed, _ := b.heal(); changed {
		t.Fatal("rebound twice")
	}
}

func TestHealWithoutADescriptionDoesNothing(t *testing.T) {
	b := resolver("{OLD}", adapterMatch{}, adapters())
	if _, _, changed, err := b.heal(); changed || err != nil || b.ID() != "{OLD}" {
		t.Fatalf("changed=%v err=%v id=%s", changed, err, b.ID())
	}
}

func TestHealStartsFromNothing(t *testing.T) {
	b := resolver("", adapterMatch{Description: "asix"}, adapters())
	if _, _, changed, err := b.heal(); !changed || err != nil || b.ID() != "{BBB}" {
		t.Fatalf("changed=%v err=%v id=%s", changed, err, b.ID())
	}
}
