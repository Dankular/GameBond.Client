package gvisorlink

import (
	"context"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

// fakeResolver answers every query from the dropFirst-th one on; earlier queries are swallowed, as a lost
// or expired datagram would be. It returns the port it listens on and a counter of the queries it saw.
func fakeResolver(t *testing.T, dropFirst int) (string, *atomic.Int32) {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	var seen atomic.Int32
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			if int(seen.Add(1)) <= dropFirst {
				continue
			}
			reply := append([]byte(nil), buf[:n]...)
			reply[2], reply[3] = 0x81, 0x80
			_, _ = conn.WriteTo(reply, from)
		}
	}()
	_, port, _ := net.SplitHostPort(conn.LocalAddr().String())
	return port, &seen
}

func testQuery() []byte {
	return []byte{0x12, 0x34, 0x01, 0, 0, 1, 0, 0, 0, 0, 0, 0, 3, 'p', 's', '5', 0, 0, 1, 0, 1}
}

func useDNSPort(t *testing.T, port string) {
	old := dnsPort
	dnsPort = port
	t.Cleanup(func() { dnsPort = old })
}

// A lost first datagram costs one retry interval, not the whole timeout.
func TestForwardDNSRecoversFromALostDatagram(t *testing.T) {
	port, seen := fakeResolver(t, 1)
	useDNSPort(t, port)
	start := time.Now()
	reply := forwardDNS(context.Background(), testQuery(), []netip.Addr{netip.MustParseAddr("127.0.0.1")})
	if len(reply) < 12 || reply[3]&0x0f != 0 || reply[2]&0x80 == 0 {
		t.Fatalf("no real answer after a lost datagram: % x", reply)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("recovery took %v; the retry interval is %v", took, dnsRetry)
	}
	if seen.Load() < 2 {
		t.Fatalf("the query was not resent: %d seen", seen.Load())
	}
}

// A resolver that never answers must not hold up the one that does.
func TestForwardDNSDoesNotWaitOnADeadFirstResolver(t *testing.T) {
	// Both resolvers share the port variable: 127.0.0.2 has nothing listening, 127.0.0.1 answers.
	live, _ := fakeResolver(t, 0)
	useDNSPort(t, live)
	start := time.Now()
	reply := forwardDNS(context.Background(), testQuery(), []netip.Addr{netip.MustParseAddr("127.0.0.2"), netip.MustParseAddr("127.0.0.1")})
	if len(reply) < 12 || reply[3]&0x0f != 0 {
		t.Fatalf("no real answer: % x", reply)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("a dead first resolver delayed the answer by %v", took)
	}
}

func TestForwardDNSFailsFastWithServfail(t *testing.T) {
	port, _ := fakeResolver(t, 1<<30)
	useDNSPort(t, port)
	start := time.Now()
	reply := forwardDNS(context.Background(), testQuery(), []netip.Addr{netip.MustParseAddr("127.0.0.1")})
	if len(reply) < 12 || reply[3]&0x0f != 2 || reply[0] != 0x12 || reply[1] != 0x34 {
		t.Fatalf("expected a SERVFAIL for the query: % x", reply)
	}
	if took := time.Since(start); took > dnsTimeout+500*time.Millisecond {
		t.Fatalf("SERVFAIL took %v", took)
	}
}
