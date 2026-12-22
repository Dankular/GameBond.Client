package svcmap

import (
	"net/netip"
	"strings"
)

func has(c Candidate, words ...string) bool {
	blob := strings.ToLower(c.Name + " " + c.Vendor)
	for _, w := range words {
		if strings.Contains(blob, w) {
			return true
		}
	}
	return false
}

// tplinkOUI lists hardware-address prefixes of the TP-Link units in this home (an Archer AX73 uses 1c:61:b4).
func tplinkOUI(mac string) bool {
	for _, p := range []string{"1c:61:b4", "50:c7:bf", "c0:06:c3", "98:da:c4", "f4:f2:6d"} {
		if strings.HasPrefix(mac, p) {
			return true
		}
	}
	return false
}

var dishNet = netip.MustParsePrefix("192.168.100.0/24")

// HomeNetRoles are the services HomeNet reaches through loopback forwards: the two TP-Link routers, the devolo unit and
// the Starlink dish. A device is recognised by what it says about itself, so a router that moved to another address or
// subnet is still the same role.
func HomeNetRoles() []Role {
	return []Role{
		// The Archer's page does not name the model (it is the same TP-Link UI as the other router), so it is recognised as
		// "the TP-Link UI that is not the WR3602BE", on a device that is called Archer, is made by TP-Link or has a
		// TP-Link hardware address. A page that does say Archer AX73 matches outright.
		{Name: "archer", Title: "TP-Link Archer AX73", Ports: []int{80, 443}, Via: []Via{ViaLAN, ViaHost},
			Hint: func(c Candidate) bool { return has(c, "archer", "tp-link", "tplink") },
			Match: func(p Probe) bool {
				if strings.Contains(p.Body, "archer") && (strings.Contains(p.Body, "ax73") || strings.Contains(p.Body, "ax5400")) {
					return true
				}
				return p.TPLink && !strings.Contains(p.Body, "wr3602be") &&
					(strings.Contains(p.Name, "archer") || strings.Contains(p.Vendor, "tp-link") || tplinkOUI(p.MAC))
			}},
		{Name: "wr3602be", Title: "TP-Link TL-WR3602BE", Ports: []int{80, 443}, Via: []Via{ViaHost, ViaLAN},
			Hint:  func(c Candidate) bool { return has(c, "wr3602", "tp-link", "tplink") || c.Addr.As4()[3] == 1 },
			Match: func(p Probe) bool { return strings.Contains(p.Body, "wr3602be") }},
		{Name: "devolo", Title: "devolo Magic", Ports: []int{443, 80}, Via: []Via{ViaLAN, ViaHost},
			Hint: func(c Candidate) bool { return has(c, "devolo") },
			Match: func(p Probe) bool {
				return strings.Contains(p.Body, "devolo") || strings.Contains(strings.ToLower(p.Cert), "devolo")
			}},
		{Name: "dish", Title: "Starlink dish", Ports: []int{80, 9201}, Via: []Via{ViaHost, ViaLAN},
			Hint: func(c Candidate) bool { return dishNet.Contains(c.Addr) || has(c, "starlink") },
			Match: func(p Probe) bool {
				if p.Port == 80 {
					return strings.Contains(p.Body, "starlink")
				}
				return p.Port == 9201 && dishNet.Contains(p.Addr) // the gRPC port has no page to read; the dish's own subnet is the evidence
			}},
	}
}
