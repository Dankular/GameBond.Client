package vlanshim

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"

	"gamebond.local/nativeedge/lan"
)

var (
	macA = [6]byte{0x02, 0, 0, 0, 0, 0x0a}
	macB = [6]byte{0x02, 0, 0, 0, 0, 0x0b}
)

// frame builds an untagged IPv4 frame with a payload of n bytes.
func frame(n int) []byte {
	f := append(append([]byte{}, macA[:]...), macB[:]...)
	f = append(f, 0x08, 0x00)
	for i := 0; i < n; i++ {
		f = append(f, byte(i))
	}
	return f
}

func tagged(f []byte, vid uint16, pcp uint8) []byte {
	out := append([]byte{}, f[:12]...)
	var tag [4]byte
	binary.BigEndian.PutUint16(tag[0:2], 0x8100)
	binary.BigEndian.PutUint16(tag[2:4], uint16(pcp)<<13|vid)
	out = append(out, tag[:]...)
	return append(out, f[12:]...)
}

type rig struct {
	wire   *lan.MemoryIO            // the far end of the trunk cable
	taps   map[uint16]*lan.MemoryIO // the OS side of each port
	shim   *Shim
	cancel context.CancelFunc
	done   chan struct{}
}

func newRig(t *testing.T, vids ...uint16) *rig {
	t.Helper()
	trunk, wire := lan.MemoryPair(macA, macB)
	r := &rig{wire: wire, taps: map[uint16]*lan.MemoryIO{}, done: make(chan struct{})}
	var ports []Port
	for _, v := range vids {
		portSide, tap := lan.MemoryPair(macA, macB)
		r.taps[v] = tap
		ports = append(ports, Port{Name: "vlan", VID: v, PCP: 5, IO: portSide})
	}
	s, err := New(Config{Trunk: trunk, Ports: ports, Poll: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	r.shim = s
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { _ = s.Run(ctx); close(r.done) }()
	t.Cleanup(func() { cancel(); <-r.done })
	return r
}

func read(t *testing.T, io *lan.MemoryIO) []byte {
	t.Helper()
	f, err := io.Read(500 * time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestTrunkFramesGoToTheirVLANUntagged(t *testing.T) {
	r := newRig(t, 10, 20)
	f := frame(100)
	_ = r.wire.Write(tagged(f, 10, 3))
	_ = r.wire.Write(tagged(f, 20, 0))
	if got := read(t, r.taps[10]); !bytes.Equal(got, f) {
		t.Fatalf("VLAN 10 port got %x, want the untagged frame", got)
	}
	if got := read(t, r.taps[20]); !bytes.Equal(got, f) {
		t.Fatalf("VLAN 20 port got %x, want the untagged frame", got)
	}
	if extra := read(t, r.taps[10]); extra != nil {
		t.Fatal("VLAN 10 must receive exactly one frame")
	}
}

func TestPortFramesAreTaggedWithTheirVIDAndPriority(t *testing.T) {
	r := newRig(t, 10, 20)
	f := frame(60)
	_ = r.taps[20].Write(f)
	got := read(t, r.wire)
	if want := tagged(f, 20, 5); !bytes.Equal(got, want) {
		t.Fatalf("trunk got %x, want %x", got, want)
	}
}

func TestUnknownVLANAndUntaggedFramesAreDropped(t *testing.T) {
	r := newRig(t, 10)
	_ = r.wire.Write(tagged(frame(60), 99, 0))                // not configured
	_ = r.wire.Write(frame(60))                               // untagged
	_ = r.wire.Write(tagged(tagged(frame(60), 10, 0), 10, 0)) // stacked tags
	time.Sleep(60 * time.Millisecond)
	if got := read(t, r.taps[10]); got != nil {
		t.Fatalf("nothing should reach VLAN 10, got %x", got)
	}
	st := r.shim.Stats()
	if st.DropUnknown != 1 || st.UntaggedRX != 1 || st.DropStacked != 1 {
		t.Fatalf("counters %+v", st)
	}
}

func TestPortCannotInjectTaggedFrames(t *testing.T) {
	r := newRig(t, 10)
	_ = r.taps[10].Write(tagged(frame(60), 20, 0)) // an access port must not pick another VLAN
	if got := read(t, r.wire); got != nil {
		t.Fatalf("a tagged frame from a port must not reach the trunk, got %x", got)
	}
	if r.shim.Stats().Ports[0].DropTagged != 1 {
		t.Fatalf("stats %+v", r.shim.Stats())
	}
}

func TestOversizeIsDroppedBothWays(t *testing.T) {
	r := newRig(t, 10)
	big := frame(1501)
	_ = r.taps[10].Write(big)
	_ = r.wire.Write(tagged(big, 10, 0))
	time.Sleep(60 * time.Millisecond)
	if read(t, r.wire) != nil || read(t, r.taps[10]) != nil {
		t.Fatal("oversize frames must be dropped")
	}
	if r.shim.Stats().Ports[0].DropOversize != 2 {
		t.Fatalf("stats %+v", r.shim.Stats())
	}
	ok := frame(1500)
	_ = r.taps[10].Write(ok)
	if got := read(t, r.wire); !bytes.Equal(got, tagged(ok, 10, 5)) {
		t.Fatal("a full-size frame must pass")
	}
}

func TestTrunkTrafficIsNeverReflectedBack(t *testing.T) {
	r := newRig(t, 10)
	_ = r.wire.Write(tagged(frame(60), 10, 0))
	_ = read(t, r.taps[10])
	time.Sleep(40 * time.Millisecond)
	if got := read(t, r.wire); got != nil {
		t.Fatalf("a frame from the trunk must not be sent back to it, got %x", got)
	}
}

func TestTagsStrippedDetection(t *testing.T) {
	if (Stats{UntaggedRX: 200}).TagsStripped() != true {
		t.Fatal("untagged-only traffic means the driver strips tags")
	}
	if (Stats{UntaggedRX: 200, TaggedRX: 1}).TagsStripped() {
		t.Fatal("any tagged frame proves tags survive")
	}
	if (Stats{UntaggedRX: 3}).TagsStripped() {
		t.Fatal("too little traffic to decide")
	}
}

func TestConfigValidation(t *testing.T) {
	a, _ := lan.MemoryPair(macA, macB)
	b, _ := lan.MemoryPair(macA, macB)
	for name, cfg := range map[string]Config{
		"no trunk": {Ports: []Port{{VID: 10, IO: a}}},
		"no ports": {Trunk: a},
		"vid zero": {Trunk: a, Ports: []Port{{VID: 0, IO: b}}},
		"vid 4095": {Trunk: a, Ports: []Port{{VID: 4095, IO: b}}},
		"bad pcp":  {Trunk: a, Ports: []Port{{VID: 10, PCP: 8, IO: b}}},
		"dup vid":  {Trunk: a, Ports: []Port{{VID: 10, IO: b}, {VID: 10, IO: b}}},
		"nil port": {Trunk: a, Ports: []Port{{VID: 10}}},
		"bad mtu":  {Trunk: a, MTU: 100, Ports: []Port{{VID: 10, IO: b}}},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
