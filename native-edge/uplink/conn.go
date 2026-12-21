package uplink

import (
	"net"
	"net/netip"
	"time"
)

// Conn is the datagram surface the bonding client needs from an uplink. A
// kernel *net.UDPConn satisfies it; so does a userspace socket such as a PPPoE
// session's UDP endpoint.
type Conn interface {
	ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error)
	WriteToUDPAddrPort(b []byte, addr netip.AddrPort) (int, error)
	SetReadDeadline(t time.Time) error
	LocalAddr() net.Addr
	Close() error
}

// OpenConn opens the uplink as a Conn. It only handles kernel sockets; a Spec
// with Virtual set is resolved by the caller (see client.Config.OpenVirtual).
func OpenConn(s Spec) (Conn, error) {
	c, err := Open(s)
	if err != nil {
		return nil, err // never wrap a nil *net.UDPConn in a non-nil interface
	}
	return c, nil
}
