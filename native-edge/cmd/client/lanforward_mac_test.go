package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gamebond.local/nativeedge/gvisorlink"
)

func TestParseMACTarget(t *testing.T) {
	mac, port, isMAC, err := parseMACTarget("mac:8E-FC-A6-30-4F-07:443")
	if !isMAC || err != nil || mac != "8e:fc:a6:30:4f:07" || port != 443 {
		t.Fatalf("got %q %d %v %v", mac, port, isMAC, err)
	}
	if _, _, isMAC, _ := parseMACTarget("10.78.0.11:80"); isMAC {
		t.Fatal("an address target must not be a MAC target")
	}
	for _, bad := range []string{"mac:zz:443", "mac:8e:fc:a6:30:4f:07:0", "mac:8e:fc:a6:30:4f:07:99999", "mac:8e:fc:a6:30:4f:07"} {
		if _, _, isMAC, err := parseMACTarget(bad); !isMAC || err == nil {
			t.Fatalf("%q should be a MAC target with an error", bad)
		}
	}
}

func TestResolveMACFollowsTheDevice(t *testing.T) {
	const mac = "8e:fc:a6:30:4f:07"
	entries := []gvisorlink.ARPEntry{
		{IP: "10.78.0.100", MAC: mac, NIC: "lan", State: "stale", AgeSeconds: 800},
		{IP: "10.78.0.104", MAC: mac, NIC: "lan", State: "stale", AgeSeconds: 5000},
		{IP: "10.78.0.105", MAC: mac, NIC: "lan", State: "reachable", AgeSeconds: 2},
		{IP: "10.78.0.103", MAC: "", NIC: "lan", State: "incomplete"},
		{IP: "10.78.0.9", MAC: mac, NIC: "app", State: "reachable"},
		{IP: "10.78.0.11", MAC: "1c:61:b4:39:88:e8", NIC: "lan", State: "reachable"},
	}
	if a, ok := resolveMAC(entries, mac); !ok || a.String() != "10.78.0.105" {
		t.Fatalf("want .105, got %v %v", a, ok)
	}
	if a, ok := resolveMAC(entries[:2], mac); !ok || a.String() != "10.78.0.100" {
		t.Fatalf("among stale entries the freshest wins, got %v %v", a, ok)
	}
	if _, ok := resolveMAC([]gvisorlink.ARPEntry{{IP: "10.78.0.3", MAC: mac, NIC: "lan", State: "failed"}}, mac); ok {
		t.Fatal("a failed entry must never resolve")
	}
	if _, ok := resolveMAC(entries, "aa:aa:aa:aa:aa:aa"); ok {
		t.Fatal("unknown MAC must not resolve")
	}
}

func TestStartLANForwardsWiresMACTargets(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	dir := t.TempDir()
	line := addr + "=mac:8e:fc:a6:30:4f:07:443\n"
	if err := os.WriteFile(filepath.Join(dir, "lan-forward.txt"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	old := neighborEntries
	neighborEntries = func(*gvisorlink.Link) []gvisorlink.ARPEntry { return nil } // the device has no live address
	oldDHCP := dhcpView
	dhcpView = func(*gvisorlink.Link) gvisorlink.DHCPView { return gvisorlink.DHCPView{} }
	defer func() { neighborEntries, dhcpView = old, oldDHCP }()

	var mu sync.Mutex
	var logs []string
	logf := func(f string, a ...any) { mu.Lock(); logs = append(logs, fmt.Sprintf(f, a...)); mu.Unlock() }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startLANForwards(ctx, nil, dir, logf)

	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "resolved by MAC at connect time") {
		t.Fatalf("the MAC line was not wired into a listener; log: %q", joined)
	}
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("forward is not listening: %v", err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	reply, _ := io.ReadAll(c)
	if !strings.Contains(string(reply), "502") || !strings.Contains(string(reply), "no known address") {
		t.Fatalf("want a 502 for an unknown MAC, got %q", reply)
	}
}

func TestCandidateAddrsOrderAndDedupe(t *testing.T) {
	const mac = "8e:fc:a6:30:4f:07"
	arp := []gvisorlink.ARPEntry{
		{IP: "10.78.0.100", MAC: mac, NIC: "lan", State: "stale", AgeSeconds: 800},
		{IP: "10.78.0.104", MAC: mac, NIC: "lan", State: "reachable", AgeSeconds: 14},
		{IP: "10.78.0.106", MAC: mac, NIC: "lan", State: "failed"},
	}
	dhcp := gvisorlink.DHCPView{
		Reservations: []gvisorlink.ReservationRow{{MAC: "8E:FC:A6:30:4F:07", IP: "10.78.0.105"}},
		Leases: []gvisorlink.LeaseRow{
			{MAC: mac, IP: "10.78.0.100", Issued: 5}, // already listed from the neighbor table
			{MAC: mac, IP: "10.78.0.107", Issued: 9},
			{MAC: "aa:aa:aa:aa:aa:aa", IP: "10.78.0.200", Issued: 99},
		},
	}
	var got []string
	for _, a := range candidateAddrs(arp, dhcp, mac) {
		got = append(got, a.String())
	}
	want := []string{"10.78.0.104", "10.78.0.100", "10.78.0.105", "10.78.0.107"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("want %v, got %v", want, got)
	}
	if len(candidateAddrs(nil, gvisorlink.DHCPView{}, mac)) != 0 {
		t.Fatal("nothing known must give no candidates")
	}
}
