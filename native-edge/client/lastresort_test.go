package client

import (
	"net/netip"
	"testing"
)

func TestLastResortLosesEveryPreference(t *testing.T) {
	a := &candidate{lastResort: true}
	b := &candidate{lastResort: false}
	if preferred(a, b) || !preferred(b, a) {
		t.Fatal("a last-resort exit must lose to any other exit")
	}
}

func TestFlowChoiceSkipsLastResortWhileAnotherExitIsReady(t *testing.T) {
	ionos := netip.MustParseAddrPort("194.164.124.139:4433")
	netcup := netip.MustParseAddrPort("62.83.174.146:4433")
	tab := newFlowRouteTable()
	exits := []flowExit{
		{addr: ionos, capacity: 1000, rtt: 30, ready: true, retain: true, lastResort: true},
		{addr: netcup, capacity: 1000, rtt: 60, ready: true, retain: true},
	}
	for i := 0; i < 50; i++ {
		if got := tab.choose(exits); got != netcup {
			t.Fatalf("flow %d went to %v while netcup was ready", i, got)
		}
		if got := chooseOverflowFlow(string(rune('a'+i%26))+"x", exits); got != netcup {
			t.Fatalf("overflow flow went to %v", got)
		}
	}
	exits[1].ready = false
	if got := tab.choose(exits); got != ionos {
		t.Fatalf("with no other exit ready the last resort must carry traffic, got %v", got)
	}
}

func TestIsLastResortMatchesByAddress(t *testing.T) {
	c := &Client{cfg: Config{LastResort: []netip.Addr{netip.MustParseAddr("194.164.124.139")}}}
	if !c.isLastResort(netip.MustParseAddrPort("194.164.124.139:4433")) || c.isLastResort(netip.MustParseAddrPort("62.83.174.146:4433")) {
		t.Fatal("last resort must match on the exit address only")
	}
}
