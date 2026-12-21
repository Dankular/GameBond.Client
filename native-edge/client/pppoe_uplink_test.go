package client

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gamebond.local/nativeedge/pppoeline"
	"gamebond.local/nativeedge/uplink"
	"github.com/Dankular/GameBond.Core/pppoe"
)

type segIO struct {
	mac  [6]byte
	in   chan []byte
	peer *segIO
}

func (s *segIO) MAC() [6]byte { return s.mac }
func (s *segIO) Close() error { return nil }
func (s *segIO) Read(d time.Duration) ([]byte, error) {
	select {
	case f := <-s.in:
		return f, nil
	case <-time.After(d):
		return nil, nil
	}
}
func (s *segIO) Write(f []byte) error {
	select {
	case s.peer.in <- append([]byte(nil), f...):
	default:
	}
	return nil
}

func ipSum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// udpRelay is a concentrator-side NAT: UDP datagrams a PPPoE client sends are
// forwarded from a real socket, and replies are wrapped back into the session.
type udpRelay struct {
	mu    sync.Mutex
	socks map[uint16]*net.UDPConn
	cur   atomic.Pointer[pppoe.ServerSession] // the client's live session; replies must not use a stale one
}

func (r *udpRelay) onPacket(ss *pppoe.ServerSession, p []byte) {
	if len(p) < 28 || p[9] != 17 {
		return
	}
	src, dst := netip.AddrFrom4([4]byte(p[12:16])), netip.AddrFrom4([4]byte(p[16:20]))
	sp, dp := binary.BigEndian.Uint16(p[20:22]), binary.BigEndian.Uint16(p[22:24])
	data := append([]byte(nil), p[28:]...)
	r.cur.Store(ss)
	r.mu.Lock()
	c := r.socks[sp]
	if c == nil {
		var err error
		if c, err = net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(dst, dp))); err != nil {
			r.mu.Unlock()
			return
		}
		r.socks[sp] = c
		go func() {
			buf := make([]byte, 65536)
			for {
				n, err := c.Read(buf)
				if err != nil {
					return
				}
				out := make([]byte, 28+n)
				out[0] = 0x45
				binary.BigEndian.PutUint16(out[2:], uint16(len(out)))
				out[8], out[9] = 64, 17
				d4, s4 := dst.As4(), src.As4()
				copy(out[12:], d4[:])
				copy(out[16:], s4[:])
				binary.BigEndian.PutUint16(out[10:], ipSum(out[:20]))
				binary.BigEndian.PutUint16(out[20:], dp)
				binary.BigEndian.PutUint16(out[22:], sp)
				binary.BigEndian.PutUint16(out[24:], uint16(8+n))
				copy(out[28:], buf[:n]) // UDP checksum 0 is legal over IPv4
				if cur := r.cur.Load(); cur != nil {
					_ = cur.Send(out)
				}
			}
		}()
	}
	r.mu.Unlock()
	_, _ = c.Write(data)
}

func TestBondOverPPPoEUplink(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	key, session := bytes.Repeat([]byte{9}, 32), bytes.Repeat([]byte{8}, 16)
	var received atomic.Int64
	server := loopbackServer(t, ctx, key, session, func([]byte) { received.Add(1) })

	cio := &segIO{mac: [6]byte{2, 0, 0, 0, 0, 1}, in: make(chan []byte, 8192)}
	sio := &segIO{mac: [6]byte{2, 0, 0, 0, 0, 2}, in: make(chan []byte, 8192)}
	cio.peer, sio.peer = sio, cio
	relay := &udpRelay{socks: map[uint16]*net.UDPConn{}}
	bras, err := pppoe.NewServer(pppoe.ServerConfig{IO: sio, Secret: func(u string) (string, bool) { return "pw", u == "dan" },
		Local: netip.MustParseAddr("10.64.0.1"), Pool: []netip.Addr{netip.MustParseAddr("10.64.0.9")},
		EchoInterval: 300 * time.Millisecond, EchoFailures: 4, RestartInterval: 100 * time.Millisecond, OnPacket: relay.onPacket})
	if err != nil {
		t.Fatal(err)
	}
	go bras.Run(ctx)
	mgr, err := pppoeline.Start(ctx, []pppoeline.Line{{Slot: 0, Interface: "x", Username: "dan", Password: "pw", EchoMS: 300}},
		func(pppoeline.Line) (pppoe.FrameIO, error) { return cio, nil }, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); !mgr.Up(0); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("PPPoE session never came up")
		}
	}

	c, err := New(Config{Key: key, Session: session, Server: server, Uplinks: []uplink.Spec{{Virtual: pppoeline.ID(0)}},
		OpenVirtual: mgr.Open, Deliver: func([]byte) {}, SendBatch: true, ECN: true})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitReady(t, c, 1, 10*time.Second)

	send := func(n int) {
		t.Helper()
		want := received.Load() + int64(n)
		for i := 0; i < n; i++ {
			if !c.Send(make([]byte, 500), "pppoe", 5*time.Second) {
				t.Fatal("queue full")
			}
			time.Sleep(time.Millisecond)
		}
		for until := time.Now().Add(8 * time.Second); received.Load() < want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(until) {
				t.Fatalf("delivered %d of %d", received.Load()-(want-int64(n)), n)
			}
		}
	}
	send(300)
	t.Logf("300/300 payloads through the PPPoE uplink; state %+v", mgr.Status()[0])

	// Kill the session from the concentrator; it redials and the same socket carries traffic again.
	attemptsBefore := mgr.Status()[0].Retries
	bras.Sessions()[0].Kick()
	for end := time.Now().Add(10 * time.Second); mgr.Status()[0].Retries <= attemptsBefore || !mgr.Up(0); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("session did not return after PADT")
		}
	}
	waitReady(t, c, 1, 15*time.Second)
	send(200)
}
