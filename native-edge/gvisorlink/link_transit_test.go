package gvisorlink

import (
	"net/netip"
	"testing"
)

func TestTransitFramesForBridgedDevicesAreNotInjected(t *testing.T) {
	l := &Link{clientIP: netip.MustParseAddr("10.77.0.2")}
	mk := func(dstMAC []byte, dstIP [4]byte) []byte {
		f := make([]byte, 14+20)
		copy(f[0:6], dstMAC)
		f[12], f[13] = 0x08, 0x00
		f[14] = 0x45
		copy(f[14+16:], dstIP[:])
		return f
	}
	device := []byte{0xc0, 0x15, 0x1b, 0xb2, 0x80, 0xac}
	if !l.transitForBridge(mk(device, [4]byte{10, 78, 0, 10})) {
		t.Fatal("a unicast frame to a bridged device must go to the bridge only")
	}
	if l.transitForBridge(mk(bondMACBytes, [4]byte{10, 78, 0, 10})) {
		t.Fatal("a frame addressed to the stack's MAC must be injected")
	}
	if l.transitForBridge(mk(device, [4]byte{10, 77, 0, 2})) {
		t.Fatal("a frame for the client address must be injected")
	}
	if l.transitForBridge(mk([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, [4]byte{10, 78, 0, 255})) {
		t.Fatal("broadcast must be injected")
	}
}
