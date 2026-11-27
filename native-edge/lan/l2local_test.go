package lan

import (
	"bytes"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestLocalCountersAppearInBridgeStats(t *testing.T) {
	var logged []string
	c := NewLocalCounters(func(format string, args ...any) { logged = append(logged, format) })
	b, _, queued := newTestL2Bridge(t, L2BridgeConfig{Name: "ps5"})
	b.SetLocalCounters(c)
	// A handler that consumes the frame and answers nothing: the case that used to be invisible.
	b.SetLocalHandler(func(frame []byte) ([]byte, bool) {
		var mac [6]byte
		copy(mac[:], frame[6:12])
		c.Unanswered("test_reason", mac)
		return nil, true
	})
	b.FromAdapter(l2frame(0x20, 0x10, 0x0800, 60))
	if len(*queued) != 0 {
		t.Fatal("a consumed frame must not be forwarded")
	}
	st := b.Stats()
	if st["local_handled"].(uint64) != 1 || st["local_unanswered"].(uint64) != 1 {
		t.Fatalf("stats %v", st)
	}
	if r := st["local_unanswered_reasons"].(map[string]uint64); r["test_reason"] != 1 {
		t.Fatalf("reasons %v", r)
	}
	if d := st["dhcp"].(map[string]uint64); d["discover"] != 0 || d["nak"] != 0 {
		t.Fatalf("dhcp counters must be present and zero: %v", d)
	}
	recent := st["local_unanswered_recent"].([]UnansweredFrame)
	if len(recent) != 1 || recent[0].MAC != "02:00:00:00:00:10" || recent[0].Reason != "test_reason" {
		t.Fatalf("recent %+v", recent)
	}
	if len(logged) != 1 {
		t.Fatalf("first occurrence must be logged, got %v", logged)
	}
	for i := 0; i < 7; i++ { // counts 2..8 log at 2, 4 and 8 only
		c.Unanswered("test_reason", [6]byte{})
	}
	if len(logged) != 4 {
		t.Fatalf("log must back off exponentially, got %d lines", len(logged))
	}
}

func TestDHCPServerNAKsWhenNothingIsLeftOnlyWhenAsked(t *testing.T) {
	mk := func(nak bool) *DHCPServer {
		pool := &DHCPPoolConfig{Start: netip.MustParseAddr("10.0.0.100"), End: netip.MustParseAddr("10.0.0.100"), LeaseSeconds: 60}
		s, err := NewDHCPServer(NetworkConfig{Name: "n", Prefix: netip.MustParsePrefix("10.0.0.1/24"), DHCP: pool}, [6]byte{2, 0, 0, 0, 0, 9}, OpenPoolLeaseTable(""), time.Now)
		if err != nil {
			t.Fatal(err)
		}
		s.SetNAKOnExhaustion(nak)
		return s
	}
	discover := func(mac [6]byte) []byte {
		b := make([]byte, 240)
		b[0], b[1], b[2] = 1, 1, 6
		copy(b[28:34], mac[:])
		copy(b[236:240], []byte{0x63, 0x82, 0x53, 0x63})
		return append(b, 53, 1, 1, 255)
	}
	zero := netip.AddrFrom4([4]byte{})
	a, c := [6]byte{2, 0, 0, 0, 0, 1}, [6]byte{2, 0, 0, 0, 0, 2}
	for _, nak := range []bool{false, true} {
		s := mk(nak)
		offer, _, reason := s.HandleMessageReason(a, zero, discover(a))
		if offer == nil || reason != "" {
			t.Fatalf("nak=%v: first device must get an offer", nak)
		}
		// Take the address for real so the pool is empty.
		req := append(discover(a)[:240], 53, 1, 3, 50, 4, 10, 0, 0, 100, 255)
		if ack, _, _ := s.HandleMessageReason(a, zero, req); ack == nil {
			t.Fatalf("nak=%v: no ack", nak)
		}
		reply, handled, reason := s.HandleMessageReason(c, zero, discover(c))
		if !handled {
			t.Fatal("must be handled")
		}
		if nak {
			if reply == nil || reply[240+2] != 6 || reason != "" {
				t.Fatalf("expected a NAK, got %v %q", reply, reason)
			}
			if s.Stats().Naks != 1 || s.Stats().Exhausted != 1 {
				t.Fatalf("stats %+v", s.Stats())
			}
		} else if reply != nil || !strings.Contains(reason, "exhausted") {
			t.Fatalf("legacy behaviour must stay silent with a reason: %v %q", reply, reason)
		}
	}
}

func dhcpTestMsg(mac [6]byte, kind byte, ciaddr [4]byte, extra ...byte) []byte {
	b := make([]byte, 240)
	b[0], b[1], b[2] = 1, 1, 6
	copy(b[12:16], ciaddr[:])
	copy(b[28:34], mac[:])
	copy(b[236:240], []byte{0x63, 0x82, 0x53, 0x63})
	b = append(b, 53, 1, kind)
	b = append(b, extra...)
	return append(b, 255)
}

func TestDHCPDeclineHoldsTheAddressAndIsNotUnanswered(t *testing.T) {
	pool := &DHCPPoolConfig{Start: netip.MustParseAddr("10.0.0.100"), End: netip.MustParseAddr("10.0.0.101"), LeaseSeconds: 60}
	now := time.Now()
	s, err := NewDHCPServer(NetworkConfig{Name: "n", Prefix: netip.MustParsePrefix("10.0.0.1/24"), DHCP: pool}, [6]byte{2, 0, 0, 0, 0, 9}, OpenPoolLeaseTable(""), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	zero := netip.AddrFrom4([4]byte{})
	a, b := [6]byte{2, 0, 0, 0, 0, 1}, [6]byte{2, 0, 0, 0, 0, 2}
	offer, _, _ := s.HandleMessageReason(a, zero, dhcpTestMsg(a, 1, [4]byte{}))
	if offer == nil || netip.AddrFrom4([4]byte(offer[16:20])) != netip.MustParseAddr("10.0.0.100") {
		t.Fatalf("first offer: %v", offer)
	}
	reply, handled, reason := s.HandleMessageReason(a, zero, dhcpTestMsg(a, 4, [4]byte{}, 50, 4, 10, 0, 0, 100))
	if reply != nil || !handled || reason != "" {
		t.Fatalf("a DECLINE is handled with no reply and no unanswered reason: %v %v %q", reply, handled, reason)
	}
	if s.Stats().Declines != 1 {
		t.Fatalf("declines = %d", s.Stats().Declines)
	}
	next, _, _ := s.HandleMessageReason(b, zero, dhcpTestMsg(b, 1, [4]byte{}))
	if next == nil || netip.AddrFrom4([4]byte(next[16:20])) != netip.MustParseAddr("10.0.0.101") {
		t.Fatalf("a declined address must not be offered again: %v", next)
	}
	now = now.Add(declineHold + time.Second)
	again, _, _ := s.HandleMessageReason(a, zero, dhcpTestMsg(a, 1, [4]byte{}))
	if again == nil || netip.AddrFrom4([4]byte(again[16:20])) != netip.MustParseAddr("10.0.0.100") {
		t.Fatalf("the address returns to the pool after the hold: %v", again)
	}
}

func TestDHCPInformGetsConfigurationWithoutALease(t *testing.T) {
	pool := &DHCPPoolConfig{Start: netip.MustParseAddr("10.0.0.100"), End: netip.MustParseAddr("10.0.0.110"), LeaseSeconds: 60, DNS: []netip.Addr{netip.MustParseAddr("1.1.1.1")}}
	s, err := NewDHCPServer(NetworkConfig{Name: "n", Prefix: netip.MustParsePrefix("10.0.0.1/24"), DHCP: pool}, [6]byte{2, 0, 0, 0, 0, 9}, OpenPoolLeaseTable(""), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	a := [6]byte{2, 0, 0, 0, 0, 1}
	reply, handled, reason := s.HandleMessageReason(a, netip.MustParseAddr("10.0.0.50"), dhcpTestMsg(a, 8, [4]byte{10, 0, 0, 50}))
	if reply == nil || !handled || reason != "" {
		t.Fatalf("INFORM must be answered: %v %v %q", reply, handled, reason)
	}
	if reply[240+2] != 5 {
		t.Fatalf("expected ACK, got type %d", reply[240+2])
	}
	if !bytes.Equal(reply[16:20], []byte{0, 0, 0, 0}) || !bytes.Equal(reply[12:16], []byte{10, 0, 0, 50}) {
		t.Fatalf("yiaddr must be zero and ciaddr echoed: %v %v", reply[16:20], reply[12:16])
	}
	options, _ := parseDHCPOptions(reply[240:])
	if len(options[51]) != 0 {
		t.Fatal("an INFORM ACK must not carry a lease time")
	}
	if len(options[6]) != 4 {
		t.Fatalf("DNS option missing: %v", options[6])
	}
	if s.Stats().Informs != 1 {
		t.Fatalf("informs = %d", s.Stats().Informs)
	}
}
