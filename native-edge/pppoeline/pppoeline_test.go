package pppoeline

import (
	"context"
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"github.com/Dankular/GameBond.Core/pppoe"
)

func TestLineValidateAndAuth(t *testing.T) {
	ok := Line{Slot: 1, Interface: "eth1", Username: "u"}
	if err := ok.Validate(2); err != nil {
		t.Fatal(err)
	}
	for name, l := range map[string]Line{
		"slot":  {Slot: 2, Interface: "e", Username: "u"},
		"iface": {Slot: 0, Username: "u"},
		"user":  {Slot: 0, Interface: "e"},
		"vlan":  {Slot: 0, Interface: "e", Username: "u", VLAN: 5000},
		"mtu":   {Slot: 0, Interface: "e", Username: "u", MTU: 2000},
		"auth":  {Slot: 0, Interface: "e", Username: "u", Auth: "kerberos"},
	} {
		if l.Validate(2) == nil {
			t.Errorf("%s: invalid line accepted", name)
		}
	}
	if m, _ := ParseAuth("pap, chap"); m != pppoe.AuthPAP|pppoe.AuthCHAP {
		t.Fatalf("mask %v", m)
	}
}

// memIO is a minimal in-process segment so the Manager can be tested without root.
type memIO struct {
	mac  [6]byte
	in   chan []byte
	peer *memIO
}

func (m *memIO) MAC() [6]byte { return m.mac }
func (m *memIO) Close() error { return nil }
func (m *memIO) Read(d time.Duration) ([]byte, error) {
	select {
	case f := <-m.in:
		return f, nil
	case <-time.After(d):
		return nil, nil
	}
}
func (m *memIO) Write(f []byte) error {
	select {
	case m.peer.in <- append([]byte(nil), f...):
	default:
	}
	return nil
}

func memPair() (*memIO, *memIO) {
	a := &memIO{mac: [6]byte{2, 0, 0, 0, 0, 1}, in: make(chan []byte, 4096)}
	b := &memIO{mac: [6]byte{2, 0, 0, 0, 0, 2}, in: make(chan []byte, 4096)}
	a.peer, b.peer = b, a
	return a, b
}

// runBRAS serves an echoing concentrator on io until ctx ends.
func runBRAS(t *testing.T, ctx context.Context, io pppoe.FrameIO) {
	t.Helper()
	srv, err := pppoe.NewServer(pppoe.ServerConfig{IO: io, Secret: func(u string) (string, bool) { return "pw", u == "dan" },
		Local: netip.MustParseAddr("10.64.0.1"), Pool: []netip.Addr{netip.MustParseAddr("10.64.0.9")}, DNS: []netip.Addr{netip.MustParseAddr("9.9.9.9")},
		OnPacket: func(s *pppoe.ServerSession, p []byte) {
			if len(p) > 28 && p[9] == 17 { // echo UDP back to the sender
				out := append([]byte(nil), p...)
				copy(out[12:16], p[16:20])
				copy(out[16:20], p[12:16])
				copy(out[20:22], p[22:24])
				copy(out[22:24], p[20:22])
				out[10], out[11], out[26], out[27] = 0, 0, 0, 0 // checksums: zero UDP checksum is legal
				var sum uint32
				for i := 0; i < 20; i += 2 {
					sum += uint32(binary.BigEndian.Uint16(out[i:]))
				}
				for sum>>16 != 0 {
					sum = sum&0xffff + sum>>16
				}
				binary.BigEndian.PutUint16(out[10:], ^uint16(sum))
				_ = s.Send(out)
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Run(ctx)
}

func exerciseManager(t *testing.T, open OpenFunc, bras pppoe.FrameIO, n int) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runBRAS(t, ctx, bras)
	m, err := Start(ctx, []Line{{Slot: 1, Interface: "x", Username: "dan", Password: "pw", EchoMS: 300}}, open, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !m.Up(1) {
		if time.Now().After(deadline) {
			t.Fatalf("line never came up: %+v", m.Status())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if m.Has(0) || m.Up(0) {
		t.Fatal("slot 0 is not a PPPoE line")
	}
	st := m.Status()[0]
	if st.Local != "10.64.0.9" || st.Peer != "10.64.0.1" || st.MTU != 1492 || len(st.DNS) != 1 {
		t.Fatalf("status %+v", st)
	}
	conn, err := m.Open(ID(1))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	dst := netip.MustParseAddrPort("10.64.0.1:7")
	buf := make([]byte, 2000)
	start := time.Now()
	got := 0
	payload := make([]byte, 1200)
	for i := 0; i < n; i++ {
		binary.BigEndian.PutUint32(payload, uint32(i))
		if _, err := conn.WriteToUDPAddrPort(payload, dst); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		nr, from, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			t.Fatalf("echo %d: %v", i, err)
		}
		if nr != 1200 || from != dst || binary.BigEndian.Uint32(buf) != uint32(i) {
			t.Fatalf("echo %d: n=%d from=%v", i, nr, from)
		}
		got++
	}
	t.Logf("%d round trips of 1200 B in %v (%.0f/s) through the PPPoE session", got, time.Since(start), float64(got)/time.Since(start).Seconds())
}

func TestManagerOverMemory(t *testing.T) {
	a, b := memPair()
	exerciseManager(t, func(Line) (pppoe.FrameIO, error) { return a, nil }, b, 500)
}
