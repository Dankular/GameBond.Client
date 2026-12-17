package gvisorlink

import (
	"context"
	"encoding/binary"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/Dankular/GameBond.Core/bond"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

// Routed LAN (Options.RouteLAN, default off).
//
// Without it a bridged device's frames cross the bond as raw Ethernet and the exit's gateway is the
// device's router and NAT. With it the client is the router: the device's gateway address (the
// provisioned exit address, so DHCP and the devices' configuration do not change) is answered with the
// virtual LAN NIC's MAC, unicast IPv4 aimed at that MAC is injected into the stack, forwarded and
// masqueraded into the segment address, and leaves the bond NIC as one client. The exit then sees a
// single host and holds no LAN state, so a switch of exit changes only the public address.
//
// Frames the routed path does not claim (broadcast, multicast, ARP for others, devices that still hold
// the exit's MAC for the gateway) keep taking the bridge path, so enabling the mode never strands a
// device that has not yet refreshed its ARP entry.

// routedStats are the routed path's counters, read through Status.
type routedStats struct {
	frames, arpAnswered, announced, notIPv4, outside atomic.Uint64
}

const gatewayAnnounceEvery = 30 * time.Second

// lanNAT names the LAN source range the default NAT table masquerades when the LAN is routed.
type lanNAT struct {
	prefix netip.Prefix // the provisioned segment, e.g. 10.78.0.0/24
	self   netip.Addr   // the client's own segment address, never masqueraded (DHCP/DNS replies)
}

// routeLANFrame is the routed path inside HandleLANFrame. It reports a reply for the device (ARP), and
// whether the frame was consumed.
func (l *Link) routeLANFrame(frame []byte) ([]byte, bool) {
	l.mu.Lock()
	on := l.routeLAN && l.active && l.exitAddr.IsValid() && l.clientAddr.IsValid() && l.lan != nil
	exit, prefix := l.exitAddr, l.clientAddr.Masked()
	l.mu.Unlock()
	if !on || len(frame) < ethernetHeaderSize+20 {
		return nil, false
	}
	switch binary.BigEndian.Uint16(frame[12:14]) {
	case 0x0806:
		return l.answerGatewayARP(frame, exit, prefix)
	case 0x0800:
		return nil, l.routeIPv4(frame, exit, prefix)
	}
	return nil, false
}

// answerGatewayARP answers "who has <exit address>" from a LAN device with the virtual LAN NIC's MAC.
func (l *Link) answerGatewayARP(frame []byte, exit netip.Addr, prefix netip.Prefix) ([]byte, bool) {
	if len(frame) < 42 || binary.BigEndian.Uint16(frame[20:22]) != 1 {
		return nil, false
	}
	target := netip.AddrFrom4([4]byte(frame[38:42]))
	sender := netip.AddrFrom4([4]byte(frame[28:32]))
	if target != exit || !prefix.Contains(sender) || sender == exit || sender.IsUnspecified() {
		return nil, false
	}
	l.routed.arpAnswered.Add(1)
	return arpReplyFrame(lanMACBytes, exit, frame[22:28], sender), true
}

// arpReplyFrame builds an ARP reply from (mac, ip) to (toMAC, toIP).
func arpReplyFrame(mac []byte, ip netip.Addr, toMAC []byte, toIP netip.Addr) []byte {
	f := make([]byte, 42)
	copy(f[0:6], toMAC)
	copy(f[6:12], mac)
	binary.BigEndian.PutUint16(f[12:14], 0x0806)
	binary.BigEndian.PutUint16(f[14:16], 1)      // Ethernet
	binary.BigEndian.PutUint16(f[16:18], 0x0800) // IPv4
	f[18], f[19] = 6, 4
	binary.BigEndian.PutUint16(f[20:22], 2) // reply
	copy(f[22:28], mac)
	a := ip.As4()
	copy(f[28:32], a[:])
	copy(f[32:38], toMAC)
	b := toIP.As4()
	copy(f[38:42], b[:])
	return f
}

// routeIPv4 claims a unicast IPv4 frame addressed to the virtual LAN NIC that is headed off the segment.
func (l *Link) routeIPv4(frame []byte, exit netip.Addr, prefix netip.Prefix) bool {
	if string(frame[:6]) != string(lanMACBytes) {
		return false
	}
	ip := ethernetIPv4Payload(frame)
	if ip == nil {
		l.routed.notIPv4.Add(1)
		return false
	}
	src, dst := netip.AddrFrom4([4]byte(ip[12:16])), netip.AddrFrom4([4]byte(ip[16:20]))
	if !prefix.Contains(src) || src == exit {
		l.routed.outside.Add(1) // not a bridged device of this segment: never route it
		return false
	}
	if prefix.Contains(dst) && dst != exit {
		return false // on-link traffic belongs to the LAN, not to the router
	}
	now := time.Now()
	l.learnLANNeighbor(src, frame[6:12])
	l.noteRoutedFlow(frame, ip, now)
	l.routed.frames.Add(1)
	l.injectLAN(frame)
	return true
}

// learnLANNeighbor pins the device's MAC so the stack can send the reply out of the LAN NIC without ARP.
func (l *Link) learnLANNeighbor(ip netip.Addr, mac []byte) {
	key := ip.As4()
	var m [6]byte
	copy(m[:], mac)
	l.mu.Lock()
	if l.routeNeigh == nil {
		l.routeNeigh = map[[4]byte][6]byte{}
	}
	known, ok := l.routeNeigh[key]
	if ok && known == m {
		l.mu.Unlock()
		return
	}
	if len(l.routeNeigh) >= maxFlowMetadata {
		clear(l.routeNeigh)
	}
	l.routeNeigh[key] = m
	l.mu.Unlock()
	_ = l.stack.AddStaticNeighbor(lanNIC, ipv4.ProtocolNumber, tcpip.AddrFrom4(key), tcpip.LinkAddress(string(mac)))
}

// noteRoutedFlow gives the packet leaving the bond NIC the device's own classification. NAT rewrites the
// source address (and rarely the port), so the policy is filed under both the device's flow and the
// translated one that packetForFrame will look up.
func (l *Link) noteRoutedFlow(frame, ip []byte, now time.Time) {
	if l.classifyFrame == nil {
		return
	}
	q, ok := l.classifyFrame(frame, now)
	if !ok {
		return
	}
	info, err := bond.ParseIPv4(ip)
	if err != nil {
		return
	}
	q.Payload = nil
	if q.Flow == "" {
		q.Flow = info.Flow
	}
	entry := flowMetadata{packet: q, expires: now.Add(30 * time.Second)}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flows[info.Flow] = entry
	if info.HasPorts {
		if self := l.clientAddr.Addr(); self.IsValid() {
			l.flows[bond.FlowKey(info.Protocol, self.As4(), info.SourcePort, info.Destination, info.DestinationPort)] = entry
		}
	}
	if len(l.flows) > maxFlowMetadata {
		l.pruneFlows(now)
	}
}

// announceGateway tells the LAN that the gateway address now lives at the virtual LAN NIC, so devices that
// still hold the exit's MAC move over without waiting for their ARP entry to expire.
func (l *Link) announceGateway(ctx context.Context) {
	defer l.done.Done()
	tick := time.NewTicker(gatewayAnnounceEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			l.announceOnce()
		}
	}
}

// announceOnce sends one gratuitous ARP for the gateway address, if the routed LAN is active.
func (l *Link) announceOnce() {
	l.mu.Lock()
	on, exit, write := l.routeLAN && l.active, l.exitAddr, l.lanWrite
	l.mu.Unlock()
	if on && exit.IsValid() && write != nil {
		broadcast := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
		write(arpReplyFrame(lanMACBytes, exit, broadcast, exit)) // gratuitous ARP
		l.routed.announced.Add(1)
	}
}

// routedLANNAT is the LAN source range the default NAT table masquerades (zero when the LAN is not routed
// or the link is not provisioned yet).
func (l *Link) routedLANNAT() lanNAT {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.routeLAN || !l.active || !l.clientAddr.IsValid() {
		return lanNAT{}
	}
	return lanNAT{prefix: l.clientAddr.Masked(), self: l.clientAddr.Addr()}
}

// routedStatus is added to Status when the routed LAN is on.
func (l *Link) routedStatus() map[string]any {
	return map[string]any{
		"frames":       l.routed.frames.Load(),
		"arp_answered": l.routed.arpAnswered.Load(),
		"announced":    l.routed.announced.Load(),
		"not_ipv4":     l.routed.notIPv4.Load(),
		"outside":      l.routed.outside.Load(),
	}
}
