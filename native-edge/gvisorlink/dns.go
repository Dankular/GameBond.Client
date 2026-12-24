package gvisorlink

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// The client's gVisor stack is the DNS server of the bridged LAN: the DHCP lease names the client's
// segment address as the resolver, the stack receives queries on the virtual LAN NIC, and the
// answers come from the configured upstream resolvers. Nothing here depends on the exit.

var defaultUpstreamDNS = []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("8.8.8.8")}

const dnsTimeout = 2 * time.Second

// dnsPort is the upstream resolvers' port; tests point it at a local fake.
var dnsPort = "53"

// startDNS binds UDP port 53 on the link's stack. Queries arrive only through HandleLANFrame, which
// injects them into the virtual LAN NIC.
func (l *Link) startDNS(ctx context.Context) error {
	queue := new(waiter.Queue)
	ep, err := l.stack.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, queue)
	if err != nil {
		return fmt.Errorf("gvisorlink: create DNS endpoint: %s", err)
	}
	if err := ep.Bind(tcpip.FullAddress{Port: 53}); err != nil {
		ep.Close()
		return fmt.Errorf("gvisorlink: bind DNS port: %s", err)
	}
	l.dnsEP = ep
	entry, ready := waiter.NewChannelEntry(waiter.ReadableEvents)
	queue.EventRegister(&entry)
	l.done.Add(1)
	go func() {
		defer l.done.Done()
		defer queue.EventUnregister(&entry)
		l.serveDNS(ctx, ep, ready)
	}()
	return nil
}

func (l *Link) serveDNS(ctx context.Context, ep tcpip.Endpoint, ready <-chan struct{}) {
	var message bytes.Buffer
	reply := make([]byte, 0, 1500) // local answers are built here, without allocating
	reader := bytes.NewReader(nil)
	for ctx.Err() == nil {
		message.Reset()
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
		if message.Len() < 12 {
			continue
		}
		// The table is swapped atomically by the gateway-config DNS applier (dnsapplier.go): records and
		// hostnames it owns are answered here, everything else is forwarded as before.
		table := l.dns.table.Load()
		if table != nil {
			if answer, ok := table.answer(message.Bytes(), l.dns.leaseMap(), time.Now(), reply[:0]); ok {
				l.dns.local.Add(1)
				to := tcpip.FullAddress{NIC: lanNIC, Addr: result.RemoteAddr.Addr, Port: result.RemoteAddr.Port}
				reader.Reset(answer)
				_, _ = ep.Write(reader, tcpip.WriteOptions{To: &to})
				continue
			}
		}
		l.dns.forwarded.Add(1)
		query := append([]byte(nil), message.Bytes()...)
		to := &tcpip.FullAddress{NIC: lanNIC, Addr: result.RemoteAddr.Addr, Port: result.RemoteAddr.Port}
		var upstream []netip.Addr
		if table != nil {
			upstream = table.upstreams // immutable, shared
		}
		go func() {
			if reply := forwardDNS(ctx, query, upstream); reply != nil {
				_, _ = ep.Write(bytes.NewReader(reply), tcpip.WriteOptions{To: to})
			}
		}()
	}
}

// dnsRetry is how long forwardDNS waits for an answer before it asks again, on the next resolver in turn.
const dnsRetry = 200 * time.Millisecond

// forwardDNS asks the upstream resolvers and returns the first valid answer, or a SERVFAIL for the query
// when none answers within dnsTimeout, so a device fails fast instead of waiting out its own timeout.
//
// A single UDP datagram to one resolver is lost now and then (the line it rides drops or ages out a bulk
// packet), and waiting a whole timeout before trying the next resolver turned each loss into a device
// that could not resolve for seconds. The query is therefore sent at once and again every dnsRetry,
// alternating the resolvers, and every socket stays open: whichever answer arrives first wins.
func forwardDNS(ctx context.Context, query []byte, upstream []netip.Addr) []byte {
	if len(upstream) == 0 {
		upstream = defaultUpstreamDNS
	}
	ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	answers := make(chan []byte, 1)
	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	listen := func(c net.Conn) {
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			if err != nil {
				return
			}
			if n >= 12 && buf[0] == query[0] && buf[1] == query[1] && buf[2]&0x80 != 0 {
				select {
				case answers <- append([]byte(nil), buf[:n]...):
				default:
				}
				return
			}
		}
	}
	send := func(server netip.Addr) {
		var c net.Conn
		for _, existing := range conns {
			if existing.RemoteAddr().String() == net.JoinHostPort(server.String(), dnsPort) {
				c = existing
				break
			}
		}
		if c == nil {
			var err error
			if c, err = net.DialTimeout("udp", net.JoinHostPort(server.String(), dnsPort), dnsRetry); err != nil {
				return
			}
			conns = append(conns, c)
			go listen(c)
		}
		_, _ = c.Write(query)
	}
	ticker := time.NewTicker(dnsRetry)
	defer ticker.Stop()
	for attempt := 0; ; attempt++ {
		send(upstream[attempt%len(upstream)])
		select {
		case reply := <-answers:
			return reply
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded {
				fail := append([]byte(nil), query[:12]...)
				fail[2], fail[3] = 0x81|query[2]&0x01, 0x82 // response, recursion available, SERVFAIL
				return fail
			}
			return nil
		case <-ticker.C:
		}
	}
}

// dnsFrame reports whether frame is a DNS query, over IPv4 UDP, addressed to the client's own
// address on the virtual LAN NIC.
func dnsFrame(frame []byte, client netip.Addr) bool {
	if len(frame) < 14+20+8+12 || binary.BigEndian.Uint16(frame[12:14]) != 0x0800 || !bytes.Equal(frame[0:6], lanMACBytes) {
		return false
	}
	ip := frame[14:]
	headerLen := int(ip[0]&0x0f) * 4
	if ip[0]>>4 != 4 || headerLen < 20 || ip[9] != 17 || len(ip) < headerLen+8+12 {
		return false
	}
	return binary.BigEndian.Uint16(ip[headerLen+2:]) == 53 && bytes.Equal(ip[16:20], client.AsSlice())
}

// arpForClient reports whether frame is ARP the virtual LAN NIC must see: a request for the client's
// address (the device looking for its DNS server), or any reply addressed to the NIC (the device
// answering the NIC's own request for its MAC, without which a reply to it can never be sent once
// the neighbour entry expires).
func arpForClient(frame []byte, client netip.Addr) bool {
	if len(frame) < 42 || binary.BigEndian.Uint16(frame[12:14]) != 0x0806 {
		return false
	}
	switch binary.BigEndian.Uint16(frame[20:22]) {
	case 1:
		return bytes.Equal(frame[38:42], client.AsSlice())
	case 2:
		return bytes.Equal(frame[0:6], lanMACBytes)
	}
	return false
}

func (l *Link) injectLAN(frame []byte) {
	frame = untagPriority(frame)
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), frame...))})
	l.eth.noteFrame(lanNIC, false, frame)
	l.lan.InjectInbound(0, pkt)
	pkt.DecRef()
}
