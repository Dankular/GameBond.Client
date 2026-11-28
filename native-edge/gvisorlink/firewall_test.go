package gvisorlink

import (
	"context"
	"encoding/binary"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gamebond.local/nativeedge/gatewaycfg"
	"github.com/Dankular/GameBond.Core/bond"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

var (
	fwApp    = netip.MustParseAddr("10.77.0.2")   // the application behind the app NIC
	fwRemote = netip.MustParseAddr("203.0.113.9") // a host on the internet side
	fwPublic = netip.MustParseAddr("10.78.0.2")   // the client's bond address
)

type fwEnv struct {
	t         *testing.T
	l         *Link
	ap        gatewaycfg.Applier
	sent      chan []byte // IP packets that left the bond NIC
	delivered chan []byte // IP packets delivered to the application
	sentN     atomic.Int64
}

func newFWEnv(t *testing.T) *fwEnv {
	t.Helper()
	e := &fwEnv{t: t, sent: make(chan []byte, 512), delivered: make(chan []byte, 512)}
	l, err := New(Options{ClientIP: fwApp,
		Send: func(q bond.QueuedPacket) bool {
			if frame, ok := bond.UnwrapFrame(q.Payload); ok {
				if ip := ethernetIPv4Payload(frame); ip != nil {
					e.sentN.Add(1)
					select {
					case e.sent <- append([]byte(nil), ip...):
					default:
					}
				}
			}
			return true
		},
		DeliverIP: func(ip []byte) {
			select {
			case e.delivered <- append([]byte(nil), ip...):
			default:
			}
		}})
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
		t.Fatal(err)
	}
	e.l, e.ap = l, NewFirewallApplier(l)
	return e
}

func (e *fwEnv) apply(f *gatewaycfg.Firewall) {
	e.t.Helper()
	if err := e.ap.Apply(context.Background(), &gatewaycfg.Config{Version: 1, Firewall: f}); err != nil {
		e.t.Fatalf("apply: %v", err)
	}
}

// fromWAN delivers an IP packet as if the exit had sent it to the bond NIC.
func (e *fwEnv) fromWAN(ip []byte) { e.fromWANMAC(ip, peerMAC) }

func (e *fwEnv) fromWANMAC(ip []byte, src []byte) {
	frame := append(append(append([]byte(nil), bondMACBytes...), src...), 0x08, 0x00)
	e.l.ReceiveEthernet(append(frame, ip...))
}

func (e *fwEnv) fromApp(ip []byte) {
	e.t.Helper()
	if !e.l.ForwardIP(bond.QueuedPacket{Payload: ip}) {
		e.t.Fatal("link refused the app packet")
	}
}

func recv(ch chan []byte, d time.Duration) []byte {
	select {
	case p := <-ch:
		return p
	case <-time.After(d):
		return nil
	}
}

func (e *fwEnv) expectSent(what string) []byte {
	e.t.Helper()
	p := recv(e.sent, time.Second)
	if p == nil {
		e.t.Fatalf("%s: nothing left the bond NIC", what)
	}
	return p
}

func (e *fwEnv) expectNoneSent(what string) {
	e.t.Helper()
	if p := recv(e.sent, 120*time.Millisecond); p != nil {
		e.t.Fatalf("%s: unexpected packet left the bond NIC: % x", what, p[:28])
	}
}

func (e *fwEnv) expectDelivered(what string) []byte {
	e.t.Helper()
	p := recv(e.delivered, time.Second)
	if p == nil {
		e.t.Fatalf("%s: nothing was delivered to the application", what)
	}
	return p
}

func (e *fwEnv) expectNoneDelivered(what string) {
	e.t.Helper()
	if p := recv(e.delivered, 120*time.Millisecond); p != nil {
		e.t.Fatalf("%s: unexpected delivery: % x", what, p[:28])
	}
}

func baseFW() *gatewaycfg.Firewall {
	return &gatewaycfg.Firewall{
		Defaults: gatewaycfg.FirewallDefaults{Input: "accept", Forward: "accept", Output: "accept"},
		Zones: []gatewaycfg.Zone{
			{Name: "lan", NICs: []string{"app"}, Input: "accept", Forward: "accept"},
			{Name: "wan", NICs: []string{"bond"}, Input: "drop", Forward: "drop", Masq: true},
		},
		Forwardings: []gatewaycfg.Forwarding{{Src: "lan", Dest: "wan"}},
	}
}

func (e *fwEnv) udpUp(dport uint16) []byte {
	return udpIPv4(fwApp, fwRemote, 40000, dport, []byte("x"))
}

func TestNoConfigKeepsTheOriginalTables(t *testing.T) {
	e := newFWEnv(t)
	if got := e.l.stack.IPTables().GetTable(stack.NATID, false); !reflect.DeepEqual(got, defaultNATTable(fwApp, e.l.cone, e.l.stack)) {
		t.Fatal("NAT table differs from the original masquerade table")
	}
	if err := e.ap.Apply(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := e.l.stack.IPTables().GetTable(stack.NATID, false); !reflect.DeepEqual(got, defaultNATTable(fwApp, e.l.cone, e.l.stack)) {
		t.Fatal("nil config must not touch the NAT table")
	}
	e.fromApp(e.udpUp(53))
	if out := e.expectSent("baseline"); !reflect.DeepEqual(out[12:16], []byte{10, 78, 0, 2}) {
		t.Fatalf("baseline masquerade broken: %v", out[12:16])
	}
}

func TestTrafficRulesInOrderWithEnabledAndPortLists(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW()
	f.Rules = []gatewaycfg.Rule{
		{ID: "r0", Enabled: true, Src: "lan", Dest: "wan", Proto: "udp", DestPort: "7000", Target: "accept"},
		{ID: "r1", Enabled: true, Src: "lan", Dest: "wan", Proto: "udp", DestPort: "5000-5010,6000,7000", Target: "drop"},
		{ID: "r2", Enabled: true, Src: "wan", Dest: "lan", Proto: "tcp", DestPort: "443", Target: "reject"},
		{ID: "r3", Enabled: false, Src: "lan", Dest: "wan", Proto: "icmp", Target: "drop"},
		{ID: "r4", Enabled: true, Src: "lan", Dest: "", Proto: "any", DestIP: "9.9.9.0/24", Target: "drop"},
		{ID: "r5", Enabled: true, Src: "lan", Dest: "wan", Proto: "udp", SrcPort: "40001", Target: "drop"},
	}
	e.apply(f)
	for _, p := range []uint16{5000, 5005, 5010, 6000} {
		e.fromApp(e.udpUp(p))
		e.expectNoneSent("udp dropped port")
	}
	for _, p := range []uint16{4999, 5011, 6001, 7000} { // 7000: the earlier accept wins
		e.fromApp(e.udpUp(p))
		e.expectSent("udp allowed port")
	}
	// reject: wan to lan on tcp/443 is refused with an ICMP destination unreachable back to the sender
	f.Forwardings = append(f.Forwardings, gatewaycfg.Forwarding{Src: "wan", Dest: "lan"})
	e.apply(f)
	e.fromWAN(tcpIPv4(fwRemote, fwApp, 50000, 443, 0x02))
	e.expectNoneDelivered("tcp reject")
	if icmp := e.expectSent("reject reply"); icmp[9] != 1 || icmp[20] != 3 || !reflect.DeepEqual(icmp[16:20], fwRemote.AsSlice()) {
		t.Fatalf("expected ICMP destination unreachable to the sender, got proto %d type %d", icmp[9], icmp[20])
	}
	e.fromWAN(tcpIPv4(fwRemote, fwApp, 50000, 80, 0x02))
	e.expectDelivered("tcp other port")
	e.fromApp(tcpIPv4(fwApp, fwRemote, 50000, 80, 0x02))
	e.expectSent("tcp other port")
	e.fromApp(icmpEcho(fwApp, fwRemote, 7)) // disabled rule
	e.expectSent("disabled rule must not apply")
	e.fromApp(udpIPv4(fwApp, netip.MustParseAddr("9.9.9.9"), 40000, 53, nil))
	e.expectNoneSent("dest_ip cidr")
	e.fromApp(udpIPv4(fwApp, fwRemote, 40001, 53, nil))
	e.expectNoneSent("src_port")
}

func TestZonePolicyAndForwardings(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW()
	e.apply(f)
	e.fromWAN(udpIPv4(fwRemote, fwApp, 9, 1234, []byte("hi")))
	e.expectNoneDelivered("wan to lan without forwarding")
	f.Forwardings = append(f.Forwardings, gatewaycfg.Forwarding{Src: "wan", Dest: "lan"})
	e.apply(f)
	e.fromWAN(udpIPv4(fwRemote, fwApp, 9, 1234, []byte("hi")))
	e.expectDelivered("wan to lan with forwarding")
	// lan to wan denied when there is no forwarding and the zone policy is drop
	f.Forwardings = nil
	f.Zones[0].Forward = "drop"
	e.apply(f)
	e.fromApp(e.udpUp(53))
	e.expectNoneSent("lan zone forward drop")
	// defaults.forward applies to NICs outside every zone (zone lan removed)
	f.Zones = f.Zones[1:]
	f.Defaults.Forward = "accept"
	e.apply(f)
	e.fromApp(e.udpUp(53))
	e.expectSent("default forward accept")
	f.Defaults.Forward = "drop"
	e.apply(f)
	e.fromApp(e.udpUp(53))
	e.expectNoneSent("default forward drop")
}

func TestInputPolicyAndRules(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW()
	e.apply(f)
	dropped := func() uint64 { return e.l.stack.Stats().IP.IPTablesInputDropped.Value() }
	before := dropped()
	e.fromWAN(udpIPv4(fwRemote, fwPublic, 9, 9999, nil))
	if dropped() != before+1 {
		t.Fatalf("wan input policy drop must hit: %d -> %d", before, dropped())
	}
	f.Rules = []gatewaycfg.Rule{{ID: "in1", Enabled: true, Src: "wan", Dest: "gateway", Proto: "udp", DestPort: "9999", Target: "accept"}}
	e.apply(f)
	before = dropped()
	e.fromWAN(udpIPv4(fwRemote, fwPublic, 9, 9999, nil))
	e.fromWAN(udpIPv4(fwRemote, fwPublic, 9, 9998, nil))
	if dropped() != before+1 {
		t.Fatalf("only port 9998 may be dropped: %d -> %d", before, dropped())
	}
}

func TestPortForwardReachesTheTargetAndReplyIsTranslatedBack(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW()
	e.apply(f)
	e.fromWAN(udpIPv4(fwRemote, fwPublic, 5555, 3074, []byte("hello")))
	e.expectNoneDelivered("no port forward yet")
	f.PortForwards = []gatewaycfg.PortForward{{ID: "pf1", Enabled: true, SrcZone: "wan", Proto: "tcpudp", SrcDPort: "3074", DestIP: fwApp.String(), DestPort: "8080"}}
	e.apply(f)
	// a new source port: gVisor keeps the NAT decision of an existing conntrack entry for the same 5-tuple
	e.fromWAN(udpIPv4(fwRemote, fwPublic, 5557, 3074, []byte("hello")))
	got := e.expectDelivered("port forward")
	if !reflect.DeepEqual(got[16:20], fwApp.AsSlice()) || binary.BigEndian.Uint16(got[22:24]) != 8080 {
		t.Fatalf("not translated: dst %v:%d", got[16:20], binary.BigEndian.Uint16(got[22:24]))
	}
	// a different port stays blocked
	e.fromWAN(udpIPv4(fwRemote, fwPublic, 5555, 3075, nil))
	e.expectNoneDelivered("other port")
	// the reply leaves with the public address and port
	e.fromApp(udpIPv4(fwApp, fwRemote, 8080, 5557, []byte("pong")))
	out := e.expectSent("port forward reply")
	if !reflect.DeepEqual(out[12:16], fwPublic.AsSlice()) || binary.BigEndian.Uint16(out[20:22]) != 3074 {
		t.Fatalf("reply source %v:%d, want 10.78.0.2:3074", out[12:16], binary.BigEndian.Uint16(out[20:22]))
	}
	// a TCP forward works as well
	e.fromWAN(tcpIPv4(fwRemote, fwPublic, 6000, 3074, 0x02))
	if tcp := e.expectDelivered("tcp port forward"); binary.BigEndian.Uint16(tcp[22:24]) != 8080 {
		t.Fatalf("tcp not translated: %d", binary.BigEndian.Uint16(tcp[22:24]))
	}
	// disabled forward stops working
	f.PortForwards[0].Enabled = false
	e.apply(f)
	e.fromWAN(udpIPv4(fwRemote, fwPublic, 5556, 3074, nil))
	e.expectNoneDelivered("disabled forward")
}

func TestMasqueradeAndSNAT(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW() // wan has masq
	e.apply(f)
	e.fromApp(e.udpUp(53))
	if out := e.expectSent("zone masq"); !reflect.DeepEqual(out[12:16], fwPublic.AsSlice()) {
		t.Fatalf("lan to bond must be masqueraded, source %v", out[12:16])
	}
	// without any masquerade the private source leaks out untouched (the config says so)
	f.Zones[1].Masq = false
	e.apply(f)
	e.fromApp(udpIPv4(fwApp, fwRemote, 40002, 53, nil))
	if out := e.expectSent("no masq"); !reflect.DeepEqual(out[12:16], fwApp.AsSlice()) {
		t.Fatalf("no masquerade configured, source %v", out[12:16])
	}
	// explicit NAT entry with source zone and destination zone
	f.NAT = []gatewaycfg.NATRule{{ID: "n1", Enabled: true, Type: "masquerade", SrcZone: "lan", DestZone: "wan"}}
	e.apply(f)
	e.fromApp(udpIPv4(fwApp, fwRemote, 40003, 53, nil))
	if out := e.expectSent("nat entry"); !reflect.DeepEqual(out[12:16], fwPublic.AsSlice()) {
		t.Fatalf("nat entry did not masquerade, source %v", out[12:16])
	}
	f.NAT[0].SrcZone = "wan" // the packet does not come from wan
	e.apply(f)
	e.fromApp(udpIPv4(fwApp, fwRemote, 40004, 53, nil))
	if out := e.expectSent("nat other zone"); !reflect.DeepEqual(out[12:16], fwApp.AsSlice()) {
		t.Fatalf("src_zone wan must not match app traffic, source %v", out[12:16])
	}
	f.NAT = []gatewaycfg.NATRule{{ID: "n2", Enabled: true, Type: "snat", SrcZone: "lan", DestZone: "wan", SNATIP: "10.78.0.77"}}
	e.apply(f)
	e.fromApp(udpIPv4(fwApp, fwRemote, 40005, 53, nil))
	if out := e.expectSent("snat"); !reflect.DeepEqual(out[12:16], []byte{10, 78, 0, 77}) {
		t.Fatalf("snat source %v", out[12:16])
	}
}

func TestAtomicSwapNeverLetsTrafficThrough(t *testing.T) {
	e := newFWEnv(t)
	a := baseFW()
	b := baseFW()
	b.Rules = []gatewaycfg.Rule{{ID: "x", Enabled: true, Src: "lan", Dest: "wan", Proto: "udp", DestPort: "1", Target: "drop"}}
	b.PortForwards = []gatewaycfg.PortForward{{ID: "pf", Enabled: true, SrcZone: "wan", Proto: "udp", SrcDPort: "30000", DestIP: fwApp.String()}}
	e.apply(a)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // hostile traffic: wan to lan on a port no config allows
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				e.fromWAN(udpIPv4(fwRemote, fwApp, 9, 4444, nil))
			}
		}
	}()
	for i := 0; i < 300; i++ {
		e.apply([]*gatewaycfg.Firewall{a, b}[i%2])
	}
	close(stop)
	wg.Wait()
	e.expectNoneDelivered("traffic during table swaps")
	if e.l.stack.Stats().IP.IPTablesForwardDropped.Value() == 0 {
		t.Fatal("the hostile traffic was never even evaluated")
	}
}

func TestIdempotentApplyKeepsCountersAndRollbackRestores(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW()
	f.Rules = []gatewaycfg.Rule{{ID: "d1", Enabled: true, Src: "lan", Dest: "wan", Proto: "udp", DestPort: "5000", Target: "drop"}}
	e.apply(f)
	e.fromApp(e.udpUp(5000))
	fa := e.ap.(*firewallApplier)
	tbl := e.l.stack.IPTables().GetTable(stack.FilterID, false)
	e.apply(f) // identical document
	if !reflect.DeepEqual(tbl, e.l.stack.IPTables().GetTable(stack.FilterID, false)) {
		t.Fatal("idempotent apply replaced the table")
	}
	if c := fa.Counters()[prefixRules+"d1"]; c.Packets != 1 {
		t.Fatalf("counter lost on idempotent apply: %+v", c)
	}
	// an edit that keeps the rule: the counter survives
	f2 := baseFW()
	f2.Rules = append([]gatewaycfg.Rule{}, f.Rules...)
	f2.Rules = append(f2.Rules, gatewaycfg.Rule{ID: "d2", Enabled: true, Src: "lan", Dest: "wan", Proto: "udp", DestPort: "5001", Target: "drop"})
	e.apply(f2)
	if c := fa.Counters()[prefixRules+"d1"]; c.Packets != 1 {
		t.Fatalf("unchanged rule must keep its counter: %+v", c)
	}
	e.fromApp(e.udpUp(5001))
	e.expectNoneSent("new rule")
	// roll back to the previous config by applying it again
	e.apply(f)
	e.fromApp(e.udpUp(5001))
	e.expectSent("5001 allowed again after re-applying the previous config")
	// Rollback() swaps the retained tables back in
	if err := fa.Rollback(); err != nil {
		t.Fatal(err)
	}
	e.fromApp(e.udpUp(5001))
	e.expectNoneSent("rollback restored the config with rule d2")
	// a config without a firewall section restores the exact original tables
	if err := e.ap.Apply(context.Background(), &gatewaycfg.Config{Version: 1}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e.l.stack.IPTables().GetTable(stack.NATID, false), defaultNATTable(fwApp, e.l.cone, e.l.stack)) ||
		!reflect.DeepEqual(e.l.stack.IPTables().GetTable(stack.FilterID, false), defaultFilterTable()) {
		t.Fatal("a config without firewall must restore the original tables")
	}
	e.fromApp(e.udpUp(5000))
	e.expectSent("original behaviour")
}

func TestCountersIncrementPerRuleForwardAndNAT(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW()
	f.Rules = []gatewaycfg.Rule{
		{ID: "c1", Enabled: true, Src: "lan", Dest: "wan", Proto: "udp", DestPort: "5000", Target: "drop"},
		{ID: "c2", Enabled: false, Src: "lan", Dest: "wan", Proto: "udp", DestPort: "5001", Target: "drop"},
	}
	f.PortForwards = []gatewaycfg.PortForward{{ID: "p1", Enabled: true, SrcZone: "wan", Proto: "udp", SrcDPort: "3074", DestIP: fwApp.String()}}
	f.NAT = []gatewaycfg.NATRule{{ID: "m1", Enabled: true, Type: "masquerade", SrcZone: "lan", DestZone: "wan"}}
	e.apply(f)
	for i := 0; i < 3; i++ {
		e.fromApp(e.udpUp(5000))
	}
	e.fromApp(e.udpUp(5001))
	e.expectSent("5001 passes: the rule is disabled")
	e.fromWAN(udpIPv4(fwRemote, fwPublic, 1, 3074, []byte("12345")))
	e.expectDelivered("pf")
	c := e.ap.(gatewaycfg.CounterSource).Counters()
	if c[prefixRules+"c1"].Packets != 3 || c[prefixRules+"c1"].Bytes != 3*29 {
		t.Fatalf("c1: %+v", c[prefixRules+"c1"])
	}
	if v, ok := c[prefixRules+"c2"]; !ok || v.Packets != 0 {
		t.Fatalf("disabled rule must report zero: %+v %v", v, ok)
	}
	if c[prefixPF+"p1"].Packets != 1 || c[prefixNAT+"m1"].Packets == 0 {
		t.Fatalf("pf/nat counters: %+v", c)
	}
	st := e.ap.Status()
	if st["ok"] != true || st["rules"] != 2 || st["rules_enabled"] != 1 || st["counters"] != true || st["last_apply"] == nil {
		t.Fatalf("status: %+v", st)
	}
}

func tcpSynMSS(src, dst netip.Addr, sport, dport, mss uint16) []byte {
	ip := make([]byte, 44)
	ip[0], ip[8], ip[9] = 0x45, 64, 6
	binary.BigEndian.PutUint16(ip[2:], 44)
	copy(ip[12:16], src.AsSlice())
	copy(ip[16:20], dst.AsSlice())
	binary.BigEndian.PutUint16(ip[10:], ipChecksum(ip[:20]))
	binary.BigEndian.PutUint16(ip[20:], sport)
	binary.BigEndian.PutUint16(ip[22:], dport)
	ip[32], ip[33] = 6<<4, 0x02
	binary.BigEndian.PutUint16(ip[34:], 65535)
	ip[40], ip[41] = 2, 4
	binary.BigEndian.PutUint16(ip[42:], mss)
	pseudo := header.PseudoHeaderChecksum(header.TCPProtocolNumber, tcpip.AddrFrom4(src.As4()), tcpip.AddrFrom4(dst.As4()), 24)
	header.TCP(ip[20:]).SetChecksum(^checksum.Checksum(ip[20:], pseudo))
	return ip
}

func TestMSSClampRewritesSynAndKeepsChecksumValid(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW()
	f.Zones[1].MSSClamp = true
	e.apply(f)
	mtu := uint16(0)
	for _, n := range e.l.stack.NICInfo() {
		if n.Name == "bond" {
			mtu = uint16(n.MTU)
		}
	}
	want := mtu - 40
	e.fromApp(tcpSynMSS(fwApp, fwRemote, 50000, 443, 1460))
	out := e.expectSent("syn")
	if got := binary.BigEndian.Uint16(out[42:]); got != want {
		t.Fatalf("MSS %d, want %d (bond MTU %d)", got, want, mtu)
	}
	src, dst := tcpip.AddrFrom4([4]byte(out[12:16])), tcpip.AddrFrom4([4]byte(out[16:20]))
	pseudo := header.PseudoHeaderChecksum(header.TCPProtocolNumber, src, dst, 24)
	if checksum.Checksum(out[20:], pseudo) != 0xffff {
		t.Fatal("TCP checksum invalid after MSS rewrite")
	}
	e.fromApp(tcpSynMSS(fwApp, fwRemote, 50001, 443, 1000)) // already smaller: untouched
	if out := e.expectSent("small syn"); binary.BigEndian.Uint16(out[42:]) != 1000 {
		t.Fatalf("a smaller MSS must be kept, got %d", binary.BigEndian.Uint16(out[42:]))
	}
	f.Zones[1].MSSClamp = false
	e.apply(f)
	e.fromApp(tcpSynMSS(fwApp, fwRemote, 50002, 443, 1460))
	if out := e.expectSent("unclamped"); binary.BigEndian.Uint16(out[42:]) != 1460 {
		t.Fatal("clamp off must not rewrite")
	}
}

func TestSourceMACMatch(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW()
	f.Forwardings = append(f.Forwardings, gatewaycfg.Forwarding{Src: "wan", Dest: "lan"})
	f.Rules = []gatewaycfg.Rule{{ID: "m", Enabled: true, Src: "wan", Dest: "lan", Proto: "any", SrcMAC: "02:aa:bb:cc:dd:ee", Target: "drop"}}
	e.apply(f)
	e.fromWANMAC(udpIPv4(fwRemote, fwApp, 9, 1, nil), []byte{0x02, 0xaa, 0xbb, 0xcc, 0xdd, 0xee})
	e.expectNoneDelivered("matching MAC")
	e.fromWANMAC(udpIPv4(fwRemote, fwApp, 9, 1, nil), []byte{0x02, 0xaa, 0xbb, 0xcc, 0xdd, 0xef})
	e.expectDelivered("other MAC")
}

func TestValidateReportsWhatGVisorCannotDo(t *testing.T) {
	e := newFWEnv(t)
	f := baseFW()
	f.Rules = []gatewaycfg.Rule{
		{ID: "a", Enabled: true, Src: "lan", Dest: "wan", Proto: "tcp", Target: "accept", Log: true},
		{ID: "b", Enabled: true, Src: "gateway", Dest: "wan", Proto: "tcp", Target: "accept"},
		{ID: "c", Enabled: true, Src: "lan", Dest: "wan", Proto: "any", DestPort: "80", Target: "accept"},
		{ID: "d", Enabled: true, Src: "nope", Dest: "wan", Proto: "tcp", DestPort: "80-70", Target: "accept"},
		{ID: "e", Enabled: true, Src: "lan", Dest: "wan", Proto: "tcp", SrcIP: "::1", SrcMAC: "AA:BB", Target: "allow"},
		{ID: "a", Enabled: true, Proto: "tcp", Target: "accept"},
	}
	f.PortForwards = []gatewaycfg.PortForward{{ID: "p", Enabled: true, SrcZone: "wan", Proto: "tcp", SrcDPort: "100-200", DestIP: "10.0.0.5", DestPort: "300-400"}}
	f.NAT = []gatewaycfg.NATRule{{ID: "n", Enabled: true, Type: "snat"}}
	f.Zones[0].NICs = []string{"app", "eth9"}
	errs := e.ap.Validate(&gatewaycfg.Config{Firewall: f})
	paths := map[string]string{}
	for _, v := range errs {
		paths[v.Path] = v.Message
	}
	for path, frag := range map[string]string{
		"firewall.rules[0].log":               "logging is not supported",
		"firewall.rules[1].src":               "OUTPUT",
		"firewall.rules[2].dest_port":         "tcp or udp",
		"firewall.rules[3].src":               "unknown zone",
		"firewall.rules[3].dest_port":         "invalid port range",
		"firewall.rules[4].src_ip":            "IPv4",
		"firewall.rules[4].src_mac":           "MAC",
		"firewall.rules[4].target":            "accept, drop or reject",
		"firewall.rules[5].id":                "duplicate",
		"firewall.port_forwards[0].dest_port": "one port",
		"firewall.nat[0].snat_ip":             "IPv4",
		"firewall.zones[0].nics[1]":           "unknown NIC",
	} {
		if m, ok := paths[path]; !ok || !strings.Contains(m, frag) {
			t.Errorf("%s: want message containing %q, got %q (all: %v)", path, frag, m, errs)
		}
	}
	if err := e.ap.Apply(context.Background(), &gatewaycfg.Config{Firewall: f}); err == nil {
		t.Fatal("apply must refuse an invalid document")
	}
	if e.ap.Status()["ok"] != false {
		t.Fatal("status must report the last error")
	}
	if got := e.ap.Validate(&gatewaycfg.Config{Firewall: baseFW()}); len(got) != 0 {
		t.Fatalf("valid config rejected: %v", got)
	}
	if got := e.ap.Validate(&gatewaycfg.Config{}); got != nil {
		t.Fatalf("absent firewall section must validate: %v", got)
	}
}

func TestNICNamesAreSetAndConntrackDirectionIsAvailable(t *testing.T) {
	e := newFWEnv(t)
	e.apply(baseFW())
	for name, id := range map[string]tcpip.NICID{"app": appNIC, "bond": bondNIC} {
		if got := e.l.stack.FindNICNameFromID(id); got != name {
			t.Fatalf("NIC %d is %q, want %q", id, got, name)
		}
	}
	if !replyDetect {
		t.Fatal("conntrack reply direction is not readable in this gVisor version")
	}
}
