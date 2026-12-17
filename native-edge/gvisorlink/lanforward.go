package gvisorlink

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

// lanDials counts the TCP connections the client stack has opened toward bridged devices. While it is
// above zero, TCP frames a bridged device addresses to the virtual LAN NIC are injected into it; with no
// dial open they are left to the bridge as before, so the NIC never answers unsolicited TCP.
var lanDials atomic.Int64

// DialLAN opens a TCP connection from the client stack to a device on the bridged LAN (a reserved host
// reached through the virtual LAN NIC). It is how a local port is forwarded to a device's web page: the
// connection starts here, so the device's replies are the only inbound TCP the NIC accepts.
func (l *Link) DialLAN(ctx context.Context, to netip.AddrPort) (net.Conn, error) {
	l.mu.Lock()
	ready := l.active && l.lan != nil && l.lanAddr.Len() != 0
	l.mu.Unlock()
	if !ready {
		return nil, errors.New("gvisorlink: the virtual LAN is not up")
	}
	lanDials.Add(1)
	conn, err := gonet.DialContextTCP(ctx, l.stack, tcpip.FullAddress{Addr: tcpip.AddrFrom4(to.Addr().As4()), Port: to.Port()}, ipv4.ProtocolNumber)
	if err != nil {
		lanDials.Add(-1)
		return nil, err
	}
	return &lanConn{Conn: conn}, nil
}

// ListenLAN accepts TCP connections that bridged LAN devices open to the client's own segment address on port.
// It is how a device on the LAN reaches something only the PC can reach (the Starlink dish, a router page): the
// caller dials the real target from the host and relays. The listener holds the same gate as a dial, so
// TCP aimed at the virtual LAN NIC is injected into the stack while it is open.
func (l *Link) ListenLAN(port uint16) (net.Listener, error) {
	l.mu.Lock()
	ready := l.active && l.lan != nil && l.lanAddr.Len() != 0
	addr := l.lanAddr
	l.mu.Unlock()
	if !ready {
		return nil, errors.New("gvisorlink: the virtual LAN is not up")
	}
	ln, err := gonet.ListenTCP(l.stack, tcpip.FullAddress{NIC: lanNIC, Addr: addr, Port: port}, ipv4.ProtocolNumber)
	if err != nil {
		return nil, err
	}
	lanDials.Add(1)
	return &lanListener{Listener: ln}, nil
}

type lanListener struct {
	net.Listener
	closed atomic.Bool
}

func (c *lanListener) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		lanDials.Add(-1)
	}
	return c.Listener.Close()
}

type lanConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *lanConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		lanDials.Add(-1)
	}
	return c.Conn.Close()
}

// tcpForClient reports whether frame is a TCP segment addressed to the virtual LAN NIC and the client
// address, which a dial from DialLAN is waiting for.
func tcpForClient(frame []byte, client netip.Addr) bool {
	if lanDials.Load() <= 0 || len(frame) < 14+20+20 || binary.BigEndian.Uint16(frame[12:14]) != 0x0800 || !bytes.Equal(frame[0:6], lanMACBytes) {
		return false
	}
	ip := frame[14:]
	headerLen := int(ip[0]&0x0f) * 4
	if ip[0]>>4 != 4 || headerLen < 20 || ip[9] != 6 || len(ip) < headerLen+20 {
		return false
	}
	return bytes.Equal(ip[16:20], client.AsSlice())
}
