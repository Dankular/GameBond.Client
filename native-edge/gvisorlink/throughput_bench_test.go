package gvisorlink

// Throughput ceiling of the client-side gVisor router/NAT (Link), measured in memory with no network and
// no privileges. The load generator injects IPv4 packets exactly where the client netstack and the bond
// would (ForwardIP for application->exit, ReceiveEthernet for exit->application) and counts what comes out
// of the other side (Send / DeliverIP), so the numbers cover everything the Link does per packet: the
// flow-metadata bookkeeping, the gVisor forward + NAT + conntrack + firewall tables, and the two pump
// goroutines. A bounded in-flight window keeps the stack's queues from overflowing, so loss should be zero
// and the rate is the saturation rate of the pipeline, not an offered load.
//
// Run: go test ./gvisorlink -run '^$' -bench BenchmarkGW -benchtime 300000x -cpuprofile cpu.out
//
// Sizes are IP packet lengths (what the bond carries) and Mbit/s counts those bytes. IMIX is 7x64, 4x594,
// 1x1400 (the usual 7:4:1 mix with the top size capped at the 1400 B link MTU), mean about 352 B.
// TCP is forwarded segment by segment (a router/NAT, not a proxy): the connection is opened with a
// SYN/SYN-ACK/ACK and the data segments then carry advancing sequence numbers. No congestion control or
// ACK clocking is involved, so TCP here measures per-packet cost, not a transfer rate.

import (
	"encoding/binary"
	"net/netip"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Dankular/GameBond.Core/bond"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
)

var (
	tpApp    = netip.MustParseAddr("10.77.0.2")
	tpRemote = netip.MustParseAddr("203.0.113.9")
	tpSeg    = netip.MustParseAddr("10.78.0.2")
)

// tpWindow is the number of packets allowed in flight (GW_BENCH_WINDOW overrides it). Credits are returned
// in chunks of half a window so the consumer goroutines drain a batch without a wake-up per packet, as they
// do under real load; the sender never spins.
var tpWindow = func() int {
	if n, err := strconv.Atoi(os.Getenv("GW_BENCH_WINDOW")); err == nil && n > 0 {
		return n
	}
	return 64
}()

var tpChunk = max(tpWindow/2, 1)

type tpSizes struct {
	name  string
	sizes []int
}

var tpMixes = []tpSizes{
	{"64B", []int{64}},
	{"512B", []int{512}},
	{"1400B", []int{1400}},
	{"IMIX", []int{64, 64, 64, 64, 64, 64, 64, 594, 594, 594, 594, 1400}},
}

type tpRig struct {
	l         *Link
	up, down  atomic.Int64 // packets seen leaving the bond NIC / delivered to the application
	natPort   atomic.Uint32
	upBase    atomic.Int64
	downBase  atomic.Int64
	tokUp     chan struct{}
	tokDown   chan struct{}
	proto     byte // only count this IP protocol
	lastEvent atomic.Int64
}

func newTPRig(b *testing.B, proto byte) *tpRig {
	b.Helper()
	r := &tpRig{proto: proto, tokUp: make(chan struct{}, 4), tokDown: make(chan struct{}, 4)}
	l, err := New(Options{ClientIP: tpApp,
		Send: func(q bond.QueuedPacket) bool {
			frame, ok := bond.UnwrapFrame(q.Payload)
			if !ok {
				return true
			}
			if ip := ethernetIPv4Payload(frame); ip != nil && ip[9] == r.proto {
				r.natPort.Store(uint32(binary.BigEndian.Uint16(ip[20:22])))
				n := r.up.Add(1) - r.upBase.Load()
				r.lastEvent.Store(time.Now().UnixNano())
				if n > 0 && n%int64(tpChunk) == 0 {
					select {
					case r.tokUp <- struct{}{}:
					default:
					}
				}
			}
			return true
		},
		DeliverIP: func(ip []byte) {
			if len(ip) > 9 && ip[9] == r.proto {
				n := r.down.Add(1) - r.downBase.Load()
				r.lastEvent.Store(time.Now().UnixNano())
				if n > 0 && n%int64(tpChunk) == 0 {
					select {
					case r.tokDown <- struct{}{}:
					default:
					}
				}
			}
		}})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(l.Close)
	p := &bond.GatewayProvisioning{Revision: 1, TopologyID: "t", SegmentID: "s", ExitID: "e", Mode: bond.GatewayPrimary, DHCPAuthorityID: "e",
		Link: bond.GatewayLinkProvisioning{ClientAddress: "10.78.0.2/24", ExitAddress: "10.78.0.1", MTU: 1400}}
	if err := l.Configure(p); err != nil {
		b.Fatal(err)
	}
	if err := l.stack.AddStaticNeighbor(bondNIC, header.IPv4ProtocolNumber, tcpip.AddrFrom4([4]byte{10, 78, 0, 1}), tcpip.LinkAddress(string(peerMAC))); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		r.tokUp <- struct{}{}
		r.tokDown <- struct{}{}
	}
	r.l = l
	return r
}

func tpUDP(src, dst netip.Addr, sport, dport uint16, size int) []byte {
	pl := size - 28
	if pl < 0 {
		pl = 0
	}
	return udpIPv4(src, dst, sport, dport, make([]byte, pl))
}

func tpFrameFromExit(ip []byte) []byte {
	f := append(append(append(make([]byte, 0, 14+len(ip)), bondMACBytes...), peerMAC...), 0x08, 0x00)
	return append(f, ip...)
}

// tpTCP builds a TCP segment (20-byte header, no options) of total IP length size with a valid checksum.
func tpTCP(src, dst netip.Addr, sport, dport uint16, seq, ack uint32, flags byte, size int) []byte {
	if size < 40 {
		size = 40
	}
	ip := make([]byte, size)
	ip[0], ip[8], ip[9] = 0x45, 64, 6
	binary.BigEndian.PutUint16(ip[2:], uint16(size))
	copy(ip[12:16], src.AsSlice())
	copy(ip[16:20], dst.AsSlice())
	binary.BigEndian.PutUint16(ip[10:], ipChecksum(ip[:20]))
	t := header.TCP(ip[20:])
	binary.BigEndian.PutUint16(ip[20:], sport)
	binary.BigEndian.PutUint16(ip[22:], dport)
	binary.BigEndian.PutUint32(ip[24:], seq)
	binary.BigEndian.PutUint32(ip[28:], ack)
	ip[32], ip[33] = 5<<4, flags
	binary.BigEndian.PutUint16(ip[34:], 65535)
	pseudo := header.PseudoHeaderChecksum(header.TCPProtocolNumber, tcpip.AddrFrom4(src.As4()), tcpip.AddrFrom4(dst.As4()), uint16(size-20))
	t.SetChecksum(0)
	t.SetChecksum(^checksum.Checksum(ip[20:], pseudo))
	return ip
}

// tpSetSeq rewrites the sequence number and fixes the TCP checksum incrementally (RFC 1624).
func tpSetSeq(ip []byte, seq uint32) {
	sum := uint32(^binary.BigEndian.Uint16(ip[36:]))
	sum += uint32(^binary.BigEndian.Uint16(ip[24:])) + uint32(^binary.BigEndian.Uint16(ip[26:]))
	sum += seq>>16 + seq&0xffff
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint32(ip[24:], seq)
	binary.BigEndian.PutUint16(ip[36:], ^uint16(sum))
}

// waitDrain waits until got reaches want or no packet has moved for 2 s, and returns the delivered count
// and the time of the last delivery.
func (r *tpRig) waitDrain(got *atomic.Int64, want int64) (int64, time.Time) {
	called := time.Now()
	for got.Load() < want {
		idleFrom := time.Unix(0, r.lastEvent.Load())
		if called.After(idleFrom) {
			idleFrom = called
		}
		if time.Since(idleFrom) > 2*time.Second {
			break
		}
		time.Sleep(200 * time.Microsecond)
	}
	return got.Load(), time.Unix(0, r.lastEvent.Load())
}

func (r *tpRig) report(b *testing.B, delivered, bytes int64, start, end time.Time, cpu0 time.Duration) {
	el := end.Sub(start).Seconds()
	if el <= 0 {
		el = b.Elapsed().Seconds()
	}
	cpu := (processCPU() - cpu0).Seconds()
	b.ReportMetric(float64(delivered)/el, "pkts/s")
	b.ReportMetric(float64(bytes)*8/el/1e6, "Mbit/s")
	b.ReportMetric(100*float64(int64(b.N)-delivered)/float64(b.N), "loss%")
	if bytes > 0 {
		b.ReportMetric(cpu/(float64(bytes)*8/1e9), "cpu-s/Gbit")
	}
	b.ReportMetric(cpu/el, "cores")
}

// BenchmarkGWUDPUp: application -> exit. ForwardIP -> NAT (masquerade) -> bond NIC -> Send.
func BenchmarkGWUDPUp(b *testing.B) {
	for _, mix := range tpMixes {
		b.Run(mix.name, func(b *testing.B) {
			r := newTPRig(b, 17)
			pk := make([][]byte, len(mix.sizes))
			for i, s := range mix.sizes {
				pk[i] = tpUDP(tpApp, tpRemote, 40000, 3074, s)
			}
			r.l.ForwardIP(bond.QueuedPacket{Payload: pk[0]}) // creates the NAT mapping
			r.waitDrain(&r.up, 1)
			base := r.up.Load()
			r.upBase.Store(base)
			var total int64
			b.ReportAllocs()
			b.ResetTimer()
			cpu0 := processCPU()
			start := time.Now()
			for i := 0; i < b.N; i++ {
				p := pk[i%len(pk)]
				if i%tpChunk == 0 {
					r.take(b, r.tokUp)
				}
				if !r.l.ForwardIP(bond.QueuedPacket{Payload: p}) {
					b.Fatal("refused")
				}
				total += int64(len(p))
			}
			got, end := r.waitDrain(&r.up, base+int64(b.N))
			b.StopTimer()
			r.report(b, got-base, total, start, end, cpu0)
		})
	}
}

// BenchmarkGWUDPDown: exit -> application. ReceiveEthernet -> reverse NAT -> app NIC -> DeliverIP.
func BenchmarkGWUDPDown(b *testing.B) {
	for _, mix := range tpMixes {
		b.Run(mix.name, func(b *testing.B) {
			r := newTPRig(b, 17)
			r.l.ForwardIP(bond.QueuedPacket{Payload: tpUDP(tpApp, tpRemote, 40000, 3074, 64)})
			r.waitDrain(&r.up, 1)
			natPort := uint16(r.natPort.Load())
			pk := make([][]byte, len(mix.sizes))
			for i, s := range mix.sizes {
				pk[i] = tpFrameFromExit(tpUDP(tpRemote, tpSeg, 3074, natPort, s))
			}
			var total int64
			b.ReportAllocs()
			b.ResetTimer()
			cpu0 := processCPU()
			start := time.Now()
			for i := 0; i < b.N; i++ {
				p := pk[i%len(pk)]
				if i%tpChunk == 0 {
					r.take(b, r.tokDown)
				}
				r.l.ReceiveEthernet(p)
				total += int64(len(p) - 14)
			}
			got, end := r.waitDrain(&r.down, int64(b.N))
			b.StopTimer()
			r.report(b, got, total, start, end, cpu0)
		})
	}
}

// tpEstablish opens a NATed TCP connection through the link and returns the NAT port and the exit ISN+1.
func tpEstablish(b *testing.B, r *tpRig) (natPort uint16, exitNext uint32) {
	b.Helper()
	const appISN, srvISN = 1000, 5000
	r.l.ForwardIP(bond.QueuedPacket{Payload: tpTCP(tpApp, tpRemote, 50000, 443, appISN, 0, 0x02, 40)})
	if n, _ := r.waitDrain(&r.up, 1); n < 1 {
		b.Fatal("SYN did not leave")
	}
	natPort = uint16(r.natPort.Load())
	r.l.ReceiveEthernet(tpFrameFromExit(tpTCP(tpRemote, tpSeg, 443, natPort, srvISN, appISN+1, 0x12, 40)))
	if n, _ := r.waitDrain(&r.down, 1); n < 1 {
		b.Fatal("SYN-ACK was not delivered")
	}
	r.l.ForwardIP(bond.QueuedPacket{Payload: tpTCP(tpApp, tpRemote, 50000, 443, appISN+1, srvISN+1, 0x10, 40)})
	r.waitDrain(&r.up, 2)
	return natPort, srvISN + 1
}

// BenchmarkGWTCPUp: application -> exit data segments of an established, NATed connection.
func BenchmarkGWTCPUp(b *testing.B) {
	for _, mix := range tpMixes {
		b.Run(mix.name, func(b *testing.B) {
			r := newTPRig(b, 6)
			_, exitNext := tpEstablish(b, r)
			base := r.up.Load()
			r.upBase.Store(base)
			pk := make([][]byte, len(mix.sizes))
			for i, s := range mix.sizes {
				pk[i] = tpTCP(tpApp, tpRemote, 50000, 443, 1001, exitNext, 0x18, s)
			}
			seq := uint32(1001)
			var total int64
			b.ReportAllocs()
			b.ResetTimer()
			cpu0 := processCPU()
			start := time.Now()
			for i := 0; i < b.N; i++ {
				p := pk[i%len(pk)]
				tpSetSeq(p, seq)
				seq += uint32(len(p) - 40)
				if i%tpChunk == 0 {
					r.take(b, r.tokUp)
				}
				if !r.l.ForwardIP(bond.QueuedPacket{Payload: p}) {
					b.Fatal("refused")
				}
				total += int64(len(p))
			}
			got, end := r.waitDrain(&r.up, base+int64(b.N))
			b.StopTimer()
			r.report(b, got-base, total, start, end, cpu0)
		})
	}
}

// BenchmarkGWTCPDown: exit -> application data segments of an established, NATed connection.
func BenchmarkGWTCPDown(b *testing.B) {
	for _, mix := range tpMixes {
		b.Run(mix.name, func(b *testing.B) {
			r := newTPRig(b, 6)
			natPort, exitNext := tpEstablish(b, r)
			base := r.down.Load()
			r.downBase.Store(base)
			pk := make([][]byte, len(mix.sizes))
			for i, s := range mix.sizes {
				pk[i] = tpFrameFromExit(tpTCP(tpRemote, tpSeg, 443, natPort, exitNext, 1001, 0x18, s))
			}
			seq := exitNext
			var total int64
			b.ReportAllocs()
			b.ResetTimer()
			cpu0 := processCPU()
			start := time.Now()
			for i := 0; i < b.N; i++ {
				p := pk[i%len(pk)]
				tpSetSeq(p[14:], seq)
				seq += uint32(len(p) - 14 - 40)
				if i%tpChunk == 0 {
					r.take(b, r.tokDown)
				}
				r.l.ReceiveEthernet(p)
				total += int64(len(p) - 14)
			}
			got, end := r.waitDrain(&r.down, base+int64(b.N))
			b.StopTimer()
			r.report(b, got-base, total, start, end, cpu0)
		})
	}
}

// take waits for an in-flight slot; a stall means the stack dropped packets the window was counting on.
func (r *tpRig) take(b *testing.B, ch chan struct{}) {
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		b.Fatalf("pipeline stalled (up=%d down=%d): packets were dropped inside the stack", r.up.Load(), r.down.Load())
	}
}
