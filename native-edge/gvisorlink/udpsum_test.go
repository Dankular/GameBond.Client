package gvisorlink

import (
	"encoding/binary"
	"net/netip"
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

func TestFillZeroUDPChecksumProducesAValidChecksumAndLeavesTheRestAlone(t *testing.T) {
	src, dst := netip.MustParseAddr("10.77.0.2"), netip.MustParseAddr("203.0.113.9")
	valid := func(ip []byte) bool {
		udp := header.UDP(ip[20:])
		return udp.IsChecksumValid(tcpip.AddrFrom4(src.As4()), tcpip.AddrFrom4(dst.As4()), checksum.Checksum(udp.Payload(), 0))
	}
	for _, payload := range [][]byte{nil, []byte("a"), []byte("hello"), make([]byte, 1200)} {
		ip := udpIPv4(src, dst, 40000, 7, payload)
		if binary.BigEndian.Uint16(ip[26:28]) != 0 {
			t.Fatal("the builder is expected to leave the checksum zero")
		}
		fillZeroUDPChecksum(ip)
		if !valid(ip) {
			t.Fatalf("payload %d bytes: checksum %#04x is not valid", len(payload), binary.BigEndian.Uint16(ip[26:28]))
		}
	}

	// A checksum the sender already computed is never touched.
	ip := udpIPv4(src, dst, 40000, 7, []byte("keep"))
	binary.BigEndian.PutUint16(ip[26:], 0x1234)
	fillZeroUDPChecksum(ip)
	if binary.BigEndian.Uint16(ip[26:28]) != 0x1234 {
		t.Fatal("an existing checksum was overwritten")
	}

	// Fragments, TCP and runt packets are ignored without panicking.
	frag := udpIPv4(src, dst, 40000, 7, []byte("frag"))
	frag[6] = 0x20 // more fragments
	fillZeroUDPChecksum(frag)
	if binary.BigEndian.Uint16(frag[26:28]) != 0 {
		t.Fatal("a fragment was given a checksum computed from partial data")
	}
	tcpPkt := tcpIPv4(src, dst, 1, 2, 2)
	fillZeroUDPChecksum(tcpPkt)
	fillZeroUDPChecksum(nil)
	fillZeroUDPChecksum(ip[:10])
}
