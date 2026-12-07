package gvisorlink

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"sync"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

// lanUDPPorts holds the UDP ports a ListenLANUDP socket is bound to. Only datagrams a bridged device sends to
// the virtual LAN NIC on one of those ports are injected into the client stack; with none open, nothing UDP is
// taken, so the NIC never answers unsolicited UDP.
var (
	lanUDPMu    sync.Mutex
	lanUDPPorts = map[uint16]int{}
)

// ListenLANUDP binds a UDP socket on the client's virtual LAN address. It is how a local program talks to a
// device that answers to a fixed port (a Govee light replies to port 4002 whatever the sender's source port was).
// Datagrams sent through it leave by the bridged LAN; datagrams a device addresses to this port come back to it.
func (l *Link) ListenLANUDP(port uint16) (net.PacketConn, error) {
	l.mu.Lock()
	addr := l.lanAddr
	ready := l.active && l.lan != nil && addr.Len() != 0
	l.mu.Unlock()
	if !ready {
		return nil, errors.New("gvisorlink: the virtual LAN is not up")
	}
	lanUDPMu.Lock()
	lanUDPPorts[port]++
	lanUDPMu.Unlock()
	conn, err := gonet.DialUDP(l.stack, &tcpip.FullAddress{Addr: addr, Port: port}, nil, ipv4.ProtocolNumber)
	if err != nil {
		releaseLANUDP(port)
		return nil, err
	}
	return &lanUDPConn{UDPConn: conn, port: port}, nil
}

type lanUDPConn struct {
	*gonet.UDPConn
	port uint16
	once sync.Once
}

func (c *lanUDPConn) Close() error {
	c.once.Do(func() { releaseLANUDP(c.port) })
	return c.UDPConn.Close()
}

func releaseLANUDP(port uint16) {
	lanUDPMu.Lock()
	defer lanUDPMu.Unlock()
	if lanUDPPorts[port] <= 1 {
		delete(lanUDPPorts, port)
	} else {
		lanUDPPorts[port]--
	}
}

// LANClientAddr is the client's address on the virtual LAN, invalid while the LAN is down.
func (l *Link) LANClientAddr() netip.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lanAddr.Len() != 4 {
		return netip.Addr{}
	}
	return netip.AddrFrom4(l.lanAddr.As4())
}

// udpForClient reports whether frame is a UDP datagram addressed to the virtual LAN NIC and the client address
// on a port a ListenLANUDP socket holds.
func udpForClient(frame []byte, client netip.Addr) bool {
	lanUDPMu.Lock()
	open := len(lanUDPPorts) > 0
	lanUDPMu.Unlock()
	if !open || len(frame) < 14+20+8 || binary.BigEndian.Uint16(frame[12:14]) != 0x0800 || !bytes.Equal(frame[0:6], lanMACBytes) {
		return false
	}
	ip := frame[14:]
	headerLen := int(ip[0]&0x0f) * 4
	if ip[0]>>4 != 4 || headerLen < 20 || ip[9] != 17 || len(ip) < headerLen+8 || !bytes.Equal(ip[16:20], client.AsSlice()) {
		return false
	}
	lanUDPMu.Lock()
	defer lanUDPMu.Unlock()
	return lanUDPPorts[binary.BigEndian.Uint16(ip[headerLen+2:headerLen+4])] > 0
}
