//go:build !linux

package client

import (
	"net"
	"net/netip"
)

// sendBatcher is only implemented on Linux (sendmmsg); elsewhere frames are written one by one.
type sendBatcher struct{}

func newSendBatcher([]*net.UDPConn) *sendBatcher                   { return nil }
func (*sendBatcher) add(int, []byte, netip.AddrPort) (bool, error) { return false, nil }
func (*sendBatcher) rebind(int, *net.UDPConn)                      {}
func (*sendBatcher) flush() error                                  { return nil }
