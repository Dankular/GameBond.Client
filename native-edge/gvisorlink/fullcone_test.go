package gvisorlink

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"github.com/Dankular/GameBond.Core/bond"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

type coneHarness struct {
	l         *Link
	sent      chan []byte
	delivered chan []byte
}

func newConeHarness(t *testing.T, fullCone bool) *coneHarness {
	t.Helper()
	h := &coneHarness{sent: make(chan []byte, 16), delivered: make(chan []byte, 16)}
	l, err := New(Options{ClientIP: netip.MustParseAddr("10.77.0.2"), FullConeUDP: fullCone,
		Send: func(q bond.QueuedPacket) bool {
			if frame, ok := bond.UnwrapFrame(q.Payload); ok {
				h.sent <- append([]byte(nil), frame...)
			}
			return true
		},
		DeliverIP: func(ip []byte) { h.delivered <- append([]byte(nil), ip...) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	p := &bond.GatewayProvisioning{Revision: 1, TopologyID: "t", SegmentID: "s", ExitID: "e", Mode: bond.GatewayPrimary, DHCPAuthorityID: "e",
		Link: bond.GatewayLinkProvisioning{ClientAddress: "10.78.0.2/24", ExitAddress: "10.78.0.1", MTU: 1400}}
	if err := l.Configure(p); err != nil {
		t.Fatal(err)
	}
	if err := l.stack.AddStaticNeighbor(bondNIC, header.IPv4ProtocolNumber, tcpip.AddrFrom4([4]byte{10, 78, 0, 1}), tcpip.LinkAddress(string(peerMAC))); err != nil {
		t.Fatalf("neighbor: %s", err)
	}
	h.l = l
	return h
}

// send forwards one application UDP datagram and returns the NAT-translated packet that left the bond NIC.
func (h *coneHarness) send(t *testing.T, src, dst netip.Addr, sport, dport uint16) []byte {
	t.Helper()
	if !h.l.ForwardIP(bond.QueuedPacket{Payload: udpIPv4(src, dst, sport, dport, []byte("x"))}) {
		t.Fatal("the link refused the application packet")
	}
	select {
	case frame := <-h.sent:
		return ethernetIPv4Payload(frame)
	case <-time.After(time.Second):
		t.Fatal("no frame left the bond NIC")
	}
	return nil
}

// receive injects one datagram from the exit side, addressed to the segment address.
func (h *coneHarness) receive(src netip.Addr, sport, dport uint16) {
	pkt := udpIPv4(src, netip.MustParseAddr("10.78.0.2"), sport, dport, []byte("hello"))
	frame := append(append(append([]byte(nil), bondMACBytes...), peerMAC...), 0x08, 0x00)
	h.l.ReceiveEthernet(append(frame, pkt...))
}

func (h *coneHarness) next(wait time.Duration) []byte {
	select {
	case ip := <-h.delivered:
		return ip
	case <-time.After(wait):
		return nil
	}
}

func TestFullConeUDPAdmitsAPeerTheApplicationNeverContacted(t *testing.T) {
	h := newConeHarness(t, true)
	app, dns, peer := netip.MustParseAddr("10.77.0.2"), netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("9.9.9.9")

	out := h.send(t, app, dns, 40000, 53)
	natPort := binary.BigEndian.Uint16(out[20:22])
	if !bytes.Equal(out[12:16], []byte{10, 78, 0, 2}) {
		t.Fatalf("source must be the segment address, got %v", out[12:16])
	}

	// A peer the application never sent to, using the mapped port: the full-cone redirect.
	h.receive(peer, 5000, natPort)
	ip := h.next(time.Second)
	if ip == nil {
		t.Fatal("a peer that learned the mapped port was dropped; the NAT is not full-cone")
	}
	if !bytes.Equal(ip[12:16], peer.AsSlice()) || binary.BigEndian.Uint16(ip[20:22]) != 5000 ||
		!bytes.Equal(ip[16:20], app.AsSlice()) || binary.BigEndian.Uint16(ip[22:24]) != 40000 {
		t.Fatalf("redirect wrong: %v:%d -> %v:%d", ip[12:16], binary.BigEndian.Uint16(ip[20:22]), ip[16:20], binary.BigEndian.Uint16(ip[22:24]))
	}
	if header.IPv4(ip).Checksum() != ipChecksumOf(ip) {
		t.Fatalf("IP checksum not updated after DNAT")
	}

	// The application's answer to that peer leaves from the mapped endpoint, so the peer sees one address.
	back := h.send(t, app, peer, 40000, 5000)
	if !bytes.Equal(back[12:16], []byte{10, 78, 0, 2}) || binary.BigEndian.Uint16(back[20:22]) != natPort ||
		!bytes.Equal(back[16:20], peer.AsSlice()) || binary.BigEndian.Uint16(back[22:24]) != 5000 {
		t.Fatalf("answer not translated back to the mapped endpoint: %v:%d -> %v:%d", back[12:16], binary.BigEndian.Uint16(back[20:22]), back[16:20], binary.BigEndian.Uint16(back[22:24]))
	}

	// The original remote still works, and a second datagram from the new peer follows the same flow.
	h.receive(dns, 53, natPort)
	if ip := h.next(time.Second); ip == nil || !bytes.Equal(ip[12:16], dns.AsSlice()) || binary.BigEndian.Uint16(ip[22:24]) != 40000 {
		t.Fatalf("the contacted remote's reply regressed: %v", ip)
	}
	h.receive(peer, 5000, natPort)
	if ip := h.next(time.Second); ip == nil || binary.BigEndian.Uint16(ip[22:24]) != 40000 {
		t.Fatal("a second datagram from the admitted peer was lost")
	}

	// A port nobody mapped stays dropped.
	h.receive(peer, 5000, natPort+1)
	if ip := h.next(300 * time.Millisecond); ip != nil {
		t.Fatalf("an unmapped port reached the application: %v", ip)
	}
	if n := h.l.cone.size(); n != 1 {
		t.Fatalf("mappings = %d, want 1", n)
	}
}

func TestPortRestrictedByDefaultWhenFullConeIsOff(t *testing.T) {
	h := newConeHarness(t, false)
	app, dns, peer := netip.MustParseAddr("10.77.0.2"), netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("9.9.9.9")
	out := h.send(t, app, dns, 40000, 53)
	natPort := binary.BigEndian.Uint16(out[20:22])
	h.receive(peer, 5000, natPort)
	if ip := h.next(300 * time.Millisecond); ip != nil {
		t.Fatalf("with full-cone off an uncontacted peer reached the application: %v", ip)
	}
	h.receive(dns, 53, natPort)
	if h.next(time.Second) == nil {
		t.Fatal("the contacted remote's reply was lost")
	}
}

func TestConeTableExpiresAndBoundsItself(t *testing.T) {
	c := newConeTable()
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	addr := tcpip.AddrFrom4([4]byte{10, 77, 0, 2})
	c.learn(1, addr, 10)
	now = now.Add(coneTTL - time.Second)
	if _, _, ok := c.lookup(1); !ok {
		t.Fatal("mapping expired early")
	}
	now = now.Add(coneTTL - time.Second) // the lookup above refreshed it
	if _, _, ok := c.lookup(1); !ok {
		t.Fatal("a refreshed mapping expired")
	}
	now = now.Add(coneTTL + time.Second)
	if _, _, ok := c.lookup(1); ok {
		t.Fatal("expired mapping still served")
	}
	for i := 0; i < coneMaxEntries+100; i++ {
		now = now.Add(time.Millisecond)
		c.learn(uint16(i), addr, 1)
	}
	if n := c.size(); n > coneMaxEntries {
		t.Fatalf("table grew to %d, cap is %d", n, coneMaxEntries)
	}
}

func ipChecksumOf(ip []byte) uint16 {
	b := append([]byte(nil), ip[:20]...)
	b[10], b[11] = 0, 0
	return ipChecksum(b)
}
