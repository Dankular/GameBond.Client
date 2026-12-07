package main

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func ipFrame(src, dst [4]byte, proto byte) []byte {
	f := make([]byte, 14+28)
	f[0] = 0x02
	f[12], f[13] = 0x08, 0x00
	p := f[14:]
	p[0], p[9] = 0x45, proto
	binary.BigEndian.PutUint16(p[2:], 28)
	copy(p[12:], src[:])
	copy(p[16:], dst[:])
	return f
}

func TestLocalExitMatchesOnlyListedDevicesLeavingTheLAN(t *testing.T) {
	x := testExit(&exitRules{devices: map[netip.Addr]bool{netip.MustParseAddr("10.78.0.105"): true}, lan: netip.MustParsePrefix("10.78.0.0/24")})
	dev := [4]byte{10, 78, 0, 105}
	cases := []struct {
		name  string
		frame []byte
		want  bool
	}{
		{"tcp to internet", ipFrame(dev, [4]byte{1, 1, 1, 1}, 6), true},
		{"udp to internet", ipFrame(dev, [4]byte{8, 8, 8, 8}, 17), true},
		{"icmp stays on the tunnel", ipFrame(dev, [4]byte{1, 1, 1, 1}, 1), false},
		{"lan peer stays", ipFrame(dev, [4]byte{10, 78, 0, 11}, 6), false},
		{"gateway dns stays", ipFrame(dev, [4]byte{10, 78, 0, 1}, 17), false},
		{"multicast stays", ipFrame(dev, [4]byte{224, 0, 0, 251}, 17), false},
		{"other device stays", ipFrame([4]byte{10, 78, 0, 106}, [4]byte{1, 1, 1, 1}, 6), false},
	}
	for _, c := range cases {
		if _, _, ok := x.match(c.frame); ok != c.want {
			t.Errorf("%s: match=%v want %v", c.name, ok, c.want)
		}
	}
}

func TestParseLocalExit(t *testing.T) {
	if c, err := parseLocalExit(nil); c != nil || err != nil {
		t.Fatal("absent section must disable the feature")
	}
	if c, _ := parseLocalExit([]byte(`{"devices":[]}`)); c != nil {
		t.Fatal("no devices must disable the feature")
	}
	if _, err := parseLocalExit([]byte(`{"devices":["nope"]}`)); err == nil {
		t.Fatal("bad address accepted")
	}
	if c, err := parseLocalExit([]byte(`{"devices":["10.78.0.105"],"uplink_index":0}`)); err != nil || c == nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

func dnsPayload(t *testing.T, name string, response bool, addr [4]byte, ttl uint32) []byte {
	t.Helper()
	n := dnsmessage.MustNewName(name)
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{Response: response})
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	b.Question(dnsmessage.Question{Name: n, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
	if response {
		b.StartAnswers()
		b.AResource(dnsmessage.ResourceHeader{Name: n, Class: dnsmessage.ClassINET, TTL: ttl}, dnsmessage.AResource{A: addr})
	}
	out, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func udpFrame(src, dst [4]byte, dport uint16, payload []byte) []byte {
	f := make([]byte, 14+20+8+len(payload))
	f[0] = 0x02
	f[12], f[13] = 0x08, 0x00
	p := f[14:]
	p[0], p[9] = 0x45, 17
	binary.BigEndian.PutUint16(p[2:], uint16(20+8+len(payload)))
	copy(p[12:], src[:])
	copy(p[16:], dst[:])
	binary.BigEndian.PutUint16(p[22:], dport)
	copy(p[28:], payload)
	return f
}

func TestSiteRulesSendOnlyMatchingNamesAndTheirAddressesLocally(t *testing.T) {
	x := testExit(&exitRules{devices: map[netip.Addr]bool{}, lan: netip.MustParsePrefix("10.78.0.0/24"),
		sites: newSiteRules([]string{"disneyplus.com", "bamgrid.com"}), domainDevices: map[netip.Addr]bool{}})
	dev, gw := [4]byte{10, 78, 0, 120}, [4]byte{10, 78, 0, 1}
	site := [4]byte{23, 1, 2, 3}
	other := [4]byte{93, 184, 216, 34}

	if _, _, ok := x.match(udpFrame(dev, gw, 53, dnsPayload(t, "example.com.", false, [4]byte{}, 0))); ok {
		t.Fatal("a lookup for an unlisted name must stay on the exit nodes")
	}
	if _, _, ok := x.match(udpFrame(dev, gw, 53, dnsPayload(t, "www.disneyplus.com.", false, [4]byte{}, 0))); !ok {
		t.Fatal("a lookup for a listed site must be diverted")
	}
	if _, _, ok := x.match(ipFrame(dev, site, 6)); ok {
		t.Fatal("an address not yet learned must stay on the exit nodes")
	}
	if n := x.rules.Load().sites.learn(dnsPayload(t, "disney.bamgrid.com.", true, site, 30), time.Now()); n != 1 {
		t.Fatalf("learned %d addresses", n)
	}
	if n := x.rules.Load().sites.learn(dnsPayload(t, "example.com.", true, other, 30), time.Now()); n != 0 {
		t.Fatal("answers for an unlisted name must not be learned")
	}
	if _, _, ok := x.match(ipFrame(dev, site, 6)); !ok {
		t.Fatal("a learned address must be reached locally")
	}
	if _, _, ok := x.match(ipFrame(dev, other, 6)); ok {
		t.Fatal("any other address must stay on the exit nodes")
	}
	x.rules.Load().domainDevices[netip.MustParseAddr("10.78.0.121")] = true
	if _, _, ok := x.match(ipFrame(dev, site, 6)); ok {
		t.Fatal("a device outside domain_devices must stay on the exit nodes")
	}
}

func TestSiteAddressesExpire(t *testing.T) {
	r := newSiteRules([]string{"disneyplus.com"})
	now := time.Now()
	r.learn(dnsPayload(t, "disneyplus.com.", true, [4]byte{23, 1, 2, 3}, 1), now)
	if !r.has(netip.MustParseAddr("23.1.2.3"), now.Add(time.Minute)) {
		t.Fatal("a short TTL must still hold for the minimum window")
	}
	if r.has(netip.MustParseAddr("23.1.2.3"), now.Add(siteMinTTL+time.Second)) {
		t.Fatal("address did not expire")
	}
}

func testExit(r *exitRules) *localExit {
	x := &localExit{macs: map[netip.Addr][2][6]byte{}}
	x.rules.Store(r)
	return x
}
