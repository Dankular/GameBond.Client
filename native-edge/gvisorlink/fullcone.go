package gvisorlink

import (
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// Full-cone UDP for the client's own NAT.
//
// gVisor's conntrack accepts a reply only from the exact remote the application contacted, which is a
// port-restricted cone: a peer that learned the mapping from somewhere else (a game lobby, a STUN
// server, a hole-punching rendezvous) is dropped. The exit already maps UDP endpoint-independently,
// so without this the client would add a second, stricter filter on top of it.
//
// coneLearn runs after the masquerade for the first packet of each UDP flow and records which
// application endpoint owns the translated port; coneDNAT, in PREROUTING, sends an unsolicited UDP
// packet for such a port to that endpoint. Established flows are untouched (conntrack skips the NAT
// table for them) and the reverse translation of the redirected flow is conntrack's own.

const (
	coneTTL        = 5 * time.Minute
	coneMaxEntries = 8192
)

type coneMapping struct {
	addr tcpip.Address
	port uint16
	seen time.Time
}

type coneTable struct {
	mu    sync.Mutex
	now   func() time.Time
	byExt map[uint16]coneMapping
}

func newConeTable() *coneTable {
	return &coneTable{now: time.Now, byExt: make(map[uint16]coneMapping)}
}

func (c *coneTable) learn(ext uint16, addr tcpip.Address, port uint16) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, replacing := c.byExt[ext]; !replacing && len(c.byExt) >= coneMaxEntries {
		for k, m := range c.byExt {
			if now.Sub(m.seen) > coneTTL {
				delete(c.byExt, k)
			}
		}
		if len(c.byExt) >= coneMaxEntries { // still full of live mappings: evict the oldest
			var oldest uint16
			var at time.Time
			for k, m := range c.byExt {
				if at.IsZero() || m.seen.Before(at) {
					oldest, at = k, m.seen
				}
			}
			delete(c.byExt, oldest)
		}
	}
	c.byExt[ext] = coneMapping{addr: addr, port: port, seen: now}
}

// lookup returns the endpoint behind ext and refreshes it; an expired mapping is removed.
func (c *coneTable) lookup(ext uint16) (tcpip.Address, uint16, bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.byExt[ext]
	if !ok {
		return tcpip.Address{}, 0, false
	}
	if now.Sub(m.seen) > coneTTL {
		delete(c.byExt, ext)
		return tcpip.Address{}, 0, false
	}
	m.seen = now
	c.byExt[ext] = m
	return m.addr, m.port, true
}

func (c *coneTable) size() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.byExt)
}

// coneLearn wraps a source-NAT target (masquerade or SNAT) and records UDP translations.
type coneLearn struct {
	inner stack.Target
	cone  *coneTable
}

func (l *coneLearn) Action(pkt *stack.PacketBuffer, hook stack.Hook, r *stack.Route, ep stack.AddressableEndpoint) (stack.RuleVerdict, int) {
	if l.cone == nil || pkt.TransportProtocolNumber != header.UDPProtocolNumber || pkt.NetworkProtocolNumber != header.IPv4ProtocolNumber ||
		len(pkt.TransportHeader().Slice()) < header.UDPMinimumSize || len(pkt.NetworkHeader().Slice()) < header.IPv4MinimumSize {
		return l.inner.Action(pkt, hook, r, ep)
	}
	origAddr := header.IPv4(pkt.NetworkHeader().Slice()).SourceAddress()
	origPort := header.UDP(pkt.TransportHeader().Slice()).SourcePort()
	verdict, idx := l.inner.Action(pkt, hook, r, ep)
	if verdict == stack.RuleAccept {
		// performNAT rewrites the packet before it returns, so the header now holds the translation.
		l.cone.learn(header.UDP(pkt.TransportHeader().Slice()).SourcePort(), origAddr, origPort)
	}
	return verdict, idx
}

// coneDNAT redirects an unsolicited UDP packet addressed to a translated port to the application
// endpoint that owns it. Everything else is accepted unchanged for the next rule.
type coneDNAT struct {
	cone *coneTable
	s    *stack.Stack
}

func (d *coneDNAT) Action(pkt *stack.PacketBuffer, hook stack.Hook, r *stack.Route, ep stack.AddressableEndpoint) (stack.RuleVerdict, int) {
	if d.cone == nil || hook != stack.Prerouting || pkt.TransportProtocolNumber != header.UDPProtocolNumber ||
		pkt.NetworkProtocolNumber != header.IPv4ProtocolNumber || !hasTuple(pkt) || isReplyPacket(pkt) ||
		len(pkt.TransportHeader().Slice()) < header.UDPMinimumSize || len(pkt.NetworkHeader().Slice()) < header.IPv4MinimumSize {
		return stack.RuleAccept, 0
	}
	// Only packets for the segment address itself: forwarded traffic is never redirected.
	if d.s.CheckLocalAddress(bondNIC, header.IPv4ProtocolNumber, header.IPv4(pkt.NetworkHeader().Slice()).DestinationAddress()) == 0 {
		return stack.RuleAccept, 0
	}
	addr, port, ok := d.cone.lookup(header.UDP(pkt.TransportHeader().Slice()).DestinationPort())
	if !ok {
		return stack.RuleAccept, 0
	}
	t := &stack.DNATTarget{Addr: addr, Port: port, NetworkProtocol: ipv4.ProtocolNumber, ChangeAddress: true, ChangePort: true}
	return t.Action(pkt, hook, r, ep)
}
