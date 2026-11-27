package publicip

import (
	"bufio"
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"gamebond.local/nativeedge/uplink"
)

func TestParseTrace(t *testing.T) {
	a, err := parseTrace(bufio.NewScanner(strings.NewReader("fl=1\nh=1.1.1.1\nip=203.0.113.7\nts=1\n")))
	if err != nil || a.String() != "203.0.113.7" {
		t.Fatalf("got %v %v", a, err)
	}
	if _, err := parseTrace(bufio.NewScanner(strings.NewReader("nothing here\n"))); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestEachLineGetsItsOwnAddressAndUnavailableLinesAreMarked(t *testing.T) {
	p := New(3)
	p.fetch = func(_ context.Context, s uplink.Spec) (netip.Addr, error) {
		if s.Addr == netip.MustParseAddr("192.168.1.5") {
			return netip.MustParseAddr("198.51.100.1"), nil
		}
		return netip.Addr{}, errors.New("timeout")
	}
	p.SetSpecs([]uplink.Spec{
		{Addr: netip.MustParseAddr("192.168.1.5")},
		{Addr: netip.MustParseAddr("172.20.10.3")},
		{Addr: netip.MustParseAddr("10.0.0.2")},
	}, []bool{true, true, false})
	p.pass(context.Background())
	got := p.Snapshot()
	if got[0].IP != "198.51.100.1" || got[0].Checked == 0 || got[0].Error != "" {
		t.Fatalf("line 0: %+v", got[0])
	}
	if got[1].IP != "" || got[1].Error != "timeout" {
		t.Fatalf("line 1: %+v", got[1])
	}
	if got[2].IP != "" || got[2].Error == "" {
		t.Fatalf("line 2: %+v", got[2])
	}
}

func TestChangedAdapterIsReprobedAndStaleAnswerDropped(t *testing.T) {
	p := New(1)
	n := 0
	p.fetch = func(_ context.Context, s uplink.Spec) (netip.Addr, error) {
		n++
		return netip.MustParseAddr("198.51.100.9"), nil
	}
	p.SetSpecs([]uplink.Spec{{Addr: netip.MustParseAddr("192.168.1.5")}}, nil)
	p.pass(context.Background())
	p.pass(context.Background()) // unchanged and fresh: no second lookup
	if n != 1 {
		t.Fatalf("lookups = %d, want 1", n)
	}
	p.SetSpecs([]uplink.Spec{{Addr: netip.MustParseAddr("192.168.2.9")}}, nil)
	p.pass(context.Background())
	if n != 2 || p.Snapshot()[0].LocalAddr != "192.168.2.9" {
		t.Fatalf("lookups = %d, info %+v", n, p.Snapshot()[0])
	}
	_ = time.Second
}
