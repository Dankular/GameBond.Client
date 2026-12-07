package gvisorlink

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

func udpFrame(dstMAC []byte, dstIP [4]byte, dstPort uint16) []byte {
	f := make([]byte, 14+20+8+4)
	copy(f[0:6], dstMAC)
	binary.BigEndian.PutUint16(f[12:14], 0x0800)
	f[14] = 0x45
	f[14+9] = 17
	copy(f[14+16:14+20], dstIP[:])
	binary.BigEndian.PutUint16(f[14+20+2:14+20+4], dstPort)
	return f
}

func TestUDPForClientOnlyForOpenPorts(t *testing.T) {
	client := netip.MustParseAddr("10.78.0.2")
	frame := udpFrame(lanMACBytes, [4]byte{10, 78, 0, 2}, 4002)
	if udpForClient(frame, client) {
		t.Fatal("a datagram was taken with no UDP socket open")
	}
	lanUDPMu.Lock()
	lanUDPPorts[4002] = 1
	lanUDPMu.Unlock()
	defer releaseLANUDP(4002)
	if !udpForClient(frame, client) {
		t.Fatal("a datagram for an open port was not taken")
	}
	if udpForClient(udpFrame(lanMACBytes, [4]byte{10, 78, 0, 2}, 4003), client) {
		t.Fatal("a datagram for a port that is not open was taken")
	}
	if udpForClient(udpFrame(lanMACBytes, [4]byte{10, 78, 0, 9}, 4002), client) {
		t.Fatal("a datagram for another host was taken")
	}
	if udpForClient(udpFrame([]byte{1, 2, 3, 4, 5, 6}, [4]byte{10, 78, 0, 2}, 4002), client) {
		t.Fatal("a datagram for another MAC was taken")
	}
}
