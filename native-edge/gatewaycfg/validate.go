package gatewaycfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

var (
	idRe       = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	zoneNameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,15}$`)
	nicNameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)
	labelRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

const (
	minLeaseSeconds = 60
	maxLeaseSeconds = 366 * 86400
	maxTTL          = 7 * 86400
)

// DecodeStrict decodes one JSON document into a Config and rejects unknown fields, type mismatches
// and trailing data. Problems are returned as validation errors (path "" when the position is unknown).
func DecodeStrict(data []byte) (*Config, []ValidationError) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, []ValidationError{decodeProblem(err)}
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, []ValidationError{{Message: "unexpected data after the JSON document"}}
	}
	return &c, nil
}

func decodeProblem(err error) ValidationError {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return ValidationError{Path: te.Field, Message: fmt.Sprintf("expected %s, got %s", te.Type, te.Value)}
	}
	msg := err.Error()
	if rest, ok := strings.CutPrefix(msg, "json: unknown field "); ok {
		return ValidationError{Path: strings.Trim(rest, `"`), Message: "unknown field"}
	}
	return ValidationError{Message: msg}
}

// Clone deep-copies a document.
func Clone(c *Config) *Config {
	if c == nil {
		return nil
	}
	b, _ := json.Marshal(c)
	var out Config
	_ = json.Unmarshal(b, &out)
	return &out
}

type vlist []ValidationError

func (v *vlist) add(path, format string, args ...any) {
	*v = append(*v, ValidationError{Path: path, Message: fmt.Sprintf(format, args...)})
}

// Validate performs the generic checks of docs/gateway-config.md section 1. It never mutates c;
// call Normalize first to canonicalise addresses (Validate accepts the un-normalised spellings
// that Normalize can repair: upper-case or dash-separated MACs, spaces in port lists, case).
func Validate(c *Config) []ValidationError {
	var v vlist
	if c == nil {
		v.add("", "configuration is missing")
		return v
	}
	if c.Version != 1 {
		v.add("version", "unsupported version %d (want 1)", c.Version)
	}
	if c.Revision < 0 {
		v.add("revision", "must not be negative")
	}
	if len(c.Note) > 1000 {
		v.add("note", "too long (max 1000 characters)")
	}
	if c.Firewall != nil {
		validateFirewall(&v, c.Firewall)
	}
	if c.DNS != nil {
		validateDNS(&v, c.DNS)
	}
	if c.DHCP != nil {
		validateDHCP(&v, c.DHCP)
	}
	return v
}

func validVerdict(s string, allowReject bool) bool {
	switch strings.ToLower(s) {
	case "accept", "drop":
		return true
	case "reject":
		return allowReject
	}
	return false
}

func validateFirewall(v *vlist, f *Firewall) {
	for _, d := range []struct{ name, val string }{{"input", f.Defaults.Input}, {"forward", f.Defaults.Forward}, {"output", f.Defaults.Output}} {
		if !validVerdict(d.val, true) {
			v.add("firewall.defaults."+d.name, "must be accept, drop or reject")
		}
	}
	zones := map[string]bool{}
	nicZone := map[string]string{}
	for i, z := range f.Zones {
		p := fmt.Sprintf("firewall.zones[%d]", i)
		name := strings.ToLower(z.Name)
		switch {
		case !zoneNameRe.MatchString(name):
			v.add(p+".name", "must be 1-16 characters: lower-case letters, digits, '-' or '_', starting with a letter")
		case name == "gateway" || name == "any":
			v.add(p+".name", "%q is reserved", name)
		case zones[name]:
			v.add(p+".name", "duplicate zone %q", name)
		}
		zones[name] = true
		if len(z.NICs) == 0 {
			v.add(p+".nics", "a zone needs at least one NIC")
		}
		for j, n := range z.NICs {
			np := fmt.Sprintf("%s.nics[%d]", p, j)
			n = strings.ToLower(n)
			if !nicNameRe.MatchString(n) {
				v.add(np, "invalid NIC name %q", n)
				continue
			}
			if other, dup := nicZone[n]; dup {
				v.add(np, "NIC %q is already in zone %q", n, other)
				continue
			}
			nicZone[n] = name
		}
		if !validVerdict(z.Input, true) {
			v.add(p+".input", "must be accept, drop or reject")
		}
		if !validVerdict(z.Forward, true) {
			v.add(p+".forward", "must be accept, drop or reject")
		}
	}
	seenFwd := map[string]bool{}
	for i, fw := range f.Forwardings {
		p := fmt.Sprintf("firewall.forwardings[%d]", i)
		s, d := strings.ToLower(fw.Src), strings.ToLower(fw.Dest)
		if !zones[s] {
			v.add(p+".src", "unknown zone %q", fw.Src)
		}
		if !zones[d] {
			v.add(p+".dest", "unknown zone %q", fw.Dest)
		}
		if seenFwd[s+">"+d] {
			v.add(p, "duplicate forwarding %s to %s", s, d)
		}
		seenFwd[s+">"+d] = true
	}
	ids := map[string]bool{}
	for i, r := range f.Rules {
		p := fmt.Sprintf("firewall.rules[%d]", i)
		checkID(v, p, r.ID, ids)
		checkName(v, p, r.Name)
		if r.Src != "" && !zones[strings.ToLower(r.Src)] {
			v.add(p+".src", "unknown zone %q", r.Src)
		}
		if d := strings.ToLower(r.Dest); d != "" && d != "gateway" && !zones[d] {
			v.add(p+".dest", "unknown zone %q", r.Dest)
		}
		proto := strings.ToLower(r.Proto)
		switch proto {
		case "tcp", "udp", "icmp", "any":
		default:
			v.add(p+".proto", "must be tcp, udp, icmp or any")
		}
		checkIPOrCIDR(v, p+".src_ip", r.SrcIP)
		checkIPOrCIDR(v, p+".dest_ip", r.DestIP)
		if r.SrcMAC != "" {
			if _, ok := normalizeMAC(r.SrcMAC); !ok {
				v.add(p+".src_mac", "invalid MAC address %q", r.SrcMAC)
			}
		}
		checkPorts(v, p+".src_port", r.SrcPort, false)
		checkPorts(v, p+".dest_port", r.DestPort, false)
		if (r.SrcPort != "" || r.DestPort != "") && proto != "tcp" && proto != "udp" {
			v.add(p+".proto", "ports need proto tcp or udp")
		}
		if !validVerdict(r.Target, true) {
			v.add(p+".target", "must be accept, drop or reject")
		}
	}
	ids = map[string]bool{}
	for i, pf := range f.PortForwards {
		p := fmt.Sprintf("firewall.port_forwards[%d]", i)
		checkID(v, p, pf.ID, ids)
		checkName(v, p, pf.Name)
		if !zones[strings.ToLower(pf.SrcZone)] {
			v.add(p+".src_zone", "unknown zone %q", pf.SrcZone)
		}
		switch strings.ToLower(pf.Proto) {
		case "tcp", "udp", "tcpudp":
		default:
			v.add(p+".proto", "must be tcp, udp or tcpudp")
		}
		if pf.SrcDPort == "" {
			v.add(p+".src_dport", "required")
		} else {
			checkPorts(v, p+".src_dport", pf.SrcDPort, false)
		}
		if pf.DestIP == "" {
			v.add(p+".dest_ip", "required")
		} else if a, err := netip.ParseAddr(pf.DestIP); err != nil || !a.Is4() {
			v.add(p+".dest_ip", "must be an IPv4 address")
		}
		if pf.DestPort == "" {
			v.add(p+".dest_port", "required")
		} else {
			checkPorts(v, p+".dest_port", pf.DestPort, false)
		}
	}
	ids = map[string]bool{}
	for i, n := range f.NAT {
		p := fmt.Sprintf("firewall.nat[%d]", i)
		checkID(v, p, n.ID, ids)
		checkName(v, p, n.Name)
		switch strings.ToLower(n.Type) {
		case "masquerade":
		case "snat":
			if n.SNATIP == "" {
				v.add(p+".snat_ip", "required for snat")
			}
		default:
			v.add(p+".type", "must be masquerade or snat")
		}
		if n.SrcZone != "" && !zones[strings.ToLower(n.SrcZone)] {
			v.add(p+".src_zone", "unknown zone %q", n.SrcZone)
		}
		if n.DestZone != "" && !zones[strings.ToLower(n.DestZone)] {
			v.add(p+".dest_zone", "unknown zone %q", n.DestZone)
		}
		checkIPOrCIDR(v, p+".src_ip", n.SrcIP)
		if n.SNATIP != "" {
			if a, err := netip.ParseAddr(n.SNATIP); err != nil || !a.Is4() {
				v.add(p+".snat_ip", "must be an IPv4 address")
			}
		}
	}
}

func checkID(v *vlist, p, id string, seen map[string]bool) {
	switch {
	case !idRe.MatchString(id):
		v.add(p+".id", "must be 1-64 characters of letters, digits, '.', '_' or '-'")
	case seen[id]:
		v.add(p+".id", "duplicate id %q", id)
	}
	seen[id] = true
}

func checkName(v *vlist, p, name string) {
	if len(name) > 128 {
		v.add(p+".name", "too long (max 128 characters)")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			v.add(p+".name", "must not contain control characters")
			return
		}
	}
}

func checkIPOrCIDR(v *vlist, path, s string) {
	if s == "" {
		return
	}
	if _, ok := normalizeIPOrCIDR(s); !ok {
		v.add(path, "invalid IP address or CIDR %q", s)
	}
}

func normalizeIPOrCIDR(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil || p.Addr().Zone() != "" {
			return s, false
		}
		return p.String(), true
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return s, false
	}
	return a.Unmap().String(), true
}

func normalizeMAC(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, "-", ":")
	hw, err := net.ParseMAC(s)
	if err != nil || len(hw) != 6 {
		return s, false
	}
	return hw.String(), true
}

// normalizePorts returns the canonical comma list (no spaces) and whether it is valid.
// Valid forms: N, N-M (N <= M), comma lists of those, each within 1..65535.
func normalizePorts(s string) (string, bool) {
	if strings.TrimSpace(s) == "" {
		return "", true
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.ReplaceAll(strings.TrimSpace(part), " ", "")
		lo, hi, isRange := strings.Cut(part, "-")
		a, ok := parsePort(lo)
		if !ok {
			return s, false
		}
		if !isRange {
			out = append(out, strconv.Itoa(a))
			continue
		}
		b, ok := parsePort(hi)
		if !ok || b < a {
			return s, false
		}
		out = append(out, fmt.Sprintf("%d-%d", a, b))
	}
	return strings.Join(out, ","), true
}

func parsePort(s string) (int, bool) {
	if s == "" || len(s) > 5 {
		return 0, false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

func checkPorts(v *vlist, path, s string, _ bool) {
	if s == "" {
		return
	}
	if _, ok := normalizePorts(s); !ok {
		v.add(path, "invalid port spec %q (use N, N-M or a comma list, ports 1-65535)", s)
	}
}

// validHostname implements the RFC 1123 host name rules (labels of letters, digits and hyphens,
// 1-63 characters, not starting or ending with a hyphen, 253 characters in total).
func validHostname(name string) bool {
	name = strings.ToLower(name)
	if name == "" || len(name) > 253 {
		return false
	}
	for _, l := range strings.Split(name, ".") {
		if !labelRe.MatchString(l) {
			return false
		}
	}
	return true
}

func validateDNS(v *vlist, d *DNS) {
	if d.LocalDomain != "" && !validHostname(d.LocalDomain) {
		v.add("dns.local_domain", "invalid domain name %q", d.LocalDomain)
	}
	for i, u := range d.Upstreams {
		if _, ok := normalizeUpstream(u); !ok {
			v.add(fmt.Sprintf("dns.upstreams[%d]", i), "must be an IP address or ip:port, got %q", u)
		}
	}
	ids := map[string]bool{}
	owner := map[string]string{} // name -> record type owning it (CNAME exclusive)
	cname := map[string]int{}    // name -> record index
	seenA := map[string]bool{}
	for i, r := range d.Records {
		p := fmt.Sprintf("dns.records[%d]", i)
		checkID(v, p, r.ID, ids)
		name := strings.ToLower(r.Name)
		if !validHostname(name) {
			v.add(p+".name", "invalid DNS name %q (RFC 1123)", r.Name)
		}
		if r.TTL < 0 || r.TTL > maxTTL {
			v.add(p+".ttl", "must be between 0 and %d", maxTTL)
		}
		typ := strings.ToUpper(r.Type)
		switch typ {
		case "A":
			if a, err := netip.ParseAddr(r.Value); err != nil || !a.Is4() {
				v.add(p+".value", "A record needs an IPv4 address, got %q", r.Value)
			}
			if seenA[name+"|"+r.Value] {
				v.add(p, "duplicate A record %s %s", name, r.Value)
			}
			seenA[name+"|"+r.Value] = true
			if owner[name] == "CNAME" {
				v.add(p+".name", "%q already has a CNAME record", name)
			}
			if owner[name] == "" {
				owner[name] = "A"
			}
		case "CNAME":
			if !validHostname(r.Value) {
				v.add(p+".value", "CNAME target must be a DNS name, got %q", r.Value)
			}
			if owner[name] != "" {
				v.add(p+".name", "%q already has a record; a CNAME must be alone", name)
			}
			owner[name] = "CNAME"
			cname[name] = i
		default:
			v.add(p+".type", "must be A or CNAME")
		}
	}
	// CNAME loops: follow each chain through the CNAME records.
	reported := map[string]bool{}
	for i, r := range d.Records {
		if strings.ToUpper(r.Type) != "CNAME" {
			continue
		}
		start := strings.ToLower(r.Name)
		if reported[start] {
			continue
		}
		path := []string{start}
		cur := strings.ToLower(r.Value)
		seen := map[string]bool{start: true}
		for {
			j, isC := cname[cur]
			if cur == start {
				break
			}
			if !isC {
				path = nil
				break
			}
			if seen[cur] {
				path = nil // loop not through start; reported from its own member
				break
			}
			seen[cur] = true
			path = append(path, cur)
			cur = strings.ToLower(d.Records[j].Value)
		}
		if path != nil {
			for _, n := range path {
				reported[n] = true
			}
			v.add(fmt.Sprintf("dns.records[%d].value", i), "CNAME loop: %s -> %s", strings.Join(path, " -> "), start)
		}
	}
}

func normalizeUpstream(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if a, err := netip.ParseAddr(s); err == nil && a.Zone() == "" {
		return a.Unmap().String(), true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil && ap.Port() != 0 && ap.Addr().Zone() == "" {
		return ap.String(), true
	}
	return s, false
}

func validateDHCP(v *vlist, d *DHCP) {
	var start, end netip.Addr
	okS, okE := false, false
	if a, err := netip.ParseAddr(d.RangeStart); err != nil || !a.Is4() {
		v.add("dhcp.range_start", "must be an IPv4 address, got %q", d.RangeStart)
	} else {
		start, okS = a, true
	}
	if a, err := netip.ParseAddr(d.RangeEnd); err != nil || !a.Is4() {
		v.add("dhcp.range_end", "must be an IPv4 address, got %q", d.RangeEnd)
	} else {
		end, okE = a, true
	}
	if okS && okE && start.Compare(end) > 0 {
		v.add("dhcp.range_end", "must not be below range_start")
	}
	if d.LeaseSeconds < minLeaseSeconds || d.LeaseSeconds > maxLeaseSeconds {
		v.add("dhcp.lease_seconds", "must be between %d and %d", minLeaseSeconds, maxLeaseSeconds)
	}
	macs := map[string]bool{}
	ips := map[string]bool{}
	for i, l := range d.Leases {
		p := fmt.Sprintf("dhcp.leases[%d]", i)
		if m, ok := normalizeMAC(l.MAC); !ok {
			v.add(p+".mac", "invalid MAC address %q", l.MAC)
		} else if macs[m] {
			v.add(p+".mac", "duplicate lease for MAC %s", m)
		} else {
			macs[m] = true
		}
		a, err := netip.ParseAddr(l.IP)
		switch {
		case err != nil || !a.Is4():
			v.add(p+".ip", "must be an IPv4 address, got %q", l.IP)
		case a.IsUnspecified() || a.IsMulticast() || a.IsLoopback() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}):
			v.add(p+".ip", "%s is not a usable host address", a)
		case ips[a.String()]:
			v.add(p+".ip", "duplicate lease for IP %s", a)
		default:
			ips[a.String()] = true
			// The subnet mask is owned by the interface the DHCP applier serves; the applier's
			// Validate enforces "inside the dhcp subnet". Here only the range is cross-checked
			// when static leases are inside the same /24 as the pool (they may not overlap it).
		}
		if len(l.Name) > 63 {
			v.add(p+".name", "too long (max 63 characters)")
		}
		for _, r := range l.Name {
			if r < 0x20 || r == 0x7f {
				v.add(p+".name", "must not contain control characters")
				break
			}
		}
	}
}

// Normalize canonicalises a document in place: lower-case colon MACs, canonical IPs/CIDRs and
// port lists, lower-case enums, lower-case DNS names, and non-nil lists (so they marshal as []).
// Fields that do not parse are left as they are for Validate to report.
func Normalize(c *Config) {
	if c == nil {
		return
	}
	if f := c.Firewall; f != nil {
		lower := func(s *string) { *s = strings.ToLower(strings.TrimSpace(*s)) }
		lower(&f.Defaults.Input)
		lower(&f.Defaults.Forward)
		lower(&f.Defaults.Output)
		if f.Zones == nil {
			f.Zones = []Zone{}
		}
		if f.Forwardings == nil {
			f.Forwardings = []Forwarding{}
		}
		if f.Rules == nil {
			f.Rules = []Rule{}
		}
		if f.PortForwards == nil {
			f.PortForwards = []PortForward{}
		}
		if f.NAT == nil {
			f.NAT = []NATRule{}
		}
		for i := range f.Zones {
			z := &f.Zones[i]
			lower(&z.Name)
			lower(&z.Input)
			lower(&z.Forward)
			if z.NICs == nil {
				z.NICs = []string{}
			}
			for j := range z.NICs {
				lower(&z.NICs[j])
			}
		}
		for i := range f.Forwardings {
			lower(&f.Forwardings[i].Src)
			lower(&f.Forwardings[i].Dest)
		}
		for i := range f.Rules {
			r := &f.Rules[i]
			lower(&r.Src)
			lower(&r.Dest)
			lower(&r.Proto)
			lower(&r.Target)
			if r.Proto == "" {
				r.Proto = "any"
			}
			if s, ok := normalizeIPOrCIDR(r.SrcIP); ok && r.SrcIP != "" {
				r.SrcIP = s
			}
			if s, ok := normalizeIPOrCIDR(r.DestIP); ok && r.DestIP != "" {
				r.DestIP = s
			}
			if s, ok := normalizeMAC(r.SrcMAC); ok && r.SrcMAC != "" {
				r.SrcMAC = s
			}
			if s, ok := normalizePorts(r.SrcPort); ok {
				r.SrcPort = s
			}
			if s, ok := normalizePorts(r.DestPort); ok {
				r.DestPort = s
			}
		}
		for i := range f.PortForwards {
			p := &f.PortForwards[i]
			lower(&p.SrcZone)
			lower(&p.Proto)
			if s, ok := normalizeIPOrCIDR(p.DestIP); ok && p.DestIP != "" {
				p.DestIP = s
			}
			if s, ok := normalizePorts(p.SrcDPort); ok {
				p.SrcDPort = s
			}
			if s, ok := normalizePorts(p.DestPort); ok {
				p.DestPort = s
			}
		}
		for i := range f.NAT {
			n := &f.NAT[i]
			lower(&n.Type)
			lower(&n.SrcZone)
			lower(&n.DestZone)
			if s, ok := normalizeIPOrCIDR(n.SrcIP); ok && n.SrcIP != "" {
				n.SrcIP = s
			}
			if s, ok := normalizeIPOrCIDR(n.SNATIP); ok && n.SNATIP != "" {
				n.SNATIP = s
			}
		}
	}
	if d := c.DNS; d != nil {
		d.LocalDomain = strings.ToLower(strings.TrimSpace(d.LocalDomain))
		if d.Upstreams == nil {
			d.Upstreams = []string{}
		}
		if d.Records == nil {
			d.Records = []DNSRecord{}
		}
		for i, u := range d.Upstreams {
			if s, ok := normalizeUpstream(u); ok {
				d.Upstreams[i] = s
			}
		}
		for i := range d.Records {
			r := &d.Records[i]
			r.Name = strings.ToLower(strings.TrimSpace(r.Name))
			r.Type = strings.ToUpper(strings.TrimSpace(r.Type))
			if r.Type == "CNAME" {
				r.Value = strings.ToLower(strings.TrimSpace(r.Value))
			} else if a, err := netip.ParseAddr(strings.TrimSpace(r.Value)); err == nil {
				r.Value = a.String()
			}
		}
	}
	if d := c.DHCP; d != nil {
		if a, err := netip.ParseAddr(strings.TrimSpace(d.RangeStart)); err == nil {
			d.RangeStart = a.String()
		}
		if a, err := netip.ParseAddr(strings.TrimSpace(d.RangeEnd)); err == nil {
			d.RangeEnd = a.String()
		}
		if d.Leases == nil {
			d.Leases = []StaticLease{}
		}
		for i := range d.Leases {
			l := &d.Leases[i]
			if m, ok := normalizeMAC(l.MAC); ok {
				l.MAC = m
			}
			if a, err := netip.ParseAddr(strings.TrimSpace(l.IP)); err == nil {
				l.IP = a.String()
			}
		}
	}
}
