package lan

import (
	"fmt"
	"sort"
	"time"
)

// maxMACStats bounds the per-MAC activity table. A device beyond the bound is still forwarded; it
// only has no activity row (the switch's own MAC cap protects the domain separately).
const maxMACStats = 4096

type macStat struct {
	first, last time.Time
	up, down    uint64 // bytes from / to the device
	framesUp    uint64
	framesDown  uint64
}

// noteMAC records one frame. Upstream frames (from the adapter) are keyed by their source MAC and
// create the row; downstream frames only update a row that already exists, so a flood of unknown
// unicast destinations cannot grow the table. It is on the data path: one short mutex hold.
func (b *L2Bridge) noteMAC(mac []byte, n int, up bool) {
	if len(mac) != 6 {
		return
	}
	var key [6]byte
	copy(key[:], mac)
	now := b.now()
	b.macMu.Lock()
	defer b.macMu.Unlock()
	st := b.macs[key]
	if st == nil {
		if !up || len(b.macs) >= maxMACStats {
			return
		}
		if b.macs == nil {
			b.macs = make(map[[6]byte]*macStat)
		}
		st = &macStat{first: now}
		b.macs[key] = st
	}
	if up {
		st.last = now
		st.up += uint64(n)
		st.framesUp++
	} else {
		st.down += uint64(n)
		st.framesDown++
	}
}

// MACEntry is one row of the bridge's MAC table.
type MACEntry struct {
	MAC        string `json:"mac"`
	Port       string `json:"port"` // the adapter name for the LAN side, "bond" for the tunnel side
	VLAN       uint16 `json:"vlan,omitempty"`
	AgeSeconds int64  `json:"age_seconds"`
	FirstSeen  int64  `json:"first_seen"` // unix seconds; 0 when only the switch table knows the MAC
	LastSeen   int64  `json:"last_seen"`  // unix seconds
	BytesUp    uint64 `json:"bytes_up"`   // device to network
	BytesDown  uint64 `json:"bytes_down"` // network to device (unicast delivered to the adapter)
	FramesUp   uint64 `json:"frames_up"`
	FramesDown uint64 `json:"frames_down"`
	Local      bool   `json:"local"` // learned behind the adapter (a bridged device)
}

// PortName is the adapter-side port name used in MACEntry.Port.
func (b *L2Bridge) PortName() string { return b.cfg.Name }

// MACTable returns a snapshot of the switch's learned MACs joined with the per-device activity the
// bridge keeps. Both sources are copied under their own locks and released before the result is
// assembled, so the data path is never held. At most limit rows are returned (limit <= 0 means no
// bound); truncated reports whether rows were dropped. Rows are ordered by MAC.
func (b *L2Bridge) MACTable(limit int) (rows []MACEntry, truncated bool) {
	now := b.now()
	fdb := b.sw.FDBEntries()
	b.macMu.Lock()
	stats := make(map[[6]byte]macStat, len(b.macs))
	for k, v := range b.macs {
		stats[k] = *v
	}
	b.macMu.Unlock()
	rows = make([]MACEntry, 0, len(fdb))
	seen := make(map[[6]byte]bool, len(fdb))
	for _, e := range fdb {
		local := e.Port == L2PortLAN
		row := MACEntry{MAC: macString(e.MAC), VLAN: e.VLAN, Local: local, AgeSeconds: int64(e.Age.Seconds()), LastSeen: now.Add(-e.Age).Unix()}
		if local {
			row.Port = b.cfg.Name
		} else {
			row.Port = "bond"
		}
		if st, ok := stats[e.MAC]; ok {
			fillMACStat(&row, st, now)
		}
		seen[e.MAC] = true
		rows = append(rows, row)
	}
	// A device that spoke but has aged out of the switch table is still worth showing as recently seen.
	for k, st := range stats {
		if seen[k] {
			continue
		}
		row := MACEntry{MAC: macString(k), Port: b.cfg.Name, Local: true}
		fillMACStat(&row, st, now)
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].MAC < rows[j].MAC })
	if limit > 0 && len(rows) > limit {
		rows, truncated = rows[:limit], true
	}
	return rows, truncated
}

func fillMACStat(row *MACEntry, st macStat, now time.Time) {
	row.FirstSeen = st.first.Unix()
	row.BytesUp, row.BytesDown, row.FramesUp, row.FramesDown = st.up, st.down, st.framesUp, st.framesDown
	if !st.last.IsZero() {
		row.LastSeen = st.last.Unix()
		row.AgeSeconds = max(0, int64(now.Sub(st.last).Seconds()))
	}
}

func macString(m [6]byte) string {
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", m[0], m[1], m[2], m[3], m[4], m[5])
}

// BridgeCounters is the stats subset the admin UI shows (a typed view of Stats).
type BridgeCounters struct {
	Up, Down, Local, EchoDrops, LocalReplies uint64
}

// Counters returns the bridge's frame counters without building the full Stats map.
func (b *L2Bridge) Counters() BridgeCounters {
	return BridgeCounters{Up: b.toTunnel.Load(), Down: b.fromTunnel.Load(), Local: b.localHandled.Load(), EchoDrops: b.echoDrops.Load(), LocalReplies: b.localReply.Load()}
}
