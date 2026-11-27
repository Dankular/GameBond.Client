package gvisorlink

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gamebond.local/nativeedge/gatewaycfg"
	"gamebond.local/nativeedge/lan"
)

func dnsQ(id uint16, name string, qtype uint16) []byte {
	q := []byte{byte(id >> 8), byte(id), 0x01, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, label := range strings.Split(name, ".") {
		q = append(q, byte(len(label)))
		q = append(q, label...)
	}
	return append(q, 0, byte(qtype>>8), byte(qtype), 0, 1)
}

type dnsRR struct {
	name  string
	typ   uint16
	ttl   uint32
	rdata []byte
	cname string
}

type dnsReply struct {
	id      uint16
	flags   uint16
	rcode   int
	answers []dnsRR
}

func readName(msg []byte, i int) (string, int) {
	var parts []string
	next := -1
	for {
		l := int(msg[i])
		switch {
		case l == 0:
			if next < 0 {
				next = i + 1
			}
			return strings.Join(parts, "."), next
		case l&0xC0 == 0xC0:
			if next < 0 {
				next = i + 2
			}
			i = int(binary.BigEndian.Uint16(msg[i:]) & 0x3fff)
		default:
			parts = append(parts, string(msg[i+1:i+1+l]))
			i += 1 + l
		}
	}
}

func parseDNSReply(t *testing.T, msg []byte) dnsReply {
	t.Helper()
	r := dnsReply{id: binary.BigEndian.Uint16(msg), flags: binary.BigEndian.Uint16(msg[2:])}
	r.rcode = int(r.flags & 0xf)
	an := int(binary.BigEndian.Uint16(msg[6:]))
	_, i := readName(msg, 12)
	i += 4
	for k := 0; k < an; k++ {
		name, n := readName(msg, i)
		rr := dnsRR{name: name, typ: binary.BigEndian.Uint16(msg[n:]), ttl: binary.BigEndian.Uint32(msg[n+4:])}
		l := int(binary.BigEndian.Uint16(msg[n+8:]))
		rr.rdata = msg[n+10 : n+10+l]
		if rr.typ == 5 {
			rr.cname, _ = readName(msg, n+10)
		}
		r.answers = append(r.answers, rr)
		i = n + 10 + l
	}
	return r
}

func recs(rs ...gatewaycfg.DNSRecord) []gatewaycfg.DNSRecord { return rs }

func testDNSTable(t *testing.T, d *gatewaycfg.DNS, res []lan.Reservation) *dnsTable {
	t.Helper()
	ov, errs := parseDNSSection(d)
	if len(errs) > 0 {
		t.Fatalf("unexpected validation errors: %+v", errs)
	}
	return buildDNSTable(ov, res, nil)
}

func sampleDNS() *gatewaycfg.DNS {
	return &gatewaycfg.DNS{LocalDomain: "lan", Upstreams: []string{"9.9.9.9"}, Records: recs(
		gatewaycfg.DNSRecord{ID: "d1", Name: "ps5.lan", Type: "A", Value: "10.78.0.10", TTL: 120},
		gatewaycfg.DNSRecord{ID: "d2", Name: "game.lan", Type: "CNAME", Value: "ps5.lan", TTL: 90},
		gatewaycfg.DNSRecord{ID: "d3", Name: "a.lan", Type: "CNAME", Value: "b.lan"},
		gatewaycfg.DNSRecord{ID: "d4", Name: "b.lan", Type: "CNAME", Value: "game"}, // bare target completes under the domain
		gatewaycfg.DNSRecord{ID: "d5", Name: "ext.lan", Type: "CNAME", Value: "www.example.com"},
		gatewaycfg.DNSRecord{ID: "d6", Name: "multi.lan", Type: "A", Value: "10.78.0.21"},
		gatewaycfg.DNSRecord{ID: "d7", Name: "multi.lan", Type: "A", Value: "10.78.0.22"},
		gatewaycfg.DNSRecord{ID: "d8", Name: "x.sub.lan", Type: "A", Value: "10.78.0.30"},
		gatewaycfg.DNSRecord{ID: "d9", Name: "Outside.Example.COM.", Type: "A", Value: "10.78.0.40"},
	)}
}

func ask(t *testing.T, tb *dnsTable, leases map[string]leaseHost, name string, qtype uint16) (dnsReply, bool) {
	t.Helper()
	out, ok := tb.answer(dnsQ(0xBEEF, name, qtype), leases, time.Now(), nil)
	if !ok {
		return dnsReply{}, false
	}
	r := parseDNSReply(t, out)
	if r.id != 0xBEEF || r.flags&0x8000 == 0 || r.flags&0x0400 == 0 || r.flags&0x0100 == 0 || r.flags&0x0080 == 0 {
		t.Fatalf("%s: header flags %#x id %#x (want response, AA, RD, RA)", name, r.flags, r.id)
	}
	return r, true
}

func TestDNSLocalRecordsAndNegativeAnswers(t *testing.T) {
	tb := testDNSTable(t, sampleDNS(), []lan.Reservation{
		{MAC: ps5MAC, IP: netip.MustParseAddr("10.78.0.50"), Name: "Living Room TV"},
		{MAC: phoneMAC, IP: netip.MustParseAddr("10.78.0.99"), Name: "ps5"}, // loses to the explicit record
	})
	leases := map[string]leaseHost{"laptop": {ip: [4]byte{10, 78, 0, 120}, expires: time.Now().Add(time.Hour)},
		"stale": {ip: [4]byte{10, 78, 0, 121}, expires: time.Now().Add(-time.Hour)}}

	a := func(name string, want ...string) {
		t.Helper()
		r, ok := ask(t, tb, leases, name, 1)
		if !ok || r.rcode != 0 {
			t.Fatalf("%s: handled=%v rcode=%d", name, ok, r.rcode)
		}
		var got []string
		for _, rr := range r.answers {
			if rr.typ == 1 {
				got = append(got, net.IP(rr.rdata).String())
			}
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("%s: addresses %v, want %v", name, got, want)
		}
	}
	a("ps5.lan", "10.78.0.10")
	a("PS5.Lan", "10.78.0.10") // case-insensitive
	a("ps5", "10.78.0.10")     // bare name completed with the local domain
	a("multi.lan", "10.78.0.21", "10.78.0.22")
	a("living-room-tv.lan", "10.78.0.50")  // reservation hostname
	a("laptop.lan", "10.78.0.120")         // dynamic lease hostname
	a("outside.example.com", "10.78.0.40") // an owned name outside the local domain

	r, _ := ask(t, tb, nil, "ps5.lan", 1)
	if r.answers[0].ttl != 120 {
		t.Fatalf("ttl %d, want 120", r.answers[0].ttl)
	}
	// The question keeps the client's case (0x20 randomisation) and the answer points at it.
	out, _ := tb.answer(dnsQ(1, "PS5.lAn", 1), nil, time.Now(), nil)
	if !strings.Contains(string(out[12:30]), "PS5") || parseDNSReply(t, out).answers[0].name != "PS5.lAn" {
		t.Fatalf("question case lost: %q", out[12:30])
	}

	// CNAME chain a -> b -> game -> ps5, A at the end.
	r, _ = ask(t, tb, nil, "a.lan", 1)
	if r.rcode != 0 || len(r.answers) != 4 || r.answers[0].cname != "b.lan" || r.answers[1].cname != "game.lan" || r.answers[2].cname != "ps5.lan" ||
		r.answers[3].typ != 1 || r.answers[3].name != "ps5.lan" || net.IP(r.answers[3].rdata).String() != "10.78.0.10" {
		t.Fatalf("chain: %+v", r)
	}
	// A CNAME query returns the alias itself, not the chain.
	if r, _ = ask(t, tb, nil, "game.lan", 5); len(r.answers) != 1 || r.answers[0].cname != "ps5.lan" || r.answers[0].ttl != 90 {
		t.Fatalf("CNAME query: %+v", r)
	}
	// An alias that leaves the zone answers the alias only; the client chases it.
	if r, _ = ask(t, tb, nil, "ext.lan", 1); r.rcode != 0 || len(r.answers) != 1 || r.answers[0].cname != "www.example.com" {
		t.Fatalf("external alias: %+v", r)
	}

	// NODATA: the name exists, the type does not. Never forwarded.
	for _, qt := range []uint16{28, 65, 15, 16, 12} { // AAAA, HTTPS, MX, TXT, PTR
		if r, ok := ask(t, tb, nil, "ps5.lan", qt); !ok || r.rcode != 0 || len(r.answers) != 0 {
			t.Fatalf("type %d for an A-only name must be NODATA: handled=%v %+v", qt, ok, r)
		}
	}
	if r, ok := ask(t, tb, nil, "game.lan", 28); !ok || r.rcode != 0 || len(r.answers) != 1 || r.answers[0].typ != 5 {
		t.Fatalf("AAAA through an alias is the CNAME plus NODATA: %+v", r)
	}
	if r, ok := ask(t, tb, nil, "sub.lan", 1); !ok || r.rcode != 0 || len(r.answers) != 0 {
		t.Fatalf("an empty non-terminal is NODATA: %+v", r)
	}
	if r, ok := ask(t, tb, nil, "lan", 1); !ok || r.rcode != 0 || len(r.answers) != 0 {
		t.Fatalf("the apex is NODATA: %+v", r)
	}
	// NXDOMAIN under the local domain, including a stale lease and a bare unknown name.
	for _, n := range []string{"nope.lan", "stale.lan", "y.x.sub.lan", "nothere"} {
		if r, ok := ask(t, tb, leases, n, 1); !ok || r.rcode != 3 || len(r.answers) != 0 {
			t.Fatalf("%s must be NXDOMAIN: handled=%v %+v", n, ok, r)
		}
	}
	// Everything else is the forwarder's.
	for _, n := range []string{"example.com", "www.example.com", "sub.outside.example.com"} {
		if _, ok := ask(t, tb, nil, n, 1); ok {
			t.Fatalf("%s must be forwarded", n)
		}
	}
	// Not a plain IN query: forwarded.
	notQuery := dnsQ(1, "ps5.lan", 1)
	notQuery[2] |= 0x28 // opcode 5 (UPDATE)
	if _, ok := tb.answer(notQuery, nil, time.Now(), nil); ok {
		t.Fatal("a non-QUERY opcode must be forwarded")
	}
	chaos := dnsQ(1, "ps5.lan", 16)
	chaos[len(chaos)-1] = 3
	if _, ok := tb.answer(chaos, nil, time.Now(), nil); ok {
		t.Fatal("a non-IN class must be forwarded")
	}
	// EDNS is echoed.
	withOPT := append(dnsQ(7, "ps5.lan", 1), 0, 0, 41, 0x10, 0, 0, 0, 0, 0, 0, 0)
	withOPT[11] = 1
	out, _ = tb.answer(withOPT, nil, time.Now(), nil)
	if out[11] != 1 || out[len(out)-11] != 0 || binary.BigEndian.Uint16(out[len(out)-10:]) != 41 {
		t.Fatalf("OPT not echoed: % x", out)
	}
}

func TestDNSNoTableNoDomainForwardsEverything(t *testing.T) {
	var none *dnsTable
	if _, ok := none.answer(dnsQ(1, "ps5.lan", 1), nil, time.Now(), nil); ok {
		t.Fatal("no table must forward")
	}
	empty := buildDNSTable(nil, []lan.Reservation{{MAC: ps5MAC, IP: netip.MustParseAddr("10.78.0.50"), Name: "ps5"}}, nil)
	if _, ok := empty.answer(dnsQ(1, "ps5", 1), nil, time.Now(), nil); ok {
		t.Fatal("without a local domain and records every query is forwarded, as before")
	}
}

func TestDNSAnswerDoesNotAllocate(t *testing.T) {
	tb := testDNSTable(t, sampleDNS(), nil)
	leases := map[string]leaseHost{"laptop": {ip: [4]byte{10, 78, 0, 120}, expires: time.Now().Add(time.Hour)}}
	buf := make([]byte, 0, 1500)
	now := time.Now()
	for _, q := range [][]byte{dnsQ(1, "ps5.lan", 1), dnsQ(2, "A.LAN", 1), dnsQ(3, "ps5", 28), dnsQ(4, "laptop.lan", 1), dnsQ(5, "nope.lan", 1), dnsQ(6, "example.com", 1)} {
		q := q
		if n := testing.AllocsPerRun(200, func() { _, _ = tb.answer(q, leases, now, buf[:0]) }); n != 0 {
			t.Fatalf("query % x allocates %v times", q[12:], n)
		}
	}
}

func TestDNSValidation(t *testing.T) {
	bad := func(name string, d *gatewaycfg.DNS, wantPath, wantMsg string) {
		t.Helper()
		_, errs := parseDNSSection(d)
		for _, e := range errs {
			if strings.HasPrefix(e.Path, wantPath) && strings.Contains(e.Message, wantMsg) {
				return
			}
		}
		t.Fatalf("%s: want an error at %s containing %q, got %+v", name, wantPath, wantMsg, errs)
	}
	r := func(name, typ, value string) gatewaycfg.DNSRecord {
		return gatewaycfg.DNSRecord{ID: name + typ + value, Name: name, Type: typ, Value: value, TTL: 60}
	}
	bad("loop", &gatewaycfg.DNS{LocalDomain: "lan", Records: recs(r("a.lan", "CNAME", "b.lan"), r("b.lan", "CNAME", "c.lan"), r("c.lan", "CNAME", "a.lan"))}, "dns.records", "loop")
	bad("self", &gatewaycfg.DNS{Records: recs(r("a.lan", "CNAME", "a.lan"))}, "dns.records[0].value", "itself")
	bad("self via domain completion", &gatewaycfg.DNS{LocalDomain: "lan", Records: recs(r("a", "CNAME", "a.lan"))}, "dns.records[0].value", "itself")
	bad("cname plus a", &gatewaycfg.DNS{Records: recs(r("a.lan", "A", "10.0.0.1"), r("a.lan", "CNAME", "b.lan"))}, "dns.records[1]", "only record")
	bad("a plus cname", &gatewaycfg.DNS{Records: recs(r("a.lan", "CNAME", "b.lan"), r("a.lan", "A", "10.0.0.1"))}, "dns.records[1]", "CNAME")
	bad("two cnames", &gatewaycfg.DNS{Records: recs(r("a.lan", "CNAME", "b.lan"), r("a.lan", "CNAME", "c.lan"))}, "dns.records[1]", "only record")
	bad("dup a", &gatewaycfg.DNS{Records: recs(r("a.lan", "A", "10.0.0.1"), gatewaycfg.DNSRecord{ID: "x", Name: "A.LAN", Type: "A", Value: "10.0.0.1"})}, "dns.records[1]", "duplicate")
	bad("dup id", &gatewaycfg.DNS{Records: recs(gatewaycfg.DNSRecord{ID: "x", Name: "a.lan", Type: "A", Value: "10.0.0.1"}, gatewaycfg.DNSRecord{ID: "x", Name: "b.lan", Type: "A", Value: "10.0.0.2"})}, "dns.records[1].id", "twice")
	for _, n := range []string{"", "-a.lan", "a-.lan", "a..lan", "a_b.lan", "sp ace.lan", strings.Repeat("x", 64) + ".lan", "ünï.lan"} {
		bad("name "+n, &gatewaycfg.DNS{Records: recs(r(n, "A", "10.0.0.1"))}, "dns.records[0].name", "not a valid")
	}
	bad("type", &gatewaycfg.DNS{Records: recs(r("a.lan", "MX", "mail.lan"))}, "dns.records[0].type", "not supported")
	bad("v6 value", &gatewaycfg.DNS{Records: recs(r("a.lan", "A", "fe80::1"))}, "dns.records[0].value", "IPv4")
	bad("any addr", &gatewaycfg.DNS{Records: recs(r("a.lan", "A", "0.0.0.0"))}, "dns.records[0].value", "IPv4")
	bad("cname target", &gatewaycfg.DNS{Records: recs(r("a.lan", "CNAME", "not a name"))}, "dns.records[0].value", "valid DNS name")
	bad("ttl", &gatewaycfg.DNS{Records: recs(gatewaycfg.DNSRecord{Name: "a.lan", Type: "A", Value: "10.0.0.1", TTL: 90000})}, "dns.records[0].ttl", "between")
	bad("domain", &gatewaycfg.DNS{LocalDomain: "bad domain"}, "dns.local_domain", "not a valid")
	for _, u := range []string{"", "dns.google", "1.1.1.1:53", "0.0.0.0", "224.0.0.1", "fe80::1%eth0"} {
		bad("upstream "+u, &gatewaycfg.DNS{Upstreams: []string{u}}, "dns.upstreams[0]", "")
	}
	bad("dup upstream", &gatewaycfg.DNS{Upstreams: []string{"1.1.1.1", "1.1.1.1"}}, "dns.upstreams[1]", "twice")
	var chain []gatewaycfg.DNSRecord
	for i := 0; i < 10; i++ {
		chain = append(chain, r("c"+string(rune('0'+i))+".lan", "CNAME", "c"+string(rune('1'+i))+".lan"))
	}
	bad("long chain", &gatewaycfg.DNS{Records: chain}, "dns.records[0].value", "longer than")

	ov, errs := parseDNSSection(&gatewaycfg.DNS{LocalDomain: "LAN.", Upstreams: []string{"1.1.1.1", "2606:4700:4700::1111"}, Records: recs(r("A", "a", "10.0.0.1"))})
	if len(errs) != 0 || ov.domain != "lan" || len(ov.upstreams) != 2 {
		t.Fatalf("valid section rejected: %+v %+v", ov, errs)
	}
}

// Queries race with table swaps: every answer must come whole from one table or the other.
func TestDNSHotSwapUnderConcurrentQueries(t *testing.T) {
	mk := func(ip string) *dnsTable {
		return testDNSTable(t, &gatewaycfg.DNS{LocalDomain: "lan", Records: recs(gatewaycfg.DNSRecord{Name: "ps5.lan", Type: "A", Value: ip},
			gatewaycfg.DNSRecord{Name: "alias.lan", Type: "CNAME", Value: "ps5.lan"})}, nil)
	}
	tables := []*dnsTable{mk("10.0.0.1"), mk("10.0.0.2")}
	var state dnsState
	state.table.Store(tables[0])
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad atomic.Int64
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 0, 1500)
			q := dnsQ(9, "alias.lan", 1)
			for {
				select {
				case <-stop:
					return
				default:
				}
				out, ok := state.table.Load().answer(q, state.leaseMap(), time.Now(), buf[:0])
				if !ok || binary.BigEndian.Uint16(out[6:]) != 2 {
					bad.Add(1)
					continue
				}
				ip := out[len(out)-4:]
				if !(ip[0] == 10 && ip[1] == 0 && ip[2] == 0 && (ip[3] == 1 || ip[3] == 2)) {
					bad.Add(1)
				}
			}
		}()
	}
	for i := 0; i < 2000; i++ {
		state.table.Store(tables[i%2])
		if i%100 == 0 {
			state.noteLease(lan.PoolLease{Hostname: "tv", IP: netip.MustParseAddr("10.0.0.9"), Expires: time.Now().Add(time.Hour)}, false)
		}
	}
	close(stop)
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d queries saw a torn or missing answer", bad.Load())
	}
}

// ---- through the link -------------------------------------------------------------------

func dnsFrameFor(mac [6]byte, src, dst netip.Addr, query []byte) []byte {
	ip := udpIPv4(src, dst, 40001, 53, query)
	f := append(append([]byte(nil), lanMACBytes...), mac[:]...)
	return append(append(f, 0x08, 0x00), ip...)
}

// introduce makes the stack learn the device's MAC (ARP both ways), as in the first DNS test.
func introduce(t *testing.T, l *testLink, device netip.Addr) {
	t.Helper()
	client := netip.MustParseAddr("10.77.0.2")
	if reply, consumed := l.exchange(t, arpRequest(ps5MAC, device, client)); !consumed || reply == nil {
		t.Fatal("the virtual LAN NIC must answer ARP for the client address")
	}
	arpReply := append(append([]byte(nil), lanMACBytes...), ps5MAC[:]...)
	arpReply = append(arpReply, 0x08, 0x06, 0, 1, 8, 0, 6, 4, 0, 2)
	arpReply = append(append(append(arpReply, ps5MAC[:]...), device.AsSlice()...), append(append([]byte(nil), lanMACBytes...), client.AsSlice()...)...)
	l.HandleLANFrame(arpReply)
}

func queryOverLAN(t *testing.T, l *testLink, device netip.Addr, name string, qtype uint16, wait time.Duration) (dnsReply, bool) {
	t.Helper()
	if _, consumed := l.HandleLANFrame(dnsFrameFor(ps5MAC, device, netip.MustParseAddr("10.77.0.2"), dnsQ(0x4242, name, qtype))); !consumed {
		t.Fatal("the DNS query was not consumed by the stack")
	}
	deadline := time.After(wait)
	for {
		select {
		case f := <-l.out:
			if binary.BigEndian.Uint16(f[12:14]) != 0x0800 {
				continue
			}
			ip := f[14:]
			udp := ip[(ip[0]&0x0f)*4:]
			return parseDNSReply(t, udp[8:]), true
		case <-deadline:
			return dnsReply{}, false
		}
	}
}

func fakeUpstream(t *testing.T) (port string, hits *atomic.Int64) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	hits = new(atomic.Int64)
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			hits.Add(1)
			reply := append([]byte(nil), buf[:n]...)
			reply[2], reply[3], reply[7] = 0x81, 0x80, 1
			reply = append(reply, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 93, 184, 216, 34)
			_, _ = pc.WriteTo(reply, from)
		}
	}()
	_, port, _ = net.SplitHostPort(pc.LocalAddr().String())
	return port, hits
}

func TestDNSApplierThroughTheLink(t *testing.T) {
	port, hits := fakeUpstream(t)
	old := dnsPort
	dnsPort = port
	t.Cleanup(func() { dnsPort = old })

	cfg := baseConfig()
	cfg.DNS = []netip.Addr{netip.MustParseAddr("192.0.2.1")} // unreachable: proves the swap took effect
	l := newLinkWith(t, cfg)
	device := netip.MustParseAddr("10.77.0.50")
	introduce(t, l, device)
	ap := NewDNSApplier(l.Link)
	if ap.Name() != "dns" {
		t.Fatal(ap.Name())
	}

	doc := &gatewaycfg.Config{DNS: &gatewaycfg.DNS{LocalDomain: "lan", Upstreams: []string{"127.0.0.1"}, Records: recs(
		gatewaycfg.DNSRecord{ID: "d1", Name: "game.lan", Type: "A", Value: "10.77.0.60", TTL: 30})}}
	if errs := ap.Validate(doc); len(errs) != 0 {
		t.Fatal(errs)
	}
	if err := ap.Apply(context.Background(), doc); err != nil {
		t.Fatal(err)
	}
	if up, dom := l.EffectiveDNS(); len(up) != 1 || up[0] != "127.0.0.1" || dom != "lan" {
		t.Fatalf("effective DNS %v %q", up, dom)
	}

	// Local record, no upstream traffic. The reservation hostname is served too.
	r, ok := queryOverLAN(t, l, device, "game.lan", 1, 2*time.Second)
	if !ok || r.rcode != 0 || len(r.answers) != 1 || net.IP(r.answers[0].rdata).String() != "10.77.0.60" {
		t.Fatalf("local record: ok=%v %+v", ok, r)
	}
	if r, ok = queryOverLAN(t, l, device, "ps5", 1, 2*time.Second); !ok || len(r.answers) != 1 || net.IP(r.answers[0].rdata).String() != "10.77.0.50" {
		t.Fatalf("reservation hostname: ok=%v %+v", ok, r)
	}
	if r, ok = queryOverLAN(t, l, device, "game.lan", 28, 2*time.Second); !ok || r.rcode != 0 || len(r.answers) != 0 {
		t.Fatalf("AAAA must be NODATA: ok=%v %+v", ok, r)
	}
	if r, ok = queryOverLAN(t, l, device, "nothing.lan", 1, 2*time.Second); !ok || r.rcode != 3 {
		t.Fatalf("NXDOMAIN: ok=%v %+v", ok, r)
	}
	if hits.Load() != 0 {
		t.Fatalf("%d queries reached the upstream, local names must not be forwarded", hits.Load())
	}
	// Anything else is forwarded to the new upstream.
	if r, ok = queryOverLAN(t, l, device, "example.com", 1, 1500*time.Millisecond); !ok || r.rcode != 0 || len(r.answers) != 1 || hits.Load() != 1 {
		t.Fatalf("forwarding: ok=%v hits=%d %+v", ok, hits.Load(), r)
	}
	st := ap.Status()
	if st["ok"] != true || st["records"] != 1 || st["reservation_hosts"] != 1 || st["applies"] != 1 || st["last_apply"] == "" || st["answered_locally"].(uint64) != 4 {
		t.Fatalf("status %+v", st)
	}

	// Absent DNS section: today's behaviour (the static upstream, no local names).
	if err := ap.Apply(context.Background(), &gatewaycfg.Config{}); err != nil {
		t.Fatal(err)
	}
	if up, dom := l.EffectiveDNS(); len(up) != 1 || up[0] != "192.0.2.1" || dom != "" {
		t.Fatalf("effective DNS after reset %v %q", up, dom)
	}
}

func TestDNSApplierFailureKeepsTheOldTableAndStatusReportsIt(t *testing.T) {
	l := newLinkWith(t, baseConfig())
	ap := NewDNSApplier(l.Link)
	good := &gatewaycfg.Config{DNS: &gatewaycfg.DNS{LocalDomain: "lan", Records: recs(gatewaycfg.DNSRecord{Name: "a.lan", Type: "A", Value: "10.0.0.1"})}}
	if err := ap.Apply(context.Background(), good); err != nil {
		t.Fatal(err)
	}
	before := l.dns.table.Load()
	loop := &gatewaycfg.Config{DNS: &gatewaycfg.DNS{LocalDomain: "lan", Records: recs(
		gatewaycfg.DNSRecord{Name: "a.lan", Type: "CNAME", Value: "b.lan"}, gatewaycfg.DNSRecord{Name: "b.lan", Type: "CNAME", Value: "a.lan"})}}
	if errs := ap.Validate(loop); len(errs) == 0 {
		t.Fatal("a CNAME loop must not validate")
	}
	if err := ap.Apply(context.Background(), loop); err == nil {
		t.Fatal("a CNAME loop must not apply")
	}
	if l.dns.table.Load() != before {
		t.Fatal("a failed apply replaced the table")
	}
	st := ap.Status()
	if st["ok"] != false || !strings.Contains(st["last_error"].(string), "loop") {
		t.Fatalf("status %+v", st)
	}
	if err := ap.Apply(context.Background(), good); err != nil || ap.Status()["last_error"] != "" {
		t.Fatalf("recovery: %v %+v", err, ap.Status())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := ap.Apply(ctx, loop); err == nil {
		t.Fatal("a cancelled context must fail")
	}
}

func TestDNSLeaseHostnamesAreServed(t *testing.T) {
	cfg := baseConfig()
	l := newLinkWith(t, cfg)
	ap := NewDNSApplier(l.Link)
	if err := ap.Apply(context.Background(), &gatewaycfg.Config{DNS: &gatewaycfg.DNS{LocalDomain: "lan"}}); err != nil {
		t.Fatal(err)
	}
	// A device with a hostname takes a lease: its name resolves; releasing it drops the name.
	frame := dhcpRequest(laptopMAC, 1, netip.Addr{}, netip.Addr{})
	reply, _ := l.exchange(t, frame)
	ip, _ := dhcpOptions(reply)
	req := dhcpRequest(laptopMAC, 3, ip, server)
	req = withHostname(req, "Laptop")
	if reply, _ = l.exchange(t, req); reply == nil {
		t.Fatal("no ACK")
	}
	tb := l.dns.table.Load()
	r, ok := ask(t, tb, l.dns.leaseMap(), "laptop.lan", 1)
	if !ok || len(r.answers) != 1 || net.IP(r.answers[0].rdata).String() != ip.String() {
		t.Fatalf("lease hostname: %v %+v (ip %v)", ok, r, ip)
	}
	l.dns.dropLease(laptopMAC, ip)
	if r, _ = ask(t, tb, l.dns.leaseMap(), "laptop.lan", 1); r.rcode != 3 {
		t.Fatalf("a released lease name must be gone: %+v", r)
	}
}

// withHostname adds option 12 to a frame built by dhcpRequest (before the end option).
func withHostname(frame []byte, name string) []byte {
	end := len(frame) - 1 // the 255 option
	opt := append([]byte{12, byte(len(name))}, name...)
	out := append(append(append([]byte(nil), frame[:end]...), opt...), 255)
	ipLen := binary.BigEndian.Uint16(out[16:]) + uint16(len(opt))
	binary.BigEndian.PutUint16(out[16:], ipLen)
	binary.BigEndian.PutUint16(out[14+20+4:], binary.BigEndian.Uint16(out[14+20+4:])+uint16(len(opt)))
	binary.BigEndian.PutUint16(out[14+10:], 0)
	binary.BigEndian.PutUint16(out[14+10:], ipChecksum(out[14:34]))
	return out
}
