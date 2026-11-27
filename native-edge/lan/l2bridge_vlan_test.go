package lan

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/Dankular/GameBond.Core/bond"
)

type vlanTagSpec struct{ tpid, tci uint16 }

func vlanTestFrame(dst, src byte, tags []vlanTagSpec, et uint16, payload int) []byte {
	f := []byte{2, 0, 0, 0, 0, dst, 2, 0, 0, 0, 0, src}
	for _, tg := range tags {
		f = binary.BigEndian.AppendUint16(f, tg.tpid)
		f = binary.BigEndian.AppendUint16(f, tg.tci)
	}
	f = binary.BigEndian.AppendUint16(f, et)
	return append(f, make([]byte, payload)...)
}

func vlanBroadcast(f []byte) []byte {
	copy(f[:6], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	return f
}

func q(vid uint16) vlanTagSpec { return vlanTagSpec{0x8100, vid} }

func vlanQueuedFrames(t *testing.T, queued []bond.QueuedPacket) [][]byte {
	t.Helper()
	var out [][]byte
	for _, p := range queued {
		f, ok := bond.UnwrapFrame(p.Payload)
		if !ok {
			t.Fatalf("queued payload is not an L2 frame: %x", p.Payload[:min(8, len(p.Payload))])
		}
		out = append(out, f)
	}
	return out
}

func statU(t *testing.T, b *L2Bridge, key string) uint64 {
	t.Helper()
	v, ok := b.Stats()[key].(uint64)
	if !ok {
		t.Fatalf("stat %q missing or not uint64: %v", key, b.Stats()[key])
	}
	return v
}

// 1a. Tagged frame with no VLAN policy (transparent bridge): tag stays intact toward the tunnel and
// comes out of a peer bridge's Deliver, onto its adapter, unchanged.
func TestVLANBridgeTaggedFrameKeepsTagThroughBothBridges(t *testing.T) {
	client, _, queued := newTestL2Bridge(t, L2BridgeConfig{Name: "lan-a"})
	frame := vlanTestFrame(0x20, 0x10, []vlanTagSpec{{0x8100, 5<<13 | 10}}, 0x88b5, 100)
	client.FromAdapter(frame)
	got := vlanQueuedFrames(t, *queued)
	if len(got) != 1 || !bytes.Equal(got[0], frame) {
		t.Fatalf("tagged frame altered or lost on the way to the tunnel: %x", got)
	}
	// The same bytes arrive at a far-end bridge over the bond.
	far, farAdapter, _ := newTestL2Bridge(t, L2BridgeConfig{Name: "lan-b"})
	if !far.Deliver((*queued)[0].Payload) {
		t.Fatal("Deliver did not recognise the L2 payload")
	}
	out, _ := farAdapter.Read(50 * time.Millisecond)
	if !bytes.Equal(out[:len(frame)], frame) {
		t.Fatalf("tag (incl. PCP) not intact at far adapter: %x", out)
	}
}

// 1b. PVID: untagged ingress on a native-VLAN trunk is tagged toward the tunnel trunk.
func TestVLANBridgeUntaggedGetsPVIDTag(t *testing.T) {
	cfg := L2BridgeConfig{Name: "pvid",
		LANVLAN:    bond.L2VLANPolicy{AllowedVLANs: []uint16{10, 20}, NativeVLAN: 10},
		TunnelVLAN: bond.L2VLANPolicy{AllowedVLANs: []uint16{10, 20}}}
	b, _, queued := newTestL2Bridge(t, cfg)
	b.FromAdapter(vlanTestFrame(0x20, 0x10, nil, 0x88b5, 100))
	got := vlanQueuedFrames(t, *queued)
	want := vlanTestFrame(0x20, 0x10, []vlanTagSpec{q(10)}, 0x88b5, 100)
	if len(got) != 1 || !bytes.Equal(got[0], want) {
		t.Fatalf("PVID 10 tag not inserted toward the tunnel: %x", got)
	}
	// Access-mode adapter: untagged frame is VLAN 30, tunnel trunk carries 30.
	acc := L2BridgeConfig{Name: "acc", LANVLAN: bond.L2VLANPolicy{AccessVLAN: 30}, TunnelVLAN: bond.L2VLANPolicy{AllowedVLANs: []uint16{30}}}
	b, _, queued = newTestL2Bridge(t, acc)
	b.FromAdapter(vlanTestFrame(0x20, 0x10, nil, 0x88b5, 100))
	got = vlanQueuedFrames(t, *queued)
	if len(got) != 1 || !bytes.Equal(got[0], vlanTestFrame(0x20, 0x10, []vlanTagSpec{q(30)}, 0x88b5, 100)) {
		t.Fatalf("access VLAN 30 not applied: %x", got)
	}
	// The other direction: tagged-30 from the tunnel is delivered to the access adapter untagged.
	b, peer, _ := newTestL2Bridge(t, acc)
	b.Deliver(bond.WrapFrame(vlanTestFrame(0x10, 0x20, []vlanTagSpec{q(30)}, 0x88b5, 100)))
	out, _ := peer.Read(50 * time.Millisecond)
	if len(out) < 14 || out[12] != 0x88 || out[13] != 0xb5 {
		t.Fatalf("access adapter did not receive an untagged frame: %x", out[:min(18, len(out))])
	}
}

// 1c. A frame on a disallowed VLAN is dropped and COUNTED, in both directions.
func TestVLANBridgeDisallowedVLANDroppedAndCounted(t *testing.T) {
	cfg := L2BridgeConfig{Name: "trunk",
		LANVLAN:    bond.L2VLANPolicy{AllowedVLANs: []uint16{10}},
		TunnelVLAN: bond.L2VLANPolicy{AllowedVLANs: []uint16{10, 20}}}
	b, peer, queued := newTestL2Bridge(t, cfg)
	b.FromAdapter(vlanTestFrame(0x20, 0x10, []vlanTagSpec{q(20)}, 0x88b5, 100))
	if len(*queued) != 0 || statU(t, b, "drop_vlan") != 1 || statU(t, b, "switch_drops") != 1 {
		t.Fatalf("disallowed VLAN from LAN: queued=%d stats=%v", len(*queued), b.Stats())
	}
	// Untagged on a trunk with no native VLAN is also refused and counted.
	b.FromAdapter(vlanTestFrame(0x20, 0x11, nil, 0x88b5, 100))
	if len(*queued) != 0 || statU(t, b, "drop_vlan") != 2 {
		t.Fatalf("untagged on no-native trunk: queued=%d stats=%v", len(*queued), b.Stats())
	}
	// From the tunnel: VLAN 20 is allowed on the tunnel but the LAN adapter does not carry it.
	b.Deliver(bond.WrapFrame(vlanBroadcast(vlanTestFrame(0, 0x30, []vlanTagSpec{q(20)}, 0x88b5, 100))))
	if got, _ := peer.Read(20 * time.Millisecond); len(got) != 0 {
		t.Fatalf("VLAN 20 leaked to the LAN adapter: %x", got)
	}
	if statU(t, b, "from_tunnel") != 0 {
		t.Fatal("from_tunnel counted a frame that was not written")
	}
	if statU(t, b, "drop_vlan")+statU(t, b, "switch_drops") < 3 {
		t.Fatalf("frame withheld from the LAN on VLAN 20 left no counter: %v", b.Stats())
	}
	if statU(t, b, "drop_vlan") < 3 {
		t.Logf("FINDING: tunnel->LAN egress VLAN filtering is counted in switch_drops=%d only, drop_vlan=%d", statU(t, b, "switch_drops"), statU(t, b, "drop_vlan"))
	}
}

// 1d. The same MAC on two VLANs behind the adapter: two FDB rows, no move, no loop hold.
func TestVLANBridgeSameMACOnTwoVLANsNoCrossTalk(t *testing.T) {
	trunk := bond.L2VLANPolicy{AllowedVLANs: []uint16{10, 20}}
	b, peer, queued := newTestL2Bridge(t, L2BridgeConfig{Name: "t", LANVLAN: trunk, TunnelVLAN: trunk})
	b.FromAdapter(vlanTestFrame(0xee, 0x10, []vlanTagSpec{q(10)}, 0x88b5, 100))
	b.FromAdapter(vlanTestFrame(0xee, 0x10, []vlanTagSpec{q(20)}, 0x88b5, 100))
	st := b.Stats()
	if st["moves"].(uint64) != 0 || st["loop_holds"].(uint64) != 0 || len(*queued) != 2 {
		t.Fatalf("same MAC on two VLANs mis-learned as a move/loop: queued=%d stats=%v", len(*queued), st)
	}
	vlans := map[uint16]bool{}
	for _, d := range b.Devices() {
		vlans[d.VLAN] = true
	}
	if len(b.Devices()) != 2 || !vlans[10] || !vlans[20] {
		t.Fatalf("Devices() should list the MAC once per VLAN: %+v", b.Devices())
	}
	// A unicast to that MAC on VLAN 20 from the tunnel reaches the LAN tagged 20.
	rep := vlanTestFrame(0x10, 0x77, []vlanTagSpec{q(20)}, 0x88b5, 100)
	b.Deliver(bond.WrapFrame(rep))
	out, _ := peer.Read(50 * time.Millisecond)
	if len(out) < 16 || binary.BigEndian.Uint16(out[14:16])&0x0fff != 20 {
		t.Fatalf("VLAN 20 reply missing/mis-tagged on the LAN: %x", out[:min(20, len(out))])
	}
}

// 1d'. Documented gap: the echo guard in Deliver is MAC-only, so a tunnel frame whose source MAC was
// learned on the LAN in another VLAN is treated as an echo.
func TestVLANBridgeEchoGuardIsNotVLANAware(t *testing.T) {
	trunk := bond.L2VLANPolicy{AllowedVLANs: []uint16{10, 20}}
	b, peer, _ := newTestL2Bridge(t, L2BridgeConfig{Name: "t", LANVLAN: trunk, TunnelVLAN: trunk})
	b.FromAdapter(vlanTestFrame(0xee, 0x10, []vlanTagSpec{q(10)}, 0x88b5, 100))
	// Same source MAC 0x10 now appears from the exit on VLAN 20 (e.g. a router MAC reused per VLAN).
	b.Deliver(bond.WrapFrame(vlanTestFrame(0xff, 0x10, []vlanTagSpec{q(20)}, 0x88b5, 100)))
	out, _ := peer.Read(20 * time.Millisecond)
	if len(out) == 0 && statU(t, b, "echo_drops") == 1 {
		t.Logf("FINDING (low): L2Bridge.Deliver drops a VLAN-20 frame as an 'echo' because the same source MAC was learned on the LAN in VLAN 10 (echo guard keys on MAC only, l2bridge.go learnedOnLAN)")
	}
}

// 1e. QinQ: a transparent bridge rejects (counts) a double-tagged frame; a service-VLAN policy keeps both
// tags and their TPIDs; a 3-tag frame is rejected as malformed and counted.
func TestVLANBridgeQinQPreservedOrRejectedAndCounted(t *testing.T) {
	qinq := []vlanTagSpec{{0x88a8, 100}, {0x8100, 10}}
	// no policy
	b, _, queued := newTestL2Bridge(t, L2BridgeConfig{Name: "plain"})
	b.FromAdapter(vlanTestFrame(0x20, 0x10, qinq, 0x88b5, 100))
	if len(*queued) != 0 || statU(t, b, "drop_vlan") != 1 {
		t.Fatalf("QinQ on a policy-less bridge: queued=%d stats=%v (expected rejected and counted in drop_vlan)", len(*queued), b.Stats())
	}
	// service policy both sides
	pol := bond.L2VLANPolicy{ServiceVLAN: 100, AllowedCustomerVLANs: []uint16{10}}
	b, _, queued = newTestL2Bridge(t, L2BridgeConfig{Name: "qinq", LANVLAN: pol, TunnelVLAN: pol})
	f := vlanTestFrame(0x20, 0x10, qinq, 0x88b5, 100)
	b.FromAdapter(f)
	got := vlanQueuedFrames(t, *queued)
	if len(got) != 1 || !bytes.Equal(got[0], f) {
		t.Fatalf("QinQ not preserved: %x", got)
	}
	// triple tag
	three := vlanTestFrame(0x20, 0x11, []vlanTagSpec{{0x88a8, 100}, {0x8100, 10}, {0x8100, 11}}, 0x88b5, 100)
	b.FromAdapter(three)
	if len(*queued) != 1 || statU(t, b, "switch_drops") != 1 {
		t.Fatalf("triple tag: queued=%d stats=%v (expected counted malformed drop)", len(*queued), b.Stats())
	}
	// customer on a different C-VID than allowed
	b.FromAdapter(vlanTestFrame(0x20, 0x12, []vlanTagSpec{{0x88a8, 100}, {0x8100, 11}}, 0x88b5, 100))
	if len(*queued) != 1 || statU(t, b, "drop_vlan") != 1 {
		t.Fatalf("disallowed C-VID: queued=%d stats=%v", len(*queued), b.Stats())
	}
}

// 1f. Broadcast and multicast from the tunnel are confined to the VLAN the adapter carries.
func TestVLANBridgeBroadcastAndMulticastConfinedToVLAN(t *testing.T) {
	cfg := L2BridgeConfig{Name: "t",
		LANVLAN:    bond.L2VLANPolicy{AccessVLAN: 10},
		TunnelVLAN: bond.L2VLANPolicy{AllowedVLANs: []uint16{10, 20}}}
	b, peer, _ := newTestL2Bridge(t, cfg)
	bc20 := vlanBroadcast(vlanTestFrame(0, 0x40, []vlanTagSpec{q(20)}, 0x88b5, 100))
	b.Deliver(bond.WrapFrame(bc20))
	if got, _ := peer.Read(20 * time.Millisecond); len(got) != 0 {
		t.Fatalf("VLAN 20 broadcast reached the VLAN 10 access adapter: %x", got[:20])
	}
	mc20 := vlanTestFrame(0, 0x40, []vlanTagSpec{q(20)}, 0x88b5, 100)
	copy(mc20[:6], []byte{0x01, 0x00, 0x5e, 0x01, 0x02, 0x03})
	b.Deliver(bond.WrapFrame(mc20))
	if got, _ := peer.Read(20 * time.Millisecond); len(got) != 0 {
		t.Fatalf("VLAN 20 multicast reached the VLAN 10 access adapter")
	}
	bc10 := vlanBroadcast(vlanTestFrame(0, 0x40, []vlanTagSpec{q(10)}, 0x88b5, 100))
	b.Deliver(bond.WrapFrame(bc10))
	got, _ := peer.Read(50 * time.Millisecond)
	if len(got) < 14 || got[12] != 0x88 || got[13] != 0xb5 {
		t.Fatalf("VLAN 10 broadcast not delivered untagged to the access adapter: %x", got)
	}
}

// 1g. MTU math with tags, boundary by boundary (FrameMTU 600 base).
func TestVLANBridgeMTUBoundariesWithTags(t *testing.T) {
	const base = 600
	trunk := bond.L2VLANPolicy{AllowedVLANs: []uint16{10}}
	cases := []struct {
		name   string
		cfg    L2BridgeConfig
		tagged bool
		frame  int // total frame length including tags
		pass   bool
	}{
		// trunk <-> trunk keeps the tag, reserve = +4
		{"trunk tagged at base+4", L2BridgeConfig{LANVLAN: trunk, TunnelVLAN: trunk}, true, base + 4, true},
		{"trunk tagged at base+5", L2BridgeConfig{LANVLAN: trunk, TunnelVLAN: trunk}, true, base + 5, false},
		// access LAN -> trunk tunnel: untagged ingress grows by 4 on egress, so untagged limit stays base
		{"access untagged at base", L2BridgeConfig{LANVLAN: bond.L2VLANPolicy{AccessVLAN: 10}, TunnelVLAN: trunk}, false, base, true},
		{"access untagged at base+1", L2BridgeConfig{LANVLAN: bond.L2VLANPolicy{AccessVLAN: 10}, TunnelVLAN: trunk}, false, base + 1, false},
		// policy-less bridge reserves nothing: a tagged frame counts its tag against the limit
		{"transparent tagged at base", L2BridgeConfig{}, true, base, true},
		{"transparent tagged at base+1 (MTU+1)", L2BridgeConfig{}, true, base + 1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.cfg.Name, c.cfg.FrameMTU = "mtu", base
			b, _, queued := newTestL2Bridge(t, c.cfg)
			var f []byte
			if c.tagged {
				f = vlanTestFrame(0x20, 0x10, []vlanTagSpec{q(10)}, 0x88b5, c.frame-18)
			} else {
				f = vlanTestFrame(0x20, 0x10, nil, 0x88b5, c.frame-14)
			}
			b.FromAdapter(f)
			passed := len(*queued) == 1
			if passed != c.pass {
				t.Fatalf("frame len %d: passed=%v want %v stats=%v", len(f), passed, c.pass, b.Stats())
			}
			if !c.pass && statU(t, b, "oversize") == 0 {
				t.Fatal("oversize frame dropped without being counted")
			}
		})
	}
}

// 1h. Oversize tagged IPv4 on a transparent bridge is still answered (ICMP frag-needed) with the tag preserved.
func TestVLANBridgeOversizeTaggedIPv4DFGetsFragNeededWithTag(t *testing.T) {
	b, peer, queued := newTestL2Bridge(t, L2BridgeConfig{Name: "p", FrameMTU: 600})
	f := vlanTestFrame(0x20, 0x10, []vlanTagSpec{q(10)}, 0x0800, 1000)
	ip := f[18:]
	ip[0], ip[8], ip[9] = 0x45, 64, 17
	binary.BigEndian.PutUint16(ip[2:], uint16(len(ip)))
	ip[6] = 0x40
	copy(ip[12:16], []byte{10, 0, 0, 1})
	copy(ip[16:20], []byte{10, 0, 0, 2})
	b.FromAdapter(f)
	if len(*queued) != 0 {
		t.Fatal("DF oversize frame was forwarded")
	}
	back, _ := peer.Read(50 * time.Millisecond)
	if len(back) < 20 || binary.BigEndian.Uint16(back[12:14]) != 0x8100 || binary.BigEndian.Uint16(back[14:16]) != 10 {
		t.Fatalf("ICMP frag-needed lost the VLAN tag: %x", back[:min(24, len(back))])
	}
	if statU(t, b, "oversize") != 1 {
		t.Fatalf("oversize not counted: %v", b.Stats())
	}
}

// 3/5. End to end: tagged frame from a LAN device -> L2Bridge -> bond payload -> Core L2 switch egress
// (exit-side model: trunk tunnel port, access gateway port, trunk uplink port). The tag survives toward
// the trunk, is removed toward the access port, and nothing reaches the wrong VLAN.
func TestVLANEndToEndLANDeviceToCoreSwitchEgress(t *testing.T) {
	trunk := bond.L2VLANPolicy{AllowedVLANs: []uint16{10, 20}}
	client, _, queued := newTestL2Bridge(t, L2BridgeConfig{Name: "dev", LANVLAN: trunk, TunnelVLAN: trunk})
	const (
		pTunnel = bond.PortID(1)
		pGw10   = bond.PortID(2)
		pGw20   = bond.PortID(3)
		pUp     = bond.PortID(4)
	)
	exit := bond.NewL2Switch(bond.L2SwitchConfig{Ports: []bond.L2PortConfig{
		{ID: pTunnel, Name: "tunnel", VLAN: trunk},
		{ID: pGw10, Name: "gw10", VLAN: bond.L2VLANPolicy{AccessVLAN: 10}},
		{ID: pGw20, Name: "gw20", VLAN: bond.L2VLANPolicy{AccessVLAN: 20}},
		{ID: pUp, Name: "uplink", VLAN: bond.L2VLANPolicy{AllowedVLANs: []uint16{10}}},
	}})
	bc := vlanBroadcast(vlanTestFrame(0, 0x10, []vlanTagSpec{{0x8100, 6<<13 | 10}}, 0x88b5, 100))
	client.FromAdapter(bc)
	if len(*queued) != 1 {
		t.Fatalf("bridge did not queue the tagged frame: %v", client.Stats())
	}
	wire, ok := bond.UnwrapFrame((*queued)[0].Payload)
	if !ok {
		t.Fatal("not an L2 payload")
	}
	v := exit.Forward(pTunnel, wire, time.Now())
	if v.Drop != bond.L2Forward || len(v.Out) != 2 || v.Out[0] != pGw10 || v.Out[1] != pUp {
		t.Fatalf("VLAN 10 broadcast went to %v (drop=%q), want gw10 and uplink only", v.Out, v.Drop)
	}
	if got := v.FrameFor(pUp, wire); !bytes.Equal(got, bc) {
		t.Fatalf("uplink trunk lost the tag/PCP: %x", got)
	}
	untagged := v.FrameFor(pGw10, wire)
	if len(untagged) != len(bc)-4 || binary.BigEndian.Uint16(untagged[12:14]) != 0x88b5 {
		t.Fatalf("access gateway port still has a tag: %x", untagged[:18])
	}
	// Return path: gateway 20 answers its own broadcast; the bridge must deliver it tagged 20 to the LAN.
	gwReply := vlanBroadcast(vlanTestFrame(0, 0x77, nil, 0x88b5, 100))
	rv := exit.Forward(pGw20, gwReply, time.Now())
	if rv.Drop != bond.L2Forward || !samePortsLan(rv.Out, []bond.PortID{pTunnel}) {
		t.Fatalf("gw20 reply not confined to the trunk: %+v", rv)
	}
	down := rv.FrameFor(pTunnel, gwReply)
	adapterRead, adapter := bridgeDeliver(t, client, down)
	if len(adapterRead) < 18 || binary.BigEndian.Uint16(adapterRead[12:14]) != 0x8100 || binary.BigEndian.Uint16(adapterRead[14:16])&0x0fff != 20 {
		t.Fatalf("LAN device did not receive the reply tagged VLAN 20: %x", adapterRead[:min(20, len(adapterRead))])
	}
	_ = adapter
}

func samePortsLan(a, b []bond.PortID) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// bridgeDeliver pushes a frame into the bridge from the bond side and reads what the adapter wrote.
// newTestL2Bridge returns the bridge's peer end, which we must reuse, so this helper recreates it.
func bridgeDeliver(t *testing.T, b *L2Bridge, frame []byte) ([]byte, *MemoryIO) {
	t.Helper()
	peer, wire := MemoryPair([6]byte{2, 0, 0, 0, 0, 0xcc}, [6]byte{2, 0, 0, 0, 0, 0xdd})
	b.io = wire
	if !b.Deliver(bond.WrapFrame(frame)) {
		t.Fatal("Deliver refused an L2 payload")
	}
	got, _ := peer.Read(50 * time.Millisecond)
	return got, peer
}
