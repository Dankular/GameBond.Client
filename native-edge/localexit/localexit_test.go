package localexit

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

// rig connects a second gVisor stack, standing in for the device, to the engine.
type rig struct {
	e      *Engine
	dev    *stack.Stack
	mu     sync.Mutex
	dialed []string
	target string // real address every dial is steered to
	fail   bool
	devEP  *channel.Endpoint
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{}
	e, err := New(Config{MTU: 1400,
		Dial: func(ctx context.Context, network string, dst netip.AddrPort) (net.Conn, error) {
			r.mu.Lock()
			r.dialed = append(r.dialed, network+" "+dst.String())
			target, fail := r.target, r.fail
			r.mu.Unlock()
			if fail {
				return nil, errors.New("refused")
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		},
		Out: func(ip []byte) { r.toDevice(ip) }})
	if err != nil {
		t.Fatal(err)
	}
	r.e = e
	t.Cleanup(e.Close)

	r.dev = stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	ep := channel.New(256, 1400, "")
	if err := r.dev.CreateNIC(1, ep); err != nil {
		t.Fatal(err)
	}
	addr := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4([4]byte{10, 78, 0, 105}), PrefixLen: 24}}
	if err := r.dev.AddProtocolAddress(1, addr, stack.AddressProperties{}); err != nil {
		t.Fatal(err)
	}
	r.dev.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); r.dev.Close() })
	go func() { // device -> engine
		for {
			pkt := ep.ReadContext(ctx)
			if pkt == nil {
				return
			}
			view := pkt.ToView()
			pkt.DecRef()
			e.Input(view.AsSlice())
			view.Release()
		}
	}()
	r.devEP = ep
	return r
}

func (r *rig) toDevice(ip []byte) {
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), ip...))})
	defer pkt.DecRef()
	r.devEP.InjectInbound(ipv4.ProtocolNumber, pkt)
}

func TestTCPFlowIsReoriginatedAndRelayed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	r := newRig(t)
	r.target = ln.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := gonet.DialContextTCP(ctx, r.dev, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{203, 0, 113, 9}), Port: 80}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatalf("device could not open the flow: %v", err)
	}
	defer conn.Close()
	msg := []byte("hello through the local exit")
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != string(msg) {
		t.Fatalf("echo %q err %v", got, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.dialed) != 1 || r.dialed[0] != "tcp 203.0.113.9:80" {
		t.Fatalf("the original destination was not passed to Dial: %v", r.dialed)
	}
}

func TestRefusedDialResetsTheDevice(t *testing.T) {
	r := newRig(t)
	r.fail = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if c, err := gonet.DialContextTCP(ctx, r.dev, tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{203, 0, 113, 9}), Port: 80}, ipv4.ProtocolNumber); err == nil {
		c.Close()
		t.Fatal("device connected although the outbound dial was refused")
	}
	if r.e.Stats()["tcp_failed"].(uint64) != 1 {
		t.Fatalf("stats %v", r.e.Stats())
	}
}

func TestUDPFlowIsRelayedBothWays(t *testing.T) {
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
			pc.WriteTo(append([]byte("re:"), buf[:n]...), from)
		}
	}()
	r := newRig(t)
	r.target = pc.LocalAddr().String()

	conn, err := gonet.DialUDP(r.dev, &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{10, 78, 0, 105}), Port: 40000},
		&tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4([4]byte{198, 51, 100, 7}), Port: 53}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("query")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	if err != nil || string(buf[:n]) != "re:query" {
		t.Fatalf("reply %q err %v", buf[:n], err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.dialed) != 1 || r.dialed[0] != "udp 198.51.100.7:53" {
		t.Fatalf("dialed %v", r.dialed)
	}
}

func TestOtherProtocolsAreDropped(t *testing.T) {
	r := newRig(t)
	ping := make([]byte, 28)
	ping[0], ping[9] = 0x45, 1 // ICMP
	r.e.Input(ping)
	if r.e.Stats()["packets_in"].(uint64) != 0 {
		t.Fatal("ICMP must not enter the stack")
	}
}
