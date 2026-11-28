package gvisorlink

import (
	"bytes"
	"testing"
)

func frameWithTag(vid uint16, inner uint16) []byte {
	f := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 0x81, 0x00, byte(0xa0 | vid>>8), byte(vid), byte(inner >> 8), byte(inner), 0xde, 0xad}
	return f
}

func TestUntagPriorityStripsOnlyVID0IPv4AndARP(t *testing.T) {
	got := untagPriority(frameWithTag(0, etherIPv4)) // PCP 5, VID 0
	want := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 0x08, 0x00, 0xde, 0xad}
	if !bytes.Equal(got, want) {
		t.Fatalf("priority-tagged IPv4 = %x, want %x", got, want)
	}
	if got := untagPriority(frameWithTag(0, etherARP)); got[12] != 0x08 || got[13] != 0x06 || len(got) != 16 {
		t.Fatalf("priority-tagged ARP not untagged: %x", got)
	}
	for name, f := range map[string][]byte{
		"real VLAN": frameWithTag(100, etherIPv4),
		"VID0 IPv6": frameWithTag(0, etherIPv6),
		"untagged":  {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 0x08, 0x00, 0xde, 0xad},
		"short tag": {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 0x81, 0x00, 0, 0},
	} {
		if out := untagPriority(f); !bytes.Equal(out, f) {
			t.Errorf("%s must be returned unchanged, got %x", name, out)
		}
	}
	in := frameWithTag(0, etherIPv4)
	orig := append([]byte(nil), in...)
	untagPriority(in)
	if !bytes.Equal(in, orig) {
		t.Fatal("untagPriority modified its input")
	}
}
