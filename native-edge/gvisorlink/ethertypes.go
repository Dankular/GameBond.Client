package gvisorlink

import (
	"encoding/binary"
	"fmt"
	"sort"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
)

// The client stack runs IPv4 and ARP only, so any other EtherType injected into a NIC is counted by
// gVisor as unknown_l3_protocol without saying what it was. ethStats keeps a small, bounded table of
// those EtherTypes per NIC and direction so the admin Stack view can explain the drop reason.
const (
	// MaxEtherTypesPerNIC is the number of distinct unhandled EtherTypes kept per NIC; more go to "other".
	MaxEtherTypesPerNIC = 32

	etherIPv4 = 0x0800
	etherARP  = 0x0806
	etherIPv6 = 0x86dd

	ethNICSlots = 4 // index = NIC id (1 app, 2 bond, 3 lan); other ids are ignored
)

// icmp6Types is the fixed set of ICMPv6 types that get their own counter; every other type is "other".
var icmp6Types = [...]struct {
	typ  uint8
	name string
}{
	{1, "dest_unreachable"}, {2, "packet_too_big"}, {3, "time_exceeded"}, {4, "param_problem"},
	{128, "echo_request"}, {129, "echo_reply"},
	{130, "mld_query"}, {131, "mld_report"}, {132, "mld_done"},
	{133, "router_solicit"}, {134, "router_advert"}, {135, "neighbor_solicit"}, {136, "neighbor_advert"},
	{137, "redirect"}, {143, "mldv2_report"},
}

const icmp6Other = len(icmp6Types) // index of the "other" counter

var icmp6Index = func() (m [256]int8) {
	for i := range m {
		m[i] = int8(icmp6Other)
	}
	for i, t := range icmp6Types {
		m[t.typ] = int8(i)
	}
	return
}()

// EtherTypeName names the EtherTypes the admin view recognises.
func EtherTypeName(t uint16) string {
	switch t {
	case 0x86dd:
		return "IPv6"
	case 0x88cc:
		return "LLDP"
	case 0x8100:
		return "VLAN"
	case 0x88a8:
		return "QinQ"
	case 0x8863:
		return "PPPoE discovery"
	case 0x8864:
		return "PPPoE session"
	case 0x0842:
		return "WoL"
	case 0x888e:
		return "EAPOL"
	case 0x22f0:
		return "AVB"
	}
	return "unknown"
}

// parseEtherType returns the EtherType of an Ethernet frame, looking through at most two 802.1Q/802.1ad
// tags, and the offset of the layer-3 header. ok is false for a frame shorter than its headers.
func parseEtherType(frame []byte) (et uint16, off int, ok bool) {
	if len(frame) < ethernetHeaderSize {
		return 0, 0, false
	}
	et, off = binary.BigEndian.Uint16(frame[12:14]), ethernetHeaderSize
	for i := 0; i < 2 && (et == 0x8100 || et == 0x88a8); i++ {
		if len(frame) < off+4 {
			return 0, 0, false
		}
		et = binary.BigEndian.Uint16(frame[off+2 : off+4])
		off += 4
	}
	return et, off, true
}

type ethEntry struct {
	et       uint16
	rx, tx   uint64
	lastMAC  [6]byte
	lastSeen int64
}

// ethTable is one NIC's table. The mutex is private and held only for a few stores, never across a call.
type ethTable struct {
	mu               sync.Mutex
	n                int
	entries          [MaxEtherTypesPerNIC]ethEntry
	otherRx, otherTx uint64
	otherMAC         [6]byte
	otherSeen        int64
	icmp6            [len(icmp6Types) + 1]uint64
}

type ethStats struct {
	nics [ethNICSlots]ethTable
}

// noteFrame counts one frame injected into (tx false) or read from (tx true) NIC id. IPv4 and ARP return
// before any lock is taken. It never allocates and holds its lock only for a few stores.
func (e *ethStats) noteFrame(id tcpip.NICID, tx bool, frame []byte) {
	if id <= 0 || int(id) >= ethNICSlots {
		return
	}
	et, off, ok := parseEtherType(frame)
	if !ok {
		return
	}
	if et == etherIPv4 || et == etherARP {
		// An untagged frame, or any frame the stack itself emitted (tx), is ordinary traffic. A
		// VLAN-tagged IPv4/ARP frame injected into a NIC is not: the channel endpoint does not
		// strip tags, so the stack sees the outer TPID, finds no protocol and drops it as
		// unknown_l3_protocol. Account it under its outer TPID (0x8100/0x88a8/0x9100) instead of
		// hiding it behind the inner type.
		if tx || off == ethernetHeaderSize {
			return
		}
		et = binary.BigEndian.Uint16(frame[12:14])
	}
	icmpIdx := -1
	if et == etherIPv6 && len(frame) >= off+41 && frame[off]>>4 == 6 && frame[off+6] == 58 {
		icmpIdx = int(icmp6Index[frame[off+40]])
	}
	now := time.Now().Unix()
	t := &e.nics[id]
	t.mu.Lock()
	defer t.mu.Unlock()
	if icmpIdx >= 0 {
		t.icmp6[icmpIdx]++
	}
	var ent *ethEntry
	for i := 0; i < t.n; i++ {
		if t.entries[i].et == et {
			ent = &t.entries[i]
			break
		}
	}
	if ent == nil && t.n < MaxEtherTypesPerNIC {
		ent = &t.entries[t.n]
		ent.et = et
		t.n++
	}
	if ent == nil {
		if tx {
			t.otherTx++
		} else {
			t.otherRx++
		}
		copy(t.otherMAC[:], frame[6:12])
		t.otherSeen = now
		return
	}
	if tx {
		ent.tx++
	} else {
		ent.rx++
	}
	copy(ent.lastMAC[:], frame[6:12])
	ent.lastSeen = now
}

// EtherTypeRow is one row of the "ethertypes" table.
type EtherTypeRow struct {
	EtherType string `json:"ethertype"`
	Name      string `json:"name"`
	Rx        uint64 `json:"rx"`
	Tx        uint64 `json:"tx"`
	LastMAC   string `json:"last_mac"`
	LastSeen  int64  `json:"last_seen"`
}

func macString(m [6]byte) string {
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", m[0], m[1], m[2], m[3], m[4], m[5])
}

// snapshot copies every NIC's tables under its lock. NICs with nothing recorded are omitted. The ICMPv6
// counts are rx and tx together.
func (e *ethStats) snapshot() (map[string][]EtherTypeRow, map[string]map[string]uint64) {
	types := map[string][]EtherTypeRow{}
	icmp := map[string]map[string]uint64{}
	for id := 1; id < ethNICSlots; id++ {
		t := &e.nics[id]
		t.mu.Lock()
		rows := make([]EtherTypeRow, 0, t.n+1)
		for i := 0; i < t.n; i++ {
			en := t.entries[i]
			rows = append(rows, EtherTypeRow{EtherType: fmt.Sprintf("0x%04x", en.et), Name: EtherTypeName(en.et), Rx: en.rx, Tx: en.tx,
				LastMAC: macString(en.lastMAC), LastSeen: en.lastSeen})
		}
		other := EtherTypeRow{EtherType: "other", Name: "other", Rx: t.otherRx, Tx: t.otherTx, LastMAC: macString(t.otherMAC), LastSeen: t.otherSeen}
		counts := t.icmp6
		t.mu.Unlock()
		sort.SliceStable(rows, func(i, j int) bool {
			if a, b := rows[i].Rx+rows[i].Tx, rows[j].Rx+rows[j].Tx; a != b {
				return a > b
			}
			return rows[i].EtherType < rows[j].EtherType
		})
		if other.Rx+other.Tx > 0 {
			rows = append(rows, other)
		}
		name := nicName(tcpip.NICID(id))
		if len(rows) > 0 {
			types[name] = rows
		}
		m := map[string]uint64{}
		for i, c := range counts {
			if c == 0 {
				continue
			}
			if i == icmp6Other {
				m["other"] = c
			} else {
				m[icmp6Types[i].name] = c
			}
		}
		if len(m) > 0 {
			icmp[name] = m
		}
	}
	return types, icmp
}

// untagPriority returns frame without its 802.1Q header when it is priority-tagged: VLAN ID 0 carries only
// an 802.1p priority and IEEE 802.1Q requires receivers to treat the frame as untagged. The channel endpoint
// does not strip tags, so without this the stack drops such an IPv4 or ARP frame as unknown_l3_protocol.
// Frames with a real VLAN ID, or tagged with anything but IPv4/ARP inside, are returned unchanged.
func untagPriority(frame []byte) []byte {
	if len(frame) < ethernetHeaderSize+4 || binary.BigEndian.Uint16(frame[12:14]) != 0x8100 {
		return frame
	}
	if binary.BigEndian.Uint16(frame[14:16])&0x0fff != 0 {
		return frame
	}
	if inner := binary.BigEndian.Uint16(frame[16:18]); inner != etherIPv4 && inner != etherARP {
		return frame
	}
	out := make([]byte, len(frame)-4)
	copy(out[:12], frame[:12])
	copy(out[12:], frame[16:])
	return out
}
