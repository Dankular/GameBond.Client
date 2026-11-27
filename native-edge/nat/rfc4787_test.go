package nat

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"
)

// RFC 4787 (BCP 127) behaviour checks for the UDP NAT. Each test names the requirement it covers. Tests
// that record a gap use t.Log and say so, so the gap shows up in -v output instead of failing the build.

func ip4(s string) [4]byte { return netip.MustParseAddr(s).As4() }

// udpPacket builds a valid IPv4/UDP packet (header and UDP checksums set).
func udpPacket(src, dst string, sport, dport uint16, payload string) []byte {
	total := 20 + 8 + len(payload)
	p := make([]byte, total)
	p[0], p[8], p[9] = 0x45, 64, UDP
	binary.BigEndian.PutUint16(p[2:], uint16(total))
	s, d := ip4(src), ip4(dst)
	copy(p[12:], s[:])
	copy(p[16:], d[:])
	binary.BigEndian.PutUint16(p[10:], checksum(p[:20]))
	binary.BigEndian.PutUint16(p[20:], sport)
	binary.BigEndian.PutUint16(p[22:], dport)
	binary.BigEndian.PutUint16(p[24:], uint16(8+len(payload)))
	copy(p[28:], payload)
	binary.BigEndian.PutUint16(p[26:], udpChecksum(p))
	return p
}

func udpChecksum(p []byte) uint16 {
	seg := p[20:]
	pseudo := make([]byte, 12, 12+len(seg))
	copy(pseudo, p[12:20])
	pseudo[9] = UDP
	binary.BigEndian.PutUint16(pseudo[10:], uint16(len(seg)))
	buf := append(pseudo, seg...)
	buf[12+6], buf[12+7] = 0, 0
	c := checksum(buf)
	if c == 0 {
		c = 0xFFFF
	}
	return c
}

func validUDP(t *testing.T, p []byte) {
	t.Helper()
	if checksum(p[:20]) != 0 {
		t.Errorf("IPv4 header checksum invalid after translation")
	}
	if got, want := binary.BigEndian.Uint16(p[26:]), udpChecksum(p); got != want {
		t.Errorf("UDP checksum %#04x after translation, want %#04x", got, want)
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestNAT(t *testing.T) (*Nat, *clock) {
	t.Helper()
	n, err := New(netip.MustParseAddr("203.0.113.1"), 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Unix(1000, 0)}
	n.Now = c.now
	return n, c
}

func extPort(p []byte) uint16 { return binary.BigEndian.Uint16(p[20:]) }

// REQ-1: endpoint-independent mapping. The same internal endpoint must get the same external endpoint
// whatever the destination, or peers cannot learn the address a game advertises.
func TestRFC4787EndpointIndependentMapping(t *testing.T) {
	n, _ := newTestNAT(t)
	a := n.Outbound(udpPacket("192.168.1.10", "198.51.100.5", 40000, 3478, "x"))
	b := n.Outbound(udpPacket("192.168.1.10", "198.51.100.77", 40000, 9999, "y"))
	if a == nil || b == nil {
		t.Fatal("outbound dropped")
	}
	if extPort(a) != extPort(b) {
		t.Fatalf("mapping depends on destination: %d vs %d", extPort(a), extPort(b))
	}
	validUDP(t, a)
	validUDP(t, b)
}

// REQ-3: port preservation when the port is free (games and ICE rely on it).
func TestRFC4787PortPreservation(t *testing.T) {
	n, _ := newTestNAT(t)
	a := n.Outbound(udpPacket("192.168.1.10", "198.51.100.5", 41234, 3478, "x"))
	if extPort(a) != 41234 {
		t.Fatalf("external port %d, want the internal port 41234 preserved", extPort(a))
	}
	// A second host using the same port number must be moved, never share the mapping.
	b := n.Outbound(udpPacket("192.168.1.11", "198.51.100.5", 41234, 3478, "x"))
	if extPort(b) == 41234 {
		t.Fatal("two internal endpoints share one external port")
	}
}

// REQ-5: a UDP mapping must not expire in under two minutes of idleness.
func TestRFC4787UDPTimeoutAtLeastTwoMinutes(t *testing.T) {
	n, c := newTestNAT(t)
	out := n.Outbound(udpPacket("192.168.1.10", "198.51.100.5", 40000, 3478, "x"))
	ext := extPort(out)
	c.t = c.t.Add(119 * time.Second)
	if n.Inbound(udpPacket("198.51.100.5", "203.0.113.1", 3478, ext, "r")) == nil {
		t.Fatal("mapping expired before two minutes")
	}
	c.t = c.t.Add(121 * time.Second) // idle past the timeout, measured from the inbound refresh
	if n.Inbound(udpPacket("198.51.100.5", "203.0.113.1", 3478, ext, "r")) != nil {
		t.Fatal("mapping outlived its timeout")
	}
	t.Logf("UDP idle timeout is %s; RFC 4787 REQ-5 requires at least 2m and recommends 5m for apps that need it", UDPTimeout)
}

// REQ-6: outbound traffic refreshes the mapping.
func TestRFC4787OutboundRefreshesMapping(t *testing.T) {
	n, c := newTestNAT(t)
	ext := extPort(n.Outbound(udpPacket("192.168.1.10", "198.51.100.5", 40000, 3478, "x")))
	for i := 0; i < 5; i++ {
		c.t = c.t.Add(100 * time.Second)
		if n.Outbound(udpPacket("192.168.1.10", "198.51.100.5", 40000, 3478, "k")) == nil {
			t.Fatal("keepalive dropped")
		}
	}
	if n.Inbound(udpPacket("198.51.100.5", "203.0.113.1", 3478, ext, "r")) == nil {
		t.Fatal("mapping lost despite regular outbound refresh")
	}
}

// REQ-8: the three filtering behaviours. The default is the strictest.
func TestRFC4787FilteringModes(t *testing.T) {
	type probe struct {
		name       string
		src        string
		sport      uint16
		wantByMode [3]bool // address-and-port, address, endpoint-independent
	}
	probes := []probe{
		{"same address and port", "198.51.100.5", 3478, [3]bool{true, true, true}},
		{"same address, other port", "198.51.100.5", 4000, [3]bool{false, true, true}},
		{"other address", "198.51.100.99", 3478, [3]bool{false, false, true}},
	}
	for mode, label := range []string{"address-and-port-dependent (default)", "address-dependent", "endpoint-independent"} {
		for _, pr := range probes {
			n, _ := newTestNAT(t)
			n.SetFilter(FilterMode(mode))
			ext := extPort(n.Outbound(udpPacket("192.168.1.10", "198.51.100.5", 40000, 3478, "x")))
			got := n.Inbound(udpPacket(pr.src, "203.0.113.1", pr.sport, ext, "r"))
			if (got != nil) != pr.wantByMode[mode] {
				t.Errorf("%s filtering, %s: delivered=%v, want %v", label, pr.name, got != nil, pr.wantByMode[mode])
			}
			if got != nil {
				validUDP(t, got)
				if [4]byte(got[16:20]) != ip4("192.168.1.10") || binary.BigEndian.Uint16(got[22:]) != 40000 {
					t.Errorf("%s: inbound not rewritten to the internal endpoint", label)
				}
			}
		}
	}
}

// Unsolicited inbound with no mapping at all is dropped in every mode.
func TestRFC4787NoMappingDropsEvenWhenEndpointIndependent(t *testing.T) {
	n, _ := newTestNAT(t)
	n.SetFilter(FilterEndpointIndependent)
	if n.Inbound(udpPacket("198.51.100.5", "203.0.113.1", 3478, 55555, "r")) != nil {
		t.Fatal("packet to an unmapped port was forwarded")
	}
	if n.Stats().NoMapping != 1 {
		t.Fatalf("NoMapping = %d, want 1", n.Stats().NoMapping)
	}
}

// REQ-9 (hairpinning) and REQ-14 (fragments): documented gaps, not failures.
func TestRFC4787DocumentedGaps(t *testing.T) {
	n, _ := newTestNAT(t)
	ext := extPort(n.Outbound(udpPacket("192.168.1.10", "198.51.100.5", 40000, 3478, "x")))
	// Hairpin: host B sends to host A's external mapping. This NAT only ever sees it as an outbound packet
	// to its own external address, so it is not looped back.
	h := n.Outbound(udpPacket("192.168.1.11", "203.0.113.1", 50000, ext, "h"))
	t.Logf("GAP REQ-9 hairpinning: packet to our own external mapping is %s (it is translated as ordinary outbound traffic)",
		map[bool]string{true: "forwarded to the WAN", false: "dropped"}[h != nil])
	// Fragments are dropped and counted.
	f := udpPacket("192.168.1.10", "198.51.100.5", 40000, 3478, "frag")
	f[6] |= 0x20 // more-fragments
	if n.Outbound(f) != nil {
		t.Fatal("fragment was forwarded")
	}
	t.Logf("GAP REQ-14 fragments: dropped and counted (Fragments=%d); RFC 4787 requires handling in-order and out-of-order UDP fragments", n.Stats().Fragments)
}
