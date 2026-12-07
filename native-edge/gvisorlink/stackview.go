package gvisorlink

import (
	"net/netip"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/segstate"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// DefaultViewLimit is the most rows any table in a StackView snapshot carries.
const DefaultViewLimit = 1000

// StackView assembles bounded, copied snapshots of the client's netstack for the admin UI. Nothing
// returned references a gVisor type or shares memory with live state: every method copies under the
// owning component's own lock, releases it, and only then shapes the result. Every table is capped
// at the view limit and says so with a truncated flag. What gVisor cannot tell us is returned empty
// or zero together with an explicit note in an "unavailable" field; nothing is estimated.
type StackView struct {
	l      *Link
	limit  atomic.Int64
	nowFn  atomic.Pointer[func() time.Time]
	bridge atomic.Pointer[func() *lan.L2Bridge]
	push   atomic.Pointer[func() map[string]any]
	seg    atomic.Pointer[func() *segstate.Store]
	// events remembers what changed on each device between model builds.
	events deviceEvents
}

// View returns the link's snapshot API. It is created once and shared.
func (l *Link) View() *StackView {
	l.viewOnce.Do(func() {
		l.view = &StackView{l: l}
		l.view.limit.Store(DefaultViewLimit)
	})
	return l.view
}

// SetLimit changes the per-table row cap (values below 1 restore the default).
func (v *StackView) SetLimit(n int) {
	if n < 1 {
		n = DefaultViewLimit
	}
	v.limit.Store(int64(n))
}

// SetBridge supplies the running L2 bridge. The bridge is created after the link and replaced when
// the adapter reopens, so this is a getter. Without it the MAC table and bridge counters are empty.
func (v *StackView) SetBridge(f func() *lan.L2Bridge) { v.bridge.Store(&f) }

// SetPushStats supplies the segment-state pusher's counters (segstate.Pusher.Stats).
func (v *StackView) SetPushStats(f func() map[string]any) { v.push.Store(&f) }

// SetSegmentStore supplies the segment-state store when it is not already in the DHCP config.
func (v *StackView) SetSegmentStore(f func() *segstate.Store) { v.seg.Store(&f) }

// SetClock replaces the wall clock (tests).
func (v *StackView) SetClock(f func() time.Time) { v.nowFn.Store(&f) }

func (v *StackView) now() time.Time {
	if f := v.nowFn.Load(); f != nil {
		return (*f)()
	}
	return time.Now()
}

func (v *StackView) cap() int { return int(v.limit.Load()) }

func (v *StackView) bridgeNow() *lan.L2Bridge {
	if f := v.bridge.Load(); f != nil {
		return (*f)()
	}
	return nil
}

func (v *StackView) store() *segstate.Store {
	if f := v.seg.Load(); f != nil {
		if s := (*f)(); s != nil {
			return s
		}
	}
	if v.l.dhcpCfg != nil {
		return v.l.dhcpCfg.State
	}
	return nil
}

func itoa(n int) string { return strconv.Itoa(n) }

// ---- NICs -------------------------------------------------------------------------------------

// NICView is one network interface of the stack.
type NICView struct {
	ID          int               `json:"id"`
	Name        string            `json:"name"`
	MAC         string            `json:"mac"`
	MTU         int               `json:"mtu"`
	Up          bool              `json:"up"`
	Promiscuous bool              `json:"promiscuous"`
	Spoofing    bool              `json:"spoofing"`
	Addresses   []string          `json:"addresses"`
	RxPackets   uint64            `json:"rx_packets"`
	RxBytes     uint64            `json:"rx_bytes"`
	TxPackets   uint64            `json:"tx_packets"`
	TxBytes     uint64            `json:"tx_bytes"`
	Drops       map[string]uint64 `json:"drops"`
}

// NICsView is the /api/stack/nics document.
type NICsView struct {
	NICs        []NICView `json:"nics"`
	Unavailable []string  `json:"unavailable"`
}

func nicName(id tcpip.NICID) string {
	switch id {
	case appNIC:
		return "app"
	case bondNIC:
		return "bond"
	case lanNIC:
		return "lan"
	}
	return "nic" + itoa(int(id))
}

func (v *StackView) sortedNICIDs(info map[tcpip.NICID]stack.NICInfo) []int {
	ids := make([]int, 0, len(info))
	for id := range info {
		ids = append(ids, int(id))
	}
	sort.Ints(ids)
	return ids
}

// NICs lists every NIC with its addresses, flags and counters.
func (v *StackView) NICs() NICsView {
	info := v.l.stack.NICInfo()
	out := NICsView{NICs: []NICView{}, Unavailable: []string{
		"spoofing: gVisor has no getter; reported true only for the app NIC, where New enables it",
		"drops: only the per-NIC drop counters gVisor keeps; drops inside IP and the transports are under /api/stack/stats",
	}}
	for _, id := range v.sortedNICIDs(info) {
		ni := info[tcpip.NICID(id)]
		n := NICView{ID: id, Name: nicName(tcpip.NICID(id)), MAC: ni.LinkAddress.String(), MTU: int(ni.MTU), Up: ni.Flags.Up && ni.Flags.Running,
			Promiscuous: ni.Flags.Promiscuous, Spoofing: tcpip.NICID(id) == appNIC, Addresses: []string{}, Drops: map[string]uint64{}}
		for _, pa := range ni.ProtocolAddresses {
			if pa.Protocol == ipv4.ProtocolNumber {
				n.Addresses = append(n.Addresses, pa.AddressWithPrefix.String())
			}
		}
		st := ni.Stats
		n.RxPackets, n.RxBytes = counter(st.Rx.Packets), counter(st.Rx.Bytes)
		n.TxPackets, n.TxBytes = counter(st.Tx.Packets), counter(st.Tx.Bytes)
		addDrop(n.Drops, "tx_no_buffer_space", counter(st.TxPacketsDroppedNoBufferSpace))
		addDrop(n.Drops, "malformed_l4", counter(st.MalformedL4RcvdPackets))
		addDrop(n.Drops, "rx_disabled_nic", counter(st.DisabledRx.Packets))
		addDrop(n.Drops, "unknown_l3_protocol", mapSum(st.UnknownL3ProtocolRcvdPacketCounts))
		addDrop(n.Drops, "unknown_l4_protocol", mapSum(st.UnknownL4ProtocolRcvdPacketCounts))
		out.NICs = append(out.NICs, n)
	}
	return out
}

func addDrop(m map[string]uint64, k string, n uint64) {
	if n != 0 {
		m[k] = n
	}
}

func counter(c *tcpip.StatCounter) uint64 {
	if c == nil {
		return 0
	}
	return c.Value()
}

func mapSum(m *tcpip.IntegralStatCounterMap) uint64 {
	if m == nil {
		return 0
	}
	var n uint64
	for _, k := range m.Keys() {
		if c, ok := m.Get(k); ok {
			n += c.Value()
		}
	}
	return n
}

// ---- protocol counters ------------------------------------------------------------------------

// BridgeCountersView are the L2 bridge's frame counters.
type BridgeCountersView struct {
	Up           uint64 `json:"up"`
	Down         uint64 `json:"down"`
	Local        uint64 `json:"local"`
	LocalReply   uint64 `json:"local_reply"`
	DownDropEcho uint64 `json:"down_drop_echo"`
}

// StatsView is the /api/stack/stats document.
type StatsView struct {
	IP           map[string]uint64  `json:"ip"`
	ICMP         map[string]uint64  `json:"icmp"`
	UDP          map[string]uint64  `json:"udp"`
	TCP          map[string]uint64  `json:"tcp"`
	ARP          map[string]uint64  `json:"arp"`
	Bridge       BridgeCountersView `json:"bridge"`
	DroppedTotal uint64             `json:"dropped_packets"`
	BridgeUp     bool               `json:"bridge_available"`
	// EtherTypes is, per NIC name, the frames the stack cannot handle (anything but IPv4 and ARP) by EtherType;
	// it explains the NIC drop reason unknown_l3_protocol. IPv6ICMP counts ICMPv6 types among them.
	EtherTypes  map[string][]EtherTypeRow    `json:"ethertypes"`
	IPv6ICMP    map[string]map[string]uint64 `json:"ipv6_icmp"`
	Unavailable []string                     `json:"unavailable"`
}

// Stats flattens gVisor's protocol counters (every counter, zero or not) into name to value maps.
func (v *StackView) Stats() StatsView {
	st := v.l.stack.Stats()
	out := StatsView{
		IP: flattenCounters(reflect.ValueOf(&st.IP).Elem()), ICMP: flattenCounters(reflect.ValueOf(&st.ICMP).Elem()),
		UDP: flattenCounters(reflect.ValueOf(&st.UDP).Elem()), TCP: flattenCounters(reflect.ValueOf(&st.TCP).Elem()),
		ARP: flattenCounters(reflect.ValueOf(&st.ARP).Elem()), DroppedTotal: counter(st.DroppedPackets),
		Unavailable: []string{"per-NIC drop reasons are in /api/stack/nics; ICMPv6, IGMP and NDP counters are not reported because this stack does not run IPv6"},
	}
	out.EtherTypes, out.IPv6ICMP = v.l.eth.snapshot()
	if b := v.bridgeNow(); b != nil {
		c := b.Counters()
		out.Bridge = BridgeCountersView{Up: c.Up, Down: c.Down, Local: c.Local, LocalReply: c.LocalReplies, DownDropEcho: c.EchoDrops}
		out.BridgeUp = true
	}
	return out
}

var (
	statCounterType = reflect.TypeOf(tcpip.StatCounter{})
	counterPtrType  = reflect.TypeOf((*tcpip.StatCounter)(nil))
	counterMapType  = reflect.TypeOf((*tcpip.IntegralStatCounterMap)(nil))
)

// flattenCounters walks a gVisor stats struct and returns every counter by snake_case path.
func flattenCounters(rv reflect.Value) map[string]uint64 {
	out := map[string]uint64{}
	walkCounters(rv, "", out)
	return out
}

func walkCounters(rv reflect.Value, prefix string, out map[string]uint64) {
	rt := rv.Type()
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if f.PkgPath != "" { // unexported
			continue
		}
		name := prefix + snake(f.Name)
		fv := rv.Field(i)
		switch {
		case f.Type == counterPtrType:
			if !fv.IsNil() {
				out[name] = fv.Interface().(*tcpip.StatCounter).Value()
			}
		case f.Type == statCounterType:
			if fv.CanAddr() {
				out[name] = fv.Addr().Interface().(*tcpip.StatCounter).Value()
			}
		case f.Type == counterMapType:
			if !fv.IsNil() {
				out[name] = mapSum(fv.Interface().(*tcpip.IntegralStatCounterMap))
			}
		case f.Type.Kind() == reflect.Struct:
			walkCounters(fv, name+"_", out)
		case f.Type.Kind() == reflect.Ptr && f.Type.Elem().Kind() == reflect.Struct && !fv.IsNil():
			walkCounters(fv.Elem(), name+"_", out)
		}
	}
}

func snake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 && !(s[i-1] >= 'A' && s[i-1] <= 'Z') {
				b.WriteByte('_')
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// ---- routes -----------------------------------------------------------------------------------

// RouteView is one routing table row.
type RouteView struct {
	Destination string `json:"destination"`
	Gateway     string `json:"gateway"`
	NIC         string `json:"nic"`
	Metric      int    `json:"metric"`
}

// AddressView is one address bound to a NIC.
type AddressView struct {
	NIC     string `json:"nic"`
	Address string `json:"address"`
}

// RoutesView is the /api/stack/routes document.
type RoutesView struct {
	Forwarding  bool          `json:"forwarding"`
	Routes      []RouteView   `json:"routes"`
	Addresses   []AddressView `json:"addresses"`
	Truncated   bool          `json:"truncated"`
	Unavailable []string      `json:"unavailable"`
}

// Routes reports the route table in lookup order, the NIC addresses and IPv4 forwarding.
func (v *StackView) Routes() RoutesView {
	out := RoutesView{Routes: []RouteView{}, Addresses: []AddressView{}, Unavailable: []string{
		"metric: gVisor routes carry no metric; the value is the row's position in the first-match lookup order",
	}}
	info := v.l.stack.NICInfo()
	out.Forwarding = len(info) > 0
	for _, ni := range info {
		if !ni.Forwarding[ipv4.ProtocolNumber] {
			out.Forwarding = false
		}
	}
	for i, r := range v.l.stack.GetRouteTable() {
		if len(out.Routes) >= v.cap() {
			out.Truncated = true
			break
		}
		gw := ""
		if r.Gateway.Len() != 0 && !r.Gateway.Unspecified() {
			gw = r.Gateway.String()
		}
		out.Routes = append(out.Routes, RouteView{Destination: r.Destination.String(), Gateway: gw, NIC: nicName(r.NIC), Metric: i})
	}
	all := v.l.stack.AllAddresses()
	ids := make([]int, 0, len(all))
	for id := range all {
		ids = append(ids, int(id))
	}
	sort.Ints(ids)
	for _, id := range ids {
		for _, pa := range all[tcpip.NICID(id)] {
			if pa.Protocol != ipv4.ProtocolNumber {
				continue
			}
			if len(out.Addresses) >= v.cap() {
				out.Truncated = true
				break
			}
			out.Addresses = append(out.Addresses, AddressView{NIC: nicName(tcpip.NICID(id)), Address: pa.AddressWithPrefix.String()})
		}
	}
	return out
}

// ---- NAT --------------------------------------------------------------------------------------

// NATRuleView is one rule of the stack's NAT table.
type NATRuleView struct {
	Table  string `json:"table"`
	Chain  string `json:"chain"`
	Target string `json:"target"`
	Match  string `json:"match"`
	Hits   uint64 `json:"hits"`
}

// NATView is the /api/stack/nat document.
type NATView struct {
	Rules              []NATRuleView `json:"rules"`
	Flows              []FlowRow     `json:"flows"`
	ConntrackAvailable bool          `json:"conntrack_available"`
	Truncated          bool          `json:"truncated"`
	Unavailable        []string      `json:"unavailable"`
}

var hookNames = map[stack.Hook]string{stack.Prerouting: "PREROUTING", stack.Input: "INPUT", stack.Forward: "FORWARD", stack.Output: "OUTPUT", stack.Postrouting: "POSTROUTING"}

// NAT lists the rules of the NAT table (installed by installMasquerade). gVisor keeps no per-rule hit
// counters and does not export its connection-tracking table, so hits are 0 and translated flows are
// not listed; the application flows and the address they are masqueraded to are in Flows().
func (v *StackView) NAT() NATView {
	out := NATView{Rules: []NATRuleView{}, Flows: []FlowRow{}, Unavailable: []string{
		"hits: gVisor keeps no per-rule packet counters; always 0",
		"conntrack: gVisor does not export its connection-tracking table, so translated flows and NAT source ports are unavailable; /api/stack/flows lists the application flows with the source address they are masqueraded to",
	}}
	table := v.l.stack.IPTables().GetTable(stack.NATID, false)
	type start struct {
		hook stack.Hook
		idx  int
	}
	var starts []start
	for h := stack.Hook(0); h < stack.NumHooks; h++ {
		if idx := table.BuiltinChains[h]; idx != stack.HookUnset {
			starts = append(starts, start{h, idx})
		}
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i].idx < starts[j].idx })
	chainOf := func(rule int) string {
		name := ""
		for _, s := range starts {
			if s.idx <= rule {
				name = hookNames[s.hook]
			}
		}
		return name
	}
	for i, r := range table.Rules {
		if len(out.Rules) >= v.cap() {
			out.Truncated = true
			break
		}
		out.Rules = append(out.Rules, NATRuleView{Table: "nat", Chain: chainOf(i), Target: targetName(r.Target), Match: matchString(r.Filter, len(r.Matchers))})
	}
	return out
}

func targetName(t stack.Target) string {
	switch t := t.(type) {
	case *stack.AcceptTarget:
		return "ACCEPT"
	case *stack.DropTarget:
		return "DROP"
	case *stack.MasqueradeTarget:
		return "MASQUERADE"
	case *coneLearn:
		return targetName(t.inner)
	case *coneDNAT:
		return "DNAT (full-cone)"
	case *stack.ErrorTarget:
		return "ERROR"
	case *stack.ReturnTarget:
		return "RETURN"
	case *stack.SNATTarget:
		return "SNAT"
	case *stack.DNATTarget:
		return "DNAT"
	case *stack.RedirectTarget:
		return "REDIRECT"
	case nil:
		return ""
	}
	return strings.TrimPrefix(strings.TrimSuffix(reflect.TypeOf(t).String(), "Target"), "*stack.")
}

func matchString(f stack.IPHeaderFilter, matchers int) string {
	var parts []string
	if f.CheckProtocol {
		switch f.Protocol {
		case 6:
			parts = append(parts, "proto=tcp")
		case 17:
			parts = append(parts, "proto=udp")
		case 1:
			parts = append(parts, "proto=icmp")
		default:
			parts = append(parts, "proto="+itoa(int(f.Protocol)))
		}
	}
	if s := addrMatch(f.Src, f.SrcMask, f.SrcInvert); s != "" {
		parts = append(parts, "src="+s)
	}
	if s := addrMatch(f.Dst, f.DstMask, f.DstInvert); s != "" {
		parts = append(parts, "dst="+s)
	}
	if f.InputInterface != "" {
		parts = append(parts, "in="+f.InputInterface)
	}
	if f.OutputInterface != "" {
		parts = append(parts, "out="+f.OutputInterface)
	}
	if matchers > 0 {
		parts = append(parts, "matchers="+itoa(matchers))
	}
	if len(parts) == 0 {
		return "any"
	}
	return strings.Join(parts, " ")
}

func addrMatch(a, mask tcpip.Address, invert bool) string {
	if a.Len() != 4 || mask.Len() != 4 {
		return ""
	}
	bits := 0
	for _, b := range mask.AsSlice() {
		for ; b != 0; b <<= 1 {
			if b&0x80 != 0 {
				bits++
			}
		}
	}
	if bits == 0 {
		return ""
	}
	s := netip.PrefixFrom(netip.AddrFrom4(a.As4()), bits).String()
	if invert {
		s = "!" + s
	}
	return s
}

// ---- neighbors --------------------------------------------------------------------------------

type neighborRow struct {
	nic   string
	ip    netip.Addr
	mac   string
	state string
	age   int64
}

func nudName(s stack.NeighborState) string {
	switch s {
	case stack.Incomplete:
		return "incomplete"
	case stack.Reachable:
		return "reachable"
	case stack.Stale:
		return "stale"
	case stack.Delay:
		return "delay"
	case stack.Probe:
		return "probe"
	case stack.Static:
		return "static"
	case stack.Unreachable:
		return "unreachable"
	}
	return "unknown"
}

// neighbors copies the IPv4 neighbor cache of every NIC (at most the view limit overall).
func (v *StackView) neighbors() (rows []neighborRow, truncated bool) {
	info := v.l.stack.NICInfo()
	nowMono := v.l.stack.Clock().NowMonotonic()
	for _, id := range v.sortedNICIDs(info) {
		entries, err := v.l.stack.Neighbors(tcpip.NICID(id), ipv4.ProtocolNumber)
		if err != nil {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Addr.String() < entries[j].Addr.String() })
		for _, e := range entries {
			if len(rows) >= v.cap() {
				return rows, true
			}
			ip, ok := netip.AddrFromSlice(e.Addr.AsSlice())
			if !ok {
				continue
			}
			age := int64(nowMono.Sub(e.UpdatedAt).Seconds())
			rows = append(rows, neighborRow{nic: nicName(tcpip.NICID(id)), ip: ip, mac: strings.ToLower(e.LinkAddr.String()), state: nudName(e.State), age: max(age, 0)})
		}
	}
	return rows, false
}
