package main

import (
	"net/netip"
	"testing"
)

func TestParseServiceTarget(t *testing.T) {
	r, p, fb, ok, err := parseServiceTarget("svc:archer:443 | mac:1c:61:b4:39:88:e8:443")
	if !ok || err != nil || r != "archer" || p != 443 || fb != "mac:1c:61:b4:39:88:e8:443" {
		t.Fatal(r, p, fb, ok, err)
	}
	if _, _, _, ok, _ := parseServiceTarget("mac:aa:bb:cc:dd:ee:ff:80"); ok {
		t.Fatal("not a service target")
	}
	for _, bad := range []string{"svc:archer", "svc:nope:80", "svc:archer:0", "svc:archer:x"} {
		if _, _, _, ok, err := parseServiceTarget(bad); !ok || err == nil {
			t.Fatal("must be refused:", bad, err)
		}
	}
}

func TestGameBondNetsAreNotHostCandidates(t *testing.T) {
	if !gameBondNet(netip.MustParseAddr("10.78.0.2")) || !gameBondNet(netip.MustParseAddr("10.77.0.2")) || gameBondNet(netip.MustParseAddr("192.168.0.1")) {
		t.Fatal("the bond's virtual networks are excluded, home networks are not")
	}
}
