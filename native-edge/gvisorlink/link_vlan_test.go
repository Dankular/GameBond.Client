package gvisorlink

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"
)

// vlanWrap inserts the given tags (outermost first) into an untagged Ethernet frame.
func vlanWrap(frame []byte, tags ...[2]uint16) []byte {
	out := append([]byte(nil), frame[:12]...)
	for _, tg := range tags {
		out = binary.BigEndian.AppendUint16(out, tg[0])
		out = binary.BigEndian.AppendUint16(out, tg[1])
	}
	return append(out, frame[12:]...)
}

func vlanARPRequestTo(dst []byte, src [6]byte, srcIP, targetIP [4]byte) []byte {
	f := append(append([]byte(nil), dst...), src[:]...)
	f = append(f, 0x08, 0x06, 0, 1, 8, 0, 6, 4, 0, 1)
	f = append(f, src[:]...)
	f = append(f, srcIP[:]...)
	f = append(f, 0, 0, 0, 0, 0, 0)
	return append(f, targetIP[:]...)
}

func vlanIPv4To(dst []byte, src [6]byte, srcIP, dstIP [4]byte) []byte {
	f := append(append([]byte(nil), dst...), src[:]...)
	f = append(f, 0x08, 0x00)
	ip := make([]byte, 28)
	ip[0], ip[8], ip[9] = 0x45, 64, 17
	binary.BigEndian.PutUint16(ip[2:], uint16(len(ip)))
	copy(ip[12:16], srcIP[:])
	copy(ip[16:20], dstIP[:])
	binary.BigEndian.PutUint16(ip[10:], ipChecksum(ip[:20]))
	binary.BigEndian.PutUint16(ip[20:], 9999)
	binary.BigEndian.PutUint16(ip[22:], 9)
	binary.BigEndian.PutUint16(ip[24:], 8)
	return append(f, ip...)
}

func unknownL3(t *testing.T, l *testLink, nic string) uint64 {
	t.Helper()
	for _, n := range l.View().NICs().NICs {
		if n.Name == nic {
			return n.Drops["unknown_l3_protocol"]
		}
	}
	t.Fatalf("NIC %q missing from the stack view", nic)
	return 0
}

func ethRx(l *testLink, nic string, et string) uint64 {
	for _, r := range l.View().Stats().EtherTypes[nic] {
		if r.EtherType == et {
			return r.Rx
		}
	}
	return 0
}

// A single-tagged ARP request for a gVisor address, injected into the bond NIC: the gVisor stack is
// IPv4+ARP only and its ethernet endpoint does not strip tags, so the frame must die as an unknown L3
// protocol. The EtherType accounting must say it was a VLAN frame (0x8100) instead of silently skipping
// it because the inner type looks like ARP. No panic, no reply.
func TestVLANGVisorBondNICTaggedFrameIsCountedNotParsedAsIPv4(t *testing.T) {
	l := newDHCPLink(t)
	provision(t, l.Link)
	host := [6]byte{2, 0, 0, 0, 0, 0x66}
	arp := vlanARPRequestTo(bondMACBytes, host, [4]byte{10, 77, 0, 9}, [4]byte{10, 77, 0, 2})
	tagged := vlanWrap(arp, [2]uint16{0x8100, 10})
	beforeUnknown := unknownL3(t, l, "bond")
	l.ReceiveEthernet(tagged)
	time.Sleep(100 * time.Millisecond)
	if got := unknownL3(t, l, "bond") - beforeUnknown; got != 1 {
		t.Fatalf("gVisor unknown_l3_protocol rose by %d, want 1 (tagged ARP must not be understood)", got)
	}
	if n := ethRx(l, "bond", "0x8100"); n != 1 {
		t.Fatalf("tagged ARP injected into the bond NIC left no EtherType row: 0x8100 rx=%d, rows=%+v", n, l.View().Stats().EtherTypes)
	}
	// Control: the same ARP untagged is understood by the stack (no new unknown drop, no VLAN row).
	l.ReceiveEthernet(arp)
	time.Sleep(100 * time.Millisecond)
	if got := unknownL3(t, l, "bond") - beforeUnknown; got != 1 {
		t.Fatalf("untagged ARP was counted as unknown (total %d)", got)
	}
}

// Same for a tagged IPv4 frame, and for QinQ (0x88a8 + 0x8100).
func TestVLANGVisorBondNICTaggedIPv4AndQinQCounted(t *testing.T) {
	l := newDHCPLink(t)
	provision(t, l.Link)
	host := [6]byte{2, 0, 0, 0, 0, 0x66}
	ip := vlanIPv4To(bondMACBytes, host, [4]byte{10, 77, 0, 9}, [4]byte{10, 77, 0, 2})
	l.ReceiveEthernet(vlanWrap(ip, [2]uint16{0x8100, 10}))
	l.ReceiveEthernet(vlanWrap(ip, [2]uint16{0x88a8, 100}, [2]uint16{0x8100, 10}))
	time.Sleep(100 * time.Millisecond)
	if got := unknownL3(t, l, "bond"); got != 2 {
		t.Fatalf("unknown_l3_protocol=%d, want 2 for tagged+QinQ IPv4", got)
	}
	if a, b := ethRx(l, "bond", "0x8100"), ethRx(l, "bond", "0x88a8"); a != 1 || b != 1 {
		t.Fatalf("EtherType rows 0x8100=%d 0x88a8=%d, want 1 each: %+v", a, b, l.View().Stats().EtherTypes)
	}
}

// ReceiveEthernet reports whether the frame "belongs to the client stack and must not go to the LAN
// adapter". For a tagged frame addressed to the bond MAC the stack discards it, so claiming it makes the
// frame vanish; this documents the behaviour (it is at least counted above).
func TestVLANGVisorReceiveEthernetClaimsTaggedFramesItCannotProcess(t *testing.T) {
	l := newDHCPLink(t)
	provision(t, l.Link)
	host := [6]byte{2, 0, 0, 0, 0, 0x66}
	tagged := vlanWrap(vlanARPRequestTo(bondMACBytes, host, [4]byte{10, 77, 0, 9}, [4]byte{10, 77, 0, 2}), [2]uint16{0x8100, 10})
	claimed := l.ReceiveEthernet(tagged)
	t.Logf("FINDING: ReceiveEthernet(tagged ARP to bond MAC) claimed=%v although the stack cannot handle VLAN tags", claimed)
	// Tagged IPv4 for the client's own address (not the bond MAC) is also claimed by the dest-IP rule.
	ip := vlanWrap(vlanIPv4To([]byte{2, 0, 0, 0, 0, 0x99}, host, [4]byte{10, 77, 0, 9}, [4]byte{10, 200, 0, 2}), [2]uint16{0x8100, 10})
	if l.ReceiveEthernet(ip) {
		t.Logf("FINDING: tagged IPv4 to the client address is claimed (dropped before the LAN adapter) without being processed")
	}
	// The lookalike must not crash the length checks.
	for n := 0; n < 40; n++ {
		l.ReceiveEthernet(tagged[:n])
	}
}

// A DHCP Discover carried in a tagged frame must not be answered by the client-side DHCP server and must
// not be consumed: HandleLANFrame leaves it to the bridge (so it is forwarded to the exit on its VLAN).
func TestVLANGVisorTaggedDHCPDiscoverIsLeftToTheBridge(t *testing.T) {
	l := newDHCPLink(t)
	provision(t, l.Link)
	disc := dhcpRequest(ps5MAC, 1, netip.Addr{}, netip.Addr{})
	// control: untagged is consumed and answered
	if reply, consumed := l.exchange(t, disc); !consumed || reply == nil {
		t.Fatalf("control: untagged DISCOVER not answered (consumed=%v)", consumed)
	}
	for name, f := range map[string][]byte{
		"802.1Q":  vlanWrap(disc, [2]uint16{0x8100, 10}),
		"QinQ":    vlanWrap(disc, [2]uint16{0x88a8, 100}, [2]uint16{0x8100, 10}),
		"VID0":    vlanWrap(disc, [2]uint16{0x8100, 0}),
		"0x9100":  vlanWrap(disc, [2]uint16{0x9100, 10}),
		"3 tags":  vlanWrap(disc, [2]uint16{0x88a8, 1}, [2]uint16{0x8100, 2}, [2]uint16{0x8100, 3}),
		"too cut": vlanWrap(disc, [2]uint16{0x8100, 10})[:15],
	} {
		reply, consumed := l.exchange(t, f)
		if consumed || reply != nil {
			t.Errorf("%s: tagged DISCOVER was consumed=%v reply=%v; expected to be left to the bridge", name, consumed, reply != nil)
		}
	}
	t.Logf("FINDING: a tagged DHCP DISCOVER is neither answered locally nor counted in the local counters (it passes to the bridge); VLAN-tagged DHCP is only ever served by the exit")
	// Tagged DNS to the virtual NIC and tagged ARP for the client address are likewise not injected.
	host := [6]byte{2, 0, 0, 0, 0, 0x66}
	arp := vlanWrap(vlanARPRequestTo([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, host, [4]byte{10, 77, 0, 9}, [4]byte{10, 77, 0, 2}), [2]uint16{0x8100, 10})
	if _, consumed := l.HandleLANFrame(arp); consumed {
		t.Fatal("tagged ARP for the client address was injected into the LAN NIC")
	}
}
