package gvisorlink

import (
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/segstate"
)

// Device activity thresholds: a bridged device that sent a frame within onlineWindow is online, within
// idleWindow idle, and offline beyond that (or when it is known only from configuration).
const (
	onlineWindow = 2 * time.Minute
	// attentionWindow is how long an unanswered frame keeps flagging its device.
	attentionWindow = 10 * time.Minute
	idleWindow      = 15 * time.Minute
)

// ---- joined model -----------------------------------------------------------------------------

type reservation struct {
	mac, ip, name string
}

type leaseRow struct {
	mac, ip, name   string
	issued, expires int64
	reserved        bool
}

// model is one consistent copy of everything the L2 views join: bridge MAC table, neighbor cache,
// leases, reservations, segment state and the local counters. It is built once per request.
type model struct {
	now         time.Time
	bridge      []lan.MACEntry
	haveBridge  bool
	bridgeTrunc bool
	neigh       []neighborRow
	neighTrunc  bool
	leases      []leaseRow
	resv        []reservation
	seg         segstate.Document
	haveSeg     bool
	counters    lan.CountersView
	rangeStart  netip.Addr
	rangeEnd    netip.Addr
	leaseSecs   int
	serving     bool
	serverIP    netip.Addr
	devices     map[string]*Device // by lower-case MAC
	conflicts   []Conflict
	bridged     []Bridged
	proxies     map[string]bool // Ethernet sources of Wi-Fi client bridges (config proxy_sources)
	ipToMAC     map[netip.Addr]string
}

func macKey(m [6]byte) string { return strings.ToLower(net.HardwareAddr(m[:]).String()) }

func (v *StackView) build() *model {
	m := &model{now: v.now(), devices: map[string]*Device{}, ipToMAC: map[netip.Addr]string{}}
	if b := v.bridgeNow(); b != nil {
		m.bridge, m.bridgeTrunc = b.MACTable(v.cap())
		m.haveBridge = true
	}
	m.neigh, m.neighTrunc = v.neighbors()
	m.counters = v.l.counters.View()
	if st := v.store(); st != nil {
		m.seg, m.haveSeg = st.Snapshot(), true
	}
	v.l.mu.Lock()
	server := v.l.dhcp
	if v.l.clientAddr.IsValid() {
		m.serverIP = v.l.clientAddr.Addr()
	}
	v.l.mu.Unlock()
	if server != nil {
		m.serving = true
		cfg := server.Config()
		if d := cfg.DHCP; d != nil {
			m.rangeStart, m.rangeEnd, m.leaseSecs = d.Start, d.End, d.LeaseSeconds
			for _, r := range d.Reservations {
				m.resv = append(m.resv, reservation{mac: macKey(r.MAC), ip: r.IP.String(), name: r.Name})
			}
		}
	} else if m.haveSeg {
		m.rangeStart, _ = netip.ParseAddr(m.seg.DHCP.RangeStart)
		m.rangeEnd, _ = netip.ParseAddr(m.seg.DHCP.RangeEnd)
		m.leaseSecs = m.seg.DHCP.LeaseSeconds
		for _, r := range m.seg.Reservations {
			m.resv = append(m.resv, reservation{mac: strings.ToLower(r.MAC), ip: r.IP, name: r.Name})
		}
	}
	reserved := map[string]bool{}
	for _, r := range m.resv {
		reserved[r.mac] = true
	}
	if v.l.dhcpCfg != nil {
		for _, row := range v.l.dhcpCfg.leases.Rows() {
			if !m.now.Before(row.Expires) {
				continue
			}
			mk := macKey(row.MAC)
			m.leases = append(m.leases, leaseRow{mac: mk, ip: row.IP.String(), name: row.Hostname, issued: row.Granted.Unix(), expires: row.Expires.Unix(), reserved: reserved[mk]})
		}
	}
	if cfg := v.l.dhcpCfg; cfg != nil && len(cfg.ProxySources) > 0 {
		m.proxies = map[string]bool{}
		for mac := range cfg.ProxySources {
			m.proxies[macKey(mac)] = true
		}
	}
	m.joinDevices()
	m.findConflicts()
	v.events.observe(m.now, m.devices)
	return m
}

func (m *model) device(mac string) *Device {
	d := m.devices[mac]
	if d == nil {
		d = &Device{MAC: mac, Vendor: vendorFor(mac), Kind: "unknown", State: "offline", Attention: []string{}}
		m.devices[mac] = d
	}
	return d
}

func (m *model) hasLeaseOrReservation(mac string) bool {
	for _, l := range m.leases {
		if l.mac == mac {
			return true
		}
	}
	for _, r := range m.resv {
		if r.mac == mac {
			return true
		}
	}
	return false
}

// joinDevices merges the bridge MAC table, reservations, leases, segment-state devices and the LAN
// neighbor cache into one row per MAC.
func (m *model) joinDevices() {
	assigned := map[string]bool{} // has an address from a lease, a reservation or the segment state
	dynamicSeg := map[string]bool{}
	for _, r := range m.bridge {
		if !r.Local {
			continue
		}
		d := m.device(r.MAC)
		d.Port, d.FirstSeen, d.LastSeen = r.Port, r.FirstSeen, r.LastSeen
		d.BytesUp, d.BytesDown = r.BytesUp, r.BytesDown
	}
	for _, sd := range m.seg.Devices {
		mac := strings.ToLower(sd.MAC)
		d := m.device(mac)
		if sd.IP != "" {
			d.IP, assigned[mac] = sd.IP, true
		}
		if sd.Name != "" {
			d.Name = sd.Name
		}
		if sd.Kind == segstate.KindDynamic {
			dynamicSeg[mac] = sd.IP != ""
		}
		if t, err := time.Parse(time.RFC3339, sd.LeaseExpires); err == nil && m.now.Before(t) {
			d.LeaseExpires = t.Unix()
		}
		if t, err := time.Parse(time.RFC3339, sd.LastSeen); err == nil && t.Unix() > d.LastSeen {
			d.LastSeen = t.Unix()
		}
		if d.Port == "" {
			d.Port = sd.Port
		}
	}
	for _, r := range m.resv {
		d := m.device(r.mac)
		d.Kind, d.IP, assigned[r.mac] = "reserved", r.ip, true
		if r.name != "" {
			d.Name = r.name
		}
	}
	for _, l := range m.leases {
		d := m.device(l.mac)
		d.IP, d.LeaseExpires, assigned[l.mac] = l.ip, l.expires, true
		if l.reserved {
			d.Kind = "reserved"
		} else if d.Kind != "reserved" {
			d.Kind = "dynamic"
		}
		if d.Name == "" {
			d.Name = l.name
		}
	}
	for mac, hasIP := range dynamicSeg {
		if d := m.devices[mac]; d != nil && d.Kind == "unknown" && hasIP {
			d.Kind = "dynamic"
		}
	}
	for _, n := range m.neigh {
		if n.nic != "lan" || n.state == "incomplete" || n.state == "unreachable" {
			continue
		}
		d := m.device(n.mac)
		if d.IP == "" {
			d.IP = n.ip.String()
		}
		if d.NeighborState == "" {
			d.NeighborState = n.state
		}
	}
	for _, n := range m.neigh { // a neighbor entry for the device's own address wins over a LAN guess
		if d := m.devices[n.mac]; d != nil && d.IP == n.ip.String() && n.nic == "lan" {
			d.NeighborState = n.state
		}
	}
	for _, d := range m.devices {
		d.DHCP = DHCPCounts{}
		if c := m.counters.DHCPByMAC[d.MAC]; c != nil {
			d.DHCP = DHCPCounts{Discover: c["discover"], Offer: c["offer"], Request: c["request"], ACK: c["ack"], NAK: c["nak"]}
		}
		switch age := m.now.Unix() - d.LastSeen; {
		case d.LastSeen == 0:
			d.State = "offline"
		case age <= int64(onlineWindow.Seconds()):
			d.State = "online"
		case age <= int64(idleWindow.Seconds()):
			d.State = "idle"
		default:
			d.State = "offline"
		}
		if d.FirstSeen == 0 {
			d.FirstSeen = d.LastSeen
		}
		if ip, err := netip.ParseAddr(d.IP); err == nil {
			m.ipToMAC[ip] = d.MAC
		}
		if d.State != "offline" && !assigned[d.MAC] && d.Port != "" {
			d.Attention = append(d.Attention, "no_lease")
		}
	}
	seen := map[string]map[string]bool{}
	for _, u := range m.counters.RecentUnanswered {
		// An old frame must not flag a device forever: only recent ones need attention.
		if at, err := time.Parse(time.RFC3339, u.At); err == nil && m.now.Sub(at) > attentionWindow {
			continue
		}
		mac := strings.ToLower(u.MAC)
		d := m.devices[mac]
		if d == nil {
			d = m.device(mac)
		}
		if seen[mac] == nil {
			seen[mac] = map[string]bool{}
		}
		if !seen[mac][u.Reason] {
			seen[mac][u.Reason] = true
			d.Attention = append(d.Attention, "unanswered:"+u.Reason)
		}
	}
}

// findConflicts cross-checks the neighbor cache against leases and reservations.
func (m *model) findConflicts() {
	m.conflicts = []Conflict{}
	live := func(s string) bool { return s == "reachable" || s == "stale" || s == "delay" || s == "probe" }
	byIP := map[netip.Addr]map[string]bool{}
	lanIPs := map[string]map[string]bool{}
	for _, n := range m.neigh {
		if !live(n.state) {
			continue
		}
		if byIP[n.ip] == nil {
			byIP[n.ip] = map[string]bool{}
		}
		byIP[n.ip][n.mac] = true
		if n.nic == "lan" {
			if lanIPs[n.mac] == nil {
				lanIPs[n.mac] = map[string]bool{}
			}
			lanIPs[n.mac][n.ip.String()] = true
			if !m.hasLeaseOrReservation(n.mac) && !m.isBridge(n.mac) {
				m.conflict("arp_without_lease", n.ip.String()+" answers from "+n.mac+" with no lease or reservation", n.mac, n.ip.String())
			}
		}
	}
	for _, r := range m.resv {
		ip, err := netip.ParseAddr(r.ip)
		if err != nil {
			continue
		}
		for mac := range byIP[ip] {
			if mac != r.mac {
				if m.isBridge(mac) {
					m.explain(r.ip, r.mac, mac, sameUnit(r.mac, mac))
					continue
				}
				m.conflict("reservation_held_elsewhere", r.ip+" is reserved for "+r.mac+" but answers from "+mac, r.mac, r.ip)
			}
		}
	}
	for _, l := range m.leases {
		ip, err := netip.ParseAddr(l.ip)
		if err != nil {
			continue
		}
		for mac := range byIP[ip] {
			if mac != l.mac && !l.reserved {
				if m.isBridge(mac) {
					m.explain(l.ip, l.mac, mac, sameUnit(l.mac, mac))
					continue
				}
				m.conflict("duplicate_ip", l.ip+" is leased to "+l.mac+" but answers from "+mac, mac, l.ip)
			}
		}
	}
	ips := make([]netip.Addr, 0, len(byIP))
	for ip := range byIP {
		ips = append(ips, ip)
	}
	sort.Slice(ips, func(i, j int) bool { return ips[i].Less(ips[j]) })
	for _, ip := range ips {
		if macs := sortedKeys(byIP[ip]); len(macs) > 1 {
			bridge := 0
			for _, mac := range macs {
				if m.isBridge(mac) {
					bridge++
				}
			}
			if bridge > 0 && len(macs)-bridge <= 1 {
				continue // a Wi-Fi bridge relays for the one device that owns the address
			}
			m.conflict("duplicate_ip", ip.String()+" is claimed by "+strings.Join(macs, ", "), macs[0], ip.String())
		}
	}
	for _, mac := range sortedKeys(lanIPs) {
		if addrs := sortedKeys(lanIPs[mac]); len(addrs) > 1 && !m.isBridge(mac) {
			m.conflict("mac_multi_ip", mac+" answers for "+strings.Join(addrs, ", "), mac, addrs[0])
		}
	}
	for _, u := range m.counters.RecentUnanswered {
		m.conflict("unanswered", u.Reason, strings.ToLower(u.MAC), "")
	}
	for _, c := range m.conflicts {
		if c.Kind == "unanswered" || c.Kind == "arp_without_lease" || c.MAC == "" {
			continue
		}
		if d := m.devices[c.MAC]; d != nil && !hasString(d.Attention, "arp_conflict") {
			d.Attention = append(d.Attention, "arp_conflict")
		}
	}
}

// Bridged says an address is answered by a Wi-Fi client bridge on behalf of the device that owns it. It is not a
// conflict: a repeater or powerline adapter that joined the Wi-Fi as a client answers for the devices behind it.
type Bridged struct {
	IP     string `json:"ip"`
	MAC    string `json:"mac"` // the device that owns the address
	Via    string `json:"via"` // the bridge that answers for it
	Reason string `json:"reason"`
}

// isBridge reports whether mac is a configured Wi-Fi client bridge, or another address of the same unit (a unit's
// radios and LAN port share octets 2 to 5, like the devolo's 88:fc:a6:30:4f:08 and 8e:fc:a6:30:4f:07).
func (m *model) isBridge(mac string) bool {
	if m.proxies[mac] {
		return true
	}
	tail := macTail(mac)
	for p := range m.proxies {
		if tail != "" && macTail(p) == tail {
			return true
		}
	}
	return false
}

func macTail(mac string) string {
	p := strings.Split(strings.ToLower(mac), ":")
	if len(p) != 6 {
		return ""
	}
	return strings.Join(p[1:5], ":")
}

func sameUnit(a, b string) bool { return macTail(a) != "" && macTail(a) == macTail(b) }

func (m *model) explain(ip, owner, via string, same bool) {
	for _, b := range m.bridged {
		if b.IP == ip && b.MAC == owner && b.Via == via {
			return
		}
	}
	reason := owner + " sits behind the Wi-Fi bridge " + via + ", which answers ARP for it"
	if same {
		reason = ip + " is the bridge's own address, answered from its Wi-Fi client address " + via + " (same unit as " + owner + ")"
	} else if d := m.devices[owner]; d != nil {
		d.Via = via
	}
	m.bridged = append(m.bridged, Bridged{IP: ip, MAC: owner, Via: via, Reason: reason})
}

func (m *model) conflict(kind, detail, mac, ip string) {
	for _, c := range m.conflicts {
		if c.Kind == kind && c.Detail == detail && c.MAC == mac {
			return
		}
	}
	m.conflicts = append(m.conflicts, Conflict{Kind: kind, Detail: detail, MAC: mac, IP: ip})
}

func hasString(s []string, x string) bool {
	for _, y := range s {
		if y == x {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- devices ----------------------------------------------------------------------------------

// DHCPCounts is a device's DHCP message counts since the client started.
type DHCPCounts struct {
	Discover uint64 `json:"discover"`
	Offer    uint64 `json:"offer"`
	Request  uint64 `json:"request"`
	ACK      uint64 `json:"ack"`
	NAK      uint64 `json:"nak"`
}

// Device is one row of /api/l2/devices.
type Device struct {
	MAC           string     `json:"mac"`
	IP            string     `json:"ip"`
	Name          string     `json:"name"`
	Vendor        string     `json:"vendor"`
	Kind          string     `json:"kind"`
	State         string     `json:"state"`
	Attention     []string   `json:"attention"`
	Port          string     `json:"port"`
	FirstSeen     int64      `json:"first_seen"`
	LastSeen      int64      `json:"last_seen"`
	LeaseExpires  int64      `json:"lease_expires"`
	NeighborState string     `json:"neighbor_state"`
	Via           string     `json:"via,omitempty"` // the Wi-Fi bridge that answers ARP for it, when it sits behind one
	Flows         int        `json:"flows"`
	BytesUp       uint64     `json:"bytes_up"`
	BytesDown     uint64     `json:"bytes_down"`
	DHCP          DHCPCounts `json:"dhcp"`
}

// DeviceCounts are the summary counters over the device list.
type DeviceCounts struct {
	Online    int `json:"online"`
	Offline   int `json:"offline"`
	Attention int `json:"attention"`
}

// DevicesView is the /api/l2/devices document.
type DevicesView struct {
	Generated   int64        `json:"generated"`
	Devices     []Device     `json:"devices"`
	Counts      DeviceCounts `json:"counts"`
	Truncated   bool         `json:"truncated"`
	Unavailable []string     `json:"unavailable"`
}

func deviceNotes() []string {
	return []string{
		"flows: counts only application flows tracked by the stack for the device's address; frames of bridged devices are switched at layer 2 and are not flows in the stack",
		"bytes_up/bytes_down: bridge byte counters since the bridge opened (device to network and unicast network to device)",
		"dhcp: counts since the client started; unanswered-by-reason is only the last 8 frames",
	}
}

// Devices lists every device the client knows, keyed by MAC.
func (v *StackView) Devices() DevicesView {
	m := v.build()
	return v.devicesFrom(m)
}

func (v *StackView) devicesFrom(m *model) DevicesView {
	flows := v.flowRows(m)
	out := DevicesView{Generated: m.now.Unix(), Devices: []Device{}, Unavailable: deviceNotes(), Truncated: m.bridgeTrunc || m.neighTrunc}
	rank := map[string]int{"online": 0, "idle": 1, "offline": 2}
	list := make([]*Device, 0, len(m.devices))
	for _, d := range m.devices {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if rank[a.State] != rank[b.State] {
			return rank[a.State] < rank[b.State]
		}
		if ai, bi := parseAddr(a.IP), parseAddr(b.IP); ai != bi {
			return ai.Less(bi)
		}
		return a.MAC < b.MAC
	})
	kept := list[:0]
	for _, d := range list {
		if forgettable(d, m.now) {
			continue
		}
		kept = append(kept, d)
	}
	list = kept
	for _, d := range list {
		if len(out.Devices) >= v.cap() {
			out.Truncated = true
			break
		}
		cp := *d
		cp.Attention = append([]string{}, d.Attention...)
		if ip := parseAddr(d.IP); ip.IsValid() {
			for _, f := range flows {
				if f.sip == ip || f.dip == ip {
					cp.Flows++
				}
			}
		}
		out.Devices = append(out.Devices, cp)
		if cp.State == "offline" {
			out.Counts.Offline++
		} else {
			out.Counts.Online++
		}
		if len(cp.Attention) > 0 {
			out.Counts.Attention++
		}
	}
	return out
}

// forgetAfter is how long a device that is not on the network, holds no lease and has no reservation stays in the list.
const forgetAfter = 24 * time.Hour

// forgettable reports whether an old entry should leave the device list: offline, not reserved, no lease running and
// either never seen or not seen for forgetAfter. Anything flagged for attention stays. Reservations are configuration and stay; the stored lease and
// segment records are not deleted, only the list stops showing the device.
func forgettable(d *Device, now time.Time) bool {
	if d.State != "offline" || d.Kind == "reserved" || d.LeaseExpires > now.Unix() || len(d.Attention) > 0 {
		return false
	}
	return d.LastSeen == 0 || now.Unix()-d.LastSeen > int64(forgetAfter.Seconds())
}

func parseAddr(s string) netip.Addr {
	a, _ := netip.ParseAddr(s)
	return a
}

// DeviceDetail is /api/l2/devices/{mac}: the device plus everything attached to it. "flows" stays the
// integer count of the device row; the device's flow rows are "flow_list".
type DeviceDetail struct {
	Device
	Neighbors []ARPEntry `json:"neighbors"`
	FlowRows  []FlowRow  `json:"flow_list"`
	Events    []any      `json:"events"`
	Leases    []LeaseRow `json:"leases"`
	Notes     []string   `json:"unavailable"`
}

// Device returns one device by MAC (any case, colon separated). ok is false for an unknown MAC.
func (v *StackView) Device(mac string) (DeviceDetail, bool) {
	mac = strings.ToLower(mac)
	m := v.build()
	if _, ok := m.devices[mac]; !ok {
		return DeviceDetail{}, false
	}
	return v.deviceFrom(m, v.devicesFrom(m), v.flowRows(m), mac)
}

// deviceFrom assembles one device's detail from an already built model, device list and flow rows,
// so a caller that needs many details (the published stack view) builds those once.
func (v *StackView) deviceFrom(m *model, all DevicesView, flows []FlowRow, mac string) (DeviceDetail, bool) {
	if _, ok := m.devices[mac]; !ok {
		return DeviceDetail{}, false
	}
	out := DeviceDetail{Neighbors: []ARPEntry{}, FlowRows: []FlowRow{}, Events: []any{}, Leases: []LeaseRow{},
		Notes: deviceNotes()}
	out.Events = v.events.list(mac)
	for _, d := range all.Devices {
		if d.MAC == mac {
			out.Device = d
		}
	}
	if out.MAC == "" { // beyond the cap of the list
		out.Device = *m.devices[mac]
	}
	for _, e := range v.arpEntries(m) {
		if e.MAC == mac || e.IP == out.IP {
			out.Neighbors = append(out.Neighbors, e)
		}
	}
	if ip := parseAddr(out.IP); ip.IsValid() {
		for _, f := range flows {
			if (f.sip == ip || f.dip == ip) && len(out.FlowRows) < 100 {
				out.FlowRows = append(out.FlowRows, f)
			}
		}
	}
	for _, l := range m.leaseRows() {
		if l.MAC == mac {
			out.Leases = append(out.Leases, l)
		}
	}
	return out, true
}

// ---- DHCP -------------------------------------------------------------------------------------

// LeaseRow is one active lease.
type LeaseRow struct {
	MAC     string `json:"mac"`
	IP      string `json:"ip"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Issued  int64  `json:"issued"`
	Expires int64  `json:"expires"`
}

// ReservationRow is one configured reservation.
type ReservationRow struct {
	MAC  string `json:"mac"`
	IP   string `json:"ip"`
	Name string `json:"name"`
}

// PoolView sizes the dynamic range.
type PoolView struct {
	Total    int `json:"total"`
	Reserved int `json:"reserved"`
	Dynamic  int `json:"dynamic"`
	Free     int `json:"free"`
}

// ServerSeen is a DHCP server heard on the segment.
type ServerSeen struct {
	IP            string `json:"ip"`
	MAC           string `json:"mac"`
	Authoritative bool   `json:"authoritative"`
	LastOffer     int64  `json:"last_offer"`
}

// DHCPView is the /api/l2/dhcp document.
type DHCPView struct {
	RangeStart   string           `json:"range_start"`
	RangeEnd     string           `json:"range_end"`
	LeaseSeconds int              `json:"lease_seconds"`
	Pool         PoolView         `json:"pool"`
	Leases       []LeaseRow       `json:"leases"`
	Reservations []ReservationRow `json:"reservations"`
	ServersSeen  []ServerSeen     `json:"servers_seen"`
	ServersNote  string           `json:"servers_note"`
	Counters     DHCPCounts       `json:"counters"`
	Truncated    bool             `json:"truncated"`
}

func (m *model) leaseRows() []LeaseRow {
	out := make([]LeaseRow, 0, len(m.leases))
	for _, l := range m.leases {
		kind, name := "dynamic", l.name
		if l.reserved {
			kind = "reserved"
		}
		for _, r := range m.resv {
			if r.mac == l.mac && r.name != "" {
				name = r.name
			}
		}
		out = append(out, LeaseRow{MAC: l.mac, IP: l.ip, Name: name, Kind: kind, Issued: l.issued, Expires: l.expires})
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := parseAddr(out[i].IP), parseAddr(out[j].IP); a != b {
			return a.Less(b)
		}
		return out[i].MAC < out[j].MAC
	})
	return out
}

// DHCP reports the pool, leases and reservations. The pool counts are over the dynamic range:
// reserved are reservations whose address lies in the range, dynamic are active leases in the range
// that are not reservations, free is the rest.
func (v *StackView) DHCP() DHCPView {
	m := v.build()
	out := DHCPView{Leases: []LeaseRow{}, Reservations: []ReservationRow{}, ServersSeen: []ServerSeen{},
		ServersNote:  "passive detection of other DHCP servers is not available: the stack only sees DHCP frames addressed to it, so only the client's own server is listed",
		LeaseSeconds: m.leaseSecs}
	if m.rangeStart.IsValid() {
		out.RangeStart = m.rangeStart.String()
	}
	if m.rangeEnd.IsValid() {
		out.RangeEnd = m.rangeEnd.String()
	}
	inRange := func(ip netip.Addr) bool {
		return m.rangeStart.IsValid() && m.rangeEnd.IsValid() && ip.IsValid() && !ip.Less(m.rangeStart) && !m.rangeEnd.Less(ip)
	}
	if m.rangeStart.IsValid() && m.rangeEnd.IsValid() && !m.rangeEnd.Less(m.rangeStart) {
		a, b := m.rangeStart.As4(), m.rangeEnd.As4()
		out.Pool.Total = int(uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3])) - int(uint32(a[0])<<24|uint32(a[1])<<16|uint32(a[2])<<8|uint32(a[3])) + 1
	}
	for _, r := range m.resv {
		if inRange(parseAddr(r.ip)) {
			out.Pool.Reserved++
		}
	}
	for _, l := range m.leaseRows() {
		if l.Kind == "dynamic" && inRange(parseAddr(l.IP)) {
			out.Pool.Dynamic++
		}
		if len(out.Leases) < v.cap() {
			out.Leases = append(out.Leases, l)
		} else {
			out.Truncated = true
		}
	}
	out.Pool.Free = max(out.Pool.Total-out.Pool.Reserved-out.Pool.Dynamic, 0)
	for _, r := range m.resv {
		if len(out.Reservations) >= v.cap() {
			out.Truncated = true
			break
		}
		out.Reservations = append(out.Reservations, ReservationRow{MAC: r.mac, IP: r.ip, Name: r.name})
	}
	sort.Slice(out.Reservations, func(i, j int) bool { return out.Reservations[i].MAC < out.Reservations[j].MAC })
	c := m.counters.DHCP
	out.Counters = DHCPCounts{Discover: c["discover"], Offer: c["offer"], Request: c["request"], ACK: c["ack"], NAK: c["nak"]}
	if m.serving && m.serverIP.IsValid() {
		out.ServersSeen = append(out.ServersSeen, ServerSeen{IP: m.serverIP.String(), MAC: strings.ToLower(lanMAC.String()), Authoritative: true, LastOffer: m.counters.LastDHCP["offer"].Unix()})
		if m.counters.LastDHCP["offer"].IsZero() {
			out.ServersSeen[0].LastOffer = 0
		}
	}
	return out
}

// ---- ARP --------------------------------------------------------------------------------------

// ARPEntry is one neighbor-cache row.
type ARPEntry struct {
	IP         string `json:"ip"`
	MAC        string `json:"mac"`
	NIC        string `json:"nic"`
	State      string `json:"state"`
	AgeSeconds int64  `json:"age_seconds"`
	Source     string `json:"source"`
	HasLease   bool   `json:"has_lease"`
}

// Conflict is one inconsistency between the neighbor cache, leases and reservations.
type Conflict struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	MAC    string `json:"mac"`
	IP     string `json:"ip"`
}

// UnansweredRecent is a frame handled locally and not answered.
type UnansweredRecent struct {
	MAC    string `json:"mac"`
	Reason string `json:"reason"`
	At     int64  `json:"at"`
}

// UnansweredView summarises the "handled but not answered" counters.
type UnansweredView struct {
	Total   uint64             `json:"total"`
	Reasons map[string]uint64  `json:"reasons"`
	Recent  []UnansweredRecent `json:"recent"`
}

// ARPView is the /api/l2/arp document.
type ARPView struct {
	Entries     []ARPEntry     `json:"entries"`
	Conflicts   []Conflict     `json:"conflicts"`
	Bridged     []Bridged      `json:"bridged"`
	Unanswered  UnansweredView `json:"unanswered"`
	Truncated   bool           `json:"truncated"`
	Unavailable []string       `json:"unavailable"`
}

func (v *StackView) arpEntries(m *model) []ARPEntry {
	out := make([]ARPEntry, 0, len(m.neigh))
	for _, n := range m.neigh {
		source := "learned"
		for _, r := range m.resv {
			if r.mac == n.mac && r.ip == n.ip.String() {
				source = "reservation"
			}
		}
		if n.state == "static" {
			source = "static"
		}
		out = append(out, ARPEntry{IP: n.ip.String(), MAC: n.mac, NIC: n.nic, State: n.state, AgeSeconds: n.age, Source: source, HasLease: m.hasLeaseOrReservation(n.mac)})
	}
	return out
}

// ARP reports the neighbor cache with NUD state, the conflicts found by cross-checking it, and the
// unanswered-frame counters.
func (v *StackView) ARP() ARPView {
	m := v.build()
	out := ARPView{Entries: v.arpEntries(m), Conflicts: m.conflicts, Bridged: append([]Bridged{}, m.bridged...), Truncated: m.neighTrunc,
		Unavailable: []string{
			"arp_without_lease is checked on the lan NIC only: the app and bond NICs legitimately hold the exit and the tunnel peers, which have no leases",
			"unanswered.recent holds the last 8 frames; totals and reasons are complete",
		}}
	out.Unanswered = UnansweredView{Total: m.counters.Unanswered, Reasons: m.counters.Reasons, Recent: []UnansweredRecent{}}
	for _, u := range m.counters.RecentUnanswered {
		var at int64
		if t, err := time.Parse(time.RFC3339, u.At); err == nil {
			at = t.Unix()
		}
		out.Unanswered.Recent = append(out.Unanswered.Recent, UnansweredRecent{MAC: strings.ToLower(u.MAC), Reason: u.Reason, At: at})
	}
	if len(out.Conflicts) > v.cap() {
		out.Conflicts, out.Truncated = out.Conflicts[:v.cap()], true
	}
	return out
}

// ---- segment ----------------------------------------------------------------------------------

// PushExit is one exit's sync state.
type PushExit struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	InSync   bool   `json:"in_sync"`
}

// PushView is the segment-state push status.
type PushView struct {
	Configured   bool       `json:"configured"`
	LastOK       int64      `json:"last_ok"`
	LastError    string     `json:"last_error"`
	Exits        []PushExit `json:"exits"`
	PushesOK     uint64     `json:"pushes_ok"`
	PushesFailed uint64     `json:"pushes_failed"`
	LastRevision int64      `json:"last_revision"`
}

// SegmentDNS is the resolver section of the segment.
type SegmentDNS struct {
	Upstreams []string `json:"upstreams"`
}

// SegmentView is the /api/l2/segment document.
type SegmentView struct {
	SegmentID   string        `json:"segment_id"`
	Revision    int64         `json:"revision"`
	UpdatedAt   string        `json:"updated_at"`
	DHCP        segstate.DHCP `json:"dhcp"`
	DNS         SegmentDNS    `json:"dns"`
	Gateway     string        `json:"gateway"`
	MTU         int           `json:"mtu"`
	Push        PushView      `json:"push"`
	Unavailable []string      `json:"unavailable"`
}

// Segment reports the declared segment state and its push status.
func (v *StackView) Segment() SegmentView {
	out := SegmentView{DNS: SegmentDNS{Upstreams: []string{}}, Push: PushView{Exits: []PushExit{}}, Unavailable: []string{
		"push.last_ok: the pusher records counters and the last error, not the time of the last success; 0 unless a future pusher reports it",
		"push.exits: per-exit sync state is held by the control plane and is not visible to the client; always empty",
	}}
	if st := v.store(); st != nil {
		d := st.Snapshot()
		out.SegmentID, out.Revision, out.UpdatedAt = d.SegmentID, d.Revision, d.UpdatedAt
		out.DHCP, out.Gateway, out.MTU = d.DHCP, d.DHCP.Gateway, d.DHCP.MTU
		out.DNS.Upstreams = append(out.DNS.Upstreams, d.DNS.Upstreams...)
	} else {
		out.Unavailable = append(out.Unavailable, "segment state: no segment-state store is attached; the fields above are empty")
	}
	if f := v.push.Load(); f != nil {
		if s := (*f)(); s != nil {
			out.Push.Configured = true
			if e, ok := s["last_error"].(string); ok {
				out.Push.LastError = e
			}
			out.Push.PushesOK = toU64(s["pushes_ok"])
			out.Push.PushesFailed = toU64(s["pushes_failed"])
			out.Push.LastRevision = int64(toU64(s["last_revision"]))
		}
	}
	return out
}

func toU64(x any) uint64 {
	switch n := x.(type) {
	case uint64:
		return n
	case int64:
		return uint64(max(n, 0))
	case int:
		return uint64(max(n, 0))
	case uint:
		return uint64(n)
	case float64:
		return uint64(max(n, 0))
	}
	return 0
}

// ---- flows ------------------------------------------------------------------------------------

// FlowQuery filters /api/stack/flows. Empty fields match everything.
type FlowQuery struct {
	MAC   string
	Proto string
	Port  int
}

// TopTalker is a device or address by traffic.
type TopTalker struct {
	MAC   string `json:"mac"`
	IP    string `json:"ip"`
	Bytes uint64 `json:"bytes"`
}

// FlowsView is the /api/stack/flows document.
type FlowsView struct {
	Flows       []FlowRow   `json:"flows"`
	TopTalkers  []TopTalker `json:"top_talkers"`
	Truncated   bool        `json:"truncated"`
	Unavailable []string    `json:"unavailable"`
}

// flowRows copies the tracker and resolves each flow's owning device and NAT address. Rows are
// newest first.
func (v *StackView) flowRows(m *model) []FlowRow {
	rows := v.l.tracker.snapshot(m.now)
	v.l.mu.Lock()
	bondAddr, active := v.l.clientAddr.Addr(), v.l.active
	appIP := v.l.clientIP
	v.l.mu.Unlock()
	for i := range rows {
		r := &rows[i]
		if mac := m.ipToMAC[r.sip]; mac != "" {
			r.MAC = mac
		} else if mac := m.ipToMAC[r.dip]; mac != "" {
			r.MAC = mac
		}
		if active && bondAddr.IsValid() && r.sip == appIP {
			r.NATTo = bondAddr.String() // the masquerade source address; the translated port is not observable
		}
	}
	return rows
}

// Flows lists the live application flows with their owning device and the top talkers.
func (v *StackView) Flows(q FlowQuery) FlowsView {
	m := v.build()
	out := FlowsView{Flows: []FlowRow{}, TopTalkers: []TopTalker{}, Unavailable: []string{
		"scope: only flows of applications on this host that pass through the stack; bridged LAN devices are switched at layer 2 and are not flows here (see top_talkers for their byte counts)",
		"state: derived from the packets seen (TCP flags, replies), not gVisor's TCP state machine, which is not exported",
		"nat_to: the masquerade source address; the translated port is unavailable (no conntrack export)",
		"mac: set only when the flow's address is known to belong to a device (lease, reservation or neighbor)",
	}}
	mac := strings.ToLower(q.MAC)
	proto := strings.ToLower(q.Proto)
	talkers := map[string]*TopTalker{}
	for _, r := range v.flowRows(m) {
		if proto != "" && r.Proto != proto {
			continue
		}
		if mac != "" && r.MAC != mac {
			continue
		}
		if q.Port > 0 && int(r.sprt) != q.Port && int(r.dprt) != q.Port {
			continue
		}
		key := r.sip.String()
		t := talkers[key]
		if t == nil {
			t = &TopTalker{MAC: m.ipToMAC[r.sip], IP: key}
			talkers[key] = t
		}
		t.Bytes += r.BytesUp + r.BytesDown
		if len(out.Flows) >= v.cap() {
			out.Truncated = true
			continue
		}
		out.Flows = append(out.Flows, r)
	}
	if proto == "" && q.Port == 0 { // bridged devices are not stack flows; their bytes come from the bridge
		for _, d := range m.devices {
			if d.BytesUp+d.BytesDown == 0 || (mac != "" && d.MAC != mac) {
				continue
			}
			key := "mac:" + d.MAC
			talkers[key] = &TopTalker{MAC: d.MAC, IP: d.IP, Bytes: d.BytesUp + d.BytesDown}
		}
	}
	list := make([]TopTalker, 0, len(talkers))
	for _, t := range talkers {
		list = append(list, *t)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Bytes != list[j].Bytes {
			return list[i].Bytes > list[j].Bytes
		}
		return list[i].MAC+list[i].IP < list[j].MAC+list[j].IP
	})
	out.TopTalkers = append(out.TopTalkers, list[:min(len(list), 10)]...)
	return out
}

// ---- vendor -----------------------------------------------------------------------------------

// ouiVendors is a small best-effort table of common vendors by OUI. A locally administered
// (randomised) address has no vendor.
var ouiVendors = map[string]string{
	"00:50:56": "VMware", "00:0c:29": "VMware", "00:05:69": "VMware", "08:00:27": "VirtualBox", "52:54:00": "QEMU/KVM", "00:16:3e": "Xen",
	"b8:27:eb": "Raspberry Pi", "dc:a6:32": "Raspberry Pi", "e4:5f:01": "Raspberry Pi", "d8:3a:dd": "Raspberry Pi",
	"00:17:f2": "Apple", "3c:07:54": "Apple", "f0:18:98": "Apple", "a4:83:e7": "Apple", "ac:de:48": "Apple",
	"00:04:1f": "Sony Interactive Entertainment", "00:13:15": "Sony Interactive Entertainment", "00:15:c1": "Sony Interactive Entertainment",
	"00:19:c5": "Sony Interactive Entertainment", "00:1d:0d": "Sony Interactive Entertainment", "00:24:8d": "Sony Interactive Entertainment",
	"28:0d:fc": "Sony Interactive Entertainment", "70:9e:29": "Sony Interactive Entertainment", "bc:60:a7": "Sony Interactive Entertainment",
	"fc:0f:e6": "Sony Interactive Entertainment",
	"1c:61:b4": "TP-Link", "50:c7:bf": "TP-Link", "f4:f2:6d": "TP-Link", "14:cc:20": "TP-Link", "ec:08:6b": "TP-Link",
	"00:50:f2": "Microsoft", "7c:1e:52": "Microsoft", "98:5f:d3": "Microsoft",
	"00:09:bf": "Nintendo", "00:17:ab": "Nintendo", "7c:bb:8a": "Nintendo", "e0:e7:51": "Nintendo",
	"00:1b:21": "Intel", "3c:97:0e": "Intel", "a4:34:d9": "Intel",
	"00:12:47": "Samsung", "8c:77:12": "Samsung",
	"24:0a:c4": "Espressif", "30:ae:a4": "Espressif", "84:0d:8e": "Espressif",
	"44:65:0d": "Amazon", "f0:27:2d": "Amazon",
	"00:09:5b": "Netgear", "a0:04:60": "Netgear",
	"24:5a:4c": "Ubiquiti", "78:8a:20": "Ubiquiti", "fc:ec:da": "Ubiquiti",
	"00:1a:11": "Google", "f4:f5:d8": "Google", "3c:5a:b4": "Google",
}

func vendorFor(mac string) string {
	if len(mac) < 8 {
		return ""
	}
	if v, ok := ouiVendors[strings.ToLower(mac[:8])]; ok {
		return v
	}
	return ""
}

// ---- API adapter ------------------------------------------------------------------------------

// API adapts a StackView to the dashboard's source interface: every method returns a JSON-ready
// value so the dashboard package never imports this one.
type API struct{ v *StackView }

// API returns the dashboard adapter for the view.
func (v *StackView) API() *API { return &API{v} }

func (a *API) NICs() any    { return a.v.NICs() }
func (a *API) Stats() any   { return a.v.Stats() }
func (a *API) Routes() any  { return a.v.Routes() }
func (a *API) NAT() any     { return a.v.NAT() }
func (a *API) Devices() any { return a.v.Devices() }
func (a *API) DHCP() any    { return a.v.DHCP() }
func (a *API) ARP() any     { return a.v.ARP() }
func (a *API) Segment() any { return a.v.Segment() }
func (a *API) Flows(mac, proto string, port int) any {
	return a.v.Flows(FlowQuery{MAC: mac, Proto: proto, Port: port})
}
func (a *API) Device(mac string) (any, bool) {
	d, ok := a.v.Device(mac)
	return d, ok
}
