//go:build linux

package client

import (
	"net"
	"net/netip"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// sendBatchMax is the most datagrams one sendmmsg call carries; a full batch is flushed at once.
const sendBatchMax = 64

// sendBatcher queues plain UDP datagrams per uplink and sends each uplink's queue with one sendmmsg call, so a
// burst of frames costs one system call instead of one per frame. It is used only from the engine loop.
type sendBatcher struct {
	conns []*batchConn
}

type batchConn struct {
	raw    syscall.RawConn
	v6     bool
	frames [][]byte
	eps    []netip.AddrPort
	msgs   [sendBatchMax]unix.Mmsghdr
	iov    [sendBatchMax]unix.Iovec
	names  [sendBatchMax]unix.RawSockaddrInet6
	names4 [sendBatchMax]unix.RawSockaddrInet4
}

// rebind replaces uplink i's socket (after the client rebinds that uplink); nil disables batching for it.
func (b *sendBatcher) rebind(i int, c *net.UDPConn) {
	if i < 0 || i >= len(b.conns) {
		return
	}
	b.conns[i] = newBatchConn(c)
}

func newBatchConn(c *net.UDPConn) *batchConn {
	if c == nil {
		return nil
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return nil
	}
	bc := &batchConn{raw: raw}
	var sa unix.Sockaddr
	var gerr error
	if err := raw.Control(func(fd uintptr) { sa, gerr = unix.Getsockname(int(fd)) }); err != nil || gerr != nil {
		return nil
	}
	switch sa.(type) {
	case *unix.SockaddrInet4:
	case *unix.SockaddrInet6:
		bc.v6 = true
	default:
		return nil
	}
	return bc
}

// newSendBatcher returns nil when any uplink socket cannot be batched (the caller then writes frame by frame).
func newSendBatcher(conns []*net.UDPConn) *sendBatcher {
	b := &sendBatcher{conns: make([]*batchConn, len(conns))}
	for i, c := range conns {
		if c != nil {
			if b.conns[i] = newBatchConn(c); b.conns[i] == nil {
				return nil
			}
		}
	}
	return b
}

// add queues one datagram for uplink local and reports whether it was queued (false: write it directly). A full
// queue is flushed first.
func (b *sendBatcher) add(local int, frame []byte, ep netip.AddrPort) (bool, error) {
	if local < 0 || local >= len(b.conns) || b.conns[local] == nil {
		return false, nil
	}
	bc := b.conns[local]
	if !bc.v6 && !ep.Addr().Is4() && !ep.Addr().Is4In6() {
		return false, nil // IPv6 destination on an IPv4 socket: let the normal path report it
	}
	var err error
	if len(bc.frames) >= sendBatchMax {
		err = bc.flush()
	}
	bc.frames = append(bc.frames, frame)
	bc.eps = append(bc.eps, ep)
	return true, err
}

// flush sends everything queued, returning the first error. A datagram the kernel refuses is dropped, as a failed
// plain UDP write would be, and the rest still go out.
func (b *sendBatcher) flush() error {
	var first error
	for _, bc := range b.conns {
		if bc != nil && len(bc.frames) > 0 {
			if err := bc.flush(); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

func (bc *batchConn) flush() error {
	n := len(bc.frames)
	for i := 0; i < n; i++ {
		f := bc.frames[i]
		bc.iov[i].Base = nil
		if len(f) > 0 {
			bc.iov[i].Base = &f[0]
		}
		bc.iov[i].SetLen(len(f))
		h := &bc.msgs[i]
		*h = unix.Mmsghdr{}
		h.Hdr.Iov = &bc.iov[i]
		h.Hdr.Iovlen = 1
		ep := bc.eps[i]
		if bc.v6 {
			s := &bc.names[i]
			*s = unix.RawSockaddrInet6{Family: unix.AF_INET6, Port: htons(ep.Port())}
			s.Addr = ep.Addr().As16() // an IPv4 destination becomes the v4-mapped form, as the Go runtime does
			if z := ep.Addr().Zone(); z != "" {
				if ifi, err := net.InterfaceByName(z); err == nil {
					s.Scope_id = uint32(ifi.Index)
				}
			}
			h.Hdr.Name = (*byte)(unsafe.Pointer(s))
			h.Hdr.Namelen = unix.SizeofSockaddrInet6
		} else {
			s := &bc.names4[i]
			*s = unix.RawSockaddrInet4{Family: unix.AF_INET, Port: htons(ep.Port())}
			s.Addr = ep.Addr().Unmap().As4()
			h.Hdr.Name = (*byte)(unsafe.Pointer(s))
			h.Hdr.Namelen = unix.SizeofSockaddrInet4
		}
	}
	var first error
	start := 0
	for start < n {
		var sent int
		var errno syscall.Errno
		err := bc.raw.Write(func(fd uintptr) bool {
			r, _, e := syscall.Syscall6(unix.SYS_SENDMMSG, fd, uintptr(unsafe.Pointer(&bc.msgs[start])), uintptr(n-start), 0, 0, 0)
			if e == syscall.EAGAIN {
				return false // socket buffer full: wait until writable
			}
			if e != 0 {
				errno = e
			} else {
				sent = int(r)
			}
			return true
		})
		if err != nil && first == nil {
			first = err
		}
		if errno != 0 {
			if first == nil {
				first = errno
			}
			sent = 1 // drop the datagram the kernel refused and carry on with the rest
		}
		if sent == 0 {
			sent = 1
		}
		start += sent
	}
	for i := range bc.frames {
		bc.frames[i] = nil
	}
	bc.frames, bc.eps = bc.frames[:0], bc.eps[:0]
	return first
}

func htons(p uint16) uint16 { return p<<8 | p>>8 }
