package gvisorlink

import (
	"bytes"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Dankular/GameBond.Core/bond"
)

// The flow tracker observes the application side of the stack: every packet an application injects
// (ForwardIP, upstream) and every packet the stack hands back to it (pumpClient, downstream). It is
// a read-only mirror: it never influences forwarding, and it has its own lock so a snapshot never
// holds up the data path longer than a map copy.
//
// gVisor does not export its connection-tracking table, so this is the only flow view available.
// Bridged LAN devices are switched at layer 2 by lan.L2Bridge and never reach the stack as flows;
// their traffic is counted per MAC by the bridge instead.

const (
	flowIdleUDP   = 60 * time.Second
	flowIdleTCP   = 5 * time.Minute
	flowIdleDone  = 10 * time.Second // after FIN or RST
	maxTrackFlows = maxFlowMetadata
)

type flowEndpoint struct {
	ip   [4]byte
	port uint16
}

// flowKey is direction independent: the lower endpoint comes first.
type flowKey struct {
	proto byte
	a, b  flowEndpoint
}

type flowStat struct {
	proto       byte
	src, dst    flowEndpoint // the direction of the first packet seen
	first, last time.Time
	up, down    uint64 // bytes of IP packets, initiator to responder and back
	pktsUp      uint64
	pktsDown    uint64
	fin, rst    bool
}

type flowTracker struct {
	mu    sync.Mutex
	flows map[flowKey]*flowStat
}

func (e flowEndpoint) less(o flowEndpoint) bool {
	if c := bytes.Compare(e.ip[:], o.ip[:]); c != 0 {
		return c < 0
	}
	return e.port < o.port
}

func keyFor(proto byte, src, dst flowEndpoint) flowKey {
	if dst.less(src) {
		src, dst = dst, src
	}
	return flowKey{proto: proto, a: src, b: dst}
}

func endpoints(info bond.IPv4Info) (src, dst flowEndpoint) {
	src.ip, dst.ip = info.Source, info.Destination
	if info.HasPorts {
		src.port, dst.port = info.SourcePort, info.DestinationPort
	}
	return src, dst
}

func tcpFlags(info bond.IPv4Info, packet []byte) (fin, rst bool) {
	if info.Protocol != 6 || info.Fragmented || len(packet) < info.HeaderLength+14 {
		return false, false
	}
	f := packet[info.HeaderLength+13]
	return f&1 != 0, f&4 != 0
}

// noteUp records an application packet entering the stack.
func (t *flowTracker) noteUp(info bond.IPv4Info, packet []byte, now time.Time) {
	src, dst := endpoints(info)
	key := keyFor(info.Protocol, src, dst)
	fin, rst := tcpFlags(info, packet)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.flows == nil {
		t.flows = make(map[flowKey]*flowStat)
	}
	st := t.flows[key]
	if st == nil {
		if len(t.flows) >= maxTrackFlows {
			t.pruneLocked(now)
			if len(t.flows) >= maxTrackFlows {
				return // full of live flows: stop adding rather than evict traffic that is in use
			}
		}
		st = &flowStat{proto: info.Protocol, src: src, dst: dst, first: now}
		t.flows[key] = st
	}
	st.last = now
	if src == st.src {
		st.up += uint64(len(packet))
		st.pktsUp++
	} else {
		st.down += uint64(len(packet))
		st.pktsDown++
	}
	st.fin = st.fin || fin
	st.rst = st.rst || rst
}

// noteDown records a packet the stack returns to the application. It only updates a flow the
// application opened; stray inbound packets are not tracked.
func (t *flowTracker) noteDown(packet []byte, now time.Time) {
	info, err := bond.ParseIPv4(packet)
	if err != nil {
		return
	}
	src, dst := endpoints(info)
	key := keyFor(info.Protocol, src, dst)
	fin, rst := tcpFlags(info, packet)
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.flows[key]
	if st == nil {
		return
	}
	st.last = now
	if src == st.src {
		st.up += uint64(len(packet))
		st.pktsUp++
	} else {
		st.down += uint64(len(packet))
		st.pktsDown++
	}
	st.fin = st.fin || fin
	st.rst = st.rst || rst
}

func (s *flowStat) idle() time.Duration {
	switch {
	case s.fin || s.rst:
		return flowIdleDone
	case s.proto == 6:
		return flowIdleTCP
	}
	return flowIdleUDP
}

func (t *flowTracker) pruneLocked(now time.Time) {
	for k, s := range t.flows {
		if now.Sub(s.last) > s.idle() {
			delete(t.flows, k)
		}
	}
}

// FlowRow is one live flow as the admin API reports it.
type FlowRow struct {
	Proto      string `json:"proto"`
	Src        string `json:"src"`
	Dst        string `json:"dst"`
	State      string `json:"state"`
	AgeSeconds int64  `json:"age_seconds"`
	BytesUp    uint64 `json:"bytes_up"`
	BytesDown  uint64 `json:"bytes_down"`
	MAC        string `json:"mac"`
	NATTo      string `json:"nat_to"`

	last time.Time
	sip  netip.Addr
	dip  netip.Addr
	sprt uint16
	dprt uint16
}

// snapshot copies the live flows. Idle ones are skipped (they are pruned when the table fills).
func (t *flowTracker) snapshot(now time.Time) []FlowRow {
	t.mu.Lock()
	rows := make([]FlowRow, 0, len(t.flows))
	for _, s := range t.flows {
		if now.Sub(s.last) > s.idle() {
			continue
		}
		rows = append(rows, rowFor(s, now))
	}
	t.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].last.Equal(rows[j].last) {
			return rows[i].last.After(rows[j].last)
		}
		return rows[i].Src+rows[i].Dst < rows[j].Src+rows[j].Dst
	})
	return rows
}

func rowFor(s *flowStat, now time.Time) FlowRow {
	r := FlowRow{Proto: protoName(s.proto), State: flowState(s), AgeSeconds: int64(now.Sub(s.first).Seconds()),
		BytesUp: s.up, BytesDown: s.down, last: s.last,
		sip: netip.AddrFrom4(s.src.ip), dip: netip.AddrFrom4(s.dst.ip), sprt: s.src.port, dprt: s.dst.port}
	r.Src, r.Dst = endpointString(s.proto, s.src), endpointString(s.proto, s.dst)
	return r
}

func endpointString(proto byte, e flowEndpoint) string {
	a := netip.AddrFrom4(e.ip)
	if proto == 6 || proto == 17 {
		return netip.AddrPortFrom(a, e.port).String()
	}
	return a.String()
}

func protoName(p byte) string {
	switch p {
	case 6:
		return "tcp"
	case 17:
		return "udp"
	case 1:
		return "icmp"
	}
	return "ip" + strconv.Itoa(int(p))
}

// flowState is derived from what the tracker has seen; it is not a copy of gVisor's TCP state
// machine (which is not exported). TCP: syn_sent (nothing back yet), established (traffic in both
// directions), closing (a FIN was seen), reset. UDP/ICMP: unreplied or replied, as conntrack says.
func flowState(s *flowStat) string {
	switch {
	case s.rst:
		return "reset"
	case s.fin:
		return "closing"
	case s.pktsDown == 0:
		if s.proto == 6 {
			return "syn_sent"
		}
		return "unreplied"
	case s.proto == 6:
		return "established"
	}
	return "replied"
}
