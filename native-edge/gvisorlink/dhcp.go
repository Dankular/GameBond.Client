package gvisorlink

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/segstate"
	"github.com/Dankular/GameBond.Core/bond"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// DHCPConfig is the client-side DHCPv4 service for the devices bridged onto the bond network
// from the client's adapter (an attached access point and the PS5 behind it). The client's gVisor
// stack answers it, using the subnet and gateway the exit provisions. Only fixed reservations are
// served for now; a pool can be added later without changing the link or the bridge hook.
//
// The exit normally supplies the hosts and DNS in its provisioning (client_hosts, client_dns), so
// an empty DHCPConfig is valid: it serves only what the exit delegates. Reservations here are a
// local override that applies when the exit delegates nothing.
//
// A device that is not reserved gets a dynamic lease from the pool (RangeStart-RangeEnd; by default
// host numbers 100-249 of the provisioned subnet). An exhausted pool answers DHCPNAK, never nothing.
type DHCPConfig struct {
	Reservations []lan.Reservation
	DNS          []netip.Addr
	LeaseSeconds int // default 86400
	// RangeStart and RangeEnd bound the dynamic pool; both zero selects the default range.
	RangeStart, RangeEnd netip.Addr
	// LeaseFile persists dynamic leases across restarts (empty keeps them in memory).
	LeaseFile string
	// Counters receives the unanswered-frame and DHCP message counts (created when nil).
	Counters *lan.LocalCounters
	// State, when set, is kept current with the provisioned config and every lease.
	State *segstate.Store
	// Logf receives DHCP and unanswered-frame log lines.
	Logf func(format string, args ...any)
	// ProxySources are Ethernet source addresses of Wi-Fi client bridges (a repeater or powerline adapter that joined
	// the segment's access point). They replace the source MAC of everything behind them, so the DHCP client's own
	// address in the request never equals the frame source; for these sources alone that check is waived.
	ProxySources map[[6]byte]bool
	// SkipChaddrCheck turns the client-address check off for every source (temporary, until a better scheme exists).
	SkipChaddrCheck bool

	leases *lan.PoolLeaseTable
	// onLease and onRelease are set by the Link: the local DNS answers the hostnames of the leases.
	onLease   func(lease lan.PoolLease, reserved bool)
	onRelease func(mac [6]byte, ip netip.Addr)
}

const defaultLeaseSeconds = 86400

// Validate checks the settings that do not depend on the provisioned subnet.
func (c DHCPConfig) Validate() error {
	seenMAC, seenIP := map[[6]byte]bool{}, map[netip.Addr]bool{}
	for _, r := range c.Reservations {
		if r.MAC == ([6]byte{}) || r.MAC[0]&1 != 0 || !r.IP.Is4() || r.IP.IsUnspecified() || r.IP.IsMulticast() {
			return fmt.Errorf("gvisorlink: invalid DHCP reservation %q", r.Name)
		}
		if seenMAC[r.MAC] || seenIP[r.IP] {
			return fmt.Errorf("gvisorlink: duplicate DHCP reservation %q", r.Name)
		}
		seenMAC[r.MAC], seenIP[r.IP] = true, true
	}
	for _, d := range c.DNS {
		if !d.Is4() {
			return errors.New("gvisorlink: DHCP DNS servers must be IPv4")
		}
	}
	if c.LeaseSeconds < 0 || c.LeaseSeconds > 7*24*3600 {
		return errors.New("gvisorlink: DHCP lease_seconds out of range")
	}
	if c.RangeStart.IsValid() != c.RangeEnd.IsValid() {
		return errors.New("gvisorlink: DHCP range_start and range_end must be set together")
	}
	if c.RangeStart.IsValid() && (!c.RangeStart.Is4() || !c.RangeEnd.Is4() || c.RangeEnd.Less(c.RangeStart)) {
		return errors.New("gvisorlink: DHCP range must be IPv4 with range_start <= range_end")
	}
	return nil
}

// dynamicRange is the pool for unreserved devices. Without a configured range it is host numbers
// 100-249 of the subnet; a subnet too small for that has no pool (start > end), so every unreserved
// device is refused with a NAK rather than ignored.
func dynamicRange(c *DHCPConfig, subnet netip.Prefix, exit, client netip.Addr) (start, end netip.Addr, err error) {
	if c.RangeStart.IsValid() {
		start, end = c.RangeStart, c.RangeEnd
		if !subnet.Contains(start) || !subnet.Contains(end) {
			return start, end, fmt.Errorf("gvisorlink: DHCP range %s-%s is outside the provisioned subnet %s", start, end, subnet)
		}
		if (!exit.Less(start) && !end.Less(exit)) || (!client.Less(start) && !end.Less(client)) {
			return start, end, fmt.Errorf("gvisorlink: DHCP range %s-%s contains the gateway or client address", start, end)
		}
		return start, end, nil
	}
	base := subnet.Addr().As4()
	n := binary.BigEndian.Uint32(base[:])
	at := func(host uint32) netip.Addr {
		var a [4]byte
		binary.BigEndian.PutUint32(a[:], n+host)
		return netip.AddrFrom4(a)
	}
	start, end = at(100), at(249)
	if subnet.Contains(start) && subnet.Contains(end) {
		return start, end, nil
	}
	return subnet.Addr().Next(), subnet.Addr(), nil
}

// rangePrefixes covers [start, end] with CIDR blocks (for the routes that send DNS replies to the
// dynamic devices out of the virtual LAN NIC).
func rangePrefixes(start, end netip.Addr) []netip.Prefix {
	var out []netip.Prefix
	if !start.IsValid() || end.Less(start) {
		return nil
	}
	a, b := start.As4(), end.As4()
	lo, hi := uint64(binary.BigEndian.Uint32(a[:])), uint64(binary.BigEndian.Uint32(b[:]))
	for lo <= hi {
		size := uint64(1)
		bits := 32
		for lo%(size*2) == 0 && lo+size*2-1 <= hi && bits > 0 {
			size *= 2
			bits--
		}
		var addr [4]byte
		binary.BigEndian.PutUint32(addr[:], uint32(lo))
		out = append(out, netip.PrefixFrom(netip.AddrFrom4(addr), bits))
		lo += size
	}
	return out
}

// buildDHCP creates the server for the current provisioning. The exit address is the router
// option; the client's own bond address is the server identifier, because that is the address the
// virtual LAN NIC owns.
// The lease names the client itself as the DNS server (the link answers it, see dns.go); the
// configured or provisioned servers become the upstream resolvers it forwards to. The hosts are the
// reserved device addresses, which need a route out of the virtual LAN NIC.
//
// Precedence, per setting (highest first): gateway-config (ov, see dhcpapplier.go) over the exit's
// provisioning over the static l2_bridge.dhcp configuration over the built-in default. A gateway-config
// reservation list replaces the provisioned or static one as a whole.
func buildDHCP(c *DHCPConfig, p *bond.GatewayProvisioning, client netip.Prefix, exit netip.Addr, ov *dhcpOverride) (server *lan.DHCPServer, upstream []netip.Addr, hosts []netip.Prefix, err error) {
	if c == nil {
		return nil, nil, nil, nil
	}
	reservations, dns, err := baseReservations(c, p)
	if err != nil {
		return nil, nil, nil, err
	}
	if ov != nil && ov.hasReservations {
		reservations = ov.reservations
	}
	if len(reservations) == 0 {
		return nil, nil, nil, nil // nothing delegated: the exit's own DHCP keeps answering
	}
	subnet := client.Masked()
	for _, r := range reservations {
		if !subnet.Contains(r.IP) || r.IP == exit || r.IP == client.Addr() || r.IP == subnet.Addr() {
			return nil, nil, nil, fmt.Errorf("gvisorlink: DHCP reservation %s is not a usable host address in %s", r.IP, subnet)
		}
	}
	rc := *c
	if ov != nil && ov.start.IsValid() {
		rc.RangeStart, rc.RangeEnd = ov.start, ov.end
	}
	start, end, err := dynamicRange(&rc, subnet, exit, client.Addr())
	if err != nil {
		return nil, nil, nil, err
	}
	lease := c.LeaseSeconds
	if ov != nil && ov.lease > 0 {
		lease = ov.lease
	}
	if lease == 0 {
		lease = defaultLeaseSeconds
	}
	network := lan.NetworkConfig{Name: "bond-lan", Prefix: netip.PrefixFrom(exit, client.Bits()), ServerID: client.Addr(), MTU: int(p.Link.MTU),
		DHCP: &lan.DHCPPoolConfig{Start: start, End: end, LeaseSeconds: lease, DNS: []netip.Addr{client.Addr()}, Reservations: reservations}}
	server, err = lan.NewDHCPServer(network, [6]byte(lanMACBytes), c.leases, time.Now)
	if err != nil {
		return nil, nil, nil, err
	}
	hosts = dhcpHosts(reservations, start, end)
	server.SetNAKOnExhaustion(true)
	obs := lan.DHCPObserver{Logf: c.Logf}
	st := c.State
	obs.Lease = func(l lan.PoolLease, reserved bool) {
		if st != nil {
			st.Lease(net.HardwareAddr(l.MAC[:]).String(), l.IP.String(), l.Hostname, l.Expires, reserved)
		}
		if c.onLease != nil {
			c.onLease(l, reserved)
		}
	}
	obs.Release = func(mac [6]byte, ip netip.Addr) {
		if st != nil {
			st.Release(net.HardwareAddr(mac[:]).String())
		}
		if c.onRelease != nil {
			c.onRelease(mac, ip)
		}
	}
	server.SetObserver(obs)
	return server, dns, hosts, nil
}

// baseReservations are the reservations and DNS servers before gateway-config: the exit's
// provisioning when it delegates hosts, else the static configuration.
func baseReservations(c *DHCPConfig, p *bond.GatewayProvisioning) (reservations []lan.Reservation, dns []netip.Addr, err error) {
	reservations, dns = c.Reservations, c.DNS
	if len(p.ClientHosts) > 0 { // the exit is the source of truth
		reservations = make([]lan.Reservation, 0, len(p.ClientHosts))
		for _, h := range p.ClientHosts {
			mac, err := net.ParseMAC(h.MAC)
			ip, ipErr := netip.ParseAddr(h.IP)
			if err != nil || len(mac) != 6 || ipErr != nil {
				return nil, nil, fmt.Errorf("gvisorlink: provisioned DHCP host %q is malformed", h.Name)
			}
			reservations = append(reservations, lan.Reservation{MAC: [6]byte(mac), IP: ip, Name: h.Name})
		}
		if len(dns) == 0 {
			for _, d := range p.ClientDNS {
				a, err := netip.ParseAddr(d)
				if err != nil {
					return nil, nil, fmt.Errorf("gvisorlink: provisioned DNS server %q is malformed", d)
				}
				dns = append(dns, a)
			}
		}
	}
	return reservations, dns, nil
}

// dhcpHosts are the prefixes routed out of the virtual LAN NIC: every reserved device and the pool.
func dhcpHosts(reservations []lan.Reservation, start, end netip.Addr) []netip.Prefix {
	var hosts []netip.Prefix
	for _, r := range reservations {
		hosts = append(hosts, netip.PrefixFrom(r.IP, 32))
	}
	return append(hosts, rangePrefixes(start, end)...)
}

// dhcpMessageType reads option 53 of a DHCP message (0 when absent or malformed).
func dhcpMessageType(msg []byte) byte {
	if len(msg) < 241 {
		return 0
	}
	for i := 240; i < len(msg); {
		switch msg[i] {
		case 255:
			return 0
		case 0:
			i++
			continue
		}
		if i+1 >= len(msg) || i+2+int(msg[i+1]) > len(msg) {
			return 0
		}
		if msg[i] == 53 && msg[i+1] == 1 {
			return msg[i+2]
		}
		i += 2 + int(msg[i+1])
	}
	return 0
}

func dhcpKindName(t byte) string {
	switch t {
	case 1:
		return "discover"
	case 2:
		return "offer"
	case 3:
		return "request"
	case 5:
		return "ack"
	case 6:
		return "nak"
	case 4:
		return "decline"
	case 7:
		return "release"
	case 8:
		return "inform"
	}
	return "other"
}

// startDHCP creates the virtual LAN NIC and the UDP port 67 endpoint on the link's gVisor stack.
// No OS interface is involved: the NIC is a channel endpoint like the app and bond NICs. It only
// receives DHCP frames (HandleLANFrame injects nothing else), so it never answers ARP for the bond
// address on the bridged adapter. Replies leave through the NIC as ordinary broadcasts built by
// the stack and are handed to write.
func (l *Link) startDHCP(ctx context.Context, write func([]byte)) error {
	if write == nil {
		return errInvalidConfig
	}
	l.lanWrite = write
	l.lan = channel.New(256, 1500, lanMAC)
	if err := l.stack.CreateNIC(lanNIC, ethernet.New(l.lan)); err != nil {
		return fmt.Errorf("gvisorlink: create LAN NIC: %s", err)
	}
	queue := new(waiter.Queue)
	ep, err := l.stack.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, queue)
	if err != nil {
		return fmt.Errorf("gvisorlink: create DHCP endpoint: %s", err)
	}
	ep.SocketOptions().SetBroadcast(true)
	if err := ep.Bind(tcpip.FullAddress{Port: 67}); err != nil {
		ep.Close()
		return fmt.Errorf("gvisorlink: bind DHCP port: %s", err)
	}
	l.dhcpEP = ep
	entry, ready := waiter.NewChannelEntry(waiter.ReadableEvents)
	queue.EventRegister(&entry)
	l.done.Add(2)
	go func() {
		defer l.done.Done()
		defer queue.EventUnregister(&entry)
		l.serveDHCP(ctx, ep, ready)
	}()
	go l.pumpLAN(ctx)
	if l.routeLAN {
		l.done.Add(1)
		go l.announceGateway(ctx)
	}
	return l.startDNS(ctx)
}

func (l *Link) addLANAddress(address tcpip.ProtocolAddress) error {
	if l.lan == nil {
		return nil
	}
	if err := l.stack.AddProtocolAddress(lanNIC, address, stack.AddressProperties{}); err != nil {
		return fmt.Errorf("gvisorlink: configure LAN address: %s", err)
	}
	l.lanAddr = address.AddressWithPrefix.Address
	return nil
}

func (l *Link) removeLANAddress() {
	if l.lan != nil && l.lanAddr.Len() != 0 {
		_ = l.stack.RemoveAddress(lanNIC, l.lanAddr)
	}
	l.lanAddr = tcpip.Address{}
}

func (l *Link) serveDHCP(ctx context.Context, ep tcpip.Endpoint, ready <-chan struct{}) {
	to := &tcpip.FullAddress{NIC: lanNIC, Addr: tcpip.AddrFrom4([4]byte{255, 255, 255, 255}), Port: 68}
	for ctx.Err() == nil {
		var message bytes.Buffer
		result, err := ep.Read(&message, tcpip.ReadOptions{NeedRemoteAddr: true})
		if err != nil {
			if _, blocked := err.(*tcpip.ErrWouldBlock); !blocked {
				return
			}
			select {
			case <-ready:
			case <-ctx.Done():
				return
			}
			continue
		}
		l.mu.Lock()
		server := l.dhcp
		l.mu.Unlock()
		request := message.Bytes()
		var chaddr [6]byte
		if len(request) >= 34 {
			copy(chaddr[:], request[28:34]) // HandleLANFrame already proved it equals the Ethernet source
		}
		if server == nil {
			l.counters.Unanswered("dhcp_no_server", chaddr)
			continue
		}
		if len(request) < 240 {
			l.counters.Unanswered("dhcp_short_message", chaddr)
			continue
		}
		l.counters.DHCPFor(dhcpKindName(dhcpMessageType(request)), chaddr)
		source := netip.AddrFrom4(result.RemoteAddr.Addr.As4())
		reply, _, reason := server.HandleMessageReason(chaddr, source, request)
		if reply == nil {
			if reason != "" {
				l.counters.Unanswered(reason, chaddr)
			}
			continue
		}
		l.counters.DHCPFor(dhcpKindName(dhcpMessageType(reply)), chaddr)
		dest := to
		// RFC 2131 4.3.2: the ACK to a renewal (ciaddr set, no broadcast flag) goes unicast to ciaddr. Some clients in
		// RENEWING state ignore a broadcast reply and ask again every few seconds. The client's hardware address is
		// pinned as a static neighbour so the stack does not need to ARP for it.
		if len(request) >= 16 && dhcpMessageType(reply) == 5 && request[10]&0x80 == 0 && (request[12]|request[13]|request[14]|request[15]) != 0 {
			ciaddr := tcpip.AddrFrom4([4]byte{request[12], request[13], request[14], request[15]})
			if l.stack.AddStaticNeighbor(lanNIC, ipv4.ProtocolNumber, ciaddr, tcpip.LinkAddress(string(chaddr[:]))) == nil {
				dest = &tcpip.FullAddress{NIC: lanNIC, Addr: ciaddr, Port: 68}
			}
		}
		if _, err := ep.Write(bytes.NewReader(reply), tcpip.WriteOptions{To: dest}); err != nil {
			l.counters.Unanswered("dhcp_reply_write_failed", chaddr)
		}
	}
}

func (l *Link) pumpLAN(ctx context.Context) {
	defer l.done.Done()
	for {
		pkt := l.lan.ReadContext(ctx)
		if pkt == nil {
			return
		}
		view := pkt.ToView()
		frame := append([]byte(nil), view.AsSlice()...)
		view.Release()
		pkt.DecRef()
		l.eth.noteFrame(lanNIC, true, frame)
		l.lanWrite(frame)
	}
}

// HandleLANFrame is the bridge's local handler. A DHCP client frame from a bridged device is
// injected into the virtual LAN NIC and consumed; the reply arrives later through LANWrite. Every
// other frame, and every frame while the link is inactive or has no DHCP, is left to the bridge,
// so the exit's own DHCP still answers when the link is not serving.
func (l *Link) HandleLANFrame(frame []byte) ([]byte, bool) {
	l.mu.Lock()
	serving := l.dhcp != nil && l.lan != nil
	client := l.clientAddr.Addr()
	l.mu.Unlock()
	if !serving {
		return nil, false
	}
	if client.IsValid() && (dnsFrame(frame, client) || arpForClient(frame, client) || tcpForClient(frame, client) || udpForClient(frame, client)) {
		l.injectLAN(frame)
		return nil, true
	}
	if reply, routed := l.routeLANFrame(frame); routed {
		return reply, true
	}
	if len(frame) < 14+20+8+240 || binary.BigEndian.Uint16(frame[12:14]) != 0x0800 {
		return nil, false
	}
	ip := frame[14:]
	headerLen := int(ip[0]&0x0f) * 4
	if ip[0]>>4 != 4 || headerLen < 20 || ip[9] != 17 || len(ip) < headerLen+8+240 {
		return nil, false
	}
	udpHeader := ip[headerLen:]
	if binary.BigEndian.Uint16(udpHeader[0:2]) != 68 || binary.BigEndian.Uint16(udpHeader[2:4]) != 67 {
		return nil, false
	}
	var srcMAC [6]byte
	copy(srcMAC[:], frame[6:12])
	if !bytes.Equal(udpHeader[8+28:8+34], frame[6:12]) && !l.dhcpCfg.allowsProxy(srcMAC) {
		var src [6]byte
		copy(src[:], frame[6:12])
		l.counters.Unanswered("dhcp_chaddr_spoof", src)
		return nil, true // chaddr must equal the Ethernet source: drop a spoofed request
	}
	l.injectLAN(frame)
	return nil, true
}

// allowsProxy reports whether frames from src may carry a DHCP client address other than src (a Wi-Fi client bridge).
func (c *DHCPConfig) allowsProxy(src [6]byte) bool {
	return c != nil && (c.SkipChaddrCheck || c.ProxySources[src])
}
