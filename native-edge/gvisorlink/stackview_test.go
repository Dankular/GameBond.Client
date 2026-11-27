package gvisorlink

import (
	"encoding/json"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/segstate"
	"github.com/Dankular/GameBond.Core/bond"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

func viewLink(t *testing.T, cfg *DHCPConfig) *testLink {
	t.Helper()
	if cfg == nil {
		cfg = &DHCPConfig{Reservations: []lan.Reservation{{MAC: ps5MAC, IP: netip.MustParseAddr("10.77.0.50"), Name: "ps5"}}}
	}
	if cfg.State == nil {
		cfg.State = segstate.Open("", "home-lan", nil)
	}
	return newLinkWith(t, cfg)
}

func TestNICsReportAddressesFlagsAndNoLeakedTypes(t *testing.T) {
	l := viewLink(t, nil)
	v := l.View().NICs()
	byName := map[string]NICView{}
	for _, n := range v.NICs {
		byName[n.Name] = n
	}
	for _, name := range []string{"app", "bond", "lan"} {
		if _, ok := byName[name]; !ok {
			t.Fatalf("NIC %s missing: %+v", name, v.NICs)
		}
	}
	if got := byName["bond"].Addresses; len(got) != 1 || got[0] != "10.77.0.2/24" {
		t.Fatalf("bond addresses %v", got)
	}
	if byName["lan"].MAC != lanMAC.String() || byName["bond"].MAC != bondMAC.String() || byName["app"].MAC != appMAC.String() {
		t.Fatalf("MACs: %+v", byName)
	}
	if !byName["app"].Spoofing || byName["bond"].Spoofing || !byName["bond"].Up || byName["bond"].MTU != 1400 {
		t.Fatalf("flags: %+v", byName)
	}
	if len(v.Unavailable) == 0 {
		t.Fatal("what gVisor cannot report must be stated")
	}
	if _, err := json.Marshal(v); err != nil {
		t.Fatal(err)
	}
	if l.View() != l.View() {
		t.Fatal("View must return the one shared instance")
	}
}

func TestRoutesAndForwarding(t *testing.T) {
	l := viewLink(t, nil)
	r := l.View().Routes()
	if !r.Forwarding {
		t.Fatal("forwarding is enabled on every NIC")
	}
	var def, app *RouteView
	for i := range r.Routes {
		switch r.Routes[i].Destination {
		case "0.0.0.0/0":
			def = &r.Routes[i]
		case "10.200.0.2/32":
			app = &r.Routes[i]
		}
	}
	if def == nil || def.Gateway != "10.77.0.1" || def.NIC != "bond" {
		t.Fatalf("default route: %+v", r.Routes)
	}
	if app == nil || app.NIC != "app" || app.Gateway != "" {
		t.Fatalf("app route: %+v", r.Routes)
	}
	if def.Metric <= app.Metric {
		t.Fatalf("metric is the lookup position, default route comes last: %+v", r.Routes)
	}
	found := false
	for _, a := range r.Addresses {
		if a.NIC == "bond" && a.Address == "10.77.0.2/24" {
			found = true
		}
	}
	if !found {
		t.Fatalf("addresses %+v", r.Addresses)
	}
}

func TestStatsFlattenEveryProtocol(t *testing.T) {
	l := viewLink(t, nil)
	s := l.View().Stats()
	for name, m := range map[string]map[string]uint64{"ip": s.IP, "icmp": s.ICMP, "udp": s.UDP, "tcp": s.TCP, "arp": s.ARP} {
		if len(m) == 0 {
			t.Fatalf("%s counters empty", name)
		}
	}
	if _, ok := s.IP["packets_received"]; !ok {
		t.Fatalf("ip counters: %v", s.IP)
	}
	if _, ok := s.IP["forwarding_errors"]; !ok {
		t.Fatalf("nested counters must be flattened: %v", s.IP)
	}
	if s.BridgeUp {
		t.Fatal("no bridge attached")
	}
	b, _ := json.Marshal(s)
	for _, k := range []string{`"bridge":{"up":0,"down":0,"local":0,"local_reply":0,"down_drop_echo":0}`} {
		if !strings.Contains(string(b), k) {
			t.Fatalf("missing %s in %s", k, b)
		}
	}
}

func TestNATRulesFromTheInstalledTable(t *testing.T) {
	l := viewLink(t, nil)
	n := l.View().NAT()
	if n.ConntrackAvailable {
		t.Fatal("gVisor does not export conntrack")
	}
	masq := map[string]bool{}
	for _, r := range n.Rules {
		if r.Table != "nat" {
			t.Fatalf("table %q", r.Table)
		}
		if r.Target == "MASQUERADE" {
			if r.Chain != "POSTROUTING" || r.Hits != 0 {
				t.Fatalf("masquerade rule: %+v", r)
			}
			masq[r.Match] = true
		}
	}
	for _, p := range []string{"tcp", "udp", "icmp"} {
		if !masq["proto="+p+" src=10.200.0.2/32"] {
			t.Fatalf("no masquerade rule for %s: %+v", p, n.Rules)
		}
	}
	if len(n.Flows) != 0 || len(n.Unavailable) < 2 {
		t.Fatalf("flows must be empty with explicit notes: %+v", n)
	}
}

func TestNeighborCacheWithNUDState(t *testing.T) {
	l := viewLink(t, nil)
	peer := tcpip.LinkAddress("\x02\x00\x00\x00\x00\x09")
	if err := l.stack.AddStaticNeighbor(lanNIC, header.IPv4ProtocolNumber, tcpip.AddrFrom4([4]byte{10, 77, 0, 77}), peer); err != nil {
		t.Fatal(err)
	}
	v := l.View()
	arp := v.ARP()
	var got *ARPEntry
	for i := range arp.Entries {
		if arp.Entries[i].IP == "10.77.0.77" {
			got = &arp.Entries[i]
		}
	}
	if got == nil || got.NIC != "lan" || got.MAC != "02:00:00:00:00:09" || got.State != "static" || got.Source != "static" || got.HasLease {
		t.Fatalf("entry: %+v in %+v", got, arp.Entries)
	}
	app := false
	for _, e := range arp.Entries {
		app = app || (e.NIC == "app" && e.IP == "10.200.0.2" && e.State == "static")
	}
	if !app {
		t.Fatalf("the app NIC static neighbor must be listed: %+v", arp.Entries)
	}
	if arp.Conflicts == nil || arp.Unanswered.Recent == nil || arp.Unanswered.Reasons == nil {
		t.Fatalf("empty collections must not be null: %+v", arp)
	}
	v.SetLimit(1)
	if small := v.ARP(); len(small.Entries) != 1 || !small.Truncated {
		t.Fatalf("limit 1 must truncate: %+v", small)
	}
}

func TestNUDStateNames(t *testing.T) {
	want := map[string]bool{"reachable": true, "stale": true, "delay": true, "probe": true, "static": true, "incomplete": true, "unreachable": true, "unknown": true}
	for s := 0; s < 8; s++ {
		delete(want, nudName(neighborStateOf(s)))
	}
	if len(want) != 0 {
		t.Fatalf("states without a name: %v", want)
	}
}

func TestFlowsTrackedFromApplicationTraffic(t *testing.T) {
	l := viewLink(t, nil)
	app := netip.MustParseAddr("10.200.0.2")
	dns := netip.MustParseAddr("8.8.8.8")
	if !l.ForwardIP(bond.QueuedPacket{Payload: udpIPv4(app, dns, 40000, 53, []byte("query"))}) {
		t.Fatal("link refused the packet")
	}
	l.ForwardIP(bond.QueuedPacket{Payload: udpIPv4(app, netip.MustParseAddr("1.1.1.1"), 40001, 443, []byte("x"))})
	view := l.View()
	f := view.Flows(FlowQuery{})
	if len(f.Flows) != 2 || f.Truncated {
		t.Fatalf("flows: %+v", f.Flows)
	}
	var q *FlowRow
	for i := range f.Flows {
		if f.Flows[i].Dst == "8.8.8.8:53" {
			q = &f.Flows[i]
		}
	}
	if q == nil || q.Proto != "udp" || q.Src != "10.200.0.2:40000" || q.State != "unreplied" || q.BytesUp != uint64(20+8+5) || q.BytesDown != 0 || q.NATTo != "10.77.0.2" {
		t.Fatalf("flow: %+v", q)
	}
	// The stack returns the answer to the application: bytes_down, state replied.
	l.tracker.noteDown(udpIPv4(dns, app, 53, 40000, []byte("answer!")), time.Now())
	f = view.Flows(FlowQuery{Proto: "udp", Port: 53})
	if len(f.Flows) != 1 || f.Flows[0].State != "replied" || f.Flows[0].BytesDown != uint64(20+8+7) {
		t.Fatalf("after reply: %+v", f.Flows)
	}
	if len(f.TopTalkers) == 0 || f.TopTalkers[0].IP != "10.200.0.2" || f.TopTalkers[0].Bytes != uint64(33+35) {
		t.Fatalf("top talkers: %+v", f.TopTalkers)
	}
	if got := view.Flows(FlowQuery{Proto: "tcp"}); len(got.Flows) != 0 {
		t.Fatalf("tcp filter: %+v", got.Flows)
	}
	if got := view.Flows(FlowQuery{Port: 8080}); len(got.Flows) != 0 {
		t.Fatalf("port filter: %+v", got.Flows)
	}
	if got := view.Flows(FlowQuery{MAC: "aa:bb:cc:dd:ee:ff"}); len(got.Flows) != 0 {
		t.Fatalf("mac filter: %+v", got.Flows)
	}
	view.SetLimit(1)
	if got := view.Flows(FlowQuery{}); len(got.Flows) != 1 || !got.Truncated {
		t.Fatalf("limit must truncate: %+v", got)
	}
}

func TestIdleFlowsAreNotListedAndTableIsBounded(t *testing.T) {
	var tr flowTracker
	now := time.Now()
	app, dst := netip.MustParseAddr("10.200.0.2"), netip.MustParseAddr("9.9.9.9")
	p := udpIPv4(app, dst, 1000, 53, nil)
	info, _ := bond.ParseIPv4(p)
	tr.noteUp(info, p, now.Add(-2*time.Minute))
	if rows := tr.snapshot(now); len(rows) != 0 {
		t.Fatalf("idle UDP flow still listed: %+v", rows)
	}
	for i := 0; i < maxTrackFlows+100; i++ {
		q := udpIPv4(app, dst, uint16(i%60000+1), uint16(i/60000+1), nil)
		info, _ := bond.ParseIPv4(q)
		tr.noteUp(info, q, now)
	}
	if rows := tr.snapshot(now); len(rows) > maxTrackFlows {
		t.Fatalf("tracker exceeded its bound: %d", len(rows))
	}
}

func TestTCPFlowStates(t *testing.T) {
	var tr flowTracker
	now := time.Now()
	app, dst := netip.MustParseAddr("10.200.0.2"), netip.MustParseAddr("9.9.9.9")
	seg := func(src, dstA netip.Addr, sp, dp uint16, flags byte) []byte {
		ip := make([]byte, 40)
		ip[0], ip[9] = 0x45, 6
		ip[2], ip[3] = 0, 40
		copy(ip[12:16], src.AsSlice())
		copy(ip[16:20], dstA.AsSlice())
		ip[20], ip[21], ip[22], ip[23] = byte(sp>>8), byte(sp), byte(dp>>8), byte(dp)
		ip[32] = 5 << 4
		ip[33] = flags
		return ip
	}
	up := seg(app, dst, 5000, 443, 0x02)
	info, err := bond.ParseIPv4(up)
	if err != nil {
		t.Fatal(err)
	}
	tr.noteUp(info, up, now)
	state := func() string { return tr.snapshot(now)[0].State }
	if state() != "syn_sent" {
		t.Fatalf("got %s", state())
	}
	tr.noteDown(seg(dst, app, 443, 5000, 0x12), now)
	if state() != "established" {
		t.Fatalf("got %s", state())
	}
	tr.noteDown(seg(dst, app, 443, 5000, 0x11), now)
	if state() != "closing" {
		t.Fatalf("got %s", state())
	}
	tr.noteDown(seg(dst, app, 443, 5000, 0x04), now)
	if state() != "reset" {
		t.Fatalf("got %s", state())
	}
}

// Devices: a DHCP lease, a reservation and a bridged MAC all land on one row keyed by MAC.
func TestDevicesJoinLeaseReservationAndDHCPCounters(t *testing.T) {
	l := viewLink(t, nil)
	reply, _ := l.exchange(t, dhcpRequest(laptopMAC, 1, netip.Addr{}, netip.Addr{}))
	ip, _ := dhcpOptions(reply)
	if reply, _ = l.exchange(t, dhcpRequest(laptopMAC, 3, ip, server)); reply == nil {
		t.Fatal("no ACK")
	}
	v := l.View()
	now := time.Now()
	v.SetClock(func() time.Time { return now })
	devs := v.Devices()
	var laptop, ps5 *Device
	for i := range devs.Devices {
		switch devs.Devices[i].MAC {
		case "9e:b8:14:e2:7d:98":
			laptop = &devs.Devices[i]
		case "02:11:22:33:44:55":
			ps5 = &devs.Devices[i]
		}
	}
	if laptop == nil || ps5 == nil {
		t.Fatalf("devices: %+v", devs.Devices)
	}
	if laptop.IP != ip.String() || laptop.Kind != "dynamic" || laptop.LeaseExpires <= now.Unix() || laptop.DHCP.Discover != 1 || laptop.DHCP.Offer != 1 || laptop.DHCP.Request != 1 || laptop.DHCP.ACK != 1 {
		t.Fatalf("laptop: %+v", laptop)
	}
	if ps5.Kind != "reserved" || ps5.IP != "10.77.0.50" || ps5.Name != "ps5" || ps5.State != "offline" || len(ps5.Attention) != 0 {
		t.Fatalf("ps5: %+v", ps5)
	}
	if devs.Counts.Offline != 1 || devs.Counts.Online != 1 || laptop.State != "online" {
		t.Fatalf("counts %+v", devs.Counts)
	}
	if devs.Generated != now.Unix() || devs.Devices == nil {
		t.Fatalf("generated %d", devs.Generated)
	}
	detail, ok := v.Device("9E:B8:14:E2:7D:98")
	if !ok || detail.IP != ip.String() || len(detail.Leases) != 1 || detail.Leases[0].Kind != "dynamic" || detail.Events == nil || detail.Neighbors == nil || detail.FlowRows == nil {
		t.Fatalf("detail: %+v ok=%v", detail, ok)
	}
	b, _ := json.Marshal(detail)
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	if _, isList := raw["flow_list"].([]any); !isList {
		t.Fatalf("detail.flow_list must be the flow list: %s", b)
	}
	if _, isNum := raw["flows"].(float64); !isNum {
		t.Fatalf("detail.flows must stay the integer count: %s", b)
	}
	if _, ok := v.Device("02:99:99:99:99:99"); ok {
		t.Fatal("unknown MAC must not be found")
	}

	d := v.DHCP()
	if d.RangeStart != "10.77.0.100" || d.RangeEnd != "10.77.0.249" || d.LeaseSeconds != 86400 || d.Pool.Total != 150 || d.Pool.Dynamic != 1 || d.Pool.Reserved != 0 || d.Pool.Free != 149 {
		t.Fatalf("dhcp: %+v", d)
	}
	if len(d.Leases) != 1 || len(d.Reservations) != 1 || d.Counters.Discover != 1 || d.Counters.ACK != 1 {
		t.Fatalf("dhcp: %+v", d)
	}
	if len(d.ServersSeen) != 1 || !d.ServersSeen[0].Authoritative || d.ServersSeen[0].IP != "10.77.0.2" || d.ServersSeen[0].LastOffer == 0 || d.ServersNote == "" {
		t.Fatalf("servers: %+v", d.ServersSeen)
	}
}

func TestUnansweredFramesMarkTheDeviceForAttention(t *testing.T) {
	l := viewLink(t, nil)
	l.counters.Unanswered("dhcp_pool_exhausted", phoneMAC)
	v := l.View()
	d, ok := findDevice(v.Devices(), "02:aa:bb:cc:dd:ee")
	if !ok || len(d.Attention) != 1 || d.Attention[0] != "unanswered:dhcp_pool_exhausted" {
		t.Fatalf("device %+v ok=%v", d, ok)
	}
	if c := v.Devices().Counts; c.Attention != 1 {
		t.Fatalf("counts %+v", c)
	}
	arp := v.ARP()
	if arp.Unanswered.Total != 1 || arp.Unanswered.Reasons["dhcp_pool_exhausted"] != 1 || len(arp.Unanswered.Recent) != 1 || arp.Unanswered.Recent[0].At == 0 {
		t.Fatalf("unanswered %+v", arp.Unanswered)
	}
	if len(arp.Conflicts) != 1 || arp.Conflicts[0].Kind != "unanswered" || arp.Conflicts[0].MAC != "02:aa:bb:cc:dd:ee" {
		t.Fatalf("conflicts %+v", arp.Conflicts)
	}
}

func findDevice(v DevicesView, mac string) (Device, bool) {
	for _, d := range v.Devices {
		if d.MAC == mac {
			return d, true
		}
	}
	return Device{}, false
}

// The conflict rules are checked on a hand-built model: the stack's own cache only holds static
// entries in a test, and conflicts need live (reachable/stale) ones.
func TestConflictRules(t *testing.T) {
	n := func(nic, ip, mac, state string) neighborRow {
		return neighborRow{nic: nic, ip: netip.MustParseAddr(ip), mac: mac, state: state}
	}
	m := &model{now: time.Now(), devices: map[string]*Device{}, ipToMAC: map[netip.Addr]string{},
		resv:   []reservation{{mac: "aa:aa:aa:aa:aa:01", ip: "10.77.0.50", name: "ps5"}},
		leases: []leaseRow{{mac: "aa:aa:aa:aa:aa:02", ip: "10.77.0.101"}},
		neigh: []neighborRow{
			n("lan", "10.77.0.50", "bb:bb:bb:bb:bb:01", "reachable"), // reservation held elsewhere
			n("lan", "10.77.0.101", "bb:bb:bb:bb:bb:02", "stale"),    // lease holder differs: duplicate
			n("lan", "10.77.0.150", "cc:cc:cc:cc:cc:01", "reachable"),
			n("lan", "10.77.0.151", "cc:cc:cc:cc:cc:01", "reachable"), // one MAC on two IPs, no lease
			n("bond", "10.77.0.1", "02:47:42:00:00:03", "reachable"),  // exit: never flagged
			n("lan", "10.77.0.160", "aa:aa:aa:aa:aa:02", "static"),    // static is not evidence
			n("lan", "10.77.0.170", "dd:dd:dd:dd:dd:01", "unreachable"),
		}}
	m.device("aa:aa:aa:aa:aa:01")
	m.device("cc:cc:cc:cc:cc:01")
	m.findConflicts()
	kinds := map[string]int{}
	for _, c := range m.conflicts {
		kinds[c.Kind]++
	}
	want := map[string]int{"reservation_held_elsewhere": 1, "duplicate_ip": 1, "arp_without_lease": 4, "mac_multi_ip": 1}
	for k, v := range want {
		if kinds[k] != v {
			t.Fatalf("%s: got %d want %d in %+v", k, kinds[k], v, m.conflicts)
		}
	}
	for _, c := range m.conflicts {
		if c.IP == "10.77.0.1" || c.IP == "10.77.0.160" || c.IP == "10.77.0.170" {
			t.Fatalf("must not flag %+v", c)
		}
	}
	if !hasString(m.devices["aa:aa:aa:aa:aa:01"].Attention, "arp_conflict") || !hasString(m.devices["cc:cc:cc:cc:cc:01"].Attention, "arp_conflict") {
		t.Fatalf("devices in conflict need attention: %+v %+v", m.devices["aa:aa:aa:aa:aa:01"], m.devices["cc:cc:cc:cc:cc:01"])
	}
}

func TestSegmentView(t *testing.T) {
	l := viewLink(t, nil)
	v := l.View()
	seg := v.Segment()
	if seg.SegmentID != "home-lan" || seg.DHCP.RangeStart != "10.77.0.100" || seg.Gateway != "10.77.0.1" || seg.MTU != 1400 || seg.Push.Configured || seg.Push.Exits == nil || seg.DNS.Upstreams == nil {
		t.Fatalf("segment: %+v", seg)
	}
	v.SetPushStats(func() map[string]any {
		return map[string]any{"pushes_ok": uint64(3), "pushes_failed": uint64(1), "last_error": "boom", "last_revision": int64(42)}
	})
	p := v.Segment().Push
	if !p.Configured || p.LastError != "boom" || p.PushesOK != 3 || p.PushesFailed != 1 || p.LastRevision != 42 || p.LastOK != 0 {
		t.Fatalf("push: %+v", p)
	}
	if len(v.Segment().Unavailable) < 2 {
		t.Fatal("last_ok and per-exit sync are unavailable and must say so")
	}
}

func TestBridgeJoinsDeviceTable(t *testing.T) {
	adapter, wire := lan.MemoryPair([6]byte{2, 0, 0, 0, 0, 0xaa}, [6]byte{2, 0, 0, 0, 0, 0xbb})
	_ = adapter
	cl, err := bond.NewClassifier(nil, nil, bond.DefaultQoSSettings())
	if err != nil {
		t.Fatal(err)
	}
	b := lan.NewL2Bridge(lan.L2BridgeConfig{Name: "l2-bridge"}, wire, cl, func(bond.QueuedPacket) bool { return true })
	// A frame from the laptop (no lease yet): learned on the LAN port.
	frame := append([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, laptopMAC[:]...)
	frame = append(append(frame, 0x88, 0xb5), make([]byte, 100)...)
	b.FromAdapter(frame)

	l := viewLink(t, nil)
	v := l.View()
	v.SetBridge(func() *lan.L2Bridge { return b })
	devs := v.Devices()
	d, ok := findDevice(devs, "9e:b8:14:e2:7d:98")
	if !ok || d.State != "online" || d.Port != "l2-bridge" || d.BytesUp != 114 || d.FirstSeen == 0 || d.LastSeen < d.FirstSeen {
		t.Fatalf("bridged device: %+v ok=%v", d, ok)
	}
	if len(d.Attention) != 1 || d.Attention[0] != "no_lease" || d.Kind != "unknown" {
		t.Fatalf("a bridged device with no lease needs attention: %+v", d)
	}
	if devs.Counts.Online != 1 || devs.Counts.Attention != 1 {
		t.Fatalf("counts %+v", devs.Counts)
	}
	if !v.Stats().BridgeUp || v.Stats().Bridge.Up != 1 {
		t.Fatalf("bridge counters: %+v", v.Stats().Bridge)
	}
	top := v.Flows(FlowQuery{}).TopTalkers
	if len(top) != 1 || top[0].MAC != "9e:b8:14:e2:7d:98" || top[0].Bytes != 114 {
		t.Fatalf("bridged devices are talkers by bytes: %+v", top)
	}
	// Limit applies to the device table too.
	v.SetLimit(1)
	if got := v.Devices(); len(got.Devices) != 1 || !got.Truncated {
		t.Fatalf("limit: %+v", got)
	}
}

func TestVendorLookup(t *testing.T) {
	if vendorFor("1c:61:b4:39:88:e8") != "TP-Link" || vendorFor("1C:61:B4:00:00:00") != "TP-Link" {
		t.Fatal("known OUI")
	}
	if vendorFor("9e:b8:14:e2:7d:98") != "" || vendorFor("x") != "" {
		t.Fatal("unknown and randomised addresses have no vendor")
	}
}

// Snapshots run beside the data path and each other. The suite cannot use -race (no cgo), so this
// at least proves there is no deadlock and every call returns while traffic flows.
func TestSnapshotsDoNotBlockTheDataPath(t *testing.T) {
	l := viewLink(t, nil)
	v := l.View()
	app, dst := netip.MustParseAddr("10.200.0.2"), netip.MustParseAddr("8.8.8.8")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				l.ForwardIP(bond.QueuedPacket{Payload: udpIPv4(app, dst, uint16(2000+i%500), 53, []byte("q"))})
			}
		}
	}()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			v.NICs()
			v.Stats()
			v.Routes()
			v.NAT()
			v.Flows(FlowQuery{})
			v.Devices()
			v.DHCP()
			v.ARP()
			v.Segment()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("snapshots did not complete while traffic was flowing")
	}
	close(stop)
	wg.Wait()
}

func neighborStateOf(i int) stack.NeighborState { return stack.NeighborState(i) }
