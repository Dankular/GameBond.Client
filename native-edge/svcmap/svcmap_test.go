package svcmap

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

// fakeNet serves canned front pages by address.
type fakeNet struct {
	mu    sync.Mutex
	pages map[string]string // "10.78.0.11:80" -> body
	dials int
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
		b.Read(buf)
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
