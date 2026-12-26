// Package localexit sends chosen devices' internet traffic out of this PC's own line instead of through
// the tunnel, so those devices appear on the internet with that line's public address.
//
// It is a userspace NAT: IPv4 packets from a device are fed to a small gVisor stack in promiscuous mode, whose
// TCP and UDP forwarders accept every flow whatever its destination. Each flow is then re-originated by Dial
// (the caller binds that to the chosen adapter) and relayed. ICMP is not handled, so ping from such a device
// does not work; nothing is answered on the destination's behalf. The stack is separate from the gateway
// stack, so devices that are not listed are untouched.
package localexit

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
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
	"gvisor.dev/gvisor/pkg/waiter"
)

const (
	nicID          = 1
	tcpDialTimeout = 10 * time.Second
	udpIdle        = 60 * time.Second
	maxTCPInFlight = 1024
	// maxUDPFlows bounds concurrent relayed UDP flows. Each costs three goroutines and two 64 KiB buffers for up to
	// udpIdle, so an unbounded burst of new flows (a scan, a peer-to-peer swarm) starves the packet loop and the
	// collector. A datagram for a flow beyond the limit is dropped, as the TCP forwarder's in-flight limit does.
	maxUDPFlows = 1024
)

// Config wires the engine to the outside.
type Config struct {
	MTU uint32
	// Dial opens the outbound leg of a flow ("tcp" or "udp") toward the original destination. The caller
	// binds it to the line the devices should exit through.
	Dial func(ctx context.Context, network string, dst netip.AddrPort) (net.Conn, error)
	// Out receives each IPv4 packet addressed to a device. It must not retain the slice.
	Out func(ip []byte)
	// OnDatagram, when set, sees each UDP payload relayed, with the flow's original destination and whether it
	// came from the remote side. It must not retain the slice.
	OnDatagram func(dst netip.AddrPort, fromRemote bool, payload []byte)
}

// Engine is the NAT. Input feeds it device packets; Out returns the replies.
type Engine struct {
	cfg    Config
	s      *stack.Stack
	ep     *channel.Endpoint
	cancel context.CancelFunc
	done   sync.WaitGroup

	tcpOpened, tcpFailed, udpOpened, udpRefused, packetsIn, packetsOut atomic.Uint64
	tcpLive, udpLive                                       atomic.Int64
}

// New starts an engine.
func New(cfg Config) (*Engine, error) {
	if cfg.Dial == nil || cfg.Out == nil {
		return nil, errors.New("localexit: Dial and Out are required")
	}
	if cfg.MTU == 0 {
		cfg.MTU = 1400
	}
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	ep := channel.New(1024, cfg.MTU, "")
	if err := s.CreateNIC(nicID, ep); err != nil {
		return nil, errors.New("localexit: create NIC: " + err.String())
	}
	if err := s.SetPromiscuousMode(nicID, true); err != nil {
		return nil, errors.New("localexit: promiscuous: " + err.String())
	}
	if err := s.SetSpoofing(nicID, true); err != nil {
		return nil, errors.New("localexit: spoofing: " + err.String())
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: nicID}})

	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{cfg: cfg, s: s, ep: ep, cancel: cancel}
	tf := tcp.NewForwarder(s, 0, maxTCPInFlight, func(r *tcp.ForwarderRequest) { e.acceptTCP(ctx, r) })
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tf.HandlePacket)
	uf := udp.NewForwarder(s, func(r *udp.ForwarderRequest) { e.acceptUDP(ctx, r) })
	s.SetTransportProtocolHandler(udp.ProtocolNumber, uf.HandlePacket)

	e.done.Add(1)
	go e.pump(ctx)
	return e, nil
}

// Input feeds one IPv4 packet a device sent. Anything that is not TCP or UDP is dropped.
func (e *Engine) Input(ip []byte) {
	if len(ip) < 20 || ip[0]>>4 != 4 || (ip[9] != 6 && ip[9] != 17) {
		return
	}
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), ip...))})
	defer pkt.DecRef()
	e.packetsIn.Add(1)
	e.ep.InjectInbound(ipv4.ProtocolNumber, pkt)
}

func (e *Engine) pump(ctx context.Context) {
	defer e.done.Done()
	for {
		pkt := e.ep.ReadContext(ctx)
		if pkt == nil {
			return
		}
		view := pkt.ToView()
		pkt.DecRef()
		e.packetsOut.Add(1)
		e.cfg.Out(view.AsSlice())
		view.Release()
	}
}

// Close stops the engine and ends every relayed flow.
func (e *Engine) Close() {
	e.cancel()
	e.done.Wait()
	e.s.Close()
}

// Stats reports flow counters for the status document.
func (e *Engine) Stats() map[string]any {
	return map[string]any{"tcp_opened": e.tcpOpened.Load(), "tcp_failed": e.tcpFailed.Load(), "tcp_live": e.tcpLive.Load(),
		"udp_opened": e.udpOpened.Load(), "udp_refused": e.udpRefused.Load(), "udp_live": e.udpLive.Load(), "packets_in": e.packetsIn.Load(), "packets_out": e.packetsOut.Load(),
		"reply_queue_drops": e.s.Stats().IP.OutgoingPacketErrors.Value()}
}

func originalDst(id stack.TransportEndpointID) netip.AddrPort {
	var a [4]byte
	copy(a[:], id.LocalAddress.AsSlice())
	return netip.AddrPortFrom(netip.AddrFrom4(a), id.LocalPort)
}

func (e *Engine) acceptTCP(ctx context.Context, r *tcp.ForwarderRequest) {
	dst := originalDst(r.ID())
	go func() {
		dctx, cancel := context.WithTimeout(ctx, tcpDialTimeout)
		remote, err := e.cfg.Dial(dctx, "tcp", dst)
		cancel()
		if err != nil {
			e.tcpFailed.Add(1)
			r.Complete(true) // refuse: the device sees a reset, as if the remote had refused
			return
		}
		var wq waiter.Queue
		ep, terr := r.CreateEndpoint(&wq)
		if terr != nil {
			remote.Close()
			r.Complete(true)
			return
		}
		r.Complete(false)
		e.tcpOpened.Add(1)
		e.tcpLive.Add(1)
		defer e.tcpLive.Add(-1)
		relay(gonet.NewTCPConn(&wq, ep), remote)
	}()
}

// reserveUDP claims one of the maxUDPFlows slots, or counts a refusal when none is free. The slot is released by
// the flow's goroutine; udpLive therefore also counts flows still dialling.
func (e *Engine) reserveUDP() bool {
	for {
		n := e.udpLive.Load()
		if n >= maxUDPFlows {
			e.udpRefused.Add(1)
			return false
		}
		if e.udpLive.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

func (e *Engine) acceptUDP(ctx context.Context, r *udp.ForwarderRequest) {
	dst := originalDst(r.ID())
	if !e.reserveUDP() {
		return
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		e.udpLive.Add(-1)
		return
	}
	local := gonet.NewUDPConn(&wq, ep)
	go func() {
		defer e.udpLive.Add(-1)
		dctx, cancel := context.WithTimeout(ctx, tcpDialTimeout)
		remote, err := e.cfg.Dial(dctx, "udp", dst)
		cancel()
		if err != nil {
			local.Close()
			return
		}
		e.udpOpened.Add(1)
		relayUDP(ctx, local, remote, dst, e.cfg.OnDatagram)
	}()
}

// relay copies both ways until either side ends, then closes both.
func relay(a, b net.Conn) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(a, b); done <- struct{}{} }()
	go func() { io.Copy(b, a); done <- struct{}{} }()
	<-done
	a.Close()
	b.Close()
	<-done
}

// relayUDP shuttles datagrams until the flow has been idle for udpIdle.
func relayUDP(ctx context.Context, local net.Conn, remote net.Conn, dst netip.AddrPort, tap func(netip.AddrPort, bool, []byte)) {
	defer local.Close()
	defer remote.Close()
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	touch := func() { last.Store(time.Now().UnixNano()) }
	go func() {
		buf := make([]byte, 65535)
		for {
			n, err := remote.Read(buf)
			if err != nil {
				local.Close()
				return
			}
			touch()
			if tap != nil {
				tap(dst, true, buf[:n])
			}
			if _, err := local.Write(buf[:n]); err != nil {
				return
			}
		}
	}()
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				local.Close()
				return
			case <-t.C:
				if time.Since(time.Unix(0, last.Load())) > udpIdle {
					local.Close()
					remote.Close()
					return
				}
			}
		}
	}()
	buf := make([]byte, 65535)
	for {
		n, err := local.Read(buf)
		if err != nil {
			return
		}
		touch()
		if tap != nil {
			tap(dst, false, buf[:n])
		}
		if _, err := remote.Write(buf[:n]); err != nil {
			return
		}
	}
}
