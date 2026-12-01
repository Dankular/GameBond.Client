package gvisorlink

import (
	"net/netip"
	"strings"
	"sync"
	"testing"

	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/segstate"
	"github.com/Dankular/GameBond.Core/bond"
)

var (
	laptopMAC = [6]byte{0x9e, 0xb8, 0x14, 0xe2, 0x7d, 0x98}
	phoneMAC  = [6]byte{0x02, 0xaa, 0xbb, 0xcc, 0xdd, 0xee}
	server    = netip.MustParseAddr("10.77.0.2")
)

type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, format)
}

func (l *logSink) joined() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func newLinkWith(t *testing.T, cfg *DHCPConfig) *testLink {
	t.Helper()
	out := make(chan []byte, 16)
	l, err := New(Options{ClientIP: netip.MustParseAddr("10.200.0.2"), Send: func(bond.QueuedPacket) bool { return true }, DeliverIP: func([]byte) {},
		LANWrite: func(f []byte) { out <- f }, DHCP: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	provision(t, l)
	return &testLink{l, out}
}

func baseConfig() *DHCPConfig {
	return &DHCPConfig{Reservations: []lan.Reservation{{MAC: ps5MAC, IP: netip.MustParseAddr("10.77.0.50"), Name: "ps5"}}}
}

func TestUnknownMACGetsDynamicOfferAndAck(t *testing.T) {
	st := segstate.Open("", "home-lan", nil)
	cfg := baseConfig()
	cfg.State = st
	l := newLinkWith(t, cfg)

	reply, consumed := l.exchange(t, dhcpRequest(laptopMAC, 1, netip.Addr{}, netip.Addr{}))
	if !consumed || reply == nil {
		t.Fatal("an unknown MAC must get an OFFER, not silence")
	}
	ip, opts := dhcpOptions(reply)
	lo, hi := netip.MustParseAddr("10.77.0.100"), netip.MustParseAddr("10.77.0.249")
	if opts[53][0] != 2 || ip.Less(lo) || hi.Less(ip) {
		t.Fatalf("offer %v %v is not from the default range 100-249", ip, opts)
	}
	if got := opts[51]; len(got) != 4 || got[0] != 0 || got[1] != 1 || got[2] != 0x51 || got[3] != 0x80 {
		t.Fatalf("default lease must be 86400 s: % x", got)
	}
	reply, _ = l.exchange(t, dhcpRequest(laptopMAC, 3, ip, server))
	if reply == nil {
		t.Fatal("no ACK")
	}
	if got, o := dhcpOptions(reply); got != ip || o[53][0] != 5 {
		t.Fatalf("bad ACK %v %v", got, o)
	}
	// A second unknown device gets a different address.
	reply, _ = l.exchange(t, dhcpRequest(phoneMAC, 1, netip.Addr{}, netip.Addr{}))
	if reply == nil {
		t.Fatal("no offer for the second device")
	}
	if ip2, _ := dhcpOptions(reply); ip2 == ip {
		t.Fatalf("second device must get its own address, got %v twice", ip)
	}
	// The same device keeps its address on a new DISCOVER.
	reply, _ = l.exchange(t, dhcpRequest(laptopMAC, 1, netip.Addr{}, netip.Addr{}))
	if again, _ := dhcpOptions(reply); again != ip {
		t.Fatalf("lease not sticky: %v then %v", ip, again)
	}

	snap := l.Counters().Snapshot()
	d := snap["dhcp"].(map[string]uint64)
	if d["discover"] != 3 || d["offer"] != 3 || d["request"] != 1 || d["ack"] != 1 || d["nak"] != 0 {
		t.Fatalf("dhcp counters %v", d)
	}
	if snap["local_unanswered"].(uint64) != 0 {
		t.Fatalf("nothing should be unanswered: %v", snap)
	}
	if !st.Flush() {
		t.Fatal("the lease and config must have dirtied the segment state")
	}
	doc := st.Snapshot()
	if doc.DHCP.RangeStart != "10.77.0.100" || doc.DHCP.RangeEnd != "10.77.0.249" || doc.DHCP.LeaseSeconds != 86400 || doc.DHCP.Gateway != "10.77.0.1" || doc.DHCP.MTU != 1400 {
		t.Fatalf("state dhcp %+v", doc.DHCP)
	}
	found := false
	for _, dev := range doc.Devices {
		if dev.MAC == "9e:b8:14:e2:7d:98" {
			found = dev.Kind == segstate.KindDynamic && dev.IP == ip.String() && dev.LeaseExpires != ""
		}
	}
	if !found {
		t.Fatalf("laptop missing from the device table: %+v", doc.Devices)
	}
}

func TestReservedStillWinsAndIsNeverGivenAway(t *testing.T) {
	cfg := baseConfig()
	// A range that contains the reserved address: unknown devices must skip it.
	cfg.RangeStart, cfg.RangeEnd = netip.MustParseAddr("10.77.0.50"), netip.MustParseAddr("10.77.0.52")
	l := newLinkWith(t, cfg)
	var got []netip.Addr
	for _, mac := range [][6]byte{laptopMAC, phoneMAC} {
		reply, _ := l.exchange(t, dhcpRequest(mac, 1, netip.Addr{}, netip.Addr{}))
		if reply == nil {
			t.Fatal("no offer")
		}
		ip, _ := dhcpOptions(reply)
		got = append(got, ip)
	}
	if got[0] == netip.MustParseAddr("10.77.0.50") || got[1] == netip.MustParseAddr("10.77.0.50") {
		t.Fatalf("a reserved address was handed to an unknown device: %v", got)
	}
	reply, _ := l.exchange(t, dhcpRequest(ps5MAC, 1, netip.Addr{}, netip.Addr{}))
	if reply == nil {
		t.Fatal("no offer for the reserved device")
	}
	if ip, _ := dhcpOptions(reply); ip != netip.MustParseAddr("10.77.0.50") {
		t.Fatalf("reserved device must keep its address: %v", ip)
	}
}

func TestExhaustedPoolAnswersNAKAndLogsAndCounts(t *testing.T) {
	cfg := baseConfig()
	cfg.RangeStart, cfg.RangeEnd = netip.MustParseAddr("10.77.0.100"), netip.MustParseAddr("10.77.0.100")
	sink := &logSink{}
	cfg.Logf = sink.logf
	l := newLinkWith(t, cfg)

	reply, _ := l.exchange(t, dhcpRequest(laptopMAC, 1, netip.Addr{}, netip.Addr{}))
	if reply == nil {
		t.Fatal("no offer")
	}
	ip, _ := dhcpOptions(reply)
	if ip != netip.MustParseAddr("10.77.0.100") {
		t.Fatalf("first device should take the only address, got %v", ip)
	}
	reply, _ = l.exchange(t, dhcpRequest(laptopMAC, 3, ip, server))
	if reply == nil {
		t.Fatal("no ACK")
	}
	reply, consumed := l.exchange(t, dhcpRequest(phoneMAC, 1, netip.Addr{}, netip.Addr{}))
	if !consumed || reply == nil {
		t.Fatal("an exhausted pool must answer, not stay silent")
	}
	if _, opts := dhcpOptions(reply); opts[53][0] != 6 {
		t.Fatalf("expected DHCPNAK, got type %d", opts[53][0])
	}
	d := l.Counters().Snapshot()["dhcp"].(map[string]uint64)
	if d["nak"] != 1 {
		t.Fatalf("nak counter %v", d)
	}
	if !strings.Contains(sink.joined(), "no address available") {
		t.Fatalf("exhaustion must be logged, log=%q", sink.joined())
	}
}

func TestUnansweredFramesAreCountedWithAReason(t *testing.T) {
	l := newLinkWith(t, baseConfig())
	// Spoofed chaddr.
	frame := dhcpRequest(ps5MAC, 1, netip.Addr{}, netip.Addr{})
	copy(frame[6:12], []byte{0x02, 0x99, 0x99, 0x99, 0x99, 0x99})
	if reply, consumed := l.exchange(t, frame); !consumed || reply != nil {
		t.Fatal("spoof must be consumed without a reply")
	}
	// A REQUEST that selected another DHCP server is consumed and unanswered.
	if reply, _ := l.exchange(t, dhcpRequest(laptopMAC, 3, netip.MustParseAddr("10.77.0.101"), netip.MustParseAddr("10.77.0.1"))); reply != nil {
		t.Fatal("a request for another server must not be answered")
	}
	snap := l.Counters().Snapshot()
	reasons := snap["local_unanswered_reasons"].(map[string]uint64)
	if reasons["dhcp_chaddr_spoof"] != 1 || reasons["dhcp_other_server_selected"] != 1 || snap["local_unanswered"].(uint64) != 2 {
		t.Fatalf("reasons %v total %v", reasons, snap["local_unanswered"])
	}
	recent := snap["local_unanswered_recent"].([]lan.UnansweredFrame)
	if len(recent) != 2 || recent[0].MAC != "02:99:99:99:99:99" {
		t.Fatalf("recent %+v", recent)
	}
}

func TestDynamicRangeDefaultsAndValidation(t *testing.T) {
	subnet := netip.MustParsePrefix("10.78.0.0/24")
	exit, client := netip.MustParseAddr("10.78.0.1"), netip.MustParseAddr("10.78.0.2")
	s, e, err := dynamicRange(&DHCPConfig{}, subnet, exit, client)
	if err != nil || s.String() != "10.78.0.100" || e.String() != "10.78.0.249" {
		t.Fatalf("default range %v-%v %v", s, e, err)
	}
	// A /28 cannot hold 100-249: no pool, which means NAK rather than a bogus range.
	s, e, _ = dynamicRange(&DHCPConfig{}, netip.MustParsePrefix("10.78.0.0/28"), exit, client)
	if !e.Less(s) {
		t.Fatalf("a subnet too small for the default range must have an empty pool, got %v-%v", s, e)
	}
	bad := []DHCPConfig{
		{RangeStart: netip.MustParseAddr("10.79.0.5"), RangeEnd: netip.MustParseAddr("10.79.0.9")},
		{RangeStart: netip.MustParseAddr("10.78.0.1"), RangeEnd: netip.MustParseAddr("10.78.0.9")},
	}
	for _, c := range bad {
		c := c
		if _, _, err := dynamicRange(&c, subnet, exit, client); err == nil {
			t.Errorf("accepted bad range %v-%v", c.RangeStart, c.RangeEnd)
		}
	}
	if (DHCPConfig{RangeStart: netip.MustParseAddr("10.78.0.9")}).Validate() == nil {
		t.Error("half a range must be rejected")
	}
	var got []string
	for _, p := range rangePrefixes(netip.MustParseAddr("10.78.0.100"), netip.MustParseAddr("10.78.0.249")) {
		got = append(got, p.String())
	}
	want := "10.78.0.100/30 10.78.0.104/29 10.78.0.112/28 10.78.0.128/26 10.78.0.192/27 10.78.0.224/28 10.78.0.240/29 10.78.0.248/31"
	if strings.Join(got, " ") != want {
		t.Fatalf("range cover %v", got)
	}
}

func TestDynamicLeasesPersistAcrossRestart(t *testing.T) {
	path := t.TempDir() + "/leases.json"
	cfg := baseConfig()
	cfg.LeaseFile = path
	l := newLinkWith(t, cfg)
	reply, _ := l.exchange(t, dhcpRequest(laptopMAC, 1, netip.Addr{}, netip.Addr{}))
	ip, _ := dhcpOptions(reply)
	if reply, _ = l.exchange(t, dhcpRequest(laptopMAC, 3, ip, server)); reply == nil {
		t.Fatal("no ACK")
	}
	l.Close()
	cfg2 := baseConfig()
	cfg2.LeaseFile = path
	l2 := newLinkWith(t, cfg2)
	// Another device asks first: it must not be given the persisted address.
	reply, _ = l2.exchange(t, dhcpRequest(phoneMAC, 1, netip.Addr{}, netip.Addr{}))
	if reply == nil {
		t.Fatal("no offer")
	}
	if other, _ := dhcpOptions(reply); other == ip {
		t.Fatalf("a persisted lease was reissued: %v", other)
	}
}

// A Wi-Fi client bridge (a repeater or powerline adapter joined to the access point) rewrites the Ethernet source of the
// device behind it, so the request's own client address never equals the frame source. Only listed sources are exempt.
func TestProxySourceMayCarryAnotherClientAddress(t *testing.T) {
	bridgeSrc := [6]byte{0x8e, 0xfc, 0xa6, 0x30, 0x4f, 0x07}
	cfg := baseConfig()
	cfg.ProxySources = map[[6]byte]bool{bridgeSrc: true}
	l := newLinkWith(t, cfg)
	frame := dhcpRequest(phoneMAC, 1, netip.Addr{}, netip.Addr{}) // client address is the phone's
	copy(frame[6:12], bridgeSrc[:])                               // but the frame comes from the Wi-Fi bridge
	reply, consumed := l.exchange(t, frame)
	if !consumed || reply == nil {
		t.Fatal("a listed Wi-Fi bridge's request must be answered")
	}
	if _, opts := dhcpOptions(reply); opts[53][0] != 2 {
		t.Fatalf("expected an OFFER, got type %d", opts[53][0])
	}
	// Any other source with a mismatched client address is still dropped as a spoof.
	other := dhcpRequest(phoneMAC, 1, netip.Addr{}, netip.Addr{})
	copy(other[6:12], []byte{0x02, 0x99, 0x99, 0x99, 0x99, 0x99})
	if reply, consumed := l.exchange(t, other); !consumed || reply != nil {
		t.Fatal("an unlisted source must still be treated as a spoof")
	}
	if got := l.Counters().Snapshot()["local_unanswered_reasons"].(map[string]uint64)["dhcp_chaddr_spoof"]; got != 1 {
		t.Fatalf("spoof count %d, want 1", got)
	}
}

func TestSkipChaddrCheckAnswersAnySource(t *testing.T) {
	cfg := baseConfig()
	cfg.SkipChaddrCheck = true
	l := newLinkWith(t, cfg)
	frame := dhcpRequest(phoneMAC, 1, netip.Addr{}, netip.Addr{})
	copy(frame[6:12], []byte{0x02, 0x99, 0x99, 0x99, 0x99, 0x99})
	if reply, consumed := l.exchange(t, frame); !consumed || reply == nil {
		t.Fatal("with the check skipped a mismatched source must be answered")
	}
}
