package gvisorlink

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/gatewaycfg"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// The firewall applier turns gatewaycfg.Firewall into two gVisor iptables tables (filter and nat) and
// swaps them in with ReplaceTable. See docs/gateway-config.md and docs/openwrt-parity.md.
//
// What gVisor cannot do by itself and this file adds (all small, all in this package):
//   - interface SETS (a zone has several NICs) and the output interface at POSTROUTING, where the
//     stock IPHeaderFilter ignores interface names: nicMatcher.
//   - NIC names: gVisor names are empty unless set, so the applier names the NICs app/bond/lan.
//   - destination/source port lists and ranges: portMatcher.
//   - source MAC: macMatcher reads the Ethernet header of the received frame.
//   - "established" traffic: gVisor has no conntrack state match, replyAccept reads the
//     (unexported) conntrack tuple direction through reflection, verified at init.
//   - per-rule hit counters: countTarget wraps any target with atomic packet/byte counters.
//   - MSS clamping: mssMatcher rewrites the MSS option of SYN segments in the FORWARD chain and then
//     reports "no match" so evaluation continues.
//   - NAT source-zone: POSTROUTING does not know the ingress NIC of a forwarded packet in gVisor, so
//     srcZoneMatcher infers it from the route back to the packet's source address.
//
// Not expressible, rejected by Validate: rule logging (no event sink), traffic originating from the
// gateway (rules with src "gateway"), IPv6, port remapping of a port forward onto a list/range of
// different ports, protocols other than tcp/udp/icmp for NAT and port rules.

const (
	zoneGateway = "gateway"
	prefixRules = "rules:"
	prefixPF    = "port_forwards:"
	prefixNAT   = "nat:"
)

// stackNICNames maps the NIC names used by the document to the stack's NIC ids.
var stackNICNames = map[string]tcpip.NICID{"app": appNIC, "bond": bondNIC, "lan": lanNIC}

// ---- conntrack direction through reflection -------------------------------------------------

var (
	tupleFieldIdx int
	replyFieldIdx int
	replyDetect   bool
)

func init() {
	pt := reflect.TypeOf(stack.PacketBuffer{})
	f, ok := pt.FieldByName("tuple")
	if !ok || f.Type.Kind() != reflect.Pointer || f.Type.Elem().Kind() != reflect.Struct {
		return
	}
	rf, ok := f.Type.Elem().FieldByName("reply")
	if !ok || rf.Type.Kind() != reflect.Bool {
		return
	}
	tupleFieldIdx, replyFieldIdx, replyDetect = f.Index[0], rf.Index[0], true
}

// isReplyPacket reports whether conntrack classified the packet as the reply direction of a tracked
// connection (what iptables calls ctstate ESTABLISHED for the returning half).
func isReplyPacket(pkt *stack.PacketBuffer) bool {
	if !replyDetect {
		return false
	}
	t := reflect.ValueOf(pkt).Elem().Field(tupleFieldIdx)
	if t.IsNil() {
		return false
	}
	return t.Elem().Field(replyFieldIdx).Bool()
}

func hasTuple(pkt *stack.PacketBuffer) bool {
	return replyDetect && !reflect.ValueOf(pkt).Elem().Field(tupleFieldIdx).IsNil()
}

// natGuard runs a NAT target only for packets conntrack tracks. gVisor's own targets drop an untracked
// packet (for example an ICMP error the stack generated itself, or a non-echo ICMP type); here such a
// packet passes when it already carries one of the stack's own addresses and is dropped otherwise, so
// a private source address is never leaked.
type natGuard struct {
	inner stack.Target
	s     *stack.Stack
}

func (g *natGuard) Action(pkt *stack.PacketBuffer, hook stack.Hook, r *stack.Route, ep stack.AddressableEndpoint) (stack.RuleVerdict, int) {
	if hasTuple(pkt) || pkt.NetworkProtocolNumber != header.IPv4ProtocolNumber {
		return g.inner.Action(pkt, hook, r, ep)
	}
	if g.s.CheckLocalAddress(0, header.IPv4ProtocolNumber, header.IPv4(pkt.NetworkHeader().Slice()).SourceAddress()) != 0 {
		return stack.RuleAccept, 0
	}
	return stack.RuleDrop, 0
}

// ---- matchers ---------------------------------------------------------------------------------

// replyAccept matches the reply direction of a tracked connection.
type replyAccept struct{}

func (replyAccept) Match(_ stack.Hook, pkt *stack.PacketBuffer, _, _ string) (bool, bool) {
	return isReplyPacket(pkt), false
}

type nicMatcher struct{ in, out []string }

func (m *nicMatcher) Match(_ stack.Hook, _ *stack.PacketBuffer, inName, outName string) (bool, bool) {
	if len(m.in) > 0 && !containsStr(m.in, inName) {
		return false, false
	}
	if len(m.out) > 0 && !containsStr(m.out, outName) {
		return false, false
	}
	return true, false
}

func containsStr(set []string, s string) bool {
	for _, v := range set {
		if v == s {
			return true
		}
	}
	return false
}

type portRange struct{ lo, hi uint16 }

func inRanges(rs []portRange, p uint16) bool {
	for _, r := range rs {
		if p >= r.lo && p <= r.hi {
			return true
		}
	}
	return false
}

// portMatcher matches TCP or UDP source and/or destination ports against lists of ranges.
type portMatcher struct {
	proto    tcpip.TransportProtocolNumber // TCP or UDP
	src, dst []portRange                   // empty = any
}

func (m *portMatcher) Match(_ stack.Hook, pkt *stack.PacketBuffer, _, _ string) (bool, bool) {
	if pkt.NetworkProtocolNumber != header.IPv4ProtocolNumber {
		return false, false
	}
	nh := header.IPv4(pkt.NetworkHeader().Slice())
	if nh.TransportProtocol() != m.proto {
		return false, false
	}
	if nh.FragmentOffset() != 0 {
		return false, false
	}
	th := pkt.TransportHeader().Slice()
	if len(th) < 4 {
		return false, true // a TCP/UDP packet without ports is malformed: drop it
	}
	if len(m.src) > 0 && !inRanges(m.src, uint16(th[0])<<8|uint16(th[1])) {
		return false, false
	}
	if len(m.dst) > 0 && !inRanges(m.dst, uint16(th[2])<<8|uint16(th[3])) {
		return false, false
	}
	return true, false
}

// macMatcher matches the source MAC address of the received Ethernet frame (only available while the
// packet still carries its link header, i.e. PREROUTING, INPUT and FORWARD).
type macMatcher struct{ mac tcpip.LinkAddress }

func (m *macMatcher) Match(_ stack.Hook, pkt *stack.PacketBuffer, _, _ string) (bool, bool) {
	lh := pkt.LinkHeader().Slice()
	if len(lh) < header.EthernetMinimumSize {
		return false, false
	}
	return header.Ethernet(lh).SourceAddress() == m.mac, false
}

// srcZoneMatcher infers the ingress NIC of a packet at POSTROUTING from the route towards its source
// address (reverse-path lookup); gVisor does not carry the ingress NIC to that hook for forwarded
// packets. Exact when routing is symmetric, which holds for this stack's static topology.
type srcZoneMatcher struct {
	s     *stack.Stack
	names []string
}

func (m *srcZoneMatcher) Match(_ stack.Hook, pkt *stack.PacketBuffer, _, _ string) (bool, bool) {
	if pkt.NetworkProtocolNumber != header.IPv4ProtocolNumber {
		return false, false
	}
	src := header.IPv4(pkt.NetworkHeader().Slice()).SourceAddress()
	best, bits := tcpip.NICID(0), -1
	for _, r := range m.s.GetRouteTable() {
		if r.Destination.Contains(src) && r.Destination.Prefix() > bits {
			best, bits = r.NIC, r.Destination.Prefix()
		}
	}
	if bits < 0 {
		return false, false
	}
	return containsStr(m.names, m.s.FindNICNameFromID(best)), false
}

// mssMatcher clamps the MSS option of TCP SYN / SYN-ACK segments to the MTU of the NIC it guards
// (MTU - 40) and always reports "no match", so the chain continues unchanged.
type mssMatcher struct {
	s    *stack.Stack
	name string
}

func (m *mssMatcher) Match(_ stack.Hook, pkt *stack.PacketBuffer, _, _ string) (bool, bool) {
	if pkt.NetworkProtocolNumber != header.IPv4ProtocolNumber || pkt.TransportProtocolNumber != header.TCPProtocolNumber {
		return false, false
	}
	th := pkt.TransportHeader().Slice()
	if len(th) < header.TCPMinimumSize {
		return false, false
	}
	tcp := header.TCP(th)
	if tcp.Flags()&header.TCPFlagSyn == 0 {
		return false, false
	}
	off := int(tcp.DataOffset())
	if off <= header.TCPMinimumSize || off > len(th) {
		return false, false
	}
	opts := th[header.TCPMinimumSize:off]
	for i := 0; i < len(opts); {
		switch opts[i] {
		case 0:
			return false, false
		case 1:
			i++
			continue
		}
		if i+1 >= len(opts) || opts[i+1] < 2 || i+int(opts[i+1]) > len(opts) {
			return false, false
		}
		if opts[i] == 2 && opts[i+1] == 4 {
			old := uint16(opts[i+2])<<8 | uint16(opts[i+3])
			mtu := m.nicMTU()
			if mtu <= 40 || uint32(old) <= mtu-40 {
				return false, false
			}
			nv := uint16(mtu - 40)
			opts[i+2], opts[i+3] = byte(nv>>8), byte(nv)
			// RFC 1624 incremental checksum update: HC' = ~(~HC + ~m + m').
			sum := uint32(^tcp.Checksum()) + uint32(^old) + uint32(nv)
			for sum>>16 != 0 {
				sum = sum&0xffff + sum>>16
			}
			tcp.SetChecksum(^uint16(sum))
			return false, false
		}
		i += int(opts[i+1])
	}
	return false, false
}

func (m *mssMatcher) nicMTU() uint32 {
	for _, info := range m.s.NICInfo() {
		if info.Name == m.name {
			return info.MTU
		}
	}
	return 0
}

// ---- counting target ---------------------------------------------------------------------------

type hitCounter struct {
	spec    string
	packets atomic.Uint64
	bytes   atomic.Uint64
}

// countTarget counts the packets and bytes that reach its inner target (the rule matched).
type countTarget struct {
	inner stack.Target
	hit   *hitCounter
}

func (t *countTarget) Action(pkt *stack.PacketBuffer, hook stack.Hook, r *stack.Route, ep stack.AddressableEndpoint) (stack.RuleVerdict, int) {
	t.hit.packets.Add(1)
	t.hit.bytes.Add(uint64(pkt.Size() - len(pkt.LinkHeader().Slice())))
	return t.inner.Action(pkt, hook, r, ep)
}

// ---- parsing helpers --------------------------------------------------------------------------

func parsePorts(s string) ([]portRange, error) {
	var out []portRange
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty entry in port list %q", s)
		}
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.ParseUint(strings.TrimSpace(lo), 10, 16)
		if err != nil || a == 0 {
			return nil, fmt.Errorf("invalid port %q", part)
		}
		b := a
		if isRange {
			if b, err = strconv.ParseUint(strings.TrimSpace(hi), 10, 16); err != nil || b == 0 || b < a {
				return nil, fmt.Errorf("invalid port range %q", part)
			}
		}
		out = append(out, portRange{uint16(a), uint16(b)})
	}
	return out, nil
}

func parsePrefix4(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil || !p.Addr().Is4() {
			return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 address or CIDR", s)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 address or CIDR", s)
	}
	return netip.PrefixFrom(a, 32), nil
}

func parseMAC(s string) (tcpip.LinkAddress, error) {
	hw, err := net.ParseMAC(s)
	if err != nil || len(hw) != 6 || strings.ToLower(s) != s || strings.ContainsAny(s, "-.") {
		return "", fmt.Errorf("%q is not a lower-case colon separated MAC address", s)
	}
	return tcpip.LinkAddress(hw), nil
}

func validPolicy(p string) bool { return p == "accept" || p == "drop" || p == "reject" }

func isSinglePort(rs []portRange) (uint16, bool) {
	if len(rs) == 1 && rs[0].lo == rs[0].hi {
		return rs[0].lo, true
	}
	return 0, false
}

// ---- validation -------------------------------------------------------------------------------

func validateFirewall(f *gatewaycfg.Firewall) []gatewaycfg.ValidationError {
	var errs []gatewaycfg.ValidationError
	bad := func(path, msg string, a ...any) {
		errs = append(errs, gatewaycfg.ValidationError{Path: path, Message: fmt.Sprintf(msg, a...)})
	}
	for name, p := range map[string]string{"input": f.Defaults.Input, "forward": f.Defaults.Forward, "output": f.Defaults.Output} {
		if !validPolicy(p) {
			bad("firewall.defaults."+name, "must be accept, drop or reject, got %q", p)
		}
	}
	zones := map[string]*gatewaycfg.Zone{}
	nicZone := map[string]string{}
	for i := range f.Zones {
		z := &f.Zones[i]
		p := fmt.Sprintf("firewall.zones[%d]", i)
		switch {
		case z.Name == "":
			bad(p+".name", "zone name is required")
		case z.Name == zoneGateway:
			bad(p+".name", "\"gateway\" is reserved for traffic to the gateway itself")
		case zones[z.Name] != nil:
			bad(p+".name", "duplicate zone %q", z.Name)
		default:
			zones[z.Name] = z
		}
		for j, n := range z.NICs {
			if _, ok := stackNICNames[n]; !ok {
				bad(fmt.Sprintf("%s.nics[%d]", p, j), "unknown NIC %q (the stack has app, bond and lan)", n)
			} else if other, dup := nicZone[n]; dup {
				bad(fmt.Sprintf("%s.nics[%d]", p, j), "NIC %q is already in zone %q", n, other)
			} else {
				nicZone[n] = z.Name
			}
		}
		for name, pol := range map[string]string{"input": z.Input, "forward": z.Forward} {
			if pol != "" && !validPolicy(pol) {
				bad(p+"."+name, "must be accept, drop or reject, got %q", pol)
			}
		}
	}
	// zoneRef checks a zone reference; a zone without NICs can never match, which is reported.
	zoneRef := func(path, name string, allowGateway bool) {
		if name == "" {
			return
		}
		if allowGateway && name == zoneGateway {
			return
		}
		z := zones[name]
		if z == nil {
			bad(path, "unknown zone %q", name)
		} else if len(z.NICs) == 0 {
			bad(path, "zone %q has no NICs, so nothing can match it", name)
		}
	}
	for i, fw := range f.Forwardings {
		p := fmt.Sprintf("firewall.forwardings[%d]", i)
		if fw.Src == "" || fw.Dest == "" {
			bad(p, "forwarding needs src and dest zones")
		}
		zoneRef(p+".src", fw.Src, false)
		zoneRef(p+".dest", fw.Dest, false)
	}
	seen := map[string]bool{}
	for i := range f.Rules {
		r := &f.Rules[i]
		p := fmt.Sprintf("firewall.rules[%d]", i)
		if seen[r.ID] {
			bad(p+".id", "duplicate rule id %q", r.ID)
		}
		seen[r.ID] = true
		if r.Src == zoneGateway {
			bad(p+".src", "rules originating from the gateway (OUTPUT chain) are not supported; use firewall.defaults.output")
		} else {
			zoneRef(p+".src", r.Src, false)
		}
		zoneRef(p+".dest", r.Dest, true)
		switch r.Proto {
		case "tcp", "udp", "icmp", "any", "":
		default:
			bad(p+".proto", "unsupported protocol %q (tcp, udp, icmp or any)", r.Proto)
		}
		if !validPolicy(r.Target) {
			bad(p+".target", "must be accept, drop or reject, got %q", r.Target)
		}
		if r.Log {
			bad(p+".log", "rule logging is not supported: gVisor has no log target and the daemon has no event sink for it yet")
		}
		if r.SrcIP != "" {
			if _, err := parsePrefix4(r.SrcIP); err != nil {
				bad(p+".src_ip", "%v", err)
			}
		}
		if r.DestIP != "" {
			if _, err := parsePrefix4(r.DestIP); err != nil {
				bad(p+".dest_ip", "%v", err)
			}
		}
		if r.SrcMAC != "" {
			if _, err := parseMAC(r.SrcMAC); err != nil {
				bad(p+".src_mac", "%v", err)
			}
		}
		for name, v := range map[string]string{"src_port": r.SrcPort, "dest_port": r.DestPort} {
			if v == "" {
				continue
			}
			if r.Proto != "tcp" && r.Proto != "udp" {
				bad(p+"."+name, "ports can only be matched with proto tcp or udp, not %q", r.Proto)
			} else if _, err := parsePorts(v); err != nil {
				bad(p+"."+name, "%v", err)
			}
		}
	}
	seen = map[string]bool{}
	for i := range f.PortForwards {
		pf := &f.PortForwards[i]
		p := fmt.Sprintf("firewall.port_forwards[%d]", i)
		if seen[pf.ID] {
			bad(p+".id", "duplicate port forward id %q", pf.ID)
		}
		seen[pf.ID] = true
		if pf.SrcZone == "" {
			bad(p+".src_zone", "src_zone is required")
		}
		zoneRef(p+".src_zone", pf.SrcZone, false)
		switch pf.Proto {
		case "tcp", "udp", "tcpudp":
		default:
			bad(p+".proto", "must be tcp, udp or tcpudp, got %q", pf.Proto)
		}
		sp, err := parsePorts(pf.SrcDPort)
		if err != nil {
			bad(p+".src_dport", "%v", err)
		}
		if a, err := netip.ParseAddr(pf.DestIP); err != nil || !a.Is4() {
			bad(p+".dest_ip", "%q is not an IPv4 address", pf.DestIP)
		}
		if pf.DestPort != "" && strings.TrimSpace(pf.DestPort) != strings.TrimSpace(pf.SrcDPort) {
			dp, err := parsePorts(pf.DestPort)
			if err != nil {
				bad(p+".dest_port", "%v", err)
			} else if _, single := isSinglePort(dp); !single {
				bad(p+".dest_port", "gVisor DNAT maps to one port: dest_port must be a single port or equal src_dport (a list or range cannot be remapped)")
			}
		}
		_ = sp
	}
	seen = map[string]bool{}
	for i := range f.NAT {
		n := &f.NAT[i]
		p := fmt.Sprintf("firewall.nat[%d]", i)
		if seen[n.ID] {
			bad(p+".id", "duplicate nat id %q", n.ID)
		}
		seen[n.ID] = true
		zoneRef(p+".src_zone", n.SrcZone, false)
		zoneRef(p+".dest_zone", n.DestZone, false)
		if n.SrcIP != "" {
			if _, err := parsePrefix4(n.SrcIP); err != nil {
				bad(p+".src_ip", "%v", err)
			}
		}
		switch n.Type {
		case "masquerade":
			if n.SNATIP != "" {
				bad(p+".snat_ip", "snat_ip is only valid for type snat")
			}
		case "snat":
			if a, err := netip.ParseAddr(n.SNATIP); err != nil || !a.Is4() {
				bad(p+".snat_ip", "snat needs an IPv4 snat_ip, got %q", n.SNATIP)
			}
		default:
			bad(p+".type", "must be masquerade or snat, got %q", n.Type)
		}
	}
	if !replyDetect {
		bad("firewall", "this gVisor build does not expose the conntrack direction, so replies to allowed traffic cannot be recognised")
	}
	return errs
}

// ---- table construction -----------------------------------------------------------------------

type fwBuilder struct {
	cone     *coneTable // nil unless full-cone UDP is on
	s        *stack.Stack
	reject   stack.RejectIPv4WithHandler
	f        *gatewaycfg.Firewall
	zones    map[string][]string
	old, cur map[string]*hitCounter
	disabled int
}

func (b *fwBuilder) counter(key string, spec any) *hitCounter {
	js, _ := json.Marshal(spec)
	h := &hitCounter{spec: string(js)}
	if o := b.old[key]; o != nil && o.spec == h.spec {
		h = o
	}
	b.cur[key] = h
	return h
}

func (b *fwBuilder) policy(p, proto string) stack.Target {
	switch p {
	case "drop":
		return &stack.DropTarget{NetworkProtocol: ipv4.ProtocolNumber}
	case "reject":
		with := stack.RejectIPv4WithICMPAdminProhibited
		if proto == "tcp" || proto == "udp" {
			with = stack.RejectIPv4WithICMPPortUnreachable
		}
		return &stack.RejectIPv4Target{Handler: b.reject, RejectWith: with}
	}
	return &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}
}

func protoNumber(p string) (tcpip.TransportProtocolNumber, bool) {
	switch p {
	case "tcp":
		return header.TCPProtocolNumber, true
	case "udp":
		return header.UDPProtocolNumber, true
	case "icmp":
		return header.ICMPv4ProtocolNumber, true
	}
	return 0, false
}

func (b *fwBuilder) mkRule(proto string, src, dst *netip.Prefix, ms []stack.Matcher, t stack.Target) stack.Rule {
	r := stack.Rule{Filter: stack.EmptyFilter4(), Matchers: ms, Target: t}
	if n, ok := protoNumber(proto); ok {
		r.Filter.Protocol, r.Filter.CheckProtocol = n, true
	}
	if src != nil {
		r.Filter.Src, r.Filter.SrcMask = tcpip.AddrFrom4(src.Addr().As4()), tcpip.AddrFrom4([4]byte(netipPrefixMask(*src)))
	}
	if dst != nil {
		r.Filter.Dst, r.Filter.DstMask = tcpip.AddrFrom4(dst.Addr().As4()), tcpip.AddrFrom4([4]byte(netipPrefixMask(*dst)))
	}
	return r
}

func prefixPtr(s string) *netip.Prefix {
	if s == "" {
		return nil
	}
	p, err := parsePrefix4(s)
	if err != nil {
		return nil
	}
	return &p
}

func (b *fwBuilder) nics(zone string) []string { return b.zones[zone] }

// assemble lays the chains out contiguously, each followed by its underflow (the policy).
func assemble(hooks []stack.Hook, rules map[stack.Hook][]stack.Rule, under map[stack.Hook]stack.Rule, errTarget stack.Rule) stack.Table {
	t := stack.Table{}
	for i := range t.BuiltinChains {
		t.BuiltinChains[i], t.Underflows[i] = stack.HookUnset, stack.HookUnset
	}
	for _, h := range hooks {
		t.BuiltinChains[h] = len(t.Rules)
		t.Rules = append(t.Rules, rules[h]...)
		t.Underflows[h] = len(t.Rules)
		t.Rules = append(t.Rules, under[h])
	}
	t.Rules = append(t.Rules, errTarget)
	return t
}

func acceptRule() stack.Rule {
	return stack.Rule{Filter: stack.EmptyFilter4(), Target: &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}}
}

func (b *fwBuilder) build() (filter, nat stack.Table, err error) {
	f := b.f
	errRule := stack.Rule{Filter: stack.EmptyFilter4(), Target: &stack.ErrorTarget{NetworkProtocol: ipv4.ProtocolNumber}}
	in, fwd := []stack.Rule{}, []stack.Rule{}
	replyRule := stack.Rule{Filter: stack.EmptyFilter4(), Matchers: []stack.Matcher{replyAccept{}}, Target: &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}}
	in, fwd = append(in, replyRule), append(fwd, replyRule)

	// MSS clamp first in FORWARD: always "no match", only rewrites SYN options.
	var clamp []stack.Rule
	for _, z := range f.Zones {
		if !z.MSSClamp {
			continue
		}
		for _, n := range z.NICs {
			for _, dir := range []*nicMatcher{{out: []string{n}}, {in: []string{n}}} {
				clamp = append(clamp, stack.Rule{Filter: stack.EmptyFilter4(), Matchers: []stack.Matcher{dir, &mssMatcher{s: b.s, name: n}},
					Target: &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}})
			}
		}
	}
	fwd = append(append([]stack.Rule{}, clamp...), fwd...)

	// Traffic rules in document order.
	for i := range f.Rules {
		r := f.Rules[i]
		hit := b.counter(prefixRules+r.ID, r)
		if !r.Enabled {
			b.disabled++
			continue
		}
		var protos []string
		if r.Proto == "" || r.Proto == "any" {
			protos = []string{""}
		} else {
			protos = []string{r.Proto}
		}
		for _, proto := range protos {
			mk := func(inSet, outSet []string) stack.Rule {
				var ms []stack.Matcher
				if len(inSet) > 0 || len(outSet) > 0 {
					ms = append(ms, &nicMatcher{in: inSet, out: outSet})
				}
				if r.SrcMAC != "" {
					mac, _ := parseMAC(r.SrcMAC)
					ms = append(ms, &macMatcher{mac: mac})
				}
				if r.SrcPort != "" || r.DestPort != "" {
					pm := &portMatcher{}
					pm.proto, _ = protoNumber(proto)
					pm.src, _ = parsePortsOrNil(r.SrcPort)
					pm.dst, _ = parsePortsOrNil(r.DestPort)
					ms = append(ms, pm)
				}
				return b.mkRule(proto, prefixPtr(r.SrcIP), prefixPtr(r.DestIP), ms, &countTarget{inner: b.policy(r.Target, proto), hit: hit})
			}
			var inSet, outSet []string
			if r.Src != "" {
				inSet = b.nics(r.Src)
			}
			if r.Dest != "" && r.Dest != zoneGateway {
				outSet = b.nics(r.Dest)
			}
			if r.Dest == "" || r.Dest == zoneGateway {
				in = append(in, mk(inSet, nil))
			}
			if r.Dest != zoneGateway {
				fwd = append(fwd, mk(inSet, outSet))
			}
		}
	}

	// Port forward accepts: the filter sees the DNAT-translated destination.
	for i := range f.PortForwards {
		pf := f.PortForwards[i]
		if !pf.Enabled {
			continue
		}
		dp := pf.DestPort
		if dp == "" {
			dp = pf.SrcDPort
		}
		ports, _ := parsePorts(dp)
		dst := netip.PrefixFrom(netip.MustParseAddr(pf.DestIP), 32)
		for _, proto := range pfProtos(pf.Proto) {
			num, _ := protoNumber(proto)
			mk := func() stack.Rule {
				return b.mkRule(proto, nil, &dst, []stack.Matcher{&nicMatcher{in: b.nics(pf.SrcZone)}, &portMatcher{proto: num, dst: ports}},
					&stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber})
			}
			in, fwd = append(in, mk()), append(fwd, mk())
		}
	}

	// Forwardings, then zone policies (by ingress zone), then the default policy as underflow.
	for _, fw := range f.Forwardings {
		fwd = append(fwd, stack.Rule{Filter: stack.EmptyFilter4(),
			Matchers: []stack.Matcher{&nicMatcher{in: b.nics(fw.Src), out: b.nics(fw.Dest)}},
			Target:   &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}})
	}
	for _, z := range f.Zones {
		if len(z.NICs) == 0 {
			continue
		}
		if z.Input != "" {
			in = append(in, stack.Rule{Filter: stack.EmptyFilter4(), Matchers: []stack.Matcher{&nicMatcher{in: z.NICs}}, Target: b.policy(z.Input, "")})
		}
		if z.Forward != "" {
			fwd = append(fwd, stack.Rule{Filter: stack.EmptyFilter4(), Matchers: []stack.Matcher{&nicMatcher{in: z.NICs}}, Target: b.policy(z.Forward, "")})
		}
	}
	under := func(p string) stack.Rule {
		return stack.Rule{Filter: stack.EmptyFilter4(), Target: b.policy(p, "")}
	}
	filter = assemble([]stack.Hook{stack.Input, stack.Forward, stack.Output},
		map[stack.Hook][]stack.Rule{stack.Input: in, stack.Forward: fwd, stack.Output: {}},
		map[stack.Hook]stack.Rule{stack.Input: under(f.Defaults.Input), stack.Forward: under(f.Defaults.Forward), stack.Output: under(f.Defaults.Output)}, errRule)

	// NAT: DNAT in PREROUTING, masquerade/SNAT in POSTROUTING (one rule per transport the stack parses).
	pre, post := []stack.Rule{}, []stack.Rule{}
	for i := range f.PortForwards {
		pf := f.PortForwards[i]
		hit := b.counter(prefixPF+pf.ID, pf)
		if !pf.Enabled {
			continue
		}
		srcPorts, _ := parsePorts(pf.SrcDPort)
		tgt := &stack.DNATTarget{Addr: tcpip.AddrFrom4(netip.MustParseAddr(pf.DestIP).As4()), NetworkProtocol: ipv4.ProtocolNumber, ChangeAddress: true}
		if pf.DestPort != "" && strings.TrimSpace(pf.DestPort) != strings.TrimSpace(pf.SrcDPort) {
			dp, _ := parsePorts(pf.DestPort)
			tgt.Port, tgt.ChangePort = dp[0].lo, true
		} else if p, ok := isSinglePort(srcPorts); ok {
			tgt.Port = p
		}
		for _, proto := range pfProtos(pf.Proto) {
			num, _ := protoNumber(proto)
			pre = append(pre, b.mkRule(proto, nil, nil, []stack.Matcher{&nicMatcher{in: b.nics(pf.SrcZone)}, &portMatcher{proto: num, dst: srcPorts}},
				&countTarget{inner: tgt, hit: hit}))
		}
	}
	if b.cone != nil { // after the explicit port forwards, which take precedence
		pre = append(pre, b.mkRule("udp", nil, nil, nil, &coneDNAT{cone: b.cone, s: b.s}))
	}
	allProtos := []string{"tcp", "udp", "icmp"}
	for i := range f.NAT {
		n := f.NAT[i]
		hit := b.counter(prefixNAT+n.ID, n)
		if !n.Enabled {
			continue
		}
		var ms []stack.Matcher
		if n.DestZone != "" {
			ms = append(ms, &nicMatcher{out: b.nics(n.DestZone)})
		}
		if n.SrcZone != "" {
			ms = append(ms, &srcZoneMatcher{s: b.s, names: b.nics(n.SrcZone)})
		}
		for _, proto := range allProtos {
			var t stack.Target = &stack.MasqueradeTarget{NetworkProtocol: ipv4.ProtocolNumber}
			if n.Type == "snat" {
				t = &stack.SNATTarget{Addr: tcpip.AddrFrom4(netip.MustParseAddr(n.SNATIP).As4()), NetworkProtocol: ipv4.ProtocolNumber, ChangeAddress: true, ChangePort: true}
			}
			if b.cone != nil && proto == "udp" {
				t = &coneLearn{inner: t, cone: b.cone}
			}
			t = &natGuard{inner: t, s: b.s}
			post = append(post, b.mkRule(proto, prefixPtr(n.SrcIP), nil, append([]stack.Matcher(nil), ms...), &countTarget{inner: t, hit: hit}))
		}
	}
	for _, z := range f.Zones {
		if !z.Masq || len(z.NICs) == 0 {
			continue
		}
		for _, proto := range allProtos {
			var t stack.Target = &stack.MasqueradeTarget{NetworkProtocol: ipv4.ProtocolNumber}
			if b.cone != nil && proto == "udp" {
				t = &coneLearn{inner: t, cone: b.cone}
			}
			post = append(post, b.mkRule(proto, nil, nil, []stack.Matcher{&nicMatcher{out: z.NICs}}, &natGuard{inner: t, s: b.s}))
		}
	}
	nat = assemble([]stack.Hook{stack.Prerouting, stack.Input, stack.Output, stack.Postrouting},
		map[stack.Hook][]stack.Rule{stack.Prerouting: pre, stack.Input: {}, stack.Output: {}, stack.Postrouting: post},
		map[stack.Hook]stack.Rule{stack.Prerouting: acceptRule(), stack.Input: acceptRule(), stack.Output: acceptRule(), stack.Postrouting: acceptRule()}, errRule)
	return filter, nat, nil
}

func parsePortsOrNil(s string) ([]portRange, error) {
	if s == "" {
		return nil, nil
	}
	return parsePorts(s)
}

func pfProtos(p string) []string {
	if p == "tcpudp" {
		return []string{"tcp", "udp"}
	}
	return []string{p}
}

// ---- the applier ------------------------------------------------------------------------------

type fwSnapshot struct {
	filter, nat stack.Table
	counters    map[string]*hitCounter
	sig         string
	applied     bool
}

type firewallApplier struct {
	l  *Link
	mu sync.Mutex

	cur      fwSnapshot
	prev     *fwSnapshot
	rules    int
	enabled  int
	pfs, nat int
	lastAt   time.Time
	lastErr  string
	counters atomic.Pointer[map[string]*hitCounter]
}

// NewFirewallApplier returns the gateway-config firewall applier for the link's stack. It also
// implements gatewaycfg.CounterSource.
func NewFirewallApplier(l *Link) gatewaycfg.Applier {
	a := &firewallApplier{l: l}
	empty := map[string]*hitCounter{}
	a.counters.Store(&empty)
	return a
}

var (
	_ gatewaycfg.Applier       = (*firewallApplier)(nil)
	_ gatewaycfg.CounterSource = (*firewallApplier)(nil)
)

func (a *firewallApplier) Name() string { return "firewall" }

func (a *firewallApplier) Validate(c *gatewaycfg.Config) []gatewaycfg.ValidationError {
	if c == nil || c.Firewall == nil {
		return nil
	}
	return validateFirewall(c.Firewall)
}

// ensureNICNames gives the stack NICs the names the document uses; gVisor leaves them empty and
// the iptables interface match works on names.
func (a *firewallApplier) ensureNICNames() {
	for name, id := range stackNICNames {
		if a.l.stack.FindNICNameFromID(id) != name {
			_ = a.l.stack.SetNICName(id, name) // a NIC that does not exist (lan without DHCP) is fine
		}
	}
}

func (a *firewallApplier) fail(err error) error {
	a.lastErr = err.Error()
	return err
}

// Apply builds both tables off to the side and swaps them in: filter first (it carries the drops),
// then nat. Every table is replaced under gVisor's table lock in one call, so a packet sees either the
// old or the new table, never a partial one. A nil config or one without a firewall section restores
// today's behaviour exactly.
func (a *firewallApplier) Apply(ctx context.Context, c *gatewaycfg.Config) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return a.fail(err)
	}
	if c == nil || c.Firewall == nil {
		return a.restoreLocked()
	}
	if errs := validateFirewall(c.Firewall); len(errs) > 0 {
		return a.fail(fmt.Errorf("firewall: %s: %s", errs[0].Path, errs[0].Message))
	}
	js, _ := json.Marshal(c.Firewall)
	sig := string(js)
	a.ensureNICNames()
	if a.cur.applied && a.cur.sig == sig {
		a.lastErr = ""
		return nil // idempotent: same document, tables and counters stay
	}
	h, ok := a.l.stack.NetworkProtocolInstance(ipv4.ProtocolNumber).(stack.RejectIPv4WithHandler)
	if !ok {
		return a.fail(fmt.Errorf("firewall: IPv4 protocol cannot send reject errors"))
	}
	zones := map[string][]string{}
	for _, z := range c.Firewall.Zones {
		zones[z.Name] = z.NICs
	}
	b := &fwBuilder{cone: a.l.cone, s: a.l.stack, reject: h, f: c.Firewall, zones: zones, old: a.cur.counters, cur: map[string]*hitCounter{}}
	filter, nat, err := b.build()
	if err != nil {
		return a.fail(err)
	}
	if err := ctx.Err(); err != nil {
		return a.fail(err)
	}
	prev := a.cur
	prev.filter, prev.nat = a.l.stack.IPTables().GetTable(stack.FilterID, false), a.l.stack.IPTables().GetTable(stack.NATID, false)
	a.prev = &prev
	a.l.stack.IPTables().ForceReplaceTable(stack.FilterID, filter, false)
	a.l.stack.IPTables().ForceReplaceTable(stack.NATID, nat, false)
	a.cur = fwSnapshot{filter: filter, nat: nat, counters: b.cur, sig: sig, applied: true}
	a.l.fwApplied.Store(true)
	a.counters.Store(&b.cur)
	a.rules, a.pfs, a.nat = len(c.Firewall.Rules), len(c.Firewall.PortForwards), len(c.Firewall.NAT)
	a.enabled = len(c.Firewall.Rules) - b.disabled
	a.lastAt, a.lastErr = time.Now(), ""
	return nil
}

// restoreLocked puts back the exact tables a link has without gateway-config (installMasquerade's
// NAT table and gVisor's default accept-all filter table). It is a no-op if nothing was applied.
func (a *firewallApplier) restoreLocked() error {
	if !a.cur.applied {
		a.lastErr = ""
		return nil
	}
	prev := a.cur
	a.prev = &prev
	a.l.stack.IPTables().ForceReplaceTable(stack.FilterID, defaultFilterTable(), false)
	a.l.fwApplied.Store(false)
	a.l.stack.IPTables().ForceReplaceTable(stack.NATID, defaultNATTable(a.l.clientIP, a.l.cone, a.l.stack, a.l.routedLANNAT()), false)
	empty := map[string]*hitCounter{}
	a.cur = fwSnapshot{counters: empty}
	a.counters.Store(&empty)
	a.rules, a.pfs, a.nat, a.enabled = 0, 0, 0, 0
	a.lastAt, a.lastErr = time.Now(), ""
	return nil
}

// Rollback swaps the previously installed tables back in (what Apply replaced last).
func (a *firewallApplier) Rollback() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.prev == nil {
		return fmt.Errorf("firewall: no previous tables")
	}
	p := *a.prev
	a.prev = &fwSnapshot{filter: a.cur.filter, nat: a.cur.nat, counters: a.cur.counters, sig: a.cur.sig, applied: a.cur.applied}
	a.l.stack.IPTables().ForceReplaceTable(stack.FilterID, p.filter, false)
	a.l.stack.IPTables().ForceReplaceTable(stack.NATID, p.nat, false)
	a.l.fwApplied.Store(p.applied)
	a.cur = p
	if p.counters == nil {
		p.counters = map[string]*hitCounter{}
	}
	a.counters.Store(&p.counters)
	a.lastAt = time.Now()
	return nil
}

// defaultFilterTable is gVisor's own default (accept everything), what a link has before any config.
func defaultFilterTable() stack.Table {
	return stack.DefaultTables(nil, rand.New(rand.NewSource(1))).GetTable(stack.FilterID, false)
}

// Counters implements gatewaycfg.CounterSource; keys are "rules:<id>", "port_forwards:<id>" and "nat:<id>".
func (a *firewallApplier) Counters() map[string]gatewaycfg.Counter {
	m := *a.counters.Load()
	out := make(map[string]gatewaycfg.Counter, len(m))
	for k, h := range m {
		out[k] = gatewaycfg.Counter{Packets: h.packets.Load(), Bytes: h.bytes.Load()}
	}
	return out
}

func (a *firewallApplier) Status() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := map[string]any{
		"ok":                a.lastErr == "",
		"error":             a.lastErr,
		"applied":           a.cur.applied,
		"rules":             a.rules,
		"rules_enabled":     a.enabled,
		"port_forwards":     a.pfs,
		"nat":               a.nat,
		"counters":          true,
		"gvisor_filter":     len(a.cur.filter.Rules),
		"gvisor_nat":        len(a.cur.nat.Rules),
		"conntrack_replies": replyDetect,
	}
	if !a.lastAt.IsZero() {
		st["last_apply"] = a.lastAt.UTC().Format(time.RFC3339)
	}
	return st
}
