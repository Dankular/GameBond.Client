//go:build linux

package pppoeline

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
	"unsafe"

	"github.com/Dankular/GameBond.Core/pppoe"
	"golang.org/x/sys/unix"
)

// OpenFrameIO opens an AF_PACKET socket on the line's interface that receives
// only PPPoE discovery/session frames (kernel BPF filter), skips frames this
// process sent, and restores 802.1Q tags the NIC stripped (PACKET_AUXDATA).
func OpenFrameIO(l Line) (pppoe.FrameIO, error) {
	if l.Interface == "" {
		return nil, errors.New("pppoe on Linux needs \"interface\"")
	}
	return openLinuxIO(l.Interface)
}

type linuxIO struct {
	fd   int
	mac  [6]byte
	mu   sync.Mutex
	rbuf []byte
	oob  []byte
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// pppoeFilter accepts ethertype 0x8863/0x8864, also behind one VLAN tag, and
// A tag the NIC stripped into metadata leaves the PPPoE ethertype at offset 12, so it passes too.
func pppoeFilter() []unix.SockFilter {
	const (
		ldh  = unix.BPF_LD | unix.BPF_H | unix.BPF_ABS
		jeq  = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		ret  = unix.BPF_RET | unix.BPF_K
		accp = 0x40000
	)
	return []unix.SockFilter{
		{Code: ldh, K: 12},                   // 0
		{Code: jeq, K: 0x8863, Jt: 5},        // 1 -> accept(7)
		{Code: jeq, K: 0x8864, Jt: 4},        // 2 -> accept(7)
		{Code: jeq, K: 0x8100, Jt: 0, Jf: 4}, // 3 vlan tag? else reject
		{Code: ldh, K: 16},                   // 4
		{Code: jeq, K: 0x8863, Jt: 1},        // 5 -> accept
		{Code: jeq, K: 0x8864, Jt: 0, Jf: 1}, // 6 -> accept else reject
		{Code: ret, K: accp},                 // 7 accept
		{Code: ret, K: 0},                    // 8 reject
	}
}

func openLinuxIO(name string) (*linuxIO, error) {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return nil, err
	}
	if len(ifc.HardwareAddr) != 6 && ifc.Flags&net.FlagLoopback == 0 {
		return nil, fmt.Errorf("%s has no 6-byte MAC", name)
	}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, int(htons(unix.ETH_P_ALL)))
	if err != nil {
		return nil, err
	}
	fail := func(e error) (*linuxIO, error) { unix.Close(fd); return nil, e }
	prog := pppoeFilter()
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	if err := unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &fprog); err != nil {
		return fail(fmt.Errorf("attach filter: %w", err))
	}
	if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_AUXDATA, 1); err != nil {
		return fail(fmt.Errorf("PACKET_AUXDATA: %w", err))
	}
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 4<<20)
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: ifc.Index}); err != nil {
		return fail(err)
	}
	io := &linuxIO{fd: fd, rbuf: make([]byte, 65536), oob: make([]byte, unix.CmsgSpace(int(unsafe.Sizeof(unix.TpacketAuxdata{}))))}
	copy(io.mac[:], ifc.HardwareAddr)
	return io, nil
}

func (l *linuxIO) MAC() [6]byte { return l.mac }
func (l *linuxIO) Close() error { return unix.Close(l.fd) }

func (l *linuxIO) Write(frame []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return unix.Send(l.fd, frame, 0)
}

// Read is called from a single goroutine per line (the client session loop).
func (l *linuxIO) Read(timeout time.Duration) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	for {
		left := time.Until(deadline)
		if left < 0 {
			left = 0
		}
		fds := []unix.PollFd{{Fd: int32(l.fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, int(left/time.Millisecond)+1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return nil, err
		}
		if n == 0 {
			return nil, nil
		}
		nr, oobn, _, from, err := unix.Recvmsg(l.fd, l.rbuf, l.oob, unix.MSG_DONTWAIT)
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
				if time.Now().After(deadline) {
					return nil, nil
				}
				continue
			}
			return nil, err
		}
		if ll, ok := from.(*unix.SockaddrLinklayer); ok && ll.Pkttype == unix.PACKET_OUTGOING {
			continue // our own transmission
		}
		frame := append([]byte(nil), l.rbuf[:nr]...)
		return restoreVLAN(frame, l.oob[:oobn]), nil
	}
}

// restoreVLAN re-inserts a tag the NIC stripped into packet metadata.
func restoreVLAN(frame, oob []byte) []byte {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return frame
	}
	for _, m := range msgs {
		if m.Header.Level != unix.SOL_PACKET || m.Header.Type != unix.PACKET_AUXDATA || len(m.Data) < int(unsafe.Sizeof(unix.TpacketAuxdata{})) {
			continue
		}
		aux := (*unix.TpacketAuxdata)(unsafe.Pointer(&m.Data[0]))
		const vlanValid, tpidValid = 0x10, 0x40
		if aux.Status&vlanValid == 0 || len(frame) < 14 {
			return frame
		}
		tpid := uint16(0x8100)
		if aux.Status&tpidValid != 0 {
			tpid = aux.Vlan_tpid
		}
		return insertTag(frame, tpid, aux.Vlan_tci)
	}
	return frame
}

func insertTag(frame []byte, tpid, tci uint16) []byte {
	out := make([]byte, len(frame)+4)
	copy(out, frame[:12])
	binary.BigEndian.PutUint16(out[12:], tpid)
	binary.BigEndian.PutUint16(out[14:], tci)
	copy(out[16:], frame[12:])
	return out
}
