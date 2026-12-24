// Package gvisorlink joins the client's IP packet stream and Ethernet bridge
// to the exit's gVisor gateway over the bonded Layer 2 transport.
package gvisorlink

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/lan"
	"github.com/Dankular/GameBond.Core/bond"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
)

const (
	appNIC             tcpip.NICID = 1
	bondNIC            tcpip.NICID = 2
	lanNIC             tcpip.NICID = 3 // virtual NIC for the bridged LAN's DHCP; never answers ARP
	ethernetHeaderSize             = 14
	maxFlowMetadata                = 8192
)

var (
	errInvalidConfig = errors.New("gvisorlink: invalid link configuration")
	appMACBytes      = []byte{0x02, 0x47, 0x42, 0, 0, 2}
	bondMACBytes     = []byte{0x02, 0x47, 0x42, 0, 0, 4}
	appMAC           = tcpip.LinkAddress(string(appMACBytes))
	bondMAC          = tcpip.LinkAddress(string(bondMACBytes))
	peerMAC          = []byte{0x02, 0x47, 0x42, 0, 0, 3}
	lanMACBytes      = []byte{0x02, 0x47, 0x42, 0, 0, 5}
	lanMAC           = tcpip.LinkAddress(string(lanMACBytes))
)

// Link carries packets between the native client netstack and the exit's
// gVisor gateway. Ethernet bridge frames share the same bonded transport.
type Link struct {
	mu          sync.Mutex
	stack       *stack.Stack
	app         *channel.Endpoint
	bond        *channel.Endpoint
	cancel      context.CancelFunc
	done        sync.WaitGroup
	send        func(bond.QueuedPacket) bool
	deliverIP   func([]byte)
	clientIP    netip.Addr
	cone        *coneTable
	active      bool
	clientAddr  netip.Prefix
	exitAddr    netip.Addr
	mtu         uint16
	routes      []string
	flows       map[string]flowMetadata
	dhcpCfg     *DHCPConfig
	dhcp        *lan.DHCPServer
	lan         *channel.Endpoint
	dhcpEP      tcpip.Endpoint
	dnsEP       tcpip.Endpoint
	dnsUpstream []netip.Addr // provisioned or configured upstreams (gateway-config may override, see dnsapplier.go)
	delegation  string       // the provisioned client hosts and DNS the current DHCP server was built from
	prov        *bond.GatewayProvisioning
	fixedRoutes []tcpip.Route  // app and provisioned routes; the LAN host routes and the default route are added around them
	hostRoutes  []netip.Prefix // reserved devices and the dynamic range, routed out of the virtual LAN NIC
	gwDHCP      *dhcpOverride  // gateway-config DHCP settings (highest precedence), nil when none
	gwDNS       *dnsOverride   // gateway-config DNS settings, nil when none
	dns         dnsState       // atomically swapped local DNS table and DHCP-derived names
	lanWrite    func([]byte)
	lanAddr     tcpip.Address
	counters    *lan.LocalCounters
	tracker     flowTracker // observable per-flow table behind the admin StackView (own lock)
	viewOnce    sync.Once
	view        *StackView
	eth         ethStats // EtherTypes the stack cannot handle, per NIC (own locks)

	routeLAN      bool                                                        // Options.RouteLAN: the client is the bridged devices' router
	classifyFrame func(frame []byte, now time.Time) (bond.QueuedPacket, bool) // policy for a routed device frame
	routeNeigh    map[[4]byte][6]byte                                         // routed device IP to MAC already pinned in the stack
	routed        routedStats
	fwApplied     atomic.Bool // a gateway-config NAT table is installed (it owns the masquerade rules)
}

type flowMetadata struct {
	packet  bond.QueuedPacket
	expires time.Time
}

// Options provide the client host address and the bonded packet callbacks.
type Options struct {
	ClientIP  netip.Addr
	Send      func(bond.QueuedPacket) bool
	DeliverIP func([]byte)
	// DHCP, when set, answers DHCP for the bridged LAN device from the provisioned subnet.
	DHCP *DHCPConfig
	// LANWrite sends a frame the virtual LAN NIC produced (a DHCP reply) to the bridged adapter.
	LANWrite func([]byte)
	// FullConeUDP makes the client's own NAT endpoint-independent for UDP, matching the exit: a peer
	// that learned the mapped port elsewhere can reach the application, not just the remote it contacted.
	FullConeUDP bool
	// RouteLAN makes the client the router for bridged devices (see routelan.go). Default off: devices
	// keep reaching the exit's gateway as raw Ethernet. Needs DHCP/LANWrite (the virtual LAN NIC).
	RouteLAN bool
	// ClassifyFrame gives a routed device frame its priority, replication and queue policy (the same
	// classifier the bridge uses). Without it routed packets leave as unclassified control traffic.
	ClassifyFrame func(frame []byte, now time.Time) (bond.QueuedPacket, bool)
}

// New creates a client-side gVisor router. It remains inactive until an
// authenticated GatewayProvisioning arrives from the active exit.
func New(options Options) (*Link, error) {
	if !options.ClientIP.Is4() || options.Send == nil || options.DeliverIP == nil {
		return nil, errInvalidConfig
	}
	app := channel.New(1024, 9000, appMAC)
	bondEP := channel.New(4096, 9000, bondMAC)
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{udp.NewProtocol, tcp.NewProtocol, icmp.NewProtocol4},
	})
	if err := s.CreateNIC(appNIC, ethernet.New(app)); err != nil {
		s.Close()
		return nil, fmt.Errorf("gvisorlink: create app NIC: %s", err)
	}
	if err := s.CreateNIC(bondNIC, ethernet.New(bondEP)); err != nil {
		s.Close()
		return nil, fmt.Errorf("gvisorlink: create bond NIC: %s", err)
	}
	var cone *coneTable
	if options.FullConeUDP {
		cone = newConeTable()
	}
	if err := installMasquerade(s, options.ClientIP, cone); err != nil {
		s.Close()
		return nil, err
	}
	if err := s.SetSpoofing(appNIC, true); err != nil {
		s.Close()
		return nil, fmt.Errorf("gvisorlink: enable app NIC spoofing: %s", err)
	}
	if err := s.SetForwardingDefaultAndAllNICs(ipv4.ProtocolNumber, true); err != nil {
		s.Close()
		return nil, fmt.Errorf("gvisorlink: enable IPv4 forwarding: %s", err)
	}
	if err := s.AddStaticNeighbor(appNIC, ipv4.ProtocolNumber, tcpip.AddrFrom4(options.ClientIP.As4()), appMAC); err != nil {
		s.Close()
		return nil, fmt.Errorf("gvisorlink: configure app neighbor: %s", err)
	}
	var counters *lan.LocalCounters
	if options.DHCP != nil {
		if err := options.DHCP.Validate(); err != nil {
			s.Close()
			return nil, err
		}
		if options.DHCP.Counters == nil {
			options.DHCP.Counters = lan.NewLocalCounters(options.DHCP.Logf)
		}
		counters = options.DHCP.Counters
		options.DHCP.leases = lan.OpenPoolLeaseTable(options.DHCP.LeaseFile)
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &Link{dhcpCfg: options.DHCP, stack: s, app: app, bond: bondEP, cancel: cancel, send: options.Send, deliverIP: options.DeliverIP,
		clientIP: options.ClientIP, cone: cone, flows: make(map[string]flowMetadata), counters: counters,
		routeLAN: options.RouteLAN && options.DHCP != nil, classifyFrame: options.ClassifyFrame}
	l.dns.table.Store(&dnsTable{})
	if options.DHCP != nil {
		options.DHCP.onLease, options.DHCP.onRelease = l.dns.noteLease, l.dns.dropLease
	}
	l.done.Add(2)
	go l.pumpBond(ctx)
	go l.pumpClient(ctx)
	if options.DHCP != nil {
		if err := l.startDHCP(ctx, options.LANWrite); err != nil {
			cancel()
			l.done.Wait()
			s.Close()
			return nil, err
		}
	}
	return l, nil
}

// installMasquerade makes the client stack the NAT for its own applications. Their packets carry the
// local tunnel address, which is not part of the provisioned segment, so on the way out of the stack
// the source becomes the client's bond address (the address of the NIC the packet leaves through).
// gVisor's connection tracking reverses the translation for the replies, so the exit only ever sees
// the segment address and needs no knowledge of the application side.
func defaultNATTable(client netip.Addr, cone *coneTable, s *stack.Stack, lanSources ...lanNAT) stack.Table {
	accept := func() stack.Rule {
		return stack.Rule{Filter: stack.EmptyFilter4(), Target: &stack.AcceptTarget{NetworkProtocol: ipv4.ProtocolNumber}}
	}
	// One rule per protocol the stack parses. The target reads the transport header, which gVisor only
	// fills in for registered protocols, so anything else must never reach it.
	var masquerade []stack.Rule
	masqueradeFor := func(src tcpip.Address, mask tcpip.Address) {
		for _, proto := range []tcpip.TransportProtocolNumber{header.TCPProtocolNumber, header.UDPProtocolNumber, header.ICMPv4ProtocolNumber} {
			var target stack.Target = &stack.MasqueradeTarget{NetworkProtocol: ipv4.ProtocolNumber}
			if cone != nil && proto == header.UDPProtocolNumber {
				target = &coneLearn{inner: target, cone: cone}
			}
			r := stack.Rule{Filter: stack.EmptyFilter4(), Target: target}
			r.Filter.Src, r.Filter.SrcMask = src, mask
			r.Filter.Protocol, r.Filter.CheckProtocol = proto, true
			masquerade = append(masquerade, r)
		}
	}
	masqueradeFor(tcpip.AddrFrom4(client.As4()), tcpip.AddrFrom4([4]byte{255, 255, 255, 255}))
	for _, lan := range lanSources {
		if !lan.prefix.IsValid() || !lan.prefix.Addr().Is4() {
			continue
		}
		// The client's own segment address is accepted before the range rules: its DHCP and DNS replies
		// leave through the LAN NIC and must keep their source.
		if lan.self.IsValid() {
			r := accept()
			r.Filter.Src, r.Filter.SrcMask = tcpip.AddrFrom4(lan.self.As4()), tcpip.AddrFrom4([4]byte{255, 255, 255, 255})
			masquerade = append(masquerade, r)
		}
		masqueradeFor(tcpip.AddrFrom4(lan.prefix.Masked().Addr().As4()), tcpip.AddrFrom4([4]byte(netipPrefixMask(lan.prefix))))
	}
	table := stack.EmptyNATTable()
	// PREROUTING: the full-cone redirect (UDP only) ahead of the chain's accept.
	var pre []stack.Rule
	if cone != nil {
		r := stack.Rule{Filter: stack.EmptyFilter4(), Target: &coneDNAT{cone: cone, s: s}}
		r.Filter.Protocol, r.Filter.CheckProtocol = header.UDPProtocolNumber, true
		pre = append(pre, r)
	}
	table.Rules = append(append([]stack.Rule(nil), pre...), accept(), accept(), accept())
	table.Rules = append(table.Rules, masquerade...)
	table.Rules = append(table.Rules, accept(), stack.Rule{Filter: stack.EmptyFilter4(), Target: &stack.ErrorTarget{NetworkProtocol: ipv4.ProtocolNumber}})
	o := len(pre) // the rules ahead of PREROUTING's accept shift every later chain
	table.BuiltinChains[stack.Prerouting], table.Underflows[stack.Prerouting] = 0, o
	table.BuiltinChains[stack.Input], table.Underflows[stack.Input] = o+1, o+1
	table.BuiltinChains[stack.Output], table.Underflows[stack.Output] = o+2, o+2
	table.BuiltinChains[stack.Postrouting], table.Underflows[stack.Postrouting] = o+3, o+3+len(masquerade)
	return table
}

// installMasquerade installs defaultNATTable, the behaviour of a link without gateway-config.
func installMasquerade(s *stack.Stack, client netip.Addr, cone *coneTable) error {
	s.IPTables().ForceReplaceTable(stack.NATID, defaultNATTable(client, cone, s), false)
	return nil
}

// Configure applies an authenticated topology assignment. A disabled exit
// closes the virtual route; primary and passthrough both use the assigned
// shared gateway address.
func (l *Link) Configure(p *bond.GatewayProvisioning) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.configureLocked(p, false, false)
}

// configureLocked is Configure with l.mu held. force rebuilds even when nothing in the provisioning
// changed (a gateway-config DHCP change that turns the local server on or off). strict makes a
// gateway-config DHCP override that cannot be honoured an error; otherwise it is logged and ignored,
// because a provisioning must never fail on account of an optional override.
func (l *Link) configureLocked(p *bond.GatewayProvisioning, force, strict bool) error {
	if p == nil || p.Mode == bond.GatewayDisabled {
		if l.active {
			if l.clientAddr.IsValid() {
				_ = l.stack.RemoveAddress(bondNIC, tcpip.AddrFrom4(l.clientAddr.Addr().As4()))
			}
			l.stack.SetRouteTable(nil)
		}
		l.removeLANAddress()
		l.active = false
		l.dhcp, l.prov = nil, nil
		l.clientAddr, l.exitAddr, l.mtu = netip.Prefix{}, netip.Addr{}, 0
		l.routes = nil
		l.bond.SetMTU(9000)
		l.rebuildDNSLocked()
		return nil
	}
	if err := p.Validate(); err != nil {
		return fmt.Errorf("gvisorlink: configure bond address: %s", err)
	}
	client, _ := netip.ParsePrefix(p.Link.ClientAddress)
	exit, _ := netip.ParseAddr(p.Link.ExitAddress)
	if client.Addr() == l.clientIP || l.clientIP == exit {
		return errInvalidConfig
	}
	delegation := fmt.Sprint(p.ClientHosts, p.ClientDNS)
	if !force && l.active && l.clientAddr == client && l.exitAddr == exit && l.mtu == p.Link.MTU && slices.Equal(l.routes, p.Routes) && l.delegation == delegation {
		return nil
	}
	dhcpServer, upstream, hosts, err := buildDHCP(l.dhcpCfg, p, client, exit, l.gwDHCP)
	if err != nil && l.gwDHCP != nil && !strict {
		if l.dhcpCfg != nil && l.dhcpCfg.Logf != nil {
			l.dhcpCfg.Logf("dhcp: gateway-config DHCP settings ignored, they do not fit the provisioned subnet: %v", err)
		}
		dhcpServer, upstream, hosts, err = buildDHCP(l.dhcpCfg, p, client, exit, nil)
	}
	if err != nil {
		return err
	}
	if l.active && l.clientAddr.IsValid() {
		_ = l.stack.RemoveAddress(bondNIC, tcpip.AddrFrom4(l.clientAddr.Addr().As4()))
	}
	l.removeLANAddress()
	protocolAddress := tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddressWithPrefix{
		Address: tcpip.AddrFrom4(client.Addr().As4()), PrefixLen: client.Bits(),
	}}
	if err := l.stack.AddProtocolAddress(bondNIC, protocolAddress, stack.AddressProperties{}); err != nil {
		return fmt.Errorf("gvisorlink: configure client address: %s", err)
	}
	appMask := tcpip.MaskFromBytes([]byte{255, 255, 255, 255})
	appSubnet, err := tcpip.NewSubnet(tcpip.AddrFrom4(l.clientIP.As4()), appMask)
	if err != nil {
		_ = l.stack.RemoveAddress(bondNIC, protocolAddress.AddressWithPrefix.Address)
		return fmt.Errorf("gvisorlink: configure app route: %s", err)
	}
	fixed := []tcpip.Route{
		{Destination: appSubnet, NIC: appNIC},
	}
	for _, route := range p.Routes {
		prefix, _ := netip.ParsePrefix(route) // Validate above guarantees a canonical IPv4 prefix.
		subnet, subnetErr := tcpip.NewSubnet(tcpip.AddrFrom4(prefix.Addr().As4()), tcpip.MaskFromBytes(netipPrefixMask(prefix)))
		if subnetErr != nil {
			_ = l.stack.RemoveAddress(bondNIC, protocolAddress.AddressWithPrefix.Address)
			return fmt.Errorf("gvisorlink: configure provisioned route %s: %s", route, subnetErr)
		}
		fixed = append(fixed, tcpip.Route{Destination: subnet, Gateway: tcpip.AddrFrom4(exit.As4()), NIC: bondNIC})
	}
	if dhcpServer != nil {
		if err := l.addLANAddress(protocolAddress); err != nil {
			_ = l.stack.RemoveAddress(bondNIC, protocolAddress.AddressWithPrefix.Address)
			return err
		}
	}
	l.fixedRoutes, l.hostRoutes = fixed, hosts
	routes := composeRoutes(fixed, hosts, exit)
	if l.routeLAN && dhcpServer != nil {
		routes = withRoutedLAN(routes, client.Masked(), exit)
		if !l.fwApplied.Load() { // a gateway-config table masquerades the lan zone itself
			l.stack.IPTables().ForceReplaceTable(stack.NATID, defaultNATTable(l.clientIP, l.cone, l.stack, lanNAT{prefix: client.Masked(), self: client.Addr()}), false)
		}
	}
	l.stack.SetRouteTable(routes)
	l.bond.SetMTU(uint32(p.Link.MTU))
	l.clientAddr, l.exitAddr, l.mtu, l.active = client, exit, p.Link.MTU, true
	l.dhcp, l.delegation, l.dnsUpstream = dhcpServer, delegation, upstream
	cp := *p
	l.prov = &cp
	l.routes = append(l.routes[:0], p.Routes...)
	l.rebuildDNSLocked()
	l.syncSegStateLocked()
	if l.routeLAN && dhcpServer != nil {
		go l.announceOnce() // take the gateway address over now, not at the next tick
	}
	return nil
}

// composeRoutes is the stack's route table: the fixed routes, then the bridged devices (replies to
// them leave through the virtual LAN NIC, not toward the exit), then the default route to the exit.
func composeRoutes(fixed []tcpip.Route, hosts []netip.Prefix, exit netip.Addr) []tcpip.Route {
	table := append(make([]tcpip.Route, 0, len(fixed)+len(hosts)+1), fixed...)
	for _, h := range hosts {
		host, err := tcpip.NewSubnet(tcpip.AddrFrom4(h.Masked().Addr().As4()), tcpip.MaskFromBytes(netipPrefixMask(h)))
		if err == nil {
			table = append(table, tcpip.Route{Destination: host, NIC: lanNIC})
		}
	}
	return append(table, tcpip.Route{Destination: header.IPv4EmptySubnet, Gateway: tcpip.AddrFrom4(exit.As4()), NIC: bondNIC})
}

// withRoutedLAN adds the two routes the routed LAN needs ahead of the default route: the exit's own
// address stays on the bond NIC, and every other address of the segment is a device behind the LAN NIC
// (replies to a device outside the leased ranges must not be sent back to the exit). gVisor matches
// routes in table order, so the host route comes first.
func withRoutedLAN(table []tcpip.Route, prefix netip.Prefix, exit netip.Addr) []tcpip.Route {
	host, err1 := tcpip.NewSubnet(tcpip.AddrFrom4(exit.As4()), tcpip.MaskFromBytes([]byte{255, 255, 255, 255}))
	lan, err2 := tcpip.NewSubnet(tcpip.AddrFrom4(prefix.Addr().As4()), tcpip.MaskFromBytes(netipPrefixMask(prefix)))
	if err1 != nil || err2 != nil || len(table) == 0 {
		return table
	}
	last := len(table) - 1 // the default route
	out := append(make([]tcpip.Route, 0, len(table)+2), table[:last]...)
	out = append(out, tcpip.Route{Destination: host, NIC: bondNIC}, tcpip.Route{Destination: lan, NIC: lanNIC})
	return append(out, table[last])
}

func netipPrefixMask(prefix netip.Prefix) []byte {
	mask := make([]byte, 4)
	bits := prefix.Bits()
	for i := range mask {
		remaining := bits - i*8
		if remaining >= 8 {
			mask[i] = 0xff
		} else if remaining > 0 {
			mask[i] = byte(0xff << (8 - remaining))
		}
	}
	return mask
}

// Counters exposes the local-frame and DHCP counters (nil when DHCP is not configured).
func (l *Link) Counters() *lan.LocalCounters { return l.counters }

// Active reports whether an authenticated provisioning currently enables the link.
func (l *Link) Active() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active
}

// Status reports the active client and exit addresses for the runtime status file.
func (l *Link) Status() map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	status := map[string]any{"active": l.active}
	if l.active {
		status["client_address"] = l.clientAddr.String()
		status["exit_address"] = l.exitAddr.String()
		status["mtu"] = l.mtu
		status["routes"] = append([]string(nil), l.routes...)
		if l.routeLAN {
			status["routed_lan"] = l.routedStatus()
		}
	}
	return status
}

// ForwardIP injects an IP packet from the client netstack into the gVisor
// router. It returns false when this link is inactive or the packet is not IPv4.
func (l *Link) ForwardIP(q bond.QueuedPacket) bool {
	if len(q.Payload) == 0 || q.Payload[0]>>4 != 4 {
		return false
	}
	info, err := bond.ParseIPv4(q.Payload)
	if err != nil {
		return false
	}
	l.mu.Lock()
	if !l.active {
		l.mu.Unlock()
		return false
	}
	payload := append([]byte(nil), q.Payload...)
	fillZeroUDPChecksum(payload) // before NAT, which would otherwise corrupt a zero ("none") checksum
	q.Payload = nil
	if q.Flow == "" {
		q.Flow = info.Flow
	}
	l.flows[info.Flow] = flowMetadata{packet: q, expires: time.Now().Add(30 * time.Second)}
	if len(l.flows) > maxFlowMetadata {
		l.pruneFlows(time.Now())
	}
	frame := make([]byte, ethernetHeaderSize+len(payload))
	copy(frame[:6], appMACBytes)
	copy(frame[6:12], peerMAC)
	binary.BigEndian.PutUint16(frame[12:14], 0x0800)
	copy(frame[ethernetHeaderSize:], payload)
	l.mu.Unlock()
	l.tracker.noteUp(info, payload, time.Now())
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame)})
	l.eth.noteFrame(appNIC, false, frame)
	l.app.InjectInbound(0, pkt)
	pkt.DecRef()
	return true
}

// SendEthernet sends one LAN bridge frame over the same gVisor/bond link.
func (l *Link) SendEthernet(q bond.QueuedPacket) bool {
	if len(q.Payload) == 0 || q.Payload[0] != bond.L2Marker || l.send == nil {
		return false
	}
	return l.send(q)
}

// ReceiveEthernet feeds a frame from the exit into the client gVisor link. It
// returns true when the frame belongs to the client stack and should not be
// delivered to a physical LAN adapter.
func (l *Link) ReceiveEthernet(frame []byte) bool {
	if len(frame) < ethernetHeaderSize || len(frame) > 9216 {
		return false
	}
	if l.bond == nil {
		return false
	}
	l.mu.Lock()
	active := l.active
	l.mu.Unlock()
	if !active {
		return false
	}
	if l.transitForBridge(frame) {
		// Addressed to a bridged device, not to this stack: the bridge delivers it. Injecting it here too would let
		// the forwarding stack send a second copy to the device (every downstream segment arrived twice).
		return false
	}
	inject := untagPriority(frame)
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), inject...))})
	l.eth.noteFrame(bondNIC, false, inject)
	l.bond.InjectInbound(0, pkt)
	pkt.DecRef()
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.active {
		return false
	}
	if string(frame[:6]) == string(bondMACBytes) {
		return true
	}
	return ethernetIPv4Destination(frame) == l.clientIP
}

// transitForBridge reports whether frame is a unicast IPv4 frame for some other host on the virtual LAN: neither
// addressed to the bond MAC nor to the client address. Broadcast, multicast and ARP always go to the stack.
func (l *Link) transitForBridge(frame []byte) bool {
	if len(frame) < ethernetHeaderSize || frame[0]&1 != 0 || string(frame[:6]) == string(bondMACBytes) || string(frame[:6]) == string(lanMACBytes) {
		return false
	}
	dst := ethernetIPv4Destination(frame)
	l.mu.Lock()
	client := l.clientIP
	l.mu.Unlock()
	return dst.IsValid() && dst != client
}

// Close stops the packet pumps and closes the gVisor stack.
func (l *Link) Close() {
	if l == nil {
		return
	}
	l.cancel()
	l.stack.Close()
	l.done.Wait()
	if l.dhcpCfg != nil {
		l.dhcpCfg.leases.Flush() // leases are saved in the background: an orderly stop must not lose the last one
	}
}

func (l *Link) pumpBond(ctx context.Context) {
	defer l.done.Done()
	for {
		pkt := l.bond.ReadContext(ctx)
		if pkt == nil {
			return
		}
		view := pkt.ToView()
		frame := append([]byte(nil), view.AsSlice()...)
		view.Release()
		pkt.DecRef()
		l.eth.noteFrame(bondNIC, true, frame)
		if len(frame) < ethernetHeaderSize {
			continue
		}
		l.mu.Lock()
		active := l.active
		l.mu.Unlock()
		if !active {
			continue
		}
		q := l.packetForFrame(frame)
		q.Payload = bond.WrapFrame(frame)
		l.send(q)
	}
}

func (l *Link) pumpClient(ctx context.Context) {
	defer l.done.Done()
	for {
		pkt := l.app.ReadContext(ctx)
		if pkt == nil {
			return
		}
		view := pkt.ToView()
		frame := append([]byte(nil), view.AsSlice()...)
		view.Release()
		pkt.DecRef()
		l.eth.noteFrame(appNIC, true, frame)
		if ip := ethernetIPv4Payload(frame); ip != nil {
			l.tracker.noteDown(ip, time.Now())
			l.deliverIP(ip)
		}
	}
}

func (l *Link) packetForFrame(frame []byte) bond.QueuedPacket {
	if ip := ethernetIPv4Payload(frame); ip != nil {
		if info, err := bond.ParseIPv4(ip); err == nil {
			l.mu.Lock()
			defer l.mu.Unlock()
			if entry, ok := l.flows[info.Flow]; ok && entry.expires.After(time.Now()) {
				return entry.packet
			}
		}
	}
	return bond.QueuedPacket{Flow: "gvisor-link-control", Priority: true, Expires: time.Now().Add(2 * time.Second)}
}

func (l *Link) pruneFlows(now time.Time) {
	for flow, entry := range l.flows {
		if !entry.expires.After(now) {
			delete(l.flows, flow)
		}
	}
	for len(l.flows) > maxFlowMetadata {
		for flow := range l.flows {
			delete(l.flows, flow)
			break
		}
	}
}

func ethernetIPv4Destination(frame []byte) netip.Addr {
	ip := ethernetIPv4Payload(frame)
	if len(ip) < 20 || ip[0]>>4 != 4 {
		return netip.Addr{}
	}
	var dst [4]byte
	copy(dst[:], ip[16:20])
	return netip.AddrFrom4(dst)
}

func ethernetIPv4Payload(frame []byte) []byte {
	if len(frame) < ethernetHeaderSize {
		return nil
	}
	typeID, offset := binary.BigEndian.Uint16(frame[12:14]), ethernetHeaderSize
	for typeID == 0x8100 || typeID == 0x88a8 {
		if len(frame) < offset+4 {
			return nil
		}
		typeID = binary.BigEndian.Uint16(frame[offset+2 : offset+4])
		offset += 4
	}
	if typeID != 0x0800 || len(frame) < offset+20 {
		return nil
	}
	return frame[offset:]
}
