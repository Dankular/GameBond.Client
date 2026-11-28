// Package contract runs the real client gateway link (Speedify native-edge/gvisorlink) against the
// real exit gateway (GameBond.Server/l2gw) in one process, frame for frame, with no mocks between
// them. It exists so a change on either side that the other cannot follow fails here, in CI, instead
// of on a node.
//
// It needs all three repositories side by side and a go.work that uses them; see README.md.
package contract

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"gamebond.local/nativeedge/gvisorlink"
	"github.com/Dankular/GameBond.Core/bond"
	"github.com/Dankular/GameBond.Server/l2gw"
)

var (
	appAddr = netip.MustParseAddr("10.77.0.2") // the application side of the client
	segAddr = "10.78.0.2/24"                   // the client's address on the exit segment
)

// fakeNet stands in for the internet below the exit: the gateway's public UDP socket is a fakePC that
// answers one server address with an echo and lets the test inject datagrams from any other address.
// Nothing touches the host network, so the test behaves the same on a laptop and in CI.
type fakeNet struct {
	server netip.AddrPort
	mu     sync.Mutex
	pc     *fakePC
}

type datagram struct {
	from    netip.AddrPort
	payload []byte
}

type fakePC struct {
	in     chan datagram
	server netip.AddrPort
	done   chan struct{}
	once   sync.Once
}

func (f *fakeNet) listen() (net.PacketConn, error) {
	pc := &fakePC{in: make(chan datagram, 64), server: f.server, done: make(chan struct{})}
	f.mu.Lock()
	f.pc = pc
	f.mu.Unlock()
	return pc, nil
}

func (f *fakeNet) public() *fakePC {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pc
}

func (c *fakePC) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case d := <-c.in:
		return copy(b, d.payload), net.UDPAddrFromAddrPort(d.from), nil
	case <-c.done:
		return 0, nil, net.ErrClosed
	}
}

func (c *fakePC) WriteTo(b []byte, addr net.Addr) (int, error) {
	to := addr.(*net.UDPAddr).AddrPort()
	if to == c.server {
		c.in <- datagram{from: c.server, payload: append([]byte("echo:"), b...)}
	}
	return len(b), nil
}

func (c *fakePC) Close() error { c.once.Do(func() { close(c.done) }); return nil }
func (c *fakePC) LocalAddr() net.Addr {
	return net.UDPAddrFromAddrPort(netip.MustParseAddrPort("198.51.100.1:5555"))
}
func (c *fakePC) SetDeadline(time.Time) error      { return nil }
func (c *fakePC) SetReadDeadline(time.Time) error  { return nil }
func (c *fakePC) SetWriteDeadline(time.Time) error { return nil }

// pair is a client link and an exit gateway wired frame to frame.
type pair struct {
	link      *gvisorlink.Link
	gw        *l2gw.Gateway
	delivered chan []byte // IP packets the client hands to the application
	mu        sync.Mutex
	sent      [][]byte // Ethernet frames the client put on the wire, for diagnostics
}

func newPair(t *testing.T, mutate func(*l2gw.Config)) (*pair, *fakeNet) {
	t.Helper()
	p := &pair{delivered: make(chan []byte, 64)}
	fn := &fakeNet{server: netip.MustParseAddrPort("203.0.113.9:7")}
	toClient := make(chan []byte, 256)
	cfg := l2gw.Config{
		Address:             netip.MustParsePrefix("10.78.0.1/24"),
		DHCPStart:           netip.MustParseAddr("10.78.0.100"), // required even when the client answers DHCP
		DHCPEnd:             netip.MustParseAddr("10.78.0.120"),
		ClientAuthoritative: true, // the client owns DHCP for the segment, as in production
		AllowPrivate:        true,
		Listen:              fn.listen,
		Out: func(f []byte) {
			select {
			case toClient <- append([]byte(nil), f...):
			default:
			}
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	gw, err := l2gw.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gw.Close)
	p.gw = gw

	link, err := gvisorlink.New(gvisorlink.Options{
		ClientIP:    appAddr,
		FullConeUDP: true,
		Send: func(q bond.QueuedPacket) bool {
			if frame, ok := bond.UnwrapFrame(q.Payload); ok {
				p.mu.Lock()
				p.sent = append(p.sent, append([]byte(nil), frame...))
				p.mu.Unlock()
				gw.Inbound(append([]byte(nil), frame...))
			}
			return true
		},
		DeliverIP: func(ip []byte) {
			select {
			case p.delivered <- append([]byte(nil), ip...):
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(link.Close)
	p.link = link
	go func() { // exit -> client
		for f := range toClient {
			link.ReceiveEthernet(f)
		}
	}()
	t.Cleanup(func() { close(toClient) })

	prov := &bond.GatewayProvisioning{Revision: 1, TopologyID: "t", SegmentID: "s", ExitID: "e", Mode: bond.GatewayPrimary, DHCPAuthorityID: "e",
		Link: bond.GatewayLinkProvisioning{ClientAddress: segAddr, ExitAddress: "10.78.0.1", MTU: 1400}}
	if err := link.Configure(prov); err != nil {
		t.Fatalf("the client rejected a provisioning the exit side is built to send: %v", err)
	}
	return p, fn
}

func ipv4Checksum(h []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(h); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(h[i:]))
	}
	for sum > 0xffff {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

func udp4(src, dst netip.AddrPort, payload []byte) []byte {
	ip := make([]byte, 28+len(payload))
	ip[0], ip[8], ip[9] = 0x45, 64, 17
	binary.BigEndian.PutUint16(ip[2:], uint16(len(ip)))
	copy(ip[12:16], src.Addr().AsSlice())
	copy(ip[16:20], dst.Addr().AsSlice())
	binary.BigEndian.PutUint16(ip[10:], ipv4Checksum(ip[:20]))
	binary.BigEndian.PutUint16(ip[20:], src.Port())
	binary.BigEndian.PutUint16(ip[22:], dst.Port())
	binary.BigEndian.PutUint16(ip[24:], uint16(8+len(payload)))
	copy(ip[28:], payload) // UDP checksum 0 is valid for IPv4
	return ip
}

// next waits for one packet for the application.
func (p *pair) next(d time.Duration) []byte {
	select {
	case ip := <-p.delivered:
		return ip
	case <-time.After(d):
		return nil
	}
}

// roundTrip sends an application datagram and returns the answer, retrying while ARP resolves.
func (p *pair) roundTrip(t *testing.T, src, dst netip.AddrPort, payload []byte) []byte {
	t.Helper()
	for try := 0; try < 6; try++ {
		if !p.link.ForwardIP(bond.QueuedPacket{Payload: udp4(src, dst, payload)}) {
			t.Fatal("the client refused an application packet")
		}
		if ip := p.next(500 * time.Millisecond); ip != nil {
			return ip
		}
	}
	t.Fatal("no answer through the client NAT and the exit gateway")
	return nil
}

func payloadOf(ip []byte) []byte { return ip[28:] }

func TestClientNATAndExitGatewayCarryUDPBothWays(t *testing.T) {
	p, fn := newPair(t, nil)
	srv := fn.server

	ip := p.roundTrip(t, netip.AddrPortFrom(appAddr, 40000), srv, []byte("hello"))
	if !bytes.Equal(payloadOf(ip), []byte("echo:hello")) {
		t.Fatalf("payload = %q", payloadOf(ip))
	}
	src := netip.AddrPortFrom(netip.AddrFrom4([4]byte(ip[12:16])), binary.BigEndian.Uint16(ip[20:22]))
	dst := netip.AddrPortFrom(netip.AddrFrom4([4]byte(ip[16:20])), binary.BigEndian.Uint16(ip[22:24]))
	if src != srv || dst != netip.AddrPortFrom(appAddr, 40000) {
		t.Fatalf("the answer must read as srv -> app: %v -> %v", src, dst)
	}
	if ipv4Checksum(ip[:20]) != 0 {
		t.Fatal("the delivered IP header checksum is wrong")
	}
	if st := p.gw.Stats(); st.UDPTotal == 0 {
		t.Fatalf("the exit counted no UDP flow: %+v", st)
	}
}

// The exit maps UDP endpoint-independently, so a peer that learned the exit's public port must
// reach the application even though the application never sent to it. That needs the client NAT to
// be full-cone as well: this is the case that failed before nat_full_cone_udp existed.
func TestFullConeHoldsAcrossClientAndExit(t *testing.T) {
	p, fn := newPair(t, nil)
	p.roundTrip(t, netip.AddrPortFrom(appAddr, 41000), fn.server, []byte("open"))
	pc := fn.public()
	if pc == nil || len(p.gw.UDPMappings()) == 0 {
		t.Fatal("the exit holds no UDP mapping after the application sent")
	}
	stranger := netip.MustParseAddrPort("198.51.100.77:9000")
	for try := 0; try < 5; try++ {
		pc.in <- datagram{from: stranger, payload: []byte("knock")}
		for ip := p.next(400 * time.Millisecond); ip != nil; ip = p.next(100 * time.Millisecond) {
			if !bytes.Equal(payloadOf(ip), []byte("knock")) {
				continue // a late echo of the first exchange
			}
			from := netip.AddrPortFrom(netip.AddrFrom4([4]byte(ip[12:16])), binary.BigEndian.Uint16(ip[20:22]))
			if from != stranger || binary.BigEndian.Uint16(ip[22:24]) != 41000 || !bytes.Equal(ip[16:20], appAddr.AsSlice()) {
				t.Fatalf("redirected packet wrong: from %v to %v:%d", from, ip[16:20], binary.BigEndian.Uint16(ip[22:24]))
			}
			return
		}
	}
	t.Fatal("a peer that learned the exit's public port was dropped: the client and exit NATs disagree")
}
