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

var dishNet = netip.MustParsePrefix("192.168.100.0/24")

// HomeNetRoles are the services HomeNet reaches through loopback forwards: the two TP-Link routers, the devolo unit and
// the Starlink dish. A device is recognised by what it says about itself, so a router that moved to another address or
// subnet is still the same role.
func HomeNetRoles() []Role {
	return []Role{
		{Name: "archer", Title: "TP-Link Archer AX73", Ports: []int{80, 443}, Via: []Via{ViaLAN, ViaHost},
			Hint: func(c Candidate) bool { return has(c, "archer", "tp-link", "tplink") },
			Match: func(p Probe) bool {
				return strings.Contains(p.Body, "archer") && (strings.Contains(p.Body, "ax73") || strings.Contains(p.Body, "ax5400"))
			}},
		{Name: "wr3602be", Title: "TP-Link TL-WR3602BE", Ports: []int{80, 443}, Via: []Via{ViaHost, ViaLAN},
			Hint:  func(c Candidate) bool { return has(c, "wr3602", "tp-link", "tplink") || c.Addr.As4()[3] == 1 },
			Match: func(p Probe) bool { return strings.Contains(p.Body, "wr3602be") }},
		{Name: "devolo", Title: "devolo Magic", Ports: []int{80, 443}, Via: []Via{ViaLAN, ViaHost},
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
