//go:build linux

package pppoeline

import (
	"bytes"
	"testing"

	"github.com/Dankular/GameBond.Core/pppoe"
)

func TestInsertTag(t *testing.T) {
	f := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 0x88, 0x64, 0x11, 0x00}
	g := insertTag(f, 0x8100, 911)
	want := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 0x81, 0x00, 0x03, 0x8f, 0x88, 0x64, 0x11, 0x00}
	if !bytes.Equal(g, want) {
		t.Fatalf("% x", g)
	}
	if p, err := pppoe.ParseFrame(append(g, make([]byte, 0)...)); err == nil && p.VLAN != 911 {
		t.Fatalf("vlan %d", p.VLAN)
	}
}

// Two AF_PACKET endpoints on the loopback interface stand in for a NIC pair.
// Skipped without CAP_NET_RAW.
func TestManagerOverRealAFPacketLoopback(t *testing.T) {
	a, err := openLinuxIO("lo")
	if err != nil {
		t.Skipf("AF_PACKET unavailable: %v", err)
	}
	b, err := openLinuxIO("lo")
	if err != nil {
		t.Skip(err)
	}
	a.mac, b.mac = [6]byte{2, 0, 0, 0, 1, 1}, [6]byte{2, 0, 0, 0, 1, 2} // lo has no MAC of its own
	exerciseManager(t, func(Line) (pppoe.FrameIO, error) { return a, nil }, b, 2000)
}
