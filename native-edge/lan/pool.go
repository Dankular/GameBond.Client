package lan

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"gamebond.local/nativeedge/atomicio"
)

// PoolLease is a DHCP lease assigned by a subnet DHCP server.
type PoolLease struct {
	Network  string     `json:"network"`
	IP       netip.Addr `json:"ip"`
	MAC      [6]byte    `json:"mac"`
	Hostname string     `json:"hostname,omitempty"`
	Granted  time.Time  `json:"granted"`
	Expires  time.Time  `json:"expires"`
}

// PoolLeaseTable persists leases independently of legacy fixed-device leases.
type PoolLeaseTable struct {
	mu          sync.Mutex
	path        string
	rows        map[string]PoolLease
	WriteErrors uint64
	// Saving is off the caller's path: Put runs inside the DHCP server's lock, and a synchronous atomic
	// replace there made every reader of that lock wait for the disk. The newest snapshot is kept in
	// pending and one writer goroutine drains it, so a burst of renewals costs one write.
	pending []byte
	writing bool
	idle    *sync.Cond
}

func poolLeaseKey(network string, ip netip.Addr) string { return network + "|" + ip.String() }

// OpenPoolLeaseTable loads a versioned local-network DHCP lease file. Missing or
// invalid files are treated as empty; the table is an optimization, not a startup
// dependency.
func OpenPoolLeaseTable(path string) *PoolLeaseTable {
	t := &PoolLeaseTable{path: path, rows: map[string]PoolLease{}}
	t.idle = sync.NewCond(&t.mu)
	if path == "" {
		return t
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return t
	}
	var stored []PoolLease
	if json.Unmarshal(data, &stored) != nil {
		return t
	}
	for _, row := range stored {
		if row.Network == "" || !row.IP.Is4() || row.MAC == ([6]byte{}) || row.Expires.IsZero() {
			continue
		}
		t.rows[poolLeaseKey(row.Network, row.IP)] = row
	}
	return t
}

// GetByMAC returns the unexpired lease held by mac on network.
func (t *PoolLeaseTable) GetByMAC(network string, mac [6]byte) (PoolLease, bool) {
	return t.GetByMACAt(network, mac, time.Now())
}

// GetByMACAt returns a lease active at now.
func (t *PoolLeaseTable) GetByMACAt(network string, mac [6]byte, now time.Time) (PoolLease, bool) {
	if t == nil {
		return PoolLease{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, row := range t.rows {
		if row.Network == network && row.MAC == mac && now.Before(row.Expires) {
			return row, true
		}
	}
	return PoolLease{}, false
}

// GetByIP returns the unexpired lease for address on network.
func (t *PoolLeaseTable) GetByIP(network string, ip netip.Addr) (PoolLease, bool) {
	return t.GetByIPAt(network, ip, time.Now())
}

// GetByIPAt returns the lease for ip when it is active at now.
func (t *PoolLeaseTable) GetByIPAt(network string, ip netip.Addr, now time.Time) (PoolLease, bool) {
	if t == nil {
		return PoolLease{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	row, ok := t.rows[poolLeaseKey(network, ip)]
	return row, ok && now.Before(row.Expires)
}

// Put stores and persists a lease.
func (t *PoolLeaseTable) Put(row PoolLease) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, old := range t.rows {
		if old.Network == row.Network && old.MAC == row.MAC && key != poolLeaseKey(row.Network, row.IP) {
			delete(t.rows, key)
		}
	}
	t.rows[poolLeaseKey(row.Network, row.IP)] = row
	t.saveLocked()
}

// Release removes the lease held by mac on network.
func (t *PoolLeaseTable) Release(network string, mac [6]byte) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := false
	for key, row := range t.rows {
		if row.Network == network && row.MAC == mac {
			delete(t.rows, key)
			changed = true
		}
	}
	if changed {
		t.saveLocked()
	}
}

// Expire removes expired leases and persists only when the table changes.
func (t *PoolLeaseTable) Expire(now time.Time) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := false
	for key, row := range t.rows {
		if !now.Before(row.Expires) {
			delete(t.rows, key)
			changed = true
		}
	}
	if changed {
		t.saveLocked()
	}
}

// Rows returns a snapshot sorted by network then address.
func (t *PoolLeaseTable) Rows() []PoolLease {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	rows := make([]PoolLease, 0, len(t.rows))
	for _, row := range t.rows {
		rows = append(rows, row)
	}
	sortPoolLeases(rows)
	return rows
}

func sortPoolLeases(rows []PoolLease) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Network != rows[j].Network {
			return rows[i].Network < rows[j].Network
		}
		return rows[i].IP.Compare(rows[j].IP) < 0
	})
}

func (t *PoolLeaseTable) saveLocked() {
	if t.path == "" {
		return
	}
	rows := make([]PoolLease, 0, len(t.rows))
	for _, row := range t.rows {
		rows = append(rows, row)
	}
	sortPoolLeases(rows)
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		t.WriteErrors++
		return
	}
	t.pending = data
	if !t.writing {
		t.writing = true
		go t.writeLoop()
	}
}

// writeLoop writes the newest pending snapshot until none is left. Failures only count: the in-memory
// table stays authoritative.
func (t *PoolLeaseTable) writeLoop() {
	for {
		t.mu.Lock()
		data := t.pending
		t.pending = nil
		if data == nil {
			t.writing = false
			t.idle.Broadcast()
			t.mu.Unlock()
			return
		}
		t.mu.Unlock()
		failed := os.MkdirAll(filepath.Dir(t.path), 0o700) != nil || atomicio.WriteFileAtomic(t.path, data, 0o600) != nil
		if failed {
			t.mu.Lock()
			t.WriteErrors++
			t.mu.Unlock()
		}
	}
}

// Flush returns once every save requested so far has been written (or has failed).
func (t *PoolLeaseTable) Flush() {
	if t == nil || t.idle == nil {
		return
	}
	t.mu.Lock()
	for t.writing || t.pending != nil {
		t.idle.Wait()
	}
	t.mu.Unlock()
}

type dhcpOffer struct {
	ip      netip.Addr
	xid     [4]byte
	expires time.Time
}

// DHCPStats reports DHCP server activity.
type DHCPStats struct {
	Discovers, Offers, Requests, Acks, Naks, Releases, Declines, Informs, Malformed, Exhausted uint64
}

// DHCPObserver is told about lease changes and may carry a logger. Callbacks run with the server
// lock held and must not call back into the server or block.
type DHCPObserver struct {
	Lease   func(lease PoolLease, reserved bool)
	Release func(mac [6]byte, ip netip.Addr)
	Logf    func(format string, args ...any)
}

// DHCPServer serves a pool on one local network.
type DHCPServer struct {
	mu      sync.Mutex
	network NetworkConfig
	mac     [6]byte
	leases  *PoolLeaseTable
	now     func() time.Time
	offers  map[[6]byte]dhcpOffer
	stats   DHCPStats
	// declined holds addresses a client refused (RFC 2131 DECLINE: it found the address in use). They are
	// not offered again for declineHold, except to the MAC that reserves them.
	declined map[netip.Addr]time.Time

	nakExhausted bool
	obs          DHCPObserver
}

// Config returns a copy of the network the server serves (its DHCP pool, reservations and DNS
// are copied, so the caller may keep and read it without the server lock).
func (s *DHCPServer) Config() NetworkConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.network
	if n.DHCP != nil {
		d := *n.DHCP
		d.DNS = append([]netip.Addr(nil), d.DNS...)
		d.Reservations = append([]Reservation(nil), d.Reservations...)
		n.DHCP = &d
	}
	return n
}

// SetNAKOnExhaustion makes a DISCOVER that cannot be given an address (pool exhausted, or the
// reservation is held by another device) answer DHCPNAK instead of nothing.
func (s *DHCPServer) SetNAKOnExhaustion(on bool) {
	s.mu.Lock()
	s.nakExhausted = on
	s.mu.Unlock()
}

// SetObserver installs lease callbacks and a logger.
func (s *DHCPServer) SetObserver(o DHCPObserver) {
	s.mu.Lock()
	s.obs = o
	s.mu.Unlock()
}

func (s *DHCPServer) logf(format string, args ...any) {
	if s.obs.Logf != nil {
		s.obs.Logf(format, args...)
	}
}

// NewDHCPServer creates a DHCP server for a configured local network.
func NewDHCPServer(network NetworkConfig, mac [6]byte, leases *PoolLeaseTable, now func() time.Time) (*DHCPServer, error) {
	if network.DHCP == nil || !network.Prefix.IsValid() || !network.Prefix.Addr().Is4() || mac == ([6]byte{}) || mac[0]&1 != 0 {
		return nil, fmt.Errorf("network %q has invalid DHCP server settings", network.Name)
	}
	if now == nil {
		now = time.Now
	}
	return &DHCPServer{network: network, mac: mac, leases: leases, now: now, offers: map[[6]byte]dhcpOffer{}}, nil
}

// Handle processes a DHCP client Ethernet frame. Non-DHCP frames return
// handled=false; malformed DHCP frames are consumed and counted.
func (s *DHCPServer) Handle(frame []byte) (reply []byte, handled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(frame) < 14 || binary.BigEndian.Uint16(frame[12:14]) != ethIPv4 {
		return nil, false
	}
	ip := frame[14:]
	header, proto, src, dst, total, ok := parseIPv4(ip)
	if !ok || proto != 17 || total < header+8 {
		return nil, false
	}
	udp := ip[header:total]
	udpLen := int(binary.BigEndian.Uint16(udp[4:6]))
	if binary.BigEndian.Uint16(udp[:2]) != 68 || binary.BigEndian.Uint16(udp[2:4]) != 67 || udpLen < 8 || udpLen > len(udp) {
		return nil, false
	}
	request := udp[8:udpLen]
	var srcMAC [6]byte
	copy(srcMAC[:], frame[6:12])
	source := netip.AddrFrom4(src)
	if netip.AddrFrom4(dst) != netip.AddrFrom4([4]byte{255, 255, 255, 255}) && netip.AddrFrom4(dst) != s.serverID() {
		s.stats.Malformed++
		return nil, true
	}
	body, handled := s.handleMessage(srcMAC, source, request)
	if body == nil {
		return nil, handled
	}
	return s.frameFor(body, request), true
}

// HandleMessage processes one DHCP client message (the UDP payload) that arrived from the Ethernet
// source srcMAC and IPv4 source source. It returns the DHCP reply payload, or nil. handled is false
// only when the payload is not a DHCP request at all. The caller owns delivery: the reply is meant
// for 255.255.255.255:68.
func (s *DHCPServer) HandleMessage(srcMAC [6]byte, source netip.Addr, request []byte) (reply []byte, handled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handleMessage(srcMAC, source, request)
}

func (s *DHCPServer) handleMessage(srcMAC [6]byte, source netip.Addr, request []byte) ([]byte, bool) {
	reply, handled, _ := s.handleMessageReason(srcMAC, source, request)
	return reply, handled
}

// HandleMessageReason is HandleMessage plus the reason no reply was produced. The reason is empty
// when a reply was returned or none is owed (RELEASE); otherwise it names why the message went
// unanswered, so a caller can count it instead of dropping it silently.
func (s *DHCPServer) HandleMessageReason(srcMAC [6]byte, source netip.Addr, request []byte) (reply []byte, handled bool, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handleMessageReason(srcMAC, source, request)
}

func (s *DHCPServer) handleMessageReason(srcMAC [6]byte, source netip.Addr, request []byte) ([]byte, bool, string) {
	if len(request) < 240 || request[0] != 1 || request[1] != 1 || request[2] != 6 || !bytes.Equal(request[236:240], []byte{0x63, 0x82, 0x53, 0x63}) {
		s.stats.Malformed++
		return nil, true, "dhcp_malformed"
	}
	var chaddr [6]byte
	copy(chaddr[:], request[28:34])
	if chaddr != srcMAC || chaddr == ([6]byte{}) || chaddr[0]&1 != 0 {
		s.stats.Malformed++
		return nil, true, "dhcp_chaddr_mismatch"
	}
	if source != netip.AddrFrom4([4]byte{}) && !s.network.Prefix.Contains(source) {
		s.stats.Malformed++
		return nil, true, "dhcp_source_outside_subnet"
	}
	options, valid := parseDHCPOptions(request[240:])
	if !valid {
		s.stats.Malformed++
		return nil, true, "dhcp_bad_options"
	}
	kind := options[53]
	if len(kind) != 1 {
		s.stats.Malformed++
		return nil, true, "dhcp_no_message_type"
	}
	now := s.now()
	if s.leases != nil {
		s.leases.Expire(now)
	}
	s.expireOffers(now)
	var xid [4]byte
	copy(xid[:], request[4:8])

	switch kind[0] {
	case 1: // DISCOVER
		s.stats.Discovers++
		address, ok := s.allocate(chaddr, netip.Addr{}, now)
		if !ok {
			s.stats.Exhausted++
			s.logf("dhcp: no address available for %s (pool exhausted or reservation unavailable)", net.HardwareAddr(chaddr[:]))
			if s.nakExhausted {
				s.stats.Naks++
				return s.replyBody(request, chaddr, 6, netip.Addr{}), true, ""
			}
			return nil, true, "dhcp_pool_exhausted"
		}
		s.offers[chaddr] = dhcpOffer{ip: address, xid: xid, expires: now.Add(60 * time.Second)}
		s.stats.Offers++
		return s.replyBody(request, chaddr, 2, address), true, ""
	case 3: // REQUEST
		s.stats.Requests++
		if serverID := options[54]; len(serverID) == 4 && !bytes.Equal(serverID, s.serverID().AsSlice()) {
			return nil, true, "dhcp_other_server_selected" // the client selected a different DHCP server
		}
		requested := netip.Addr{}
		if value := options[50]; len(value) == 4 {
			var a [4]byte
			copy(a[:], value)
			requested = netip.AddrFrom4(a)
		} else if !bytes.Equal(request[12:16], []byte{0, 0, 0, 0}) {
			var a [4]byte
			copy(a[:], request[12:16])
			requested = netip.AddrFrom4(a)
		}
		address, ok := s.allocate(chaddr, requested, now)
		if !ok || !requested.IsValid() || address != requested {
			s.stats.Naks++
			s.logf("dhcp: NAK %s requested %s", net.HardwareAddr(chaddr[:]), requested)
			return s.replyBody(request, chaddr, 6, netip.Addr{}), true, ""
		}
		lease := PoolLease{Network: s.network.Name, IP: address, MAC: chaddr, Hostname: dhcpHostnameFromOptions(options), Granted: now, Expires: now.Add(time.Duration(s.network.DHCP.LeaseSeconds) * time.Second)}
		if s.leases != nil {
			s.leases.Put(lease)
		}
		delete(s.offers, chaddr)
		s.stats.Acks++
		if s.obs.Lease != nil {
			_, reserved := reservedAddress(s.network.DHCP, chaddr)
			s.obs.Lease(lease, reserved)
		}
		return s.replyBody(request, chaddr, 5, address), true, ""
	case 7: // RELEASE
		var released netip.Addr
		if s.leases != nil {
			if lease, ok := s.leases.GetByMACAt(s.network.Name, chaddr, now); ok && bytes.Equal(request[12:16], lease.IP.AsSlice()) {
				released = lease.IP
				s.leases.Release(s.network.Name, chaddr)
			}
		}
		delete(s.offers, chaddr)
		s.stats.Releases++
		if released.IsValid() && s.obs.Release != nil {
			s.obs.Release(chaddr, released)
		}
		return nil, true, "" // a RELEASE is never answered
	case 4: // DECLINE: the client found the offered address already in use. No reply is owed.
		s.stats.Declines++
		var declined netip.Addr
		if value := options[50]; len(value) == 4 {
			var a [4]byte
			copy(a[:], value)
			declined = netip.AddrFrom4(a)
		}
		if declined.IsValid() {
			if s.declined == nil {
				s.declined = map[netip.Addr]time.Time{}
			}
			s.declined[declined] = now.Add(declineHold)
			if s.leases != nil {
				if lease, ok := s.leases.GetByMACAt(s.network.Name, chaddr, now); ok && lease.IP == declined {
					s.leases.Release(s.network.Name, chaddr)
				}
			}
		}
		delete(s.offers, chaddr)
		s.logf("dhcp: DECLINE from %s for %s: that address is already in use on the segment", net.HardwareAddr(chaddr[:]), declined)
		return nil, true, ""
	case 8: // INFORM: the client has an address and wants configuration only (no lease, no yiaddr)
		s.stats.Informs++
		return s.replyBodyOpts(request, chaddr, 5, netip.Addr{}, true), true, ""
	default:
		s.logf("dhcp: unsupported message type %d from %s", kind[0], net.HardwareAddr(chaddr[:]))
		return nil, true, "dhcp_unsupported_type"
	}
}

// Stats returns a consistent DHCP counter snapshot.
func (s *DHCPServer) Stats() DHCPStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

func (s *DHCPServer) expireOffers(now time.Time) {
	for mac, offer := range s.offers {
		if !now.Before(offer.expires) {
			delete(s.offers, mac)
		}
	}
}

func (s *DHCPServer) allocate(mac [6]byte, requested netip.Addr, now time.Time) (netip.Addr, bool) {
	pool := s.network.DHCP
	if reservation, ok := reservedAddress(pool, mac); ok {
		if requested.IsValid() && requested != reservation {
			return netip.Addr{}, false
		}
		if s.available(reservation, mac, now) {
			return reservation, true
		}
		return netip.Addr{}, false
	}
	if s.leases != nil {
		if lease, ok := s.leases.GetByMACAt(s.network.Name, mac, now); ok && s.inPool(lease.IP) && (!requested.IsValid() || requested == lease.IP) {
			return lease.IP, true
		}
	}
	if requested.IsValid() {
		if s.inPool(requested) && s.available(requested, mac, now) {
			return requested, true
		}
		return netip.Addr{}, false
	}
	for n := ipv4Number(pool.Start); n <= ipv4Number(pool.End); n++ {
		address := uint32Addr(n)
		if s.available(address, mac, now) {
			return address, true
		}
	}
	return netip.Addr{}, false
}

func (s *DHCPServer) available(ip netip.Addr, mac [6]byte, now time.Time) bool {
	for _, reservation := range s.network.DHCP.Reservations {
		if reservation.IP == ip && reservation.MAC != mac {
			return false
		}
		if reservation.IP == ip && reservation.MAC == mac {
			return true // a reservation wins over a stale lease row for the same address
		}
	}
	if until, held := s.declined[ip]; held {
		if now.Before(until) {
			return false // a client found this address in use
		}
		delete(s.declined, ip)
	}
	if s.leases != nil {
		if row, ok := s.leases.GetByIPAt(s.network.Name, ip, now); ok && row.MAC != mac {
			return false
		}
	}
	for owner, offer := range s.offers {
		if offer.ip == ip && owner != mac {
			return false
		}
	}
	return true
}

func (s *DHCPServer) inPool(ip netip.Addr) bool {
	return ip.Is4() && ip.Compare(s.network.DHCP.Start) >= 0 && ip.Compare(s.network.DHCP.End) <= 0
}

func reservedAddress(pool *DHCPPoolConfig, mac [6]byte) (netip.Addr, bool) {
	for _, r := range pool.Reservations {
		if r.MAC == mac {
			return r.IP, true
		}
	}
	return netip.Addr{}, false
}

func parseDHCPOptions(data []byte) (map[byte][]byte, bool) {
	out := map[byte][]byte{}
	ended := false
	for i := 0; i < len(data); {
		kind := data[i]
		if kind == 255 {
			ended = true
			break
		}
		if kind == 0 {
			i++
			continue
		}
		if i+1 >= len(data) || i+2+int(data[i+1]) > len(data) {
			return nil, false
		}
		if _, exists := out[kind]; exists {
			return nil, false
		}
		out[kind] = data[i+2 : i+2+int(data[i+1])]
		i += 2 + int(data[i+1])
	}
	return out, ended
}

func (s *DHCPServer) replyBody(request []byte, chaddr [6]byte, message byte, yiaddr netip.Addr) []byte {
	return s.replyBodyOpts(request, chaddr, message, yiaddr, false)
}

// declineHold is how long a declined address stays out of the pool.
const declineHold = 10 * time.Minute

// replyBodyOpts builds a reply. For an INFORM answer (RFC 2131 4.3.5) ciaddr is echoed, yiaddr stays zero
// and no lease-time options are sent.
func (s *DHCPServer) replyBodyOpts(request []byte, chaddr [6]byte, message byte, yiaddr netip.Addr, inform bool) []byte {
	body := make([]byte, 240)
	body[0], body[1], body[2] = 2, 1, 6
	if inform {
		copy(body[12:16], request[12:16])
	}
	copy(body[4:8], request[4:8])
	copy(body[8:10], request[8:10])
	copy(body[10:12], request[10:12])
	if yiaddr.Is4() {
		a := yiaddr.As4()
		copy(body[16:20], a[:])
	}
	server := s.serverID().As4()
	router := s.network.Prefix.Addr().As4()
	copy(body[20:24], server[:])
	copy(body[28:34], chaddr[:])
	copy(body[236:240], []byte{0x63, 0x82, 0x53, 0x63})
	options := []byte{53, 1, message, 54, 4}
	options = append(options, server[:]...)
	if message != 6 {
		if !inform {
			lease := uint32(s.network.DHCP.LeaseSeconds)
			options = append(options, 51, 4)
			options = binary.BigEndian.AppendUint32(options, lease)
			options = append(options, 58, 4)
			options = binary.BigEndian.AppendUint32(options, lease/2)
			options = append(options, 59, 4)
			options = binary.BigEndian.AppendUint32(options, lease/8*7)
		}
		if mtu := s.network.MTU; mtu >= 576 && mtu <= 9000 {
			options = append(options, 26, 2, byte(mtu>>8), byte(mtu))
		}
		if p := s.network.Prefix; p.Bits() < 31 {
			bcast := p.Masked().Addr().As4()
			for i := p.Bits(); i < 32; i++ {
				bcast[i/8] |= 1 << (7 - uint(i%8))
			}
			options = append(options, 28, 4)
			options = append(options, bcast[:]...)
		}
		options = append(options, 1, 4)
		mask := prefixMask(s.network.Prefix.Bits())
		options = append(options, mask[:]...)
		options = append(options, 3, 4)
		options = append(options, router[:]...)
		dns := make([]byte, 0, 4*len(s.network.DHCP.DNS))
		for _, address := range s.network.DHCP.DNS {
			a := address.As4()
			dns = append(dns, a[:]...)
		}
		if len(dns) > 0 {
			options = append(options, 6, byte(len(dns)))
			options = append(options, dns...)
		}
	}
	options = append(options, 255)
	body = append(body, options...)
	return body
}

// serverID is the address the server answers from: ServerID when set, else the gateway.
func (s *DHCPServer) serverID() netip.Addr {
	if s.network.ServerID.IsValid() {
		return s.network.ServerID
	}
	return s.network.Prefix.Addr()
}

func (s *DHCPServer) frameFor(body, request []byte) []byte {
	serverIP := s.serverID().As4()
	broadcast := [4]byte{255, 255, 255, 255}
	udp := buildUDP(serverIP, broadcast, 67, 68, body)
	ip := buildIPv4(serverIP, broadcast, 17, udp, uint16(binary.BigEndian.Uint32(request[4:8])))
	frame := make([]byte, 14, 14+len(ip))
	copy(frame[:6], broadcastMAC[:])
	copy(frame[6:12], s.mac[:])
	binary.BigEndian.PutUint16(frame[12:14], ethIPv4)
	return append(frame, ip...)
}

func prefixMask(bits int) [4]byte {
	var mask [4]byte
	for i := 0; i < bits; i++ {
		mask[i/8] |= 1 << (7 - uint(i%8))
	}
	return mask
}

func uint32Addr(value uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)})
}

func dhcpHostnameFromOptions(options map[byte][]byte) string {
	value := options[12]
	if len(value) > 255 {
		value = value[:255]
	}
	for _, b := range value {
		if b < 0x20 || b > 0x7e {
			return ""
		}
	}
	return string(value)
}

// DHCPReconfig is the new pool settings for DHCPServer.Reconfigure. Reservations replace the whole
// reservation list (an empty list removes them all); a zero LeaseSeconds keeps the current lease time.
type DHCPReconfig struct {
	Start, End   netip.Addr
	LeaseSeconds int
	Reservations []Reservation
}

// Reconfigure swaps the dynamic range, lease time and reservation list of the running server in one
// step under the server lock, without a restart. It validates first and changes nothing on error.
//
// Existing leases survive a change of range (the server does not renew a lease outside the range:
// a renewal there is answered with DHCPNAK, so the device re-discovers). A dynamic lease or pending
// offer that conflicts with the new reservations (its address is reserved for another device, or its
// device is reserved at another address) is released, logged and reported through the observer, so
// a reservation is never given to another MAC. The released leases are returned.
func (s *DHCPServer) Reconfigure(r DHCPReconfig) (released []PoolLease, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := s.network.Prefix
	subnet := prefix.Masked()
	gateway, serverID := prefix.Addr(), s.serverID()
	broadcast := subnetBroadcast(subnet)
	if !r.Start.Is4() || !r.End.Is4() || !subnet.Contains(r.Start) || !subnet.Contains(r.End) {
		return nil, fmt.Errorf("DHCP range %s-%s is not inside %s", r.Start, r.End, subnet)
	}
	if !r.End.Less(r.Start) {
		for _, special := range []netip.Addr{gateway, serverID, subnet.Addr(), broadcast} {
			if special.IsValid() && !special.Less(r.Start) && !r.End.Less(special) {
				return nil, fmt.Errorf("DHCP range %s-%s contains the reserved address %s", r.Start, r.End, special)
			}
		}
	}
	if r.LeaseSeconds < 0 || r.LeaseSeconds > 7*24*3600 {
		return nil, fmt.Errorf("DHCP lease time %d s is out of range", r.LeaseSeconds)
	}
	byMAC, byIP := map[[6]byte]netip.Addr{}, map[netip.Addr][6]byte{}
	for _, res := range r.Reservations {
		if res.MAC == ([6]byte{}) || res.MAC[0]&1 != 0 {
			return nil, fmt.Errorf("DHCP reservation %q has an invalid MAC", res.Name)
		}
		if !res.IP.Is4() || !subnet.Contains(res.IP) || res.IP == gateway || res.IP == serverID || res.IP == subnet.Addr() || res.IP == broadcast {
			return nil, fmt.Errorf("DHCP reservation %s (%s) is not a usable host address in %s", res.IP, res.Name, subnet)
		}
		if _, dup := byMAC[res.MAC]; dup {
			return nil, fmt.Errorf("DHCP reservation for %s appears twice", net.HardwareAddr(res.MAC[:]))
		}
		if _, dup := byIP[res.IP]; dup {
			return nil, fmt.Errorf("DHCP reservation address %s appears twice", res.IP)
		}
		byMAC[res.MAC], byIP[res.IP] = res.IP, res.MAC
	}

	next := *s.network.DHCP
	next.Start, next.End = r.Start, r.End
	if r.LeaseSeconds > 0 {
		next.LeaseSeconds = r.LeaseSeconds
	}
	next.Reservations = append([]Reservation(nil), r.Reservations...)
	s.network.DHCP = &next

	now := s.now()
	if s.leases != nil {
		for _, row := range s.leases.Rows() {
			if row.Network != s.network.Name || !now.Before(row.Expires) {
				continue
			}
			holder, ipReserved := byIP[row.IP]
			want, macReserved := byMAC[row.MAC]
			if !(ipReserved && holder != row.MAC) && !(macReserved && want != row.IP) {
				continue
			}
			s.leases.Release(s.network.Name, row.MAC)
			released = append(released, row)
			s.logf("dhcp: released lease %s for %s: it conflicts with a reservation", row.IP, net.HardwareAddr(row.MAC[:]))
			if s.obs.Release != nil {
				s.obs.Release(row.MAC, row.IP)
			}
		}
	}
	for mac, offer := range s.offers {
		holder, ipReserved := byIP[offer.ip]
		want, macReserved := byMAC[mac]
		if (ipReserved && holder != mac) || (macReserved && want != offer.ip) {
			delete(s.offers, mac)
		}
	}
	return released, nil
}

// subnetBroadcast is the directed broadcast address of a subnet (invalid for /31 and /32).
func subnetBroadcast(subnet netip.Prefix) netip.Addr {
	if subnet.Bits() >= 31 {
		return netip.Addr{}
	}
	b := subnet.Masked().Addr().As4()
	for i := subnet.Bits(); i < 32; i++ {
		b[i/8] |= 1 << (7 - uint(i%8))
	}
	return netip.AddrFrom4(b)
}
