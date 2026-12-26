package localexit

import (
	"net"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

func TestReserveUDPStopsAtTheLimitAndReleases(t *testing.T) {
	e := &Engine{}
	for i := 0; i < maxUDPFlows; i++ {
		if !e.reserveUDP() {
			t.Fatalf("slot %d refused below the limit", i)
		}
	}
	if e.reserveUDP() {
		t.Fatal("a slot was granted past the limit")
	}
	if got := e.udpRefused.Load(); got != 1 {
		t.Fatalf("refusals = %d, want 1", got)
	}
	e.udpLive.Add(-1)
	if !e.reserveUDP() {
		t.Fatal("a released slot was not reusable")
	}
}

func TestUDPFlowBeyondTheLimitIsDroppedAndLaterOnesStillWork(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			pc.WriteTo(buf[:n], from)
		}
	}()
	r := newRig(t)
	r.target = pc.LocalAddr().String()
	dial := func(port uint16) *gonet.UDPConn {
		c, err := gonet.DialUDP(r.dev, &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{10, 78, 0, 105}), Port: port},
			&tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{198, 51, 100, 7}), Port: 4000}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	r.e.udpLive.Store(maxUDPFlows)
	over := dial(40001)
	defer over.Close()
	over.Write([]byte("x"))
	over.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	if n, err := over.Read(make([]byte, 16)); err == nil {
		t.Fatalf("a flow past the limit was relayed (%d bytes back)", n)
	}
	r.mu.Lock()
	dialed := len(r.dialed)
	r.mu.Unlock()
	if dialed != 0 || r.e.udpRefused.Load() == 0 {
		t.Fatalf("dialed %d flows, refusals %d: want 0 and >0", dialed, r.e.udpRefused.Load())
	}

	r.e.udpLive.Store(0)
	ok := dial(40002)
	defer ok.Close()
	ok.Write([]byte("hello"))
	ok.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 16)
	n, err := ok.Read(buf)
	if err != nil || string(buf[:n]) != "hello" {
		t.Fatalf("flow after the limit cleared: %q, %v", buf[:n], err)
	}
}
