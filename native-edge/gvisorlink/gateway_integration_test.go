package gvisorlink

// Integration tests: the REAL gatewaycfg.Manager with the REAL dns/dhcp/firewall appliers on a REAL
// in-memory Link. Everything is asserted on packets and replies that actually leave or enter the stack.
//
// Topology (see newGWEnv): the application (app NIC) is 10.200.0.2; the bond NIC owns 10.77.0.2/24 with
// the exit at 10.77.0.1; the bridged LAN device "ps5" (10.77.0.50, reserved) sits behind the virtual
// lan NIC; 203.0.113.9 is a host on the internet side of the exit.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gamebond.local/nativeedge/gatewaycfg"
	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/segstate"
	"github.com/Dankular/GameBond.Core/bond"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

var (
	gwApp      = netip.MustParseAddr("10.200.0.2")
	gwClient   = netip.MustParseAddr("10.77.0.2")
	gwExit     = netip.MustParseAddr("10.77.0.1")
	gwPS5      = netip.MustParseAddr("10.77.0.50")
	gwInternet = netip.MustParseAddr("203.0.113.9")
)

// ---- fake clock ---------------------------------------------------------------------------------

type gwClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*gwTimer
}
type gwTimer struct {
	c              *gwClock
	at             time.Time
	f              func()
	stopped, fired bool
}

func newGWClock() *gwClock { return &gwClock{now: time.Unix(1795600000, 0)} }
func (c *gwClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *gwClock) AfterFunc(d time.Duration, f func()) gatewaycfg.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &gwTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}
func (t *gwTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}
func (c *gwClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*gwTimer
	for _, t := range c.timers {
		if !t.stopped && !t.fired && !t.at.After(c.now) {
			t.fired = true
			due = append(due, t)
		}
	}
	c.mu.Unlock()
	for _, t := range due {
		t.f()
	}
}

// ---- environment --------------------------------------------------------------------------------

type gwEnv struct {
	t         *testing.T
	l         *Link
	sent      chan []byte // IP packets that left the bond NIC
	delivered chan []byte // IP packets delivered to the application
	lanOut    chan []byte // Ethernet frames the virtual LAN NIC emitted
	store     *segstate.Store
	sentLog   sync.Map // UDP payload -> struct{} for every UDP packet that left the bond NIC
	clk       *gwClock
	m         *gatewaycfg.Manager
	dir       string
	logMu     sync.Mutex
	logs      []string
}

// useFakeUpstream points the DNS forwarder's upstream port at a local fake resolver.
func useFakeUpstream(t *testing.T) *atomic.Int64 {
	t.Helper()
	port, hits := fakeUpstream(t)
	old := dnsPort
	dnsPort = port
	t.Cleanup(func() { dnsPort = old })
	return hits
}

func newGWEnv(t *testing.T, dir string) *gwEnv {
	t.Helper()
	e := &gwEnv{t: t, sent: make(chan []byte, 1024), delivered: make(chan []byte, 1024), lanOut: make(chan []byte, 1024), dir: dir, clk: newGWClock()}
	e.store = segstate.Open("", "home-lan", nil)
	cfg := &DHCPConfig{
		Reservations: []lan.Reservation{{MAC: ps5MAC, IP: gwPS5, Name: "ps5"}},
		DNS:          []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		State:        e.store,
	}
	l, err := New(Options{ClientIP: gwApp,
		Send: func(q bond.QueuedPacket) bool {
			if frame, ok := bond.UnwrapFrame(q.Payload); ok {
				if ip := ethernetIPv4Payload(frame); ip != nil {
					if ip[9] == 17 && len(ip) > 28 {
						e.sentLog.Store(string(ip[28:]), struct{}{})
					}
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
		},
		LANWrite: func(f []byte) {
			select {
			case e.lanOut <- append([]byte(nil), f...):
			default:
			}
		},
		DHCP: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	e.l = l
	provision(t, l)
	if err := l.stack.AddStaticNeighbor(bondNIC, header.IPv4ProtocolNumber, tcpip.AddrFrom4(gwExit.As4()), tcpip.LinkAddress(string(peerMAC))); err != nil {
		t.Fatal(err)
	}
	if err := l.stack.AddStaticNeighbor(lanNIC, header.IPv4ProtocolNumber, tcpip.AddrFrom4(gwPS5.As4()), tcpip.LinkAddress(string(ps5MAC[:]))); err != nil {
		t.Fatal(err)
	}
	e.m = gatewaycfg.NewManager(dir, NewDNSApplier(l), NewDHCPApplier(l), NewFirewallApplier(l))
	e.m.SetClock(e.clk)
	e.m.SetLogger(func(f string, a ...any) {
		e.logMu.Lock()
		e.logs = append(e.logs, fmt.Sprintf(f, a...))
		e.logMu.Unlock()
	})
	e.m.SetDefaults(gatewaycfg.EffectiveDefault(l.GatewayDefaults()))
	return e
}

func (e *gwEnv) logged(sub string) bool {
	e.logMu.Lock()
	defer e.logMu.Unlock()
	for _, l := range e.logs {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func (e *gwEnv) drain() {
	for _, ch := range []chan []byte{e.sent, e.delivered, e.lanOut} {
		for {
			select {
			case <-ch:
				continue
			default:
			}
			break
		}
	}
}

func waitPkt(ch chan []byte, d time.Duration, pred func([]byte) bool) []byte {
	deadline := time.After(d)
	for {
		select {
		case p := <-ch:
			if pred(p) {
				return p
			}
		case <-deadline:
			return nil
		}
	}
}

// ip helpers

func ipProto(p []byte) byte { return p[9] }
func ipSrc(p []byte) netip.Addr {
	return netip.AddrFrom4([4]byte(p[12:16]))
}
func ipDst(p []byte) netip.Addr {
	return netip.AddrFrom4([4]byte(p[16:20]))
}
func ipPayload(p []byte) []byte { return p[(p[0]&0x0f)*4:] }

// describe renders a packet without the (translation dependent) source port.
func describe(p []byte) string {
	if p == nil {
		return "none"
	}
	s := fmt.Sprintf("proto%d %s>%s", ipProto(p), ipSrc(p), ipDst(p))
	pl := ipPayload(p)
	switch ipProto(p) {
	case 1:
		s += fmt.Sprintf(" icmp-type%d", pl[0])
	case 6, 17:
		s += fmt.Sprintf(" dport%d", binary.BigEndian.Uint16(pl[2:4]))
	}
	return s
}

func match(proto byte, src, dst netip.Addr) func([]byte) bool {
	return func(p []byte) bool {
		return ipProto(p) == proto && (!src.IsValid() || ipSrc(p) == src) && (!dst.IsValid() || ipDst(p) == dst)
	}
}

func matchICMP(typ byte, src, dst netip.Addr) func([]byte) bool {
	m := match(1, src, dst)
	return func(p []byte) bool { return m(p) && ipPayload(p)[0] == typ }
}

// lanIPFrames filters the frames of the lan NIC down to their IPv4 packets.
func lanIP(pred func([]byte) bool) func([]byte) bool {
	return func(f []byte) bool {
		ip := ethernetIPv4Payload(f)
		return ip != nil && pred(ip)
	}
}

func (e *gwEnv) fromExit(ip []byte) {
	frame := append(append(append([]byte(nil), bondMACBytes...), peerMAC...), 0x08, 0x00)
	e.l.ReceiveEthernet(append(frame, ip...))
}

func (e *gwEnv) fromApp(ip []byte) {
	e.t.Helper()
	if !e.l.ForwardIP(bond.QueuedPacket{Payload: ip}) {
		e.t.Fatal("link refused the app packet")
	}
}

func (e *gwEnv) fromLAN(ip []byte) {
	frame := append(append(append([]byte(nil), lanMACBytes...), ps5MAC[:]...), 0x08, 0x00)
	e.l.injectLAN(append(frame, ip...))
}

// dnsAsk sends an A query from the ps5 over the virtual LAN NIC. ok is false when no reply came.
func (e *gwEnv) dnsAsk(name string, wait time.Duration) (rcode int, ips []string, ok bool) {
	e.t.Helper()
	e.drain()
	q := dnsFrameFor(ps5MAC, gwPS5, gwClient, dnsQ(0x4242, name, 1))
	if _, consumed := e.l.HandleLANFrame(q); !consumed {
		e.t.Fatal("DNS query not consumed by the stack")
	}
	f := waitPkt(e.lanOut, wait, lanIP(func(p []byte) bool {
		return ipProto(p) == 17 && binary.BigEndian.Uint16(ipPayload(p)[0:2]) == 53
	}))
	if f == nil {
		return 0, nil, false
	}
	r := parseDNSReply(e.t, ipPayload(ethernetIPv4Payload(f))[8:])
	for _, a := range r.answers {
		if a.typ == 1 {
			ips = append(ips, net.IP(a.rdata).String())
		}
	}
	return r.rcode, ips, true
}

// discover runs a DHCP DISCOVER and returns the offered address (zero when nothing or a NAK came).
func (e *gwEnv) discover(mac [6]byte) (netip.Addr, bool) {
	e.t.Helper()
	e.drain()
	if _, consumed := e.l.HandleLANFrame(dhcpRequest(mac, 1, netip.Addr{}, netip.Addr{})); !consumed {
		return netip.Addr{}, false
	}
	f := waitPkt(e.lanOut, time.Second, lanIP(func(p []byte) bool {
		return ipProto(p) == 17 && binary.BigEndian.Uint16(ipPayload(p)[0:2]) == 67
	}))
	if f == nil {
		return netip.Addr{}, true
	}
	ip, opts := dhcpOptions(f)
	if opts[53][0] != 2 {
		return netip.Addr{}, true
	}
	return ip, true
}

// ---- probes -------------------------------------------------------------------------------------

type outcome struct {
	name, got string
	raw       []byte // exact packet bytes where meaningful
}

// probes exercises every datapath that works on a link without gateway-config.
func (e *gwEnv) probes(hits *atomic.Int64) []outcome {
	e.t.Helper()
	var out []outcome
	add := func(name, got string, raw []byte) { out = append(out, outcome{name, got, raw}) }

	// 1. application UDP out through the bond NIC (masquerade) and the reply back to the application.
	e.drain()
	e.fromApp(udpIPv4(gwApp, gwInternet, 40000, 53, []byte("probe-udp")))
	p := waitPkt(e.sent, time.Second, match(17, netip.Addr{}, gwInternet))
	add("app->bond udp", describe(p), p)
	if p != nil {
		natPort := binary.BigEndian.Uint16(ipPayload(p)[0:2])
		e.fromExit(udpIPv4(gwInternet, gwClient, 53, natPort, []byte("probe-reply")))
		d := waitPkt(e.delivered, time.Second, match(17, gwInternet, netip.Addr{}))
		add("bond->app reply", describe(d)+fmt.Sprintf(" appport%d", portOf(d, 2)), nil)
	}
	// 2. application TCP SYN (masquerade of TCP).
	e.drain()
	e.fromApp(tcpIPv4(gwApp, gwInternet, 50000, 443, 0x02))
	p = waitPkt(e.sent, time.Second, match(6, netip.Addr{}, gwInternet))
	add("app->bond tcp syn", describe(p), nil)
	// 3. ICMP echo to the gateway (the exit) from the application.
	e.drain()
	e.fromApp(icmpEcho(gwApp, gwExit, 7))
	p = waitPkt(e.sent, time.Second, matchICMP(8, netip.Addr{}, gwExit))
	add("app ping gateway", describe(p), nil)
	// 4. DNS over the LAN NIC, forwarded to the configured upstream.
	before := int64(0)
	if hits != nil {
		before = hits.Load()
	}
	rc, ips, ok := e.dnsAsk("example.com", 2500*time.Millisecond)
	fwd := int64(0)
	if hits != nil {
		fwd = hits.Load() - before
	}
	add("dns forwarded", fmt.Sprintf("ok=%v rcode=%d ips=%v upstream-hits=%d", ok, rc, ips, fwd), nil)
	// 5. DHCP: reserved device and unknown device.
	ip, consumed := e.discover(ps5MAC)
	add("dhcp reserved", fmt.Sprintf("consumed=%v offer=%v", consumed, ip), nil)
	ip, consumed = e.discover(laptopMAC)
	inPool := ip.IsValid() && !ip.Less(netip.MustParseAddr("10.77.0.100")) && !netip.MustParseAddr("10.77.0.249").Less(ip)
	add("dhcp unknown", fmt.Sprintf("consumed=%v offer-in-default-pool=%v", consumed, inPool), nil)
	// 6. ICMP echo to the gateway address (client bond address) from a LAN device.
	e.drain()
	e.fromLAN(icmpEcho(gwPS5, gwClient, 9))
	f := waitPkt(e.lanOut, time.Second, lanIP(matchICMP(0, gwClient, gwPS5)))
	add("lan ping gateway", map[bool]string{true: "echo-reply", false: "none"}[f != nil], nil)
	// 7. exit-originated traffic toward the client's bond address (ping).
	e.drain()
	e.fromExit(icmpEcho(gwInternet, gwClient, 11))
	p = waitPkt(e.sent, time.Second, matchICMP(0, gwClient, gwInternet))
	add("exit ping client", describe(p), nil)
	// 8. exit-originated traffic toward a LAN device.
	e.drain()
	e.fromExit(udpIPv4(gwInternet, gwPS5, 5555, 6000, []byte("to-lan")))
	f = waitPkt(e.lanOut, time.Second, lanIP(match(17, gwInternet, gwPS5)))
	add("exit->lan device", map[bool]string{true: "delivered", false: "none"}[f != nil], nil)
	// 9. exit-originated traffic toward the application address.
	e.drain()
	e.fromExit(udpIPv4(gwInternet, gwApp, 5555, 6000, []byte("to-app")))
	p = waitPkt(e.delivered, time.Second, match(17, gwInternet, gwApp))
	add("exit->app", describe(p), nil)
	return out
}

func portOf(p []byte, off int) int {
	if p == nil {
		return -1
	}
	return int(binary.BigEndian.Uint16(ipPayload(p)[off : off+2]))
}

func compareOutcomes(t *testing.T, label string, want, got []outcome) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s: %d probes vs %d", label, len(want), len(got))
	}
	for i := range want {
		if want[i].name != got[i].name || want[i].got != got[i].got {
			t.Errorf("%s: probe %q changed:\n   before: %s\n   after:  %s", label, want[i].name, want[i].got, got[i].got)
		}
	}
}

// ---- document helpers ---------------------------------------------------------------------------

func (e *gwEnv) defaultDoc(mut func(c *gatewaycfg.Config)) *gatewaycfg.Config {
	c := gatewaycfg.EffectiveDefault(e.l.GatewayDefaults())
	c.Revision, c.UpdatedAt = 0, ""
	if mut != nil {
		mut(c)
	}
	return c
}

// blockApp makes the app NIC part of the lan zone and drops all lan->wan forwarding (rule first).
func blockApp(c *gatewaycfg.Config) {
	c.Firewall.Zones[0].NICs = []string{"lan", "app"}
	c.Firewall.Rules = append([]gatewaycfg.Rule{{ID: "block-lan-wan", Name: "block", Enabled: true, Src: "lan", Dest: "wan", Proto: "any", Target: "drop"}}, c.Firewall.Rules...)
}

func (e *gwEnv) pendingRev() int64 {
	st := e.m.State()
	if st.Pending == nil {
		e.t.Fatal("expected a pending revision")
	}
	return st.Pending.Revision
}

func (e *gwEnv) applyConfirm(c *gatewaycfg.Config) int64 {
	e.t.Helper()
	if err := e.m.ApplyAs("test", c, "test", 30*time.Second); err != nil {
		e.t.Fatalf("apply: %v", err)
	}
	rev := e.pendingRev()
	if err := e.m.Confirm(rev); err != nil {
		e.t.Fatalf("confirm: %v", err)
	}
	return rev
}

// ================================ scenario 1: no-op defaults ====================================

func TestGWNoOpDefaults(t *testing.T) {
	hits := useFakeUpstream(t)
	e := newGWEnv(t, t.TempDir())
	base := e.probes(hits)
	for _, o := range base {
		t.Logf("baseline %-18s %s", o.name, o.got)
	}
	// sanity of the baseline itself: it must really be the behaviour of a working link.
	for _, o := range base {
		if strings.HasSuffix(o.got, "none") || strings.Contains(o.got, "ok=false") || o.got == "none" {
			t.Fatalf("baseline probe %q does not work on an unconfigured link: %s", o.name, o.got)
		}
	}
	if err := e.m.Recover(); err != nil {
		t.Fatal(err)
	}
	def := gatewaycfg.EffectiveDefault(e.l.GatewayDefaults())
	if errs := e.m.Validate(def); len(errs) > 0 {
		t.Fatalf("the generated default must validate: %+v", errs)
	}
	if err := e.m.ApplyAs("test", def, "defaults", 30*time.Second); err != nil {
		t.Fatalf("apply defaults: %v", err)
	}
	after := e.probes(hits)
	compareOutcomes(t, "defaults pending", base, after)
	if err := e.m.Confirm(e.pendingRev()); err != nil {
		t.Fatal(err)
	}
	after = e.probes(hits)
	compareOutcomes(t, "defaults confirmed", base, after)
	// A second identical apply is a no-op too.
	e.applyConfirm(def)
	compareOutcomes(t, "defaults re-applied", base, e.probes(hits))
}

// ================================ scenario 2: rollback =========================================

func TestGWRollbackTimerRevertAndRestart(t *testing.T) {
	hits := useFakeUpstream(t)
	dir := t.TempDir()
	e := newGWEnv(t, dir)
	if err := e.m.Recover(); err != nil {
		t.Fatal(err)
	}
	base := e.probes(hits)

	blockedApp := func(label string) {
		t.Helper()
		e.drain()
		e.fromApp(udpIPv4(gwApp, gwInternet, 41000, 7777, []byte("blocked-"+label)))
		if p := waitPkt(e.sent, 200*time.Millisecond, match(17, netip.Addr{}, gwInternet)); p != nil {
			t.Fatalf("%s: a lan->wan packet left the bond NIC although everything lan->wan is dropped", label)
		}
	}

	// --- timer expiry
	if err := e.m.ApplyAs("test", e.defaultDoc(blockApp), "block", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	blockedApp("timer")
	e.clk.Advance(31 * time.Second)
	if st := e.m.State(); st.Pending != nil || st.DefaultsInEffect != true || st.LastResult.Action != "auto_revert" || !st.LastResult.OK {
		t.Fatalf("state after auto revert: %+v", st)
	}
	compareOutcomes(t, "after timer revert", base, e.probes(hits))
	// byte for byte: the same application packet as in the baseline
	e.drain()
	e.fromApp(udpIPv4(gwApp, gwInternet, 40000, 53, []byte("probe-udp")))
	again := waitPkt(e.sent, time.Second, match(17, netip.Addr{}, gwInternet))
	if !reflect.DeepEqual(again, base[0].raw) {
		t.Fatalf("masqueraded packet differs after the revert:\n before % x\n after  % x", base[0].raw, again)
	}

	// --- explicit revert
	if err := e.m.ApplyAs("test", e.defaultDoc(blockApp), "block", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	blockedApp("revert")
	if err := e.m.Revert(); err != nil {
		t.Fatal(err)
	}
	compareOutcomes(t, "after explicit revert", base, e.probes(hits))
	if err := e.m.Revert(); !errors.Is(err, gatewaycfg.ErrNoPending) {
		t.Fatalf("second revert: %v", err)
	}

	// --- restart with nothing ever confirmed: the pending file is discarded, the stack stays as it is today
	if err := e.m.ApplyAs("test", e.defaultDoc(blockApp), "block", 300*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); err != nil {
		t.Fatalf("pending.json must exist while unconfirmed: %v", err)
	}
	e2 := newGWEnv(t, dir) // new Link, new Manager, same directory
	if err := e2.m.Recover(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); !os.IsNotExist(err) {
		t.Fatalf("pending.json must be gone after recovery: %v", err)
	}
	st := e2.m.State()
	if st.Pending != nil || !st.DefaultsInEffect || st.Recovery == "" {
		t.Fatalf("state after recovery: %+v", st)
	}
	compareOutcomes(t, "after restart (nothing confirmed)", base, e2.probes(hits))

	// --- restart with a confirmed revision A and a pending revision B on disk
	docA := e2.defaultDoc(func(c *gatewaycfg.Config) {
		c.DNS.LocalDomain = "lan"
		c.DNS.Records = []gatewaycfg.DNSRecord{{ID: "a", Name: "a.lan", Type: "A", Value: "10.77.0.61", TTL: 60}}
	})
	revA := e2.applyConfirm(docA)
	docB := e2.defaultDoc(func(c *gatewaycfg.Config) {
		c.DNS.LocalDomain = "lan"
		c.DNS.Records = []gatewaycfg.DNSRecord{{ID: "b", Name: "b.lan", Type: "A", Value: "10.77.0.62", TTL: 60}}
		blockApp(c)
	})
	if err := e2.m.ApplyAs("test", docB, "B", 300*time.Second); err != nil {
		t.Fatal(err)
	}
	e3 := newGWEnv(t, dir)
	if err := e3.m.Recover(); err != nil { // before any traffic
		t.Fatal(err)
	}
	st = e3.m.State()
	if st.ConfirmedRevision != revA || st.ActiveRevision != revA || st.Pending != nil || st.DefaultsInEffect {
		t.Fatalf("recovery state: %+v", st)
	}
	if rc, ips, ok := e3.dnsAsk("a.lan", 2*time.Second); !ok || rc != 0 || !reflect.DeepEqual(ips, []string{"10.77.0.61"}) {
		t.Fatalf("confirmed record a.lan must answer after recovery: ok=%v rc=%d %v", ok, rc, ips)
	}
	if rc, _, ok := e3.dnsAsk("b.lan", 2*time.Second); !ok || rc != 3 {
		t.Fatalf("unconfirmed record b.lan must be gone: ok=%v rc=%d", ok, rc)
	}
	e3.drain()
	e3.fromApp(udpIPv4(gwApp, gwInternet, 40000, 53, []byte("after-recover")))
	if p := waitPkt(e3.sent, time.Second, match(17, netip.Addr{}, gwInternet)); p == nil {
		t.Fatal("application traffic must flow: the unconfirmed block rule must not survive the restart")
	}
}

// ================================ scenario 3: failure atomicity =================================

// failAfter wraps an applier: it applies for real, then fails when the document carries the poison note.
type failAfter struct {
	gatewaycfg.Applier
	poison string
}

func (f failAfter) Apply(ctx context.Context, c *gatewaycfg.Config) error {
	if err := f.Applier.Apply(ctx, c); err != nil {
		return err
	}
	if c.Note == f.poison {
		return errors.New("injected failure after a successful apply")
	}
	return nil
}

type stackSnap struct {
	dnsTable *dnsTable
	dhcp     string
	filter   stack.Table
	nat      stack.Table
	state    string
}

func snapStack(e *gwEnv) stackSnap {
	st := e.l.stack.IPTables()
	s, en, lease, res := e.l.EffectiveDHCP()
	return stackSnap{dnsTable: e.l.dns.table.Load(), dhcp: fmt.Sprint(s, en, lease, res),
		filter: st.GetTable(stack.FilterID, false), nat: st.GetTable(stack.NATID, false),
		state: fmt.Sprint(e.store.Snapshot().Reservations, e.store.Snapshot().DHCP, e.store.Snapshot().DNS)}
}

func TestGWFailureAtomicity(t *testing.T) {
	hits := useFakeUpstream(t)
	for _, failing := range []string{"dns", "dhcp", "firewall"} {
		t.Run(failing, func(t *testing.T) {
			e := newGWEnv(t, t.TempDir())
			ap := []gatewaycfg.Applier{NewDNSApplier(e.l), NewDHCPApplier(e.l), NewFirewallApplier(e.l)}
			for i := range ap {
				if ap[i].Name() == failing {
					ap[i] = failAfter{ap[i], "boom"}
				}
			}
			e.m = gatewaycfg.NewManager(e.dir, ap...)
			e.m.SetClock(e.clk)
			e.m.SetLogger(func(string, ...any) {})
			e.m.SetDefaults(gatewaycfg.EffectiveDefault(e.l.GatewayDefaults()))
			if err := e.m.Recover(); err != nil {
				t.Fatal(err)
			}
			good := e.defaultDoc(func(c *gatewaycfg.Config) {
				c.DNS.LocalDomain = "lan"
				c.DNS.Records = []gatewaycfg.DNSRecord{{ID: "g", Name: "good.lan", Type: "A", Value: "10.77.0.70", TTL: 60}}
				c.DHCP.Leases = append(c.DHCP.Leases, gatewaycfg.StaticLease{MAC: macString(phoneMAC), IP: "10.77.0.60", Name: "phone"})
				c.Firewall.Rules = []gatewaycfg.Rule{{ID: "r-udp-9", Enabled: true, Src: "lan", Dest: "wan", Proto: "udp", DestPort: "9", Target: "drop"}}
			})
			e.applyConfirm(good)
			want := snapStack(e)
			wantProbes := e.probes(hits)

			bad := e.defaultDoc(func(c *gatewaycfg.Config) {
				c.Note = "ignored-overwritten"
				c.DNS.LocalDomain = "lan"
				c.DNS.Records = []gatewaycfg.DNSRecord{{ID: "x", Name: "bad.lan", Type: "A", Value: "10.77.0.71", TTL: 60}}
				c.DHCP.Leases = []gatewaycfg.StaticLease{{MAC: macString(laptopMAC), IP: "10.77.0.61", Name: "laptop"}}
				c.Firewall.Rules = []gatewaycfg.Rule{{ID: "r-all", Enabled: true, Src: "wan", Dest: "", Proto: "any", Target: "drop"}}
			})
			err := e.m.ApplyAs("test", bad, "boom", 30*time.Second)
			if err == nil {
				t.Fatal("the injected failure must fail the apply")
			}
			if st := e.m.State(); st.Pending != nil || st.RollbackError != "" {
				t.Fatalf("state after failed apply: pending=%v rollbackErr=%q", st.Pending, st.RollbackError)
			}
			got := snapStack(e)
			if !reflect.DeepEqual(want.dnsTable, got.dnsTable) {
				t.Errorf("DNS table changed after the failed apply")
			}
			if want.dhcp != got.dhcp {
				t.Errorf("DHCP changed:\n before %s\n after  %s", want.dhcp, got.dhcp)
			}
			if want.state != got.state {
				t.Errorf("segment state changed:\n before %s\n after  %s", want.state, got.state)
			}
			if !reflect.DeepEqual(want.filter, got.filter) {
				t.Errorf("filter table changed after the failed apply")
			}
			if !reflect.DeepEqual(want.nat, got.nat) {
				t.Errorf("nat table changed after the failed apply")
			}
			compareOutcomes(t, "after failed apply", wantProbes, e.probes(hits))
			if rc, ips, ok := e.dnsAsk("good.lan", 2*time.Second); !ok || rc != 0 || len(ips) != 1 {
				t.Errorf("good.lan after the failed apply: ok=%v rc=%d %v", ok, rc, ips)
			}
			if rc, _, ok := e.dnsAsk("bad.lan", 2*time.Second); !ok || rc != 3 {
				t.Errorf("bad.lan must not exist: ok=%v rc=%d", ok, rc)
			}
			if ip, _ := e.discover(phoneMAC); ip != netip.MustParseAddr("10.77.0.60") {
				t.Errorf("the confirmed reservation must survive, got %v", ip)
			}
			if ip, _ := e.discover(laptopMAC); ip == netip.MustParseAddr("10.77.0.61") {
				t.Errorf("the failed document's reservation leaked: %v", ip)
			}
		})
	}
}

// ================================ scenario 4: lockout safety ====================================

func TestGWLockoutSafetyThroughTheMailbox(t *testing.T) {
	hits := useFakeUpstream(t)
	dir := t.TempDir()
	e := newGWEnv(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.m.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return")
		}
	})
	waitFor(t, "recovery", 3*time.Second, func() bool { _, err := os.Stat(filepath.Join(dir, "cmd")); return err == nil })
	base := e.probes(hits)

	lock := e.defaultDoc(func(c *gatewaycfg.Config) {
		c.Firewall.Zones[0].Input = "drop"
		c.Firewall.Defaults.Input = "drop"
		c.Firewall.Rules = []gatewaycfg.Rule{{ID: "lock", Enabled: true, Src: "lan", Dest: "gateway", Proto: "any", Target: "drop"}}
	})
	raw, _ := json.Marshal(lock)
	ack := sendCmd(t, dir, "00000000000000a1", map[string]any{"action": "apply", "config": json.RawMessage(raw), "confirm_seconds": 30})
	if !ack.OK {
		t.Fatalf("apply ack: %+v", ack)
	}
	// All INPUT from the lan is dropped: DNS and DHCP from the LAN devices are blocked ...
	if _, _, ok := e.dnsAsk("example.com", 700*time.Millisecond); ok {
		t.Fatal("DNS from the LAN must be dropped by the lan INPUT drop")
	}
	if ip, _ := e.discover(ps5MAC); ip.IsValid() {
		t.Fatalf("DHCP from the LAN must be dropped by the lan INPUT drop, got %v", ip)
	}
	// ... but the mailbox (files, not the stack) still confirms.
	rev := e.pendingRev()
	ack = sendCmd(t, dir, "00000000000000a2", map[string]any{"action": "confirm", "revision": rev})
	if !ack.OK || ack.StateRevision != rev {
		t.Fatalf("confirm ack: %+v", ack)
	}
	if st := e.m.State(); st.Pending != nil || st.ConfirmedRevision != rev {
		t.Fatalf("state after confirm: %+v", st)
	}
	// Revert via a new unconfirmed apply that is then revoked by the timer (fake clock).
	ack = sendCmd(t, dir, "00000000000000a3", map[string]any{"action": "apply", "config": json.RawMessage(raw), "note": "again", "confirm_seconds": 30})
	if !ack.OK {
		t.Fatalf("apply ack: %+v", ack)
	}
	// unconfirmed: the timer reverts to the confirmed (still locking) revision; now go back to defaults
	raw0, _ := json.Marshal(e.defaultDoc(nil))
	ack = sendCmd(t, dir, "00000000000000a4", map[string]any{"action": "apply", "config": json.RawMessage(raw0), "confirm_seconds": 30})
	if !ack.OK {
		t.Fatalf("apply ack: %+v", ack)
	}
	e.clk.Advance(31 * time.Second) // unconfirmed -> reverts to the confirmed lock configuration
	if st := e.m.State(); st.Pending != nil || st.ActiveRevision != rev {
		t.Fatalf("unconfirmed apply must revert to revision %d: %+v", rev, st)
	}
	if _, _, ok := e.dnsAsk("example.com", 700*time.Millisecond); ok {
		t.Fatal("after the revert the confirmed lock configuration is in force again")
	}
	// confirm a stale revision and restore defaults through the mailbox
	ack = sendCmd(t, dir, "00000000000000a5", map[string]any{"action": "confirm", "revision": rev})
	if ack.OK || ack.Code != "stale_revision" {
		t.Fatalf("stale confirm ack: %+v", ack)
	}
	ack = sendCmd(t, dir, "00000000000000a6", map[string]any{"action": "apply", "config": json.RawMessage(raw0), "confirm_seconds": 30})
	if !ack.OK {
		t.Fatalf("apply ack: %+v", ack)
	}
	ack = sendCmd(t, dir, "00000000000000a7", map[string]any{"action": "confirm", "revision": e.pendingRev()})
	if !ack.OK {
		t.Fatalf("confirm ack: %+v", ack)
	}
	compareOutcomes(t, "after leaving the lockout", base, e.probes(hits))
}

// ================================ scenario 5: port forward + DNS + DHCP =========================

func TestGWPortForwardDNSDHCPTogetherAndRestore(t *testing.T) {
	useFakeUpstream(t)
	e := newGWEnv(t, t.TempDir())
	if err := e.m.Recover(); err != nil {
		t.Fatal(err)
	}
	rev0 := e.applyConfirm(e.defaultDoc(nil))

	combined := e.defaultDoc(func(c *gatewaycfg.Config) {
		c.Firewall.PortForwards = []gatewaycfg.PortForward{{ID: "pf1", Name: "game", Enabled: true, SrcZone: "wan", Proto: "udp", SrcDPort: "5000", DestIP: gwPS5.String(), DestPort: "6000"}}
		c.DNS.LocalDomain = "lan"
		c.DNS.Records = []gatewaycfg.DNSRecord{{ID: "d1", Name: "game.lan", Type: "A", Value: "10.77.0.77", TTL: 60}}
		c.DHCP.Leases = append(c.DHCP.Leases, gatewaycfg.StaticLease{MAC: macString(phoneMAC), IP: "10.77.0.60", Name: "phone"})
	})
	rev1 := e.applyConfirm(combined)

	// DNAT: exit -> client:5000 reaches the lan device on 6000.
	reachPF := func(sport uint16) bool {
		e.drain()
		e.fromExit(udpIPv4(gwInternet, gwClient, sport, 5000, []byte("pf")))
		f := waitPkt(e.lanOut, time.Second, lanIP(match(17, gwInternet, gwPS5)))
		if f == nil {
			return false
		}
		ip := ethernetIPv4Payload(f)
		return binary.BigEndian.Uint16(ipPayload(ip)[2:4]) == 6000
	}
	if !reachPF(5555) {
		t.Fatal("the port forward must deliver wan:5000 to the lan host on port 6000")
	}
	if rc, ips, ok := e.dnsAsk("game.lan", 2*time.Second); !ok || rc != 0 || !reflect.DeepEqual(ips, []string{"10.77.0.77"}) {
		t.Fatalf("local record: ok=%v rc=%d %v", ok, rc, ips)
	}
	if ip, _ := e.discover(phoneMAC); ip != netip.MustParseAddr("10.77.0.60") {
		t.Fatalf("static lease must be offered, got %v", ip)
	}
	found := false
	for _, r := range e.store.Snapshot().Reservations {
		if strings.EqualFold(r.MAC, macString(phoneMAC)) && r.IP == "10.77.0.60" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the static lease must appear in segment-state: %+v", e.store.Snapshot().Reservations)
	}
	counters := e.m.State() // must not panic
	_ = counters

	// Restore the previous revision: all three are gone.
	if err := e.m.Restore(rev0, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Confirm(e.pendingRev()); err != nil {
		t.Fatal(err)
	}
	_ = rev1
	// a NEW flow (an established one keeps its translation, as with conntrack on Linux)
	if reachPF(5556) {
		t.Error("the port forward must be gone after the restore")
	}
	if rc, _, ok := e.dnsAsk("game.lan", 2*time.Second); !ok || rc == 0 {
		// without a local domain the name is forwarded (upstream fake answers A): it must not be the local record
		t.Logf("game.lan after restore: ok=%v rc=%d (forwarded)", ok, rc)
	}
	if _, ips, _ := e.dnsAsk("game.lan", 2*time.Second); len(ips) == 1 && ips[0] == "10.77.0.77" {
		t.Error("the local DNS record must be gone after the restore")
	}
	if ip, _ := e.discover(phoneMAC); ip == netip.MustParseAddr("10.77.0.60") {
		t.Error("the static lease must be gone after the restore")
	}
	for _, r := range e.store.Snapshot().Reservations {
		if strings.EqualFold(r.MAC, macString(phoneMAC)) {
			t.Errorf("segment-state still lists the removed reservation: %+v", r)
		}
	}
}

// ================================ scenario 6: concurrency ======================================

func TestGWConcurrentTransactionsAndTraffic(t *testing.T) {
	e := newGWEnv(t, t.TempDir())
	if err := e.m.Recover(); err != nil {
		t.Fatal(err)
	}
	type gate struct {
		mu         sync.Mutex
		gen        int
		blocked    bool
		transition bool
	}
	var g gate
	snap := func() (int, bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.gen, g.blocked && !g.transition
	}
	begin := func() {
		g.mu.Lock()
		g.gen++
		g.transition = true
		g.mu.Unlock()
	}
	end := func(blocked bool) {
		g.mu.Lock()
		g.gen++
		g.transition, g.blocked = false, blocked
		g.mu.Unlock()
	}
	block := e.defaultDoc(func(c *gatewaycfg.Config) {
		blockApp(c)
		c.Firewall.Rules[0].Proto = "udp"
		c.Firewall.Rules[0].DestPort = "9999"
	})
	open := e.defaultDoc(nil)
	var mustBlock sync.Map
	var seq atomic.Uint64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				id := fmt.Sprintf("w%d-%d", w, seq.Add(1))
				g0, blocked := snap()
				ok := e.l.ForwardIP(bond.QueuedPacket{Payload: udpIPv4(gwApp, gwInternet, uint16(30000+w), 9999, []byte(id))})
				g1, blocked1 := snap()
				if ok && blocked && blocked1 && g0 == g1 {
					mustBlock.Store(id, struct{}{})
				}
				e.l.ForwardIP(bond.QueuedPacket{Payload: udpIPv4(gwApp, gwInternet, uint16(31000+w), 8888, []byte("ok-"+id))})
				e.fromExit(udpIPv4(gwInternet, gwPS5, 5555, 6000, []byte("lan")))
			}
		}(w)
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for i := 0; i < 40; i++ {
			begin()
			if err := e.m.ApplyAs("t", block, "blk", 30*time.Second); err != nil {
				t.Errorf("apply: %v", err)
				end(false)
				return
			}
			end(true)
			time.Sleep(3 * time.Millisecond)
			switch i % 3 {
			case 0:
				begin()
				err := e.m.Confirm(e.m.State().Pending.Revision)
				end(err == nil) // confirmed block stays in force
				if err != nil {
					t.Errorf("confirm: %v", err)
				}
				begin()
				if err := e.m.ApplyAs("t", open, "open", 30*time.Second); err != nil {
					t.Errorf("apply open: %v", err)
				}
				if err := e.m.Confirm(e.m.State().Pending.Revision); err != nil {
					t.Errorf("confirm open: %v", err)
				}
				end(false)
			case 1:
				begin()
				if err := e.m.Revert(); err != nil {
					t.Errorf("revert: %v", err)
				}
				end(false)
			case 2:
				begin()
				e.clk.Advance(31 * time.Second)
				end(false)
			}
			_ = e.m.State()
		}
	}()
	select {
	case <-finished:
	case <-time.After(60 * time.Second):
		t.Fatal("deadlock: the transaction loop did not finish")
	}
	close(stop)
	wgDone := make(chan struct{})
	go func() { wg.Wait(); close(wgDone) }()
	select {
	case <-wgDone:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock: a traffic goroutine is stuck")
	}
	time.Sleep(300 * time.Millisecond) // let the pumps flush
	n, leaked := 0, 0
	mustBlock.Range(func(k, _ any) bool {
		n++
		if _, ok := e.sentLog.Load(k.(string)); ok {
			leaked++
		}
		return true
	})
	t.Logf("%d packets sent while the drop rule was provably active, %d leaked", n, leaked)
	if n == 0 {
		t.Error("the test never observed an active drop rule")
	}
	if leaked > 0 {
		t.Errorf("%d packets were forwarded although an active drop rule should have blocked them", leaked)
	}
}

// ================================ scenario 7: mailbox + defaults.json ===========================

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// sendCmd acts like the tray: temp name .<id>.tmp, then rename to <id>.json; it returns the ack.
func sendCmd(t *testing.T, dir, id string, body map[string]any) gatewaycfg.Ack {
	t.Helper()
	body["id"] = id
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	cmd := filepath.Join(dir, "cmd")
	tmp := filepath.Join(cmd, "."+id+".tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(cmd, id+".json")); err != nil {
		t.Fatal(err)
	}
	ackPath := filepath.Join(dir, "ack", id+".json")
	var ack gatewaycfg.Ack
	waitFor(t, "ack "+id, 5*time.Second, func() bool {
		data, err := os.ReadFile(ackPath)
		if err != nil {
			return false
		}
		return json.Unmarshal(data, &ack) == nil
	})
	return ack
}

func TestGWMailboxAndDefaultsJSON(t *testing.T) {
	useFakeUpstream(t)
	dir := t.TempDir()
	e := newGWEnv(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.m.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return")
		}
	})
	defPath := filepath.Join(dir, "defaults.json")
	waitFor(t, "defaults.json to appear", 4*time.Second, func() bool { _, err := os.Stat(defPath); return err == nil })
	var def gatewaycfg.Config
	data, _ := os.ReadFile(defPath)
	if err := json.Unmarshal(data, &def); err != nil || def.Firewall == nil || def.DNS == nil || def.DHCP == nil || len(def.DHCP.Leases) != 1 {
		t.Fatalf("defaults.json content: %v %s", err, data)
	}

	good := e.defaultDoc(func(c *gatewaycfg.Config) {
		c.DNS.LocalDomain = "lan"
		c.DNS.Records = []gatewaycfg.DNSRecord{{ID: "m", Name: "mail.lan", Type: "A", Value: "10.77.0.80", TTL: 60}}
	})
	raw, _ := json.Marshal(good)

	// error codes
	badDoc := e.defaultDoc(func(c *gatewaycfg.Config) {
		c.Firewall.Rules = []gatewaycfg.Rule{{ID: "x", Enabled: true, Src: "nozone", Dest: "wan", Proto: "any", Target: "drop"}}
	})
	rawBad, _ := json.Marshal(badDoc)
	if ack := sendCmd(t, dir, "00000000000000b1", map[string]any{"action": "apply", "config": json.RawMessage(rawBad), "confirm_seconds": 30}); ack.OK || ack.Code != "validation" || len(ack.Errors) == 0 {
		t.Fatalf("validation ack: %+v", ack)
	}
	if ack := sendCmd(t, dir, "00000000000000b2", map[string]any{"action": "revert"}); ack.OK || ack.Code != "no_pending" {
		t.Fatalf("no_pending ack: %+v", ack)
	}
	if ack := sendCmd(t, dir, "00000000000000b3", map[string]any{"action": "confirm", "revision": 12345}); ack.OK || ack.Code != "stale_revision" {
		t.Fatalf("stale_revision ack: %+v", ack)
	}
	if _, err := os.Stat(defPath); err != nil {
		t.Fatal("defaults.json must still exist: nothing is confirmed yet")
	}

	// apply (unconfirmed): defaults.json stays, then confirm: it disappears.
	ack := sendCmd(t, dir, "00000000000000b4", map[string]any{"action": "apply", "config": json.RawMessage(raw), "confirm_seconds": 30, "actor": "tray", "note": "mail"})
	if !ack.OK {
		t.Fatalf("apply ack: %+v", ack)
	}
	if rc, ips, ok := e.dnsAsk("mail.lan", 2*time.Second); !ok || rc != 0 || !reflect.DeepEqual(ips, []string{"10.77.0.80"}) {
		t.Fatalf("applied record: ok=%v rc=%d %v", ok, rc, ips)
	}
	if _, err := os.Stat(defPath); err != nil {
		t.Fatal("defaults.json must stay while the first configuration is only pending")
	}
	rev := e.pendingRev()
	if ack = sendCmd(t, dir, "00000000000000b5", map[string]any{"action": "confirm", "revision": rev}); !ack.OK || ack.StateRevision != rev {
		t.Fatalf("confirm ack: %+v", ack)
	}
	waitFor(t, "defaults.json to disappear after the first confirm", 4*time.Second, func() bool { _, err := os.Stat(defPath); return os.IsNotExist(err) })
	var st gatewaycfg.State
	waitFor(t, "state.json", 3*time.Second, func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "state.json"))
		return err == nil && json.Unmarshal(b, &st) == nil && st.ConfirmedRevision == rev && st.LastResult.ID == "00000000000000b5"
	})
	// stays gone (the two writers of state/defaults must not resurrect it)
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(defPath); !os.IsNotExist(err) {
		t.Fatal("defaults.json came back after the first confirm")
	}
	// A stray temp file of a writer in progress is left alone, a stale one is not an issue for the command loop.
	if ack = sendCmd(t, dir, "00000000000000b6", map[string]any{"action": "bogus"}); ack.OK || ack.Code != "bad_request" {
		t.Fatalf("bad_request ack: %+v", ack)
	}
}
