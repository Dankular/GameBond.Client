// Package vlanshim turns one 802.1Q trunk cable into several independent Ethernet segments.
//
// A multi-WAN router delivers each WAN on its own VLAN over a single cable. The Windows drivers on
// the usual NICs (Realtek, ASIX) cannot create VLAN sub-interfaces, so the shim does it in user
// space: it reads raw frames from the trunk adapter, strips the tag, and hands the untagged frame to
// the port for that VLAN (a virtual Ethernet adapter the OS sees as an ordinary NIC); frames from a
// port get the VLAN tag put back and go out the trunk. Each port then behaves like a normal adapter,
// so DHCP, secondary addresses, adapter pinning, ECN and path MTU discovery all keep working, and the
// bonding core sees one more ordinary uplink.
//
// The shim never inspects or alters anything above the Ethernet header, so it cannot touch the
// bond's first-packet-wins dedup, FEC or frame recovery.
package vlanshim

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/lan"
)

const (
	tpid8021Q  = 0x8100
	tpid8021ad = 0x88a8
	tpidLegacy = 0x9100
	macBytes   = 12 // destination + source MAC
	tagBytes   = 4
	ethHeader  = 14
	// MaxVID is the highest usable VLAN ID (0 is priority-only, 4095 is reserved).
	MaxVID = 4094
)

// Port is one VLAN's untagged side.
type Port struct {
	Name string
	VID  uint16 // 1..4094
	PCP  uint8  // 802.1p priority to stamp on frames sent to the trunk, 0..7
	IO   lan.FrameIO
}

// Config describes one trunk and its ports.
type Config struct {
	Trunk lan.FrameIO
	Ports []Port
	// MTU is the L3 MTU of each port (default 1500). A frame whose payload exceeds it is dropped.
	MTU int
	// Poll bounds how long a Read blocks so the loops notice cancellation (default 100ms).
	Poll time.Duration
}

// PortStats are one VLAN's counters.
type PortStats struct {
	Name         string `json:"name"`
	VID          uint16 `json:"vid"`
	ToPort       uint64 `json:"to_port"`
	ToTrunk      uint64 `json:"to_trunk"`
	DropOversize uint64 `json:"drop_oversize"`
	DropTagged   uint64 `json:"drop_port_tagged"`
	DropShort    uint64 `json:"drop_short"`
	WriteErrors  uint64 `json:"write_errors"`
}

// Stats are the shim's counters. TaggedRX and UntaggedRX together prove whether the adapter driver
// preserves VLAN tags: a trunk that reports UntaggedRX but never TaggedRX is having its tags stripped
// before user space sees them, and no VLAN can work on it.
type Stats struct {
	TaggedRX      uint64      `json:"tagged_rx"`
	UntaggedRX    uint64      `json:"untagged_rx"`
	DropUnknown   uint64      `json:"drop_unknown_vid"`
	DropStacked   uint64      `json:"drop_stacked_tags"`
	DropShortRX   uint64      `json:"drop_short_rx"`
	TrunkWriteErr uint64      `json:"trunk_write_errors"`
	Ports         []PortStats `json:"ports"`
}

type portState struct {
	Port
	toPort, toTrunk, dropOversize, dropTagged, dropShort, writeErrors atomic.Uint64
}

// Shim bridges the trunk and its ports.
type Shim struct {
	cfg   Config
	ports map[uint16]*portState
	order []*portState

	trunkMu sync.Mutex // serialises writes to the trunk from every port goroutine

	taggedRX, untaggedRX, dropUnknown, dropStacked, dropShortRX, trunkWriteErr atomic.Uint64
}

// New validates the configuration.
func New(cfg Config) (*Shim, error) {
	if cfg.Trunk == nil {
		return nil, errors.New("vlanshim: no trunk adapter")
	}
	if len(cfg.Ports) == 0 {
		return nil, errors.New("vlanshim: no ports")
	}
	if cfg.MTU == 0 {
		cfg.MTU = 1500
	}
	if cfg.MTU < 576 || cfg.MTU > 9000 {
		return nil, fmt.Errorf("vlanshim: MTU %d out of range", cfg.MTU)
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 100 * time.Millisecond
	}
	s := &Shim{cfg: cfg, ports: map[uint16]*portState{}}
	for _, p := range cfg.Ports {
		if p.IO == nil {
			return nil, fmt.Errorf("vlanshim: port %q has no adapter", p.Name)
		}
		if p.VID < 1 || p.VID > MaxVID {
			return nil, fmt.Errorf("vlanshim: port %q VLAN %d must be 1..%d", p.Name, p.VID, MaxVID)
		}
		if p.PCP > 7 {
			return nil, fmt.Errorf("vlanshim: port %q priority %d must be 0..7", p.Name, p.PCP)
		}
		if _, dup := s.ports[p.VID]; dup {
			return nil, fmt.Errorf("vlanshim: VLAN %d is used by two ports", p.VID)
		}
		ps := &portState{Port: p}
		s.ports[p.VID] = ps
		s.order = append(s.order, ps)
	}
	return s, nil
}

// Run bridges until ctx ends or an adapter closes.
func (s *Shim) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 1+len(s.order))
	go func() { errc <- s.trunkLoop(ctx) }()
	for _, p := range s.order {
		go func(p *portState) { errc <- s.portLoop(ctx, p) }(p)
	}
	err := <-errc
	cancel()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func (s *Shim) trunkLoop(ctx context.Context) error {
	for ctx.Err() == nil {
		frame, err := s.cfg.Trunk.Read(s.cfg.Poll)
		if err != nil {
			return fmt.Errorf("vlanshim: trunk: %w", err)
		}
		if frame != nil {
			s.fromTrunk(frame)
		}
	}
	return ctx.Err()
}

func (s *Shim) portLoop(ctx context.Context, p *portState) error {
	for ctx.Err() == nil {
		frame, err := p.IO.Read(s.cfg.Poll)
		if err != nil {
			return fmt.Errorf("vlanshim: port %s: %w", p.Name, err)
		}
		if frame != nil {
			s.fromPort(p, frame)
		}
	}
	return ctx.Err()
}

func isTPID(v uint16) bool { return v == tpid8021Q || v == tpid8021ad || v == tpidLegacy }

// fromTrunk delivers one trunk frame to the port for its VLAN with the tag removed.
func (s *Shim) fromTrunk(frame []byte) {
	if len(frame) < ethHeader {
		s.dropShortRX.Add(1)
		return
	}
	outer := binary.BigEndian.Uint16(frame[12:14])
	if !isTPID(outer) {
		s.untaggedRX.Add(1) // no VLAN: nothing here belongs to a port
		return
	}
	if len(frame) < ethHeader+tagBytes {
		s.dropShortRX.Add(1)
		return
	}
	s.taggedRX.Add(1)
	vid := binary.BigEndian.Uint16(frame[14:16]) & 0x0fff
	inner := binary.BigEndian.Uint16(frame[16:18])
	if isTPID(inner) {
		s.dropStacked.Add(1) // Q-in-Q is not carried across a port
		return
	}
	p, ok := s.ports[vid]
	if !ok {
		s.dropUnknown.Add(1)
		return
	}
	out := make([]byte, 0, len(frame)-tagBytes)
	out = append(out, frame[:macBytes]...)
	out = append(out, frame[macBytes+tagBytes:]...)
	if len(out)-ethHeader > s.cfg.MTU {
		p.dropOversize.Add(1)
		return
	}
	if err := p.IO.Write(out); err != nil {
		p.writeErrors.Add(1)
		return
	}
	p.toPort.Add(1)
}

// fromPort puts the VLAN tag on one port frame and sends it out the trunk.
func (s *Shim) fromPort(p *portState, frame []byte) {
	if len(frame) < ethHeader {
		p.dropShort.Add(1)
		return
	}
	if isTPID(binary.BigEndian.Uint16(frame[12:14])) {
		p.dropTagged.Add(1) // a port is an access port: it must send untagged frames
		return
	}
	if len(frame)-ethHeader > s.cfg.MTU {
		p.dropOversize.Add(1)
		return
	}
	out := make([]byte, 0, len(frame)+tagBytes)
	out = append(out, frame[:macBytes]...)
	var tag [tagBytes]byte
	binary.BigEndian.PutUint16(tag[0:2], tpid8021Q)
	binary.BigEndian.PutUint16(tag[2:4], uint16(p.PCP)<<13|p.VID)
	out = append(out, tag[:]...)
	out = append(out, frame[macBytes:]...)
	s.trunkMu.Lock()
	err := s.cfg.Trunk.Write(out)
	s.trunkMu.Unlock()
	if err != nil {
		s.trunkWriteErr.Add(1)
		p.writeErrors.Add(1)
		return
	}
	p.toTrunk.Add(1)
}

// Stats returns a snapshot of the counters.
func (s *Shim) Stats() Stats {
	st := Stats{
		TaggedRX: s.taggedRX.Load(), UntaggedRX: s.untaggedRX.Load(), DropUnknown: s.dropUnknown.Load(),
		DropStacked: s.dropStacked.Load(), DropShortRX: s.dropShortRX.Load(), TrunkWriteErr: s.trunkWriteErr.Load(),
	}
	for _, p := range s.order {
		st.Ports = append(st.Ports, PortStats{
			Name: p.Name, VID: p.VID, ToPort: p.toPort.Load(), ToTrunk: p.toTrunk.Load(),
			DropOversize: p.dropOversize.Load(), DropTagged: p.dropTagged.Load(), DropShort: p.dropShort.Load(),
			WriteErrors: p.writeErrors.Load(),
		})
	}
	return st
}

// TagsStripped reports whether the trunk driver appears to remove VLAN tags before user space sees
// them: frames arrive, but none of them carry a tag.
func (st Stats) TagsStripped() bool { return st.UntaggedRX >= 50 && st.TaggedRX == 0 }
