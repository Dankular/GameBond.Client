package lan

import (
	"net/netip"
	"testing"
	"time"
)

func reconfigServer(t *testing.T) (*DHCPServer, *PoolLeaseTable) {
	t.Helper()
	leases := OpenPoolLeaseTable("")
	n := NetworkConfig{Name: "n", Prefix: netip.MustParsePrefix("10.5.0.1/24"), ServerID: netip.MustParseAddr("10.5.0.2"),
		DHCP: &DHCPPoolConfig{Start: netip.MustParseAddr("10.5.0.100"), End: netip.MustParseAddr("10.5.0.110"), LeaseSeconds: 600}}
	s, err := NewDHCPServer(n, [6]byte{2, 0, 0, 0, 0, 9}, leases, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return s, leases
}

func TestReconfigureRejectsBadInputWithoutChangingAnything(t *testing.T) {
	s, _ := reconfigServer(t)
	ok := DHCPReconfig{Start: netip.MustParseAddr("10.5.0.120"), End: netip.MustParseAddr("10.5.0.130"), Reservations: []Reservation{{MAC: [6]byte{2, 1, 1, 1, 1, 1}, IP: netip.MustParseAddr("10.5.0.50")}}}
	for name, r := range map[string]DHCPReconfig{
		"range outside":   {Start: netip.MustParseAddr("10.6.0.1"), End: netip.MustParseAddr("10.6.0.9")},
		"range gateway":   {Start: netip.MustParseAddr("10.5.0.1"), End: netip.MustParseAddr("10.5.0.9")},
		"range serverid":  {Start: netip.MustParseAddr("10.5.0.2"), End: netip.MustParseAddr("10.5.0.9")},
		"range broadcast": {Start: netip.MustParseAddr("10.5.0.250"), End: netip.MustParseAddr("10.5.0.255")},
		"bad lease":       {Start: ok.Start, End: ok.End, LeaseSeconds: -1},
		"res gateway":     {Start: ok.Start, End: ok.End, Reservations: []Reservation{{MAC: [6]byte{2, 1, 1, 1, 1, 1}, IP: netip.MustParseAddr("10.5.0.1")}}},
		"res multicast":   {Start: ok.Start, End: ok.End, Reservations: []Reservation{{MAC: [6]byte{1, 1, 1, 1, 1, 1}, IP: netip.MustParseAddr("10.5.0.5")}}},
		"res dup mac": {Start: ok.Start, End: ok.End, Reservations: []Reservation{{MAC: [6]byte{2, 1, 1, 1, 1, 1}, IP: netip.MustParseAddr("10.5.0.5")},
			{MAC: [6]byte{2, 1, 1, 1, 1, 1}, IP: netip.MustParseAddr("10.5.0.6")}}},
		"res dup ip": {Start: ok.Start, End: ok.End, Reservations: []Reservation{{MAC: [6]byte{2, 1, 1, 1, 1, 1}, IP: netip.MustParseAddr("10.5.0.5")},
			{MAC: [6]byte{2, 1, 1, 1, 1, 2}, IP: netip.MustParseAddr("10.5.0.5")}}},
	} {
		if _, err := s.Reconfigure(r); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if c := s.Config(); c.DHCP.Start != netip.MustParseAddr("10.5.0.100") || len(c.DHCP.Reservations) != 0 || c.DHCP.LeaseSeconds != 600 {
			t.Fatalf("%s: a rejected reconfigure changed the server: %+v", name, c.DHCP)
		}
	}
	if _, err := s.Reconfigure(ok); err != nil {
		t.Fatal(err)
	}
	if c := s.Config(); c.DHCP.Start != ok.Start || c.DHCP.LeaseSeconds != 600 || len(c.DHCP.Reservations) != 1 {
		t.Fatalf("applied config %+v (zero lease time must keep the current value)", c.DHCP)
	}
}

func TestReconfigureReleasesOnlyConflictingLeases(t *testing.T) {
	s, leases := reconfigServer(t)
	a, b, c := [6]byte{2, 0, 0, 0, 0, 1}, [6]byte{2, 0, 0, 0, 0, 2}, [6]byte{2, 0, 0, 0, 0, 3}
	exp := time.Now().Add(time.Hour)
	leases.Put(PoolLease{Network: "n", IP: netip.MustParseAddr("10.5.0.101"), MAC: a, Granted: time.Now(), Expires: exp})
	leases.Put(PoolLease{Network: "n", IP: netip.MustParseAddr("10.5.0.102"), MAC: b, Granted: time.Now(), Expires: exp})
	leases.Put(PoolLease{Network: "n", IP: netip.MustParseAddr("10.5.0.103"), MAC: c, Granted: time.Now(), Expires: exp})
	var told []netip.Addr
	s.SetObserver(DHCPObserver{Release: func(_ [6]byte, ip netip.Addr) { told = append(told, ip) }})
	released, err := s.Reconfigure(DHCPReconfig{Start: netip.MustParseAddr("10.5.0.100"), End: netip.MustParseAddr("10.5.0.110"), Reservations: []Reservation{
		{MAC: [6]byte{2, 9, 9, 9, 9, 9}, IP: netip.MustParseAddr("10.5.0.101")}, // another device reserved a's address
		{MAC: c, IP: netip.MustParseAddr("10.5.0.103")},                         // c's own reservation: untouched
	}})
	if err != nil || len(released) != 1 || released[0].MAC != a || len(told) != 1 || told[0] != netip.MustParseAddr("10.5.0.101") {
		t.Fatalf("released %+v told %v err %v", released, told, err)
	}
	if _, ok := leases.GetByMAC("n", a); ok {
		t.Fatal("the conflicting lease is still held")
	}
	if _, ok := leases.GetByMAC("n", b); !ok {
		t.Fatal("an unrelated lease was released")
	}
	if _, ok := leases.GetByMAC("n", c); !ok {
		t.Fatal("a lease at its own reserved address was released")
	}
}
