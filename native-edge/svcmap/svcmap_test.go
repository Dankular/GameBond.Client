package svcmap

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeNet serves canned front pages by address.
type fakeNet struct {
	mu     sync.Mutex
	pages  map[string]string // "10.78.0.11:80" -> body for GET /
	byPath map[string]string // "10.78.0.11:80" -> body for GET /webpages/index.html (defaults to pages)
	dials  int
}

func (f *fakeNet) dial(_ context.Context, _ Via, to netip.AddrPort) (net.Conn, error) {
	f.mu.Lock()
	body, ok := f.pages[to.String()]
	f.dials++
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("refused")
	}
	a, b := net.Pipe()
	go func() {
		defer b.Close()
		buf := make([]byte, 512)
		n, _ := b.Read(buf)
		if strings.Contains(string(buf[:n]), "GET /webpages/index.html") {
			f.mu.Lock()
			if alt, ok := f.byPath[to.String()]; ok {
				body = alt
			}
			f.mu.Unlock()
		}
		fmt.Fprintf(b, "HTTP/1.0 200 OK\r\nServer: lighttpd\r\n\r\n%s", body)
	}()
	return a, nil
}

func cand(ip, mac string, via Via, name string) Candidate {
	return Candidate{Addr: netip.MustParseAddr(ip), MAC: mac, Via: via, Name: name}
}

func TestFindsARouterOnADifferentSubnetAndFollowsAMove(t *testing.T) {
	fn := &fakeNet{pages: map[string]string{
		"192.168.7.1:80":  "<html><title>Archer AX73</title>AX5400 login",
		"192.168.7.20:80": "<html><title>Printer</title>",
	}}
	now := time.Unix(1_800_000_000, 0)
	cands := []Candidate{cand("192.168.7.20", "aa:00:00:00:00:20", ViaLAN, "printer"), cand("192.168.7.1", "1c:61:b4:39:88:e8", ViaLAN, "")}
	m := New(Env{Candidates: func() []Candidate { return cands }, Dial: fn.dial, Now: func() time.Time { return now }}, HomeNetRoles())
	var changes int
	m.OnChange = func(Snapshot) { changes++ }
	tg, err := m.Resolve(context.Background(), "archer")
	if err != nil || tg.Addr.String() != "192.168.7.1" || tg.Via != ViaLAN || tg.Evidence == "" {
		t.Fatal("must find the Archer by what it says, wherever it is:", tg, err)
	}
	dials := fn.dials
	if again, _ := m.Resolve(context.Background(), "archer"); again.Addr != tg.Addr || fn.dials != dials {
		t.Fatal("a fresh answer is served without probing again")
	}
	// the router renews onto another subnet entirely
	delete(fn.pages, "192.168.7.1:80")
	fn.pages["10.0.5.1:80"] = "<html><title>Archer AX73</title>"
	cands = []Candidate{cand("10.0.5.1", "1c:61:b4:39:88:e8", ViaLAN, ""), cand("192.168.7.20", "aa:00:00:00:00:20", ViaLAN, "printer")}
	now = now.Add(2 * time.Minute)
	moved, err := m.Resolve(context.Background(), "archer")
	if err != nil || moved.Addr.String() != "10.0.5.1" || moved.Previous != "192.168.7.1" {
		t.Fatal("must follow the move and remember where it was:", moved, err)
	}
	if changes < 2 {
		t.Fatal("a change is announced", changes)
	}
}

func TestUnknownAndMissingAreReportedNotGuessed(t *testing.T) {
	fn := &fakeNet{pages: map[string]string{"10.78.0.50:80": "<html><title>Camera</title>"}}
	now := time.Unix(1_800_000_000, 0)
	m := New(Env{Candidates: func() []Candidate { return []Candidate{cand("10.78.0.50", "", ViaLAN, "cam")} }, Dial: fn.dial, Now: func() time.Time { return now }}, HomeNetRoles())
	if _, err := m.Resolve(context.Background(), "devolo"); err == nil {
		t.Fatal("a camera is not a devolo")
	}
	if snap := m.Snapshot(); snap.Missing["devolo"] == "" || len(snap.Services) != 0 {
		t.Fatal(snap)
	}
	if _, err := m.Resolve(context.Background(), "nope"); err == nil {
		t.Fatal("unknown role")
	}
}

func TestDishIsRecognisedOnItsOwnSubnetAndPublicAddressesAreNeverProbed(t *testing.T) {
	fn := &fakeNet{pages: map[string]string{"192.168.100.1:9201": "", "8.8.8.8:80": "starlink archer ax73"}}
	m := New(Env{Candidates: func() []Candidate {
		return []Candidate{cand("8.8.8.8", "", ViaHost, ""), cand("192.168.100.1", "", ViaHost, "")}
	}, Dial: fn.dial}, HomeNetRoles())
	tg, err := m.Resolve(context.Background(), "dish")
	if err != nil || tg.Addr.String() != "192.168.100.1" || tg.Port != 9201 {
		t.Fatal(tg, err)
	}
	if _, err := m.Resolve(context.Background(), "archer"); err == nil {
		t.Fatal("a public address must never be probed or matched")
	}
}

func TestTPLinkRoutersAreToldApartFromTheirPages(t *testing.T) {
	stub := "<html><head><meta http-equiv=\"refresh\" content=\"0; URL=/webpages/index.html\" /></head></html>"
	fn := &fakeNet{pages: map[string]string{
		"10.9.0.1:80": stub, // the line-0 router, reached from the PC's network
		"10.9.0.9:80": stub, // the Archer, on the bridged LAN
	}}
	// the fake serves the same body for every path, so make the WR page carry its model when it is asked for index.html
	fn.byPath = map[string]string{"10.9.0.1:80": "<title>Opening...</title> TL-WR3602BEv1 "}
	now := time.Unix(1_800_000_000, 0)
	cands := []Candidate{cand("10.9.0.1", "", ViaHost, ""), cand("10.9.0.9", "1c:61:b4:39:88:e8", ViaLAN, "Archer")}
	m := New(Env{Candidates: func() []Candidate { return cands }, Dial: fn.dial, Now: func() time.Time { return now }}, HomeNetRoles())
	a, err := m.Resolve(context.Background(), "archer")
	if err != nil || a.Addr.String() != "10.9.0.9" {
		t.Fatal("the Archer is the TP-Link UI that is not the WR3602BE, on a device called Archer:", a, err)
	}
	w, err := m.Resolve(context.Background(), "wr3602be")
	if err != nil || w.Addr.String() != "10.9.0.1" || w.Via != ViaHost {
		t.Fatal("the WR3602BE names itself on the page the stub points at:", w, err)
	}
	cands = []Candidate{cand("10.9.0.1", "", ViaHost, "")}
	now = now.Add(5 * time.Minute)
	if _, err := m.Resolve(context.Background(), "archer"); err == nil {
		t.Fatal("a TP-Link UI with no Archer name, vendor or hardware address is not assumed to be the Archer")
	}
}

func TestAServiceThatIsNotFoundIsNotProbedAgainForEveryRequest(t *testing.T) {
	fn := &fakeNet{pages: map[string]string{}}
	now := time.Unix(1_800_000_000, 0)
	cands := []Candidate{cand("10.9.0.1", "", ViaHost, ""), cand("10.9.0.2", "", ViaLAN, "")}
	m := New(Env{Candidates: func() []Candidate { return cands }, Dial: fn.dial, Now: func() time.Time { return now }}, HomeNetRoles())
	for i := 0; i < 20; i++ {
		if _, err := m.Resolve(context.Background(), "wr3602be"); err == nil {
			t.Fatal("nothing answers")
		}
	}
	first := fn.dials
	if first == 0 || first > 8 {
		t.Fatal("one search for twenty requests, got dials:", first)
	}
	now = now.Add(missRetry + time.Second)
	m.Resolve(context.Background(), "wr3602be")
	if fn.dials <= first {
		t.Fatal("after the retry interval it looks again")
	}
}

func TestAMissIsRetriedSoonerWhenNewAddressesAppear(t *testing.T) {
	fn := &fakeNet{pages: map[string]string{}}
	now := time.Unix(1_800_000_000, 0)
	cands := []Candidate{cand("10.9.0.1", "", ViaHost, "")}
	m := New(Env{Candidates: func() []Candidate { return cands }, Dial: fn.dial, Now: func() time.Time { return now }}, HomeNetRoles())
	m.Resolve(context.Background(), "wr3602be")
	before := fn.dials
	now = now.Add(5 * time.Second)
	m.Resolve(context.Background(), "wr3602be")
	if fn.dials != before {
		t.Fatal("same addresses: no new search")
	}
	cands = append(cands, cand("10.9.0.7", "", ViaLAN, ""))
	now = now.Add(5 * time.Second)
	m.Resolve(context.Background(), "wr3602be")
	if fn.dials != before {
		t.Fatal("new addresses but less than 20 s since the miss: still no search")
	}
	now = now.Add(20 * time.Second)
	m.Resolve(context.Background(), "wr3602be")
	if fn.dials <= before {
		t.Fatal("new addresses and 20 s on: look again")
	}
}
