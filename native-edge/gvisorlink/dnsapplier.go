package gvisorlink

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"gamebond.local/nativeedge/gatewaycfg"
	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/segstate"
)

// The gateway-config DNS applier (docs/gateway-config.md, "dns"). The link's DNS service answers
// the names it owns from an immutable table that is swapped atomically (no lock, no allocation on the
// query path) and forwards everything else to the upstream resolvers exactly as before.
//
// The table owns:
//   - the records of the document (A and CNAME), names completed with the local domain when bare;
//   - the hostnames of the DHCP reservations (name.local_domain), unless a record has that name;
//   - the hostnames of the dynamic DHCP leases (name.local_domain), kept in a copy-on-write map
//     that the DHCP server's lease observer updates.
//
// Every name at or below local_domain is answered authoritatively: a name that does not exist is
// NXDOMAIN, an existing name without a record of the asked type is NODATA (NOERROR, empty answer; this
// includes AAAA and HTTPS queries for an A-only name), and neither is forwarded upstream. Names
// outside the local domain are answered locally only when a record has exactly that name, and
// everything else is forwarded.

const (
	dnsMaxCNAMEDepth = 8
	dnsDefaultTTL    = 300
	dnsLeaseTTL      = 60
	dnsMaxTTL        = 86400
	dnsMaxRecords    = 1024
	dnsMaxUpstreams  = 8
	dnsMaxARecords   = 8
)

// dnsEntry is one owned name.
type dnsEntry struct {
	wire      []byte // owner name, uncompressed wire form
	a         [][4]byte
	aTTL      uint32
	cname     string // normalised target, "" when the name is not an alias
	cnameWire []byte
	cnameTTL  uint32
	auto      bool // derived from a DHCP reservation
	ent       bool // empty non-terminal: exists only because a name below it does
}

// dnsTable is immutable once published.
type dnsTable struct {
	domain    string
	suffix    string // "." + domain
	names     map[string]*dnsEntry
	upstreams []netip.Addr // effective upstream list (empty selects the built-in defaults)
	records   int
	hosts     int
}

type leaseHost struct {
	ip      [4]byte
	expires time.Time
	mac     [6]byte
}

// dnsState is what the DNS service reads on every query.
type dnsState struct {
	table     atomic.Pointer[dnsTable]
	leases    atomic.Pointer[map[string]leaseHost]
	leaseMu   sync.Mutex // serialises writers of leases
	local     atomic.Uint64
	forwarded atomic.Uint64
}

// dnsRecord is one validated document record, names normalised.
type dnsRecord struct {
	name   string
	target string // CNAME target, "" for an A record
	ip     [4]byte
	ttl    uint32
}

// dnsOverride is a validated document DNS section.
type dnsOverride struct {
	domain    string
	upstreams []netip.Addr
	records   []dnsRecord
}

// StaticReservation is one DHCP reservation in the notation of the gateway-config document.
type StaticReservation struct {
	MAC  string
	IP   string
	Name string
}

// ---- names -----------------------------------------------------------------------------------

func validHostname(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// normName lower-cases, drops a trailing dot and completes a bare name with the local domain.
func normName(s, domain string) string {
	s = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
	if domain != "" && s != "" && !strings.Contains(s, ".") {
		return s + "." + domain
	}
	return s
}

// hostLabel turns a DHCP or reservation name into a DNS label ("" when nothing usable is left).
func hostLabel(s string) string {
	var b []byte
	for i := 0; i < len(s) && len(b) < 63; i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z':
			b = append(b, c+32)
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b = append(b, c)
		default:
			if len(b) > 0 && b[len(b)-1] != '-' {
				b = append(b, '-')
			}
		}
	}
	return strings.Trim(string(b), "-")
}

func encodeName(name string) []byte {
	out := make([]byte, 0, len(name)+2)
	for _, label := range strings.Split(name, ".") {
		out = append(out, byte(len(label)))
		out = append(out, label...)
	}
	return append(out, 0)
}

func underDomain(name, domain, suffix string) bool {
	return domain != "" && (name == domain || strings.HasSuffix(name, suffix))
}

// ---- parsing and validation ------------------------------------------------------------------

// parseDNSSection validates the document's DNS section and returns its normalised form.
func parseDNSSection(d *gatewaycfg.DNS) (*dnsOverride, []gatewaycfg.ValidationError) {
	var errs []gatewaycfg.ValidationError
	bad := func(path, format string, args ...any) {
		errs = append(errs, gatewaycfg.ValidationError{Path: path, Message: fmt.Sprintf(format, args...)})
	}
	ov := &dnsOverride{}
	ov.domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d.LocalDomain)), ".")
	if ov.domain != "" && (!validHostname(ov.domain) || len(ov.domain) > 180) {
		bad("dns.local_domain", "%q is not a valid DNS domain name", d.LocalDomain)
		ov.domain = ""
	}
	if len(d.Upstreams) > dnsMaxUpstreams {
		bad("dns.upstreams", "at most %d upstream resolvers are supported", dnsMaxUpstreams)
	}
	seenUp := map[netip.Addr]bool{}
	for i, u := range d.Upstreams {
		path := fmt.Sprintf("dns.upstreams[%d]", i)
		a, err := netip.ParseAddr(strings.TrimSpace(u))
		switch {
		case err != nil || a.Zone() != "":
			bad(path, "%q is not an IP address (use a plain address, the port is always 53)", u)
			continue
		case a.IsUnspecified() || a.IsMulticast():
			bad(path, "%s cannot be a resolver address", a)
			continue
		}
		a = a.Unmap()
		if seenUp[a] {
			bad(path, "%s is listed twice", a)
			continue
		}
		seenUp[a] = true
		ov.upstreams = append(ov.upstreams, a)
	}
	if len(d.Records) > dnsMaxRecords {
		bad("dns.records", "at most %d records are supported", dnsMaxRecords)
		return ov, errs
	}
	seenID := map[string]bool{}
	kind := map[string]string{} // normalised name -> "A" or "CNAME"
	aCount := map[string]int{}
	target := map[string]string{}
	owner := map[string]int{}
	for i, r := range d.Records {
		path := fmt.Sprintf("dns.records[%d]", i)
		if r.ID != "" {
			if seenID[r.ID] {
				bad(path+".id", "id %q is used twice", r.ID)
			}
			seenID[r.ID] = true
		}
		raw := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(r.Name)), ".")
		if !validHostname(raw) {
			bad(path+".name", "%q is not a valid DNS name (letters, digits and hyphens, labels up to 63 characters)", r.Name)
			continue
		}
		if r.TTL < 0 || r.TTL > dnsMaxTTL {
			bad(path+".ttl", "ttl must be between 0 and %d seconds (0 selects %d)", dnsMaxTTL, dnsDefaultTTL)
			continue
		}
		ttl := uint32(r.TTL)
		if ttl == 0 {
			ttl = dnsDefaultTTL
		}
		name := normName(raw, ov.domain)
		rec := dnsRecord{name: name, ttl: ttl}
		switch strings.ToUpper(strings.TrimSpace(r.Type)) {
		case "A":
			a, err := netip.ParseAddr(strings.TrimSpace(r.Value))
			if err != nil || !a.Unmap().Is4() || a.Unmap().IsUnspecified() || a.Unmap().IsMulticast() || a.Unmap() == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
				bad(path+".value", "%q is not a usable IPv4 address", r.Value)
				continue
			}
			rec.ip = a.Unmap().As4()
			if kind[name] == "CNAME" {
				bad(path, "%s already has a CNAME record, it cannot have an A record too", name)
				continue
			}
			for _, o := range ov.records {
				if o.name == name && o.target == "" && o.ip == rec.ip {
					bad(path, "duplicate A record %s -> %s", name, a.Unmap())
				}
			}
			if aCount[name]++; aCount[name] > dnsMaxARecords {
				bad(path, "%s has more than %d A records", name, dnsMaxARecords)
				continue
			}
			kind[name] = "A"
		case "CNAME":
			t := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(r.Value)), ".")
			if !validHostname(t) {
				bad(path+".value", "%q is not a valid DNS name", r.Value)
				continue
			}
			rec.target = normName(t, ov.domain)
			if kind[name] != "" {
				bad(path, "%s already has a record, a CNAME must be the only record of its name", name)
				continue
			}
			if rec.target == name {
				bad(path+".value", "CNAME %s points at itself", name)
				continue
			}
			kind[name] = "CNAME"
			target[name] = rec.target
			owner[name] = i
		default:
			bad(path+".type", "type %q is not supported (A or CNAME)", r.Type)
			continue
		}
		ov.records = append(ov.records, rec)
	}
	// Loops and over-long chains.
	for start, i := range owner {
		cur, depth := start, 0
		for {
			next, ok := target[cur]
			if !ok {
				break
			}
			depth++
			if next == start {
				bad(fmt.Sprintf("dns.records[%d].value", i), "CNAME loop through %s", start)
				break
			}
			if depth > dnsMaxCNAMEDepth {
				bad(fmt.Sprintf("dns.records[%d].value", i), "CNAME chain from %s is longer than %d", start, dnsMaxCNAMEDepth)
				break
			}
			cur = next
		}
	}
	return ov, errs
}

// buildDNSTable assembles the immutable table. Records win over reservation hostnames.
func buildDNSTable(ov *dnsOverride, reservations []lan.Reservation, base []netip.Addr) *dnsTable {
	t := &dnsTable{names: map[string]*dnsEntry{}, upstreams: append([]netip.Addr(nil), base...)}
	if ov != nil {
		t.domain = ov.domain
		if len(ov.upstreams) > 0 {
			t.upstreams = append([]netip.Addr(nil), ov.upstreams...)
		}
		for _, r := range ov.records {
			e := t.names[r.name]
			if e == nil {
				e = &dnsEntry{wire: encodeName(r.name)}
				t.names[r.name] = e
			}
			if r.target != "" {
				e.cname, e.cnameWire, e.cnameTTL = r.target, encodeName(r.target), r.ttl
				continue
			}
			if len(e.a) == 0 || r.ttl < e.aTTL {
				e.aTTL = r.ttl
			}
			e.a = append(e.a, r.ip)
		}
		t.records = len(ov.records)
	}
	if t.domain == "" {
		return t
	}
	t.suffix = "." + t.domain
	for _, r := range reservations {
		label := hostLabel(r.Name)
		if label == "" || !r.IP.Is4() {
			continue
		}
		key := label + t.suffix
		if t.names[key] != nil {
			continue
		}
		t.names[key] = &dnsEntry{wire: encodeName(key), a: [][4]byte{r.IP.As4()}, aTTL: dnsDefaultTTL, auto: true}
		t.hosts++
	}
	// Empty non-terminals, so that a name above an owned one is NODATA and not NXDOMAIN.
	var ancestors []string
	for key := range t.names {
		if !underDomain(key, t.domain, t.suffix) {
			continue
		}
		for p := key; p != t.domain; {
			p = p[strings.IndexByte(p, '.')+1:]
			ancestors = append(ancestors, p)
		}
	}
	ancestors = append(ancestors, t.domain)
	for _, p := range ancestors {
		if t.names[p] == nil {
			t.names[p] = &dnsEntry{wire: encodeName(p), ent: true}
		}
	}
	return t
}

// ---- answering -------------------------------------------------------------------------------

const (
	dnsFound = iota
	dnsNX
	dnsForeign
)

func (t *dnsTable) find(name string, leases map[string]leaseHost, now time.Time, tmp *[1][4]byte) (dnsEntry, int) {
	if e := t.names[name]; e != nil {
		return *e, dnsFound
	}
	if underDomain(name, t.domain, t.suffix) {
		if name != t.domain {
			short := name[:len(name)-len(t.suffix)]
			if h, ok := leases[short]; ok && now.Before(h.expires) && strings.IndexByte(short, '.') < 0 {
				tmp[0] = h.ip
				return dnsEntry{a: tmp[:], aTTL: dnsLeaseTTL}, dnsFound
			}
		}
		return dnsEntry{}, dnsNX
	}
	return dnsEntry{}, dnsForeign
}

func appendRR(out, owner []byte, typ uint16, ttl uint32, rdata []byte) []byte {
	if owner == nil {
		out = append(out, 0xC0, 0x0C)
	} else {
		out = append(out, owner...)
	}
	out = append(out, byte(typ>>8), byte(typ), 0, 1, byte(ttl>>24), byte(ttl>>16), byte(ttl>>8), byte(ttl), byte(len(rdata)>>8), byte(len(rdata)))
	return append(out, rdata...)
}

// answer builds the local reply to the query q, appended to out. It reports false when the query is
// not ours (not a plain IN query, or a name that is not owned) and must be forwarded. It does not
// allocate while out has room.
func (t *dnsTable) answer(q []byte, leases map[string]leaseHost, now time.Time, out []byte) ([]byte, bool) {
	if t == nil || (t.domain == "" && len(t.names) == 0) || len(q) < 17 {
		return nil, false
	}
	flags := binary.BigEndian.Uint16(q[2:4])
	if flags&0xF800 != 0 || binary.BigEndian.Uint16(q[4:6]) != 1 || q[6]|q[7]|q[8]|q[9] != 0 {
		return nil, false // a response, a non-QUERY opcode or an unusual shape
	}
	var buf [256]byte
	n, i := 0, 12
	for {
		if i >= len(q) {
			return nil, false
		}
		l := int(q[i])
		i++
		if l == 0 {
			break
		}
		if l > 63 || i+l > len(q) || n+l+1 > 253 {
			return nil, false // compression in a question, or too long
		}
		if n > 0 {
			buf[n] = '.'
			n++
		}
		for j := 0; j < l; j++ {
			c := q[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 32
			}
			buf[n] = c
			n++
		}
		i += l
	}
	qEnd := i + 4
	if n == 0 || qEnd > len(q) || binary.BigEndian.Uint16(q[i+2:]) != 1 {
		return nil, false
	}
	qtype := binary.BigEndian.Uint16(q[i:])
	if t.domain != "" && n < 64 && strings.IndexByte(unsafe.String(&buf[0], n), '.') < 0 && unsafe.String(&buf[0], n) != t.domain {
		if n+1+len(t.domain) > 253 {
			return nil, false
		}
		buf[n] = '.'
		n += 1 + copy(buf[n+1:], t.domain)
	}
	name := unsafe.String(&buf[0], n)

	hdr := len(out)
	out = append(out, q[0], q[1], 0, 0, 0, 1, 0, 0, 0, 0, 0, 0)
	out = append(out, q[12:qEnd]...)
	var owner []byte
	var tmp [1][4]byte
	rcode, answers, first := 0, 0, true
	follow := qtype != 5 && qtype != 255
	for depth := 0; ; depth++ {
		e, st := t.find(name, leases, now, &tmp)
		if st == dnsForeign {
			if first {
				return nil, false
			}
			break // the alias leaves the local zone: the client chases it
		}
		first = false
		if st == dnsNX {
			rcode = 3
			break
		}
		if depth > dnsMaxCNAMEDepth {
			rcode = 2
			break
		}
		if e.cname != "" {
			out = appendRR(out, owner, 5, e.cnameTTL, e.cnameWire)
			answers++
			if !follow {
				break
			}
			name, owner = e.cname, e.cnameWire
			continue
		}
		if qtype == 1 || qtype == 255 {
			for k := range e.a {
				out = appendRR(out, owner, 1, e.aTTL, e.a[k][:])
				answers++
			}
		}
		break
	}
	opt := binary.BigEndian.Uint16(q[10:12]) == 1 && qEnd+11 <= len(q) && q[qEnd] == 0 && binary.BigEndian.Uint16(q[qEnd+1:]) == 41
	limit := 512
	if opt {
		limit = 1232
	}
	rflags := 0x8400 | flags&0x0100 | 0x0080 | uint16(rcode)
	if len(out)-hdr > limit {
		out = out[:hdr+12+(qEnd-12)]
		answers = 0
		rflags |= 0x0200 // TC
	}
	binary.BigEndian.PutUint16(out[hdr+2:], rflags)
	binary.BigEndian.PutUint16(out[hdr+6:], uint16(answers))
	if opt {
		out = append(out, 0, 0, 41, 0x04, 0xD0, 0, 0, 0, 0, 0, 0)
		binary.BigEndian.PutUint16(out[hdr+10:], 1)
	}
	return out, true
}

// ---- lease names -----------------------------------------------------------------------------

// noteLease is the DHCP server's lease observer (called with the server lock held).
func (d *dnsState) noteLease(lease lan.PoolLease, _ bool) {
	label := hostLabel(lease.Hostname)
	if label == "" || !lease.IP.Is4() {
		return
	}
	d.leaseMu.Lock()
	defer d.leaseMu.Unlock()
	next := d.cloneLeasesLocked()
	for k, h := range next { // a device keeps one name
		if h.mac == lease.MAC && k != label {
			delete(next, k)
		}
	}
	next[label] = leaseHost{ip: lease.IP.As4(), expires: lease.Expires, mac: lease.MAC}
	d.leases.Store(&next)
}

func (d *dnsState) dropLease(mac [6]byte, _ netip.Addr) {
	d.leaseMu.Lock()
	defer d.leaseMu.Unlock()
	next := d.cloneLeasesLocked()
	for k, h := range next {
		if h.mac == mac {
			delete(next, k)
		}
	}
	d.leases.Store(&next)
}

func (d *dnsState) cloneLeasesLocked() map[string]leaseHost {
	cur := d.leases.Load()
	next := make(map[string]leaseHost, 8)
	if cur != nil {
		for k, v := range *cur {
			next[k] = v
		}
	}
	return next
}

func (d *dnsState) seedLeases(rows []lan.PoolLease) {
	d.leaseMu.Lock()
	defer d.leaseMu.Unlock()
	next := make(map[string]leaseHost, len(rows))
	for _, r := range rows {
		if label := hostLabel(r.Hostname); label != "" && r.IP.Is4() {
			next[label] = leaseHost{ip: r.IP.As4(), expires: r.Expires, mac: r.MAC}
		}
	}
	d.leases.Store(&next)
}

func (d *dnsState) leaseMap() map[string]leaseHost {
	if m := d.leases.Load(); m != nil {
		return *m
	}
	return nil
}

// ---- link integration ------------------------------------------------------------------------

// rebuildDNSLocked republishes the DNS table from the current gateway-config override, DHCP
// reservations and upstreams. l.mu must be held.
func (l *Link) rebuildDNSLocked() {
	var reservations []lan.Reservation
	if l.dhcp != nil {
		if n := l.dhcp.Config(); n.DHCP != nil {
			reservations = n.DHCP.Reservations
		}
	}
	l.dns.table.Store(buildDNSTable(l.gwDNS, reservations, l.dnsUpstream))
	if l.dhcpCfg != nil && l.dhcpCfg.leases != nil {
		l.dns.seedLeases(l.dhcpCfg.leases.Rows())
	}
}

// syncSegStateLocked declares the live DHCP range, reservations and DNS upstreams to segment-state
// (a no-op when nothing changed, so a re-apply does not bump the revision). l.mu must be held.
func (l *Link) syncSegStateLocked() {
	if l.dhcpCfg == nil || l.dhcpCfg.State == nil || l.dhcp == nil {
		return
	}
	d := l.dhcp.Config().DHCP
	if d == nil {
		return
	}
	upstreams := make([]string, 0, 4)
	if t := l.dns.table.Load(); t != nil {
		for _, u := range t.upstreams {
			upstreams = append(upstreams, u.String())
		}
	}
	if len(upstreams) == 0 {
		for _, u := range defaultUpstreamDNS {
			upstreams = append(upstreams, u.String())
		}
	}
	cfg := segstate.Config{DHCP: segstate.DHCP{RangeStart: d.Start.String(), RangeEnd: d.End.String(), LeaseSeconds: d.LeaseSeconds, Gateway: l.exitAddr.String(), MTU: int(l.mtu)},
		DNSUpstreams: upstreams}
	for _, r := range d.Reservations {
		cfg.Reservations = append(cfg.Reservations, segstate.Reservation{MAC: macString(r.MAC), IP: r.IP.String(), Name: r.Name})
	}
	l.dhcpCfg.State.SetConfig(cfg)
}

// EffectiveDNS is the DNS configuration in force: the upstream resolvers (the built-in defaults when
// none is configured) and the local domain ("" when none).
func (l *Link) EffectiveDNS() (upstreams []string, domain string) {
	t := l.dns.table.Load()
	var list []netip.Addr
	if t != nil {
		list, domain = t.upstreams, t.domain
	}
	if len(list) == 0 {
		list = defaultUpstreamDNS
	}
	for _, u := range list {
		upstreams = append(upstreams, u.String())
	}
	return upstreams, domain
}

// ---- applier ---------------------------------------------------------------------------------

type dnsApplier struct {
	l *Link

	mu        sync.Mutex
	lastErr   string
	lastApply time.Time
	applies   int
}

// NewDNSApplier returns the gateway-config applier for the "dns" section.
func NewDNSApplier(l *Link) gatewaycfg.Applier { return &dnsApplier{l: l} }

func (a *dnsApplier) Name() string { return "dns" }

func (a *dnsApplier) Validate(c *gatewaycfg.Config) []gatewaycfg.ValidationError {
	if c == nil || c.DNS == nil {
		return nil
	}
	_, errs := parseDNSSection(c.DNS)
	if a.l == nil || a.l.dhcpCfg == nil {
		if c.DNS.LocalDomain != "" || len(c.DNS.Records) > 0 {
			errs = append(errs, gatewaycfg.ValidationError{Path: "dns", Message: "the local DNS service is not running on this client (no l2_bridge)"})
		}
	}
	return errs
}

func (a *dnsApplier) Apply(ctx context.Context, c *gatewaycfg.Config) (err error) {
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if err != nil {
			a.lastErr = err.Error()
			return
		}
		a.lastErr, a.lastApply = "", time.Now()
		a.applies++
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.l == nil {
		return fmt.Errorf("dns: no link")
	}
	var ov *dnsOverride
	if c != nil && c.DNS != nil {
		var errs []gatewaycfg.ValidationError
		if ov, errs = parseDNSSection(c.DNS); len(errs) > 0 {
			return fmt.Errorf("dns: %s: %s", errs[0].Path, errs[0].Message)
		}
	}
	a.l.mu.Lock()
	defer a.l.mu.Unlock()
	if a.l.dhcpCfg == nil {
		if ov != nil && (ov.domain != "" || len(ov.records) > 0) {
			return fmt.Errorf("dns: the local DNS service is not running on this client (no l2_bridge)")
		}
		return nil
	}
	a.l.gwDNS = ov // the document (or today's behaviour when the section is absent) is the whole override
	a.l.rebuildDNSLocked()
	a.l.syncSegStateLocked()
	return nil
}

func (a *dnsApplier) Status() map[string]any {
	a.mu.Lock()
	lastErr, lastApply, applies := a.lastErr, a.lastApply, a.applies
	a.mu.Unlock()
	st := map[string]any{"ok": lastErr == "", "last_error": lastErr, "applies": applies, "last_apply": ""}
	if !lastApply.IsZero() {
		st["last_apply"] = lastApply.UTC().Format(time.RFC3339)
	}
	if a.l == nil {
		return st
	}
	upstreams, domain := a.l.EffectiveDNS()
	st["upstreams"], st["local_domain"] = upstreams, domain
	if t := a.l.dns.table.Load(); t != nil {
		st["records"], st["reservation_hosts"] = t.records, t.hosts
	}
	st["lease_hosts"] = len(a.l.dns.leaseMap())
	st["answered_locally"], st["forwarded"] = a.l.dns.local.Load(), a.l.dns.forwarded.Load()
	return st
}
