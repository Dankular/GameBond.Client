package gvisorlink

import (
	"encoding/json"
	"sync"
	"testing"
)

func ethFrame(et uint16, tags []uint16, l3 []byte) []byte {
	f := []byte{1, 2, 3, 4, 5, 6, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	for _, tag := range tags {
		f = append(f, byte(tag>>8), byte(tag), 0, 5) // outer TPID, TCI is 0x0005 for the first, simplified
	}
	// Rewrite so each TPID is followed by a TCI and the next ethertype: build explicitly.
	f = f[:12]
	chain := append(append([]uint16{}, tags...), et)
	for i, t := range chain {
		f = append(f, byte(t>>8), byte(t))
		if i < len(tags) {
			f = append(f, 0, 7) // TCI
		}
	}
	return append(f, l3...)
}

func ipv6ICMP(typ byte) []byte {
	p := make([]byte, 48)
	p[0] = 0x60
	p[6] = 58
	p[40] = typ
	return p
}

func TestParseEtherType(t *testing.T) {
	cases := []struct {
		name string
		f    []byte
		et   uint16
		off  int
		ok   bool
	}{
		{"untagged", ethFrame(0x86dd, nil, make([]byte, 40)), 0x86dd, 14, true},
		{"single", ethFrame(0x88cc, []uint16{0x8100}, make([]byte, 4)), 0x88cc, 18, true},
		{"double", ethFrame(0x0842, []uint16{0x88a8, 0x8100}, make([]byte, 4)), 0x0842, 22, true},
		{"triple stops", ethFrame(0x0842, []uint16{0x88a8, 0x8100, 0x8100}, make([]byte, 4)), 0x8100, 22, true},
		{"short", make([]byte, 13), 0, 0, false},
		{"truncated tag", ethFrame(0x0800, []uint16{0x8100}, nil)[:16], 0, 0, false},
	}
	for _, c := range cases {
		et, off, ok := parseEtherType(c.f)
		if et != c.et || off != c.off || ok != c.ok {
			t.Errorf("%s: got %#x %d %v want %#x %d %v", c.name, et, off, ok, c.et, c.off, c.ok)
		}
	}
}

func TestEthStatsSkipsIPv4AndARP(t *testing.T) {
	var e ethStats
	e.noteFrame(bondNIC, false, ethFrame(0x0800, nil, make([]byte, 20)))
	e.noteFrame(bondNIC, false, ethFrame(0x0806, nil, make([]byte, 28)))
	e.noteFrame(bondNIC, true, ethFrame(0x0800, []uint16{0x8100, 0x88a8}, make([]byte, 20)))
	e.noteFrame(99, false, ethFrame(0x86dd, nil, make([]byte, 40)))
	e.noteFrame(bondNIC, false, make([]byte, 5))
	types, icmp := e.snapshot()
	if len(types) != 0 || len(icmp) != 0 {
		t.Fatalf("expected empty, got %v %v", types, icmp)
	}
}

func TestEthStatsCountsDirectionsAndMAC(t *testing.T) {
	var e ethStats
	e.noteFrame(bondNIC, false, ethFrame(0x86dd, nil, make([]byte, 40)))
	e.noteFrame(bondNIC, false, ethFrame(0x86dd, []uint16{0x8100}, make([]byte, 40)))
	e.noteFrame(bondNIC, true, ethFrame(0x88cc, []uint16{0x8100, 0x8100}, make([]byte, 10)))
	types, _ := e.snapshot()
	rows := types["bond"]
	if len(rows) != 2 || rows[0].EtherType != "0x86dd" || rows[0].Name != "IPv6" || rows[0].Rx != 2 || rows[0].Tx != 0 {
		t.Fatalf("rows %+v", rows)
	}
	if rows[0].LastMAC != "aa:bb:cc:dd:ee:ff" || rows[0].LastSeen == 0 {
		t.Fatalf("mac/seen %+v", rows[0])
	}
	if rows[1].EtherType != "0x88cc" || rows[1].Name != "LLDP" || rows[1].Tx != 1 {
		t.Fatalf("row1 %+v", rows[1])
	}
	if _, ok := types["app"]; ok {
		t.Fatal("app must be absent")
	}
}

func TestEthStatsICMPv6(t *testing.T) {
	var e ethStats
	for _, typ := range []byte{135, 135, 136, 133, 134, 143, 200} {
		e.noteFrame(bondNIC, false, ethFrame(0x86dd, nil, ipv6ICMP(typ)))
	}
	e.noteFrame(bondNIC, true, ethFrame(0x86dd, nil, ipv6ICMP(135)))
	notICMP := ipv6ICMP(135)
	notICMP[6] = 17
	e.noteFrame(bondNIC, false, ethFrame(0x86dd, nil, notICMP))
	e.noteFrame(bondNIC, false, ethFrame(0x86dd, nil, ipv6ICMP(135)[:41])) // too short for the type byte? 41 bytes holds it
	_, icmp := e.snapshot()
	m := icmp["bond"]
	want := map[string]uint64{"neighbor_solicit": 4, "neighbor_advert": 1, "router_solicit": 1, "router_advert": 1, "mldv2_report": 1, "other": 1}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %d want %d (%v)", k, m[k], v, m)
		}
	}
	if len(m) != len(want) {
		t.Errorf("extra keys %v", m)
	}
	// A truncated IPv6 header is counted as IPv6 but not classified.
	var e2 ethStats
	e2.noteFrame(bondNIC, false, ethFrame(0x86dd, nil, make([]byte, 30)))
	if ty, ic := e2.snapshot(); len(ic) != 0 || ty["bond"][0].Rx != 1 {
		t.Fatalf("%v %v", ty, ic)
	}
}

func TestEthStatsCapAndOverflow(t *testing.T) {
	var e ethStats
	for i := 0; i < MaxEtherTypesPerNIC+10; i++ {
		e.noteFrame(lanNIC, false, ethFrame(uint16(0x9000+i), nil, make([]byte, 4)))
	}
	// A known one keeps counting after the cap, and overflow counts both directions.
	e.noteFrame(lanNIC, true, ethFrame(0x9000, nil, make([]byte, 4)))
	e.noteFrame(lanNIC, true, ethFrame(0xfff0, nil, make([]byte, 4)))
	types, _ := e.snapshot()
	rows := types["lan"]
	if len(rows) != MaxEtherTypesPerNIC+1 {
		t.Fatalf("rows %d", len(rows))
	}
	last := rows[len(rows)-1]
	if last.EtherType != "other" || last.Rx != 10 || last.Tx != 1 {
		t.Fatalf("other %+v", last)
	}
	if rows[0].EtherType != "0x9000" || rows[0].Rx != 1 || rows[0].Tx != 1 {
		t.Fatalf("first %+v", rows[0])
	}
	if rows[0].Name != "unknown" {
		t.Fatalf("name %q", rows[0].Name)
	}
}

func TestEtherTypeNames(t *testing.T) {
	for et, n := range map[uint16]string{0x86dd: "IPv6", 0x88cc: "LLDP", 0x8100: "VLAN", 0x88a8: "QinQ", 0x8863: "PPPoE discovery",
		0x8864: "PPPoE session", 0x0842: "WoL", 0x888e: "EAPOL", 0x22f0: "AVB", 0x1234: "unknown"} {
		if EtherTypeName(et) != n {
			t.Errorf("%#x = %q want %q", et, EtherTypeName(et), n)
		}
	}
}

func TestEthStatsConcurrent(t *testing.T) {
	var e ethStats
	frames := [][]byte{ethFrame(0x86dd, nil, ipv6ICMP(135)), ethFrame(0x88cc, []uint16{0x8100}, make([]byte, 8)), ethFrame(0x0800, nil, make([]byte, 20))}
	const workers, per = 8, 5000
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var snaps sync.WaitGroup
	snaps.Add(1)
	go func() {
		defer snaps.Done()
		for {
			select {
			case <-stop:
				return
			default:
				ty, ic := e.snapshot()
				if _, err := json.Marshal(map[string]any{"a": ty, "b": ic}); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				e.noteFrame(bondNIC, w%2 == 0, frames[i%len(frames)])
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	snaps.Wait()
	ty, ic := e.snapshot()
	var total uint64
	for _, r := range ty["bond"] {
		total += r.Rx + r.Tx
	}
	// i%3 in {0,1} are counted: per worker, count of those among 0..per-1.
	perWorker := uint64(0)
	for i := 0; i < per; i++ {
		if i%3 != 2 {
			perWorker++
		}
	}
	if total != perWorker*workers {
		t.Fatalf("total %d want %d", total, perWorker*workers)
	}
	n := uint64(0)
	for i := 0; i < per; i++ {
		if i%3 == 0 {
			n++
		}
	}
	if ic["bond"]["neighbor_solicit"] != n*workers {
		t.Fatalf("ns %d want %d", ic["bond"]["neighbor_solicit"], n*workers)
	}
}

func TestEthStatsHotPathNoAllocs(t *testing.T) {
	var e ethStats
	v4 := ethFrame(0x0800, nil, make([]byte, 20))
	v6 := ethFrame(0x86dd, nil, ipv6ICMP(135))
	tagged := ethFrame(0x88cc, []uint16{0x8100, 0x88a8}, make([]byte, 8))
	e.noteFrame(bondNIC, false, v6) // create entries first
	e.noteFrame(bondNIC, false, tagged)
	if n := testing.AllocsPerRun(1000, func() {
		e.noteFrame(bondNIC, false, v4)
		e.noteFrame(bondNIC, false, v6)
		e.noteFrame(bondNIC, true, tagged)
	}); n != 0 {
		t.Fatalf("allocs per run: %v", n)
	}
	// Overflow path too.
	var o ethStats
	for i := 0; i < MaxEtherTypesPerNIC; i++ {
		o.noteFrame(appNIC, false, ethFrame(uint16(0x9000+i), nil, make([]byte, 4)))
	}
	over := ethFrame(0xabcd, nil, make([]byte, 4))
	if n := testing.AllocsPerRun(1000, func() { o.noteFrame(appNIC, true, over) }); n != 0 {
		t.Fatalf("overflow allocs: %v", n)
	}
}

func TestStatsViewExposesEtherTypes(t *testing.T) {
	l := viewLink(t, nil)
	l.eth.noteFrame(bondNIC, false, ethFrame(0x86dd, nil, ipv6ICMP(135)))
	s := l.View().Stats()
	if rows := s.EtherTypes["bond"]; len(rows) != 1 || rows[0].EtherType != "0x86dd" || rows[0].Rx != 1 {
		t.Fatalf("ethertypes %+v", s.EtherTypes)
	}
	body, err := json.Marshal(l.View().Document(4))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Stats struct {
			EtherTypes map[string][]map[string]any   `json:"ethertypes"`
			IPv6ICMP   map[string]map[string]float64 `json:"ipv6_icmp"`
			IP         map[string]uint64             `json:"ip"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Stats.EtherTypes["bond"][0]["name"] != "IPv6" || doc.Stats.IPv6ICMP["bond"]["neighbor_solicit"] != 1 || len(doc.Stats.IP) == 0 {
		t.Fatalf("published stats %s", body)
	}
	// Empty stacks must still marshal as objects, not null.
	empty := viewLink(t, nil).View().Stats()
	b, _ := json.Marshal(empty)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	if string(m["ethertypes"]) != "{}" || string(m["ipv6_icmp"]) != "{}" {
		t.Fatalf("empty shape %s %s", m["ethertypes"], m["ipv6_icmp"])
	}
}
