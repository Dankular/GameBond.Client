package lan

import (
	"fmt"
	"net"
	"sync"
	"time"
)

// LocalCounters makes the client's local handling of bridged frames visible. A frame the local
// handler consumes is never forwarded, so when it also produces no reply the device just times out
// and nothing else records why. Every such frame is counted here with a reason, and DHCP traffic
// is counted by message type.
type LocalCounters struct {
	mu         sync.Mutex
	unanswered map[string]uint64
	total      uint64
	dhcp       map[string]uint64
	dhcpByMAC  map[[6]byte]map[string]uint64 // per-device DHCP message counts (bounded by maxDHCPMACs)
	lastDHCP   map[string]time.Time          // when each DHCP message kind was last counted
	recent     [8]UnansweredFrame
	nRecent    int
	logf       func(format string, args ...any)
	now        func() time.Time
}

// UnansweredFrame is one frame that was handled locally and not answered.
type UnansweredFrame struct {
	MAC    string `json:"mac"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

// NewLocalCounters creates the counters. logf (optional) is called for the first occurrence of a
// reason and then each time its count reaches a power of two, so a flood stays quiet in the log.
func NewLocalCounters(logf func(format string, args ...any)) *LocalCounters {
	return &LocalCounters{unanswered: map[string]uint64{}, dhcp: map[string]uint64{}, logf: logf, now: time.Now}
}

// Unanswered records a locally handled frame that got no answer.
func (c *LocalCounters) Unanswered(reason string, mac [6]byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.total++
	n := c.unanswered[reason] + 1
	c.unanswered[reason] = n
	c.recent[c.nRecent%len(c.recent)] = UnansweredFrame{MAC: net.HardwareAddr(mac[:]).String(), Reason: reason, At: c.now().UTC().Format(time.RFC3339)}
	c.nRecent++
	logf := c.logf
	c.mu.Unlock()
	if logf != nil && n&(n-1) == 0 {
		logf("l2_bridge: local frame from %s handled but not answered: %s (count %d)", net.HardwareAddr(mac[:]), reason, n)
	}
}

// DHCP counts one DHCP message by kind (discover, offer, request, ack, nak, release, other).
func (c *LocalCounters) DHCP(kind string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.dhcp[kind]++
	c.mu.Unlock()
}

// maxDHCPMACs bounds the per-device DHCP table; devices beyond it are only counted in the totals.
const maxDHCPMACs = 1024

// DHCPFor counts one DHCP message by kind (as DHCP does) and also against the device it concerns.
func (c *LocalCounters) DHCPFor(kind string, mac [6]byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.dhcp[kind]++
	if c.lastDHCP == nil {
		c.lastDHCP = map[string]time.Time{}
	}
	c.lastDHCP[kind] = c.now()
	m := c.dhcpByMAC[mac]
	if m == nil && len(c.dhcpByMAC) < maxDHCPMACs {
		if c.dhcpByMAC == nil {
			c.dhcpByMAC = map[[6]byte]map[string]uint64{}
		}
		m = map[string]uint64{}
		c.dhcpByMAC[mac] = m
	}
	if m != nil {
		m[kind]++
	}
	c.mu.Unlock()
}

// CountersView is a typed, copied view of the counters for the admin UI.
type CountersView struct {
	Unanswered       uint64
	Reasons          map[string]uint64
	DHCP             map[string]uint64
	DHCPByMAC        map[string]map[string]uint64 // lower-case MAC to kind to count
	LastDHCP         map[string]time.Time
	RecentUnanswered []UnansweredFrame
}

// View copies the counters under the lock.
func (c *LocalCounters) View() CountersView {
	v := CountersView{Reasons: map[string]uint64{}, DHCP: map[string]uint64{}, DHCPByMAC: map[string]map[string]uint64{}, LastDHCP: map[string]time.Time{}}
	if c == nil {
		return v
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v.Unanswered = c.total
	for k, n := range c.unanswered {
		v.Reasons[k] = n
	}
	for k, n := range c.dhcp {
		v.DHCP[k] = n
	}
	for mac, kinds := range c.dhcpByMAC {
		m := make(map[string]uint64, len(kinds))
		for k, n := range kinds {
			m[k] = n
		}
		v.DHCPByMAC[net.HardwareAddr(mac[:]).String()] = m
	}
	for k, t := range c.lastDHCP {
		v.LastDHCP[k] = t
	}
	n := min(c.nRecent, len(c.recent))
	for i := c.nRecent - n; i < c.nRecent; i++ {
		v.RecentUnanswered = append(v.RecentUnanswered, c.recent[i%len(c.recent)])
	}
	return v
}

// UnansweredTotal is the number of local frames handled without an answer.
func (c *LocalCounters) UnansweredTotal() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// Snapshot is the status view merged into the l2_bridge stats.
func (c *LocalCounters) Snapshot() map[string]any {
	out := map[string]any{}
	if c == nil {
		return out
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	reasons := make(map[string]uint64, len(c.unanswered))
	for k, v := range c.unanswered {
		reasons[k] = v
	}
	out["local_unanswered"] = c.total
	out["local_unanswered_reasons"] = reasons
	d := map[string]uint64{"discover": 0, "offer": 0, "request": 0, "ack": 0, "nak": 0}
	for k, v := range c.dhcp {
		d[k] = v
	}
	out["dhcp"] = d
	n := min(c.nRecent, len(c.recent))
	recent := make([]UnansweredFrame, 0, n)
	for i := c.nRecent - n; i < c.nRecent; i++ {
		recent = append(recent, c.recent[i%len(c.recent)])
	}
	out["local_unanswered_recent"] = recent
	return out
}

func (c *LocalCounters) String() string { return fmt.Sprintf("unanswered=%d", c.UnansweredTotal()) }
