package gvisorlink

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"gamebond.local/nativeedge/gatewaycfg"
	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/segstate"
	"github.com/Dankular/GameBond.Core/bond"
)

func lease(mac [6]byte, ip, name string) gatewaycfg.StaticLease {
	return gatewaycfg.StaticLease{MAC: macString(mac), IP: ip, Name: name}
}

func dhcpDoc(start, end string, leaseSeconds int, leases ...gatewaycfg.StaticLease) *gatewaycfg.Config {
	if leases == nil {
		leases = []gatewaycfg.StaticLease{}
	}
	return &gatewaycfg.Config{DHCP: &gatewaycfg.DHCP{RangeStart: start, RangeEnd: end, LeaseSeconds: leaseSeconds, Leases: leases}}
}

func mustApply(t *testing.T, ap gatewaycfg.Applier, c *gatewaycfg.Config) {
	t.Helper()
	if errs := ap.Validate(c); len(errs) != 0 {
		t.Fatalf("validate: %+v", errs)
	}
	if err := ap.Apply(context.Background(), c); err != nil {
		t.Fatalf("apply: %v", err)
	}
}

// offer runs a DISCOVER and returns the offered address (invalid when answered with a NAK or nothing).
func offer(t *testing.T, l *testLink, mac [6]byte) netip.Addr {
	t.Helper()
	reply, _ := l.exchange(t, dhcpRequest(mac, 1, netip.Addr{}, netip.Addr{}))
	if reply == nil {
		return netip.Addr{}
	}
	ip, opts := dhcpOptions(reply)
	if opts[53][0] != 2 {
		return netip.Addr{}
	}
	return ip
}

// request runs a REQUEST (renewal or selection) and returns the DHCP message type of the answer (0: none).
func request(t *testing.T, l *testLink, mac [6]byte, ip netip.Addr) byte {
	t.Helper()
	reply, _ := l.exchange(t, dhcpRequest(mac, 3, ip, server))
	if reply == nil {
		return 0
	}
	_, opts := dhcpOptions(reply)
	return opts[53][0]
}

func take(t *testing.T, l *testLink, mac [6]byte) netip.Addr {
	t.Helper()
	ip := offer(t, l, mac)
	if !ip.IsValid() || request(t, l, mac, ip) != 5 {
		t.Fatalf("could not take a lease for %x (offered %v)", mac, ip)
	}
	return ip
}

func TestDHCPApplierKeepsLeasesAndHonoursNewReservations(t *testing.T) {
	cfg := baseConfig()
	sink := &logSink{}
	cfg.Logf = sink.logf
	l := newLinkWith(t, cfg)
	ap := NewDHCPApplier(l.Link)
	if ap.Name() != "dhcp" {
		t.Fatal(ap.Name())
	}
	laptop := take(t, l, laptopMAC)

	mustApply(t, ap, dhcpDoc("", "", 0, lease(ps5MAC, "10.77.0.50", "ps5"), lease(phoneMAC, "10.77.0.60", "phone")))
	if got := request(t, l, laptopMAC, laptop); got != 5 {
		t.Fatalf("an existing valid lease must renew after a reconfigure, got message type %d", got)
	}
	if ip := offer(t, l, phoneMAC); ip != netip.MustParseAddr("10.77.0.60") {
		t.Fatalf("the new reservation must be honoured on the next DISCOVER, got %v", ip)
	}
	if ip := offer(t, l, ps5MAC); ip != netip.MustParseAddr("10.77.0.50") {
		t.Fatalf("the old reservation must stay, got %v", ip)
	}
	// And is never given to another device, whatever the range.
	mustApply(t, ap, dhcpDoc("10.77.0.60", "10.77.0.62", 0, lease(ps5MAC, "10.77.0.50", "ps5"), lease(phoneMAC, "10.77.0.60", "phone")))
	other := [6]byte{0x02, 0x01, 0x01, 0x01, 0x01, 0x01}
	if ip := offer(t, l, other); ip == netip.MustParseAddr("10.77.0.60") || !ip.IsValid() {
		t.Fatalf("a reserved address was offered to another device: %v", ip)
	}

	start, end, leaseSec, res := l.EffectiveDHCP()
	if start != "10.77.0.60" || end != "10.77.0.62" || leaseSec != 86400 || len(res) != 2 || res[0].MAC != "02:11:22:33:44:55" && res[1].MAC != "02:11:22:33:44:55" {
		t.Fatalf("effective %s-%s %d %+v", start, end, leaseSec, res)
	}
	st := ap.Status()
	if st["ok"] != true || st["leases"] != 2 || st["range_start"] != "10.77.0.60" || st["server_active"] != true || st["applies"] != 2 || st["override"] != true {
		t.Fatalf("status %+v", st)
	}
	// The lease time takes effect on the next grant.
	mustApply(t, ap, dhcpDoc("", "", 600, lease(ps5MAC, "10.77.0.50", "ps5")))
	reply, _ := l.exchange(t, dhcpRequest(ps5MAC, 1, netip.Addr{}, netip.Addr{}))
	if _, opts := dhcpOptions(reply); len(opts[51]) != 4 || opts[51][2] != 0x02 || opts[51][3] != 0x58 {
		t.Fatalf("lease time not applied: % x", opts[51])
	}
}

func TestDHCPApplierReleasesAConflictingDynamicLease(t *testing.T) {
	cfg := baseConfig()
	sink := &logSink{}
	cfg.Logf = sink.logf
	cfg.State = segstate.Open("", "home-lan", nil)
	l := newLinkWith(t, cfg)
	ap := NewDHCPApplier(l.Link)
	laptop := take(t, l, laptopMAC)
	other := take(t, l, [6]byte{0x02, 0x05, 0x05, 0x05, 0x05, 0x05})

	mustApply(t, ap, dhcpDoc("", "", 0, lease(ps5MAC, "10.77.0.50", "ps5"), lease(phoneMAC, laptop.String(), "phone")))
	if !strings.Contains(sink.joined(), "released lease") {
		t.Fatalf("the release must be logged: %q", sink.joined())
	}
	if _, held := l.dhcpCfg.leases.GetByMAC("bond-lan", laptopMAC); held {
		t.Fatal("the conflicting lease must be gone from the table")
	}
	if got := request(t, l, laptopMAC, laptop); got != 6 {
		t.Fatalf("the old holder must be NAKed (type 6), got %d", got)
	}
	if ip := offer(t, l, phoneMAC); ip != laptop {
		t.Fatalf("the reserved device must get its address, got %v", ip)
	}
	if got := request(t, l, phoneMAC, laptop); got != 5 {
		t.Fatalf("the reserved device must be able to take it, got %d", got)
	}
	if ip := offer(t, l, laptopMAC); !ip.IsValid() || ip == laptop {
		t.Fatalf("the displaced device must be offered another address, got %v", ip)
	}
	// A device that is not in conflict keeps its lease.
	if got := request(t, l, [6]byte{0x02, 0x05, 0x05, 0x05, 0x05, 0x05}, other); got != 5 {
		t.Fatalf("an unrelated lease must survive, got %d", got)
	}
}

func TestDHCPApplierRangeShrinkNAKsRenewalOutsideOnly(t *testing.T) {
	l := newLinkWith(t, baseConfig())
	ap := NewDHCPApplier(l.Link)
	first := take(t, l, laptopMAC)
	second := take(t, l, phoneMAC)
	if first == second {
		t.Fatal("two devices got the same address")
	}
	// Keep only the second device's address in range.
	mustApply(t, ap, dhcpDoc(second.String(), "10.77.0.240", 0, lease(ps5MAC, "10.77.0.50", "ps5")))
	if got := request(t, l, phoneMAC, second); got != 5 {
		t.Fatalf("a lease inside the new range must renew, got %d", got)
	}
	if got := request(t, l, laptopMAC, first); got != 6 {
		t.Fatalf("a renewal outside the new range must be NAKed, got %d", got)
	}
	if ip := offer(t, l, laptopMAC); !ip.IsValid() || ip.Less(second) {
		t.Fatalf("a re-discovering device must land in the new range, got %v", ip)
	}
}

func TestDHCPApplierOverridesStaticAndProvisionedReservations(t *testing.T) {
	cfg := baseConfig() // static: ps5 -> 10.77.0.50
	l := newLinkWith(t, cfg)
	ap := NewDHCPApplier(l.Link)
	psAddr := func() netip.Addr { return offer(t, l, ps5MAC) }
	if psAddr() != netip.MustParseAddr("10.77.0.50") {
		t.Fatal("static reservation not served")
	}
	mustApply(t, ap, dhcpDoc("", "", 0, lease(ps5MAC, "10.77.0.55", "ps5")))
	if psAddr() != netip.MustParseAddr("10.77.0.55") {
		t.Fatal("gateway-config must override the static reservation")
	}
	if got := request(t, l, ps5MAC, netip.MustParseAddr("10.77.0.50")); got != 6 {
		t.Fatalf("the replaced static address must be refused, got %d", got)
	}

	// The exit re-provisions with its own hosts: gateway-config still wins.
	p := &bond.GatewayProvisioning{Revision: 2, TopologyID: "t", SegmentID: "s", ExitID: "e", Mode: bond.GatewayPrimary, DHCPAuthorityID: "e",
		Link:        bond.GatewayLinkProvisioning{ClientAddress: "10.77.0.2/24", ExitAddress: "10.77.0.1", MTU: 1400},
		ClientHosts: []bond.GatewayClientHost{{MAC: macString(ps5MAC), IP: "10.77.0.51", Name: "ps5"}}}
	if err := l.Configure(p); err != nil {
		t.Fatal(err)
	}
	if psAddr() != netip.MustParseAddr("10.77.0.55") {
		t.Fatal("a re-provisioning must not undo the gateway-config reservation")
	}
	// An override that does not fit a later provisioning is ignored (logged), never fatal.
	p.Revision, p.Link.ClientAddress, p.Link.ExitAddress = 3, "10.88.0.2/24", "10.88.0.1"
	p.ClientHosts = []bond.GatewayClientHost{{MAC: macString(ps5MAC), IP: "10.88.0.51", Name: "ps5"}}
	if err := l.Configure(p); err != nil {
		t.Fatalf("a stale override must not fail provisioning: %v", err)
	}
	if !l.Active() {
		t.Fatal("link must stay active")
	}
	p.Revision, p.Link.ClientAddress, p.Link.ExitAddress = 4, "10.77.0.2/24", "10.77.0.1"
	p.ClientHosts[0].IP = "10.77.0.51"
	if err := l.Configure(p); err != nil {
		t.Fatal(err)
	}
	// Removing the section restores today's behaviour: the provisioned address.
	mustApply(t, ap, &gatewaycfg.Config{})
	if psAddr() != netip.MustParseAddr("10.77.0.51") {
		t.Fatalf("without a dhcp section the provisioned reservation must apply, got %v", psAddr())
	}
	if _, _, _, res := l.EffectiveDHCP(); len(res) != 1 || res[0].IP != "10.77.0.51" {
		t.Fatalf("effective reservations %+v", res)
	}
}

func TestDHCPApplierDeclaresReservationsToSegmentState(t *testing.T) {
	cfg := baseConfig()
	st := segstate.Open("", "home-lan", nil)
	cfg.State = st
	l := newLinkWith(t, cfg)
	ap := NewDHCPApplier(l.Link)
	st.Flush()
	rev := st.Snapshot().Revision

	doc := dhcpDoc("10.77.0.120", "10.77.0.200", 7200, lease(ps5MAC, "10.77.0.50", "ps5"), lease(phoneMAC, "10.77.0.60", "phone"))
	mustApply(t, ap, doc)
	if !st.Flush() {
		t.Fatal("a reservation change must dirty segment-state")
	}
	snap := st.Snapshot()
	if snap.Revision <= rev || len(snap.Reservations) != 2 || snap.DHCP.RangeStart != "10.77.0.120" || snap.DHCP.RangeEnd != "10.77.0.200" || snap.DHCP.LeaseSeconds != 7200 {
		t.Fatalf("segment state %+v rev %d -> %d", snap.DHCP, rev, snap.Revision)
	}
	found := false
	for _, r := range snap.Reservations {
		found = found || (r.MAC == macString(phoneMAC) && r.IP == "10.77.0.60" && r.Name == "phone")
	}
	if !found {
		t.Fatalf("new reservation missing from segment state: %+v", snap.Reservations)
	}
	// Re-applying the same document is a no-op for the revision.
	rev = snap.Revision
	mustApply(t, ap, doc)
	if st.Flush() || st.Snapshot().Revision != rev {
		t.Fatal("an idempotent re-apply must not bump the segment-state revision")
	}
	// A DNS change reaches the declared upstreams too.
	dns := NewDNSApplier(l.Link)
	mustApply(t, dns, &gatewaycfg.Config{DNS: &gatewaycfg.DNS{Upstreams: []string{"9.9.9.9"}}})
	if !st.Flush() || len(st.Snapshot().DNS.Upstreams) != 1 || st.Snapshot().DNS.Upstreams[0] != "9.9.9.9" {
		t.Fatalf("dns upstreams not declared: %+v", st.Snapshot().DNS)
	}
}

func TestDHCPApplierFailureLeavesTheOldConfigInPlace(t *testing.T) {
	l := newLinkWith(t, baseConfig())
	ap := NewDHCPApplier(l.Link)
	mustApply(t, ap, dhcpDoc("10.77.0.120", "10.77.0.130", 0, lease(ps5MAC, "10.77.0.50", "ps5"), lease(phoneMAC, "10.77.0.60", "phone")))
	startBefore, endBefore, _, resBefore := l.EffectiveDHCP()

	for name, doc := range map[string]*gatewaycfg.Config{
		"outside subnet": dhcpDoc("", "", 0, lease(laptopMAC, "10.99.0.5", "x")),
		"gateway":        dhcpDoc("", "", 0, lease(laptopMAC, "10.77.0.1", "x")),
		"client":         dhcpDoc("", "", 0, lease(laptopMAC, "10.77.0.2", "x")),
		"broadcast":      dhcpDoc("", "", 0, lease(laptopMAC, "10.77.0.255", "x")),
		"dup mac":        dhcpDoc("", "", 0, lease(laptopMAC, "10.77.0.70", "x"), lease(laptopMAC, "10.77.0.71", "y")),
		"dup ip":         dhcpDoc("", "", 0, lease(laptopMAC, "10.77.0.70", "x"), lease(phoneMAC, "10.77.0.70", "y")),
		"bad mac":        dhcpDoc("", "", 0, gatewaycfg.StaticLease{MAC: "zz", IP: "10.77.0.70"}),
		"multicast mac":  dhcpDoc("", "", 0, gatewaycfg.StaticLease{MAC: "01:00:5e:00:00:01", IP: "10.77.0.70"}),
		"range outside":  dhcpDoc("10.99.0.10", "10.99.0.20", 0),
		"range gateway":  dhcpDoc("10.77.0.1", "10.77.0.20", 0),
		"range reversed": dhcpDoc("10.77.0.20", "10.77.0.10", 0),
		"half range":     dhcpDoc("10.77.0.20", "", 0),
		"range v6":       dhcpDoc("::1", "::2", 0),
		"lease time":     dhcpDoc("", "", -5),
		"lease too long": dhcpDoc("", "", 99999999),
	} {
		if errs := ap.Validate(doc); len(errs) == 0 {
			t.Errorf("%s: validated", name)
		}
		if err := ap.Apply(context.Background(), doc); err == nil {
			t.Errorf("%s: applied", name)
		}
	}
	if s, e, _, res := l.EffectiveDHCP(); s != startBefore || e != endBefore || len(res) != len(resBefore) {
		t.Fatalf("a failed apply changed the configuration: %s-%s %+v", s, e, res)
	}
	if ip := offer(t, l, phoneMAC); ip != netip.MustParseAddr("10.77.0.60") {
		t.Fatalf("the previous reservation must still be served, got %v", ip)
	}
	if st := ap.Status(); st["ok"] != false || st["last_error"] == "" {
		t.Fatalf("status must report the failure: %+v", st)
	}
	// The server itself rejects what the applier would let through: nothing changes.
	srv := l.dhcp
	before := srv.Config()
	if _, err := srv.Reconfigure(lan.DHCPReconfig{Start: netip.MustParseAddr("10.77.0.10"), End: netip.MustParseAddr("10.77.0.20"),
		Reservations: []lan.Reservation{{MAC: phoneMAC, IP: netip.MustParseAddr("10.55.0.1")}}}); err == nil {
		t.Fatal("Reconfigure accepted a reservation outside the subnet")
	}
	if after := srv.Config(); after.DHCP.Start != before.DHCP.Start || len(after.DHCP.Reservations) != len(before.DHCP.Reservations) {
		t.Fatal("a rejected Reconfigure changed the server")
	}
	// Recovery.
	mustApply(t, ap, dhcpDoc("", "", 0, lease(ps5MAC, "10.77.0.50", "ps5")))
	if ap.Status()["ok"] != true {
		t.Fatalf("status after recovery %+v", ap.Status())
	}
}

func TestDHCPApplierTurnsTheLocalServiceOnAndOff(t *testing.T) {
	l := newLinkWith(t, &DHCPConfig{}) // nothing reserved: the exit's DHCP answers
	ap := NewDHCPApplier(l.Link)
	if _, consumed := l.HandleLANFrame(dhcpRequest(phoneMAC, 1, netip.Addr{}, netip.Addr{})); consumed {
		t.Fatal("without reservations the exit's DHCP must answer")
	}
	mustApply(t, ap, dhcpDoc("", "", 0, lease(phoneMAC, "10.77.0.60", "phone")))
	if ip := offer(t, l, phoneMAC); ip != netip.MustParseAddr("10.77.0.60") {
		t.Fatalf("the first reservation must start the local service, got %v", ip)
	}
	mustApply(t, ap, dhcpDoc("", "", 0)) // an explicit empty list removes every reservation
	if _, consumed := l.HandleLANFrame(dhcpRequest(phoneMAC, 1, netip.Addr{}, netip.Addr{})); consumed {
		t.Fatal("with no reservation left the exit's DHCP must answer again")
	}
	mustApply(t, ap, &gatewaycfg.Config{})
	if st := ap.Status(); st["server_active"] != false || st["override"] != false {
		t.Fatalf("status %+v", st)
	}
}

func TestDHCPApplierBeforeProvisioningAndWithoutDHCPService(t *testing.T) {
	// Not provisioned yet: the override waits for the segment.
	out := make(chan []byte, 4)
	l, err := New(Options{ClientIP: netip.MustParseAddr("10.200.0.2"), Send: func(bond.QueuedPacket) bool { return true }, DeliverIP: func([]byte) {},
		LANWrite: func(f []byte) { out <- f }, DHCP: baseConfig()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	ap := NewDHCPApplier(l)
	mustApply(t, ap, dhcpDoc("", "", 0, lease(ps5MAC, "10.77.0.77", "ps5")))
	tl := &testLink{l, out}
	provision(t, l)
	if ip := offer(t, tl, ps5MAC); ip != netip.MustParseAddr("10.77.0.77") {
		t.Fatalf("a pre-provisioning override must apply at provisioning, got %v", ip)
	}

	// A link without any DHCP service cannot honour DHCP or DNS records.
	bare, err := New(Options{ClientIP: netip.MustParseAddr("10.200.0.3"), Send: func(bond.QueuedPacket) bool { return true }, DeliverIP: func([]byte) {}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bare.Close)
	if errs := NewDHCPApplier(bare).Validate(dhcpDoc("", "", 0, lease(ps5MAC, "10.77.0.77", "ps5"))); len(errs) == 0 {
		t.Fatal("DHCP without a local service must not validate")
	}
	if errs := NewDNSApplier(bare).Validate(&gatewaycfg.Config{DNS: &gatewaycfg.DNS{LocalDomain: "lan"}}); len(errs) == 0 {
		t.Fatal("local DNS without a local service must not validate")
	}
	// Today's defaults pass untouched, so the first unmodified apply is a no-op.
	if err := NewDHCPApplier(bare).Apply(context.Background(), &gatewaycfg.Config{}); err != nil {
		t.Fatal(err)
	}
	if err := NewDNSApplier(bare).Apply(context.Background(), &gatewaycfg.Config{DNS: &gatewaycfg.DNS{Upstreams: []string{"1.1.1.1"}}}); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayDefaultsDescribeTodaysBehaviour(t *testing.T) {
	cfg := baseConfig()
	cfg.DNS = []netip.Addr{netip.MustParseAddr("192.0.2.1")}
	l := newLinkWith(t, cfg)
	src := l.GatewayDefaults()
	if src == nil {
		t.Fatal("no defaults source")
	}
	start, end, lease, leases := src.DHCPDefaults()
	if start != "10.77.0.100" || end != "10.77.0.249" || lease != 86400 || len(leases) != 1 || leases[0].IP != "10.77.0.50" || leases[0].MAC != "02:11:22:33:44:55" || leases[0].Name != "ps5" {
		t.Fatalf("dhcp defaults %s-%s %d %+v", start, end, lease, leases)
	}
	if up := src.DNSUpstreams(); len(up) != 1 || up[0] != "192.0.2.1" || src.LocalDomain() != "" {
		t.Fatalf("dns defaults %v %q", up, src.LocalDomain())
	}
	// The first unmodified apply of the generated document changes nothing.
	doc := gatewaycfg.EffectiveDefault(src)
	before := l.dns.table.Load()
	mustApply(t, NewDNSApplier(l.Link), doc)
	mustApply(t, NewDHCPApplier(l.Link), doc)
	if s, e, ls, res := l.EffectiveDHCP(); s != start || e != end || ls != lease || len(res) != 1 {
		t.Fatalf("an unmodified apply changed DHCP: %s-%s %d %+v", s, e, ls, res)
	}
	if up, _ := l.EffectiveDNS(); len(up) != 1 || up[0] != "192.0.2.1" {
		t.Fatalf("an unmodified apply changed DNS: %v", up)
	}
	_ = before
	var nilLink *Link
	if nilLink.GatewayDefaults() != nil {
		t.Fatal("a nil link must give a nil source")
	}
}
