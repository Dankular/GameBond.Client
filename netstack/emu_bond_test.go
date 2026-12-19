package main

// End-to-end emulation of the production data path with real TCP on both ends and shaped lines in between:
//
//	gVisor app stack (wireguard-go netstack, 10.77.0.2)          <- the TCP the user's device would run
//	  -> client.Client (the real bond client: sender, pacing, reorder, fast lane)
//	  -> 2 impaired UDP lines (rate, queue, delay, jitter, loss; both directions)
//	  -> bond.Session (the real server engine the edge runs)
//	  -> gVisor exit stack (203.0.113.9)                           <- the far end of the connection
//
// It exists to reproduce throughput that the loopback unit tests cannot: a TCP flow over two lines with different
// delay and jitter. Nothing here is mocked on the bond side; only the lines and the two TCP endpoints are emulated.
//
// Run (needs a workspace that includes Core, native-edge and netstack):
//
//	GB_EMU=1 go test -run TestEmuBond -v -timeout 20m .
//
// Knobs (environment): GB_FASTLANE=<Mbit/s threshold, 0 = off>, GB_STRIPE=<Mbit/s>, GB_SECS=<seconds per run>,
// GB_CASE=<substring of a case name>.

import (
	"container/heap"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/netip"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"gamebond.local/nativeedge/client"
	"gamebond.local/nativeedge/uplink"
	"github.com/Dankular/GameBond.Core/bond"
	"golang.zx2c4.com/wireguard/tun/netstack"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// emuLine describes one direction of one line.
type emuLine struct {
	Mbps          float64
	Delay, Jitter time.Duration
	Loss          float64       // random loss, 0..1
	Queue         time.Duration // drop-tail buffer at the bottleneck, as time at line rate
}

type shaped struct {
	at  time.Time
	seq uint64 // tie-break: equal due times leave in arrival order, or a FIFO line would reorder
	p   []byte
}
type shapedHeap []shaped

func (h shapedHeap) Len() int { return len(h) }
func (h shapedHeap) Less(i, j int) bool {
	if h[i].at.Equal(h[j].at) {
		return h[i].seq < h[j].seq
	}
	return h[i].at.Before(h[j].at)
}
func (h shapedHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *shapedHeap) Push(v any)   { *h = append(*h, v.(shaped)) }
func (h *shapedHeap) Pop() any     { o := *h; v := o[len(o)-1]; *h = o[:len(o)-1]; return v }

// shaper is a one-direction bottleneck: serialisation at Mbps, a drop-tail queue, propagation delay plus jitter
// (jitter can reorder, as a real line does), and random loss.
type shaper struct {
	cfg     emuLine
	out     func([]byte)
	mu      sync.Mutex
	free    time.Time
	seq     uint64
	lastDue time.Time // FIFO line: a packet is never delivered before the one ahead of it (unless reorder is set)
	reorder bool
	q       shapedHeap
	wake    chan struct{}
	rng     *rand.Rand
	sent    atomic.Int64
	dropQ   atomic.Int64
	dropR   atomic.Int64
	dead    atomic.Bool // GB_KILL: the line has failed, everything offered is lost
	maxBack atomic.Int64 // worst queueing delay seen, microseconds
	done    chan struct{}
}

func newShaper(cfg emuLine, out func([]byte)) *shaper {
	s := &shaper{cfg: cfg, out: out, reorder: os.Getenv("GB_LINE_REORDER") != "", wake: make(chan struct{}, 1), rng: rand.New(rand.NewSource(time.Now().UnixNano())), done: make(chan struct{})}
	go s.run()
	return s
}

func (s *shaper) in(p []byte) {
	if s.dead.Load() {
		s.dropR.Add(1)
		return
	}
	now := time.Now()
	s.mu.Lock()
	if s.cfg.Loss > 0 && s.rng.Float64() < s.cfg.Loss {
		s.mu.Unlock()
		s.dropR.Add(1)
		return
	}
	start := s.free
	if start.Before(now) {
		start = now
	}
	backlog := start.Sub(now)
	if s.cfg.Queue > 0 && backlog > s.cfg.Queue {
		s.mu.Unlock()
		s.dropQ.Add(1)
		return
	}
	if us := backlog.Microseconds(); us > s.maxBack.Load() {
		s.maxBack.Store(us)
	}
	if s.cfg.Mbps > 0 {
		s.free = start.Add(time.Duration(float64(len(p)*8) / (s.cfg.Mbps * 1e6) * float64(time.Second)))
	} else {
		s.free = start
	}
	due := s.free.Add(s.cfg.Delay)
	if s.cfg.Jitter > 0 {
		due = due.Add(time.Duration(s.rng.Float64() * float64(s.cfg.Jitter)))
	}
	if !s.reorder && due.Before(s.lastDue) {
		due = s.lastDue
	}
	s.lastDue = due
	first := len(s.q) == 0 || due.Before(s.q[0].at)
	s.seq++
	heap.Push(&s.q, shaped{due, s.seq, p})
	s.mu.Unlock()
	if first {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (s *shaper) run() {
	timer := time.NewTimer(time.Hour)
	for {
		s.mu.Lock()
		var wait time.Duration = time.Hour
		var ready [][]byte
		now := time.Now()
		for len(s.q) > 0 && !s.q[0].at.After(now) {
			ready = append(ready, heap.Pop(&s.q).(shaped).p)
		}
		if len(s.q) > 0 {
			wait = s.q[0].at.Sub(now)
		}
		s.mu.Unlock()
		for _, p := range ready {
			s.sent.Add(1)
			s.out(p)
		}
		if len(ready) > 0 {
			continue
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(wait)
		select {
		case <-timer.C:
		case <-s.wake:
		case <-s.done:
			return
		}
	}
}

// emuNet is the two-line network between the client's uplinks and the server's socket.
type emuNet struct {
	front    *net.UDPConn   // the address the client believes is the server
	back     []*net.UDPConn // one socket per line, facing the server, so the server sees two paths
	up, down []*shaper
	server   netip.AddrPort
	mu       sync.Mutex
	client   []netip.AddrPort
	// Copy-skew tracing (GB_SKEW=1): when each data packet's copies left the client on each line.
	codec *bond.Codec
	seen  map[[2]uint64][2]time.Time
}

func newEmuNet(t *testing.T, server netip.AddrPort, up, down []emuLine, key, session []byte) *emuNet {
	t.Helper()
	front, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	front.SetReadBuffer(8 << 20)
	front.SetWriteBuffer(8 << 20)
	n := &emuNet{front: front, server: server, client: make([]netip.AddrPort, len(up))}
	if os.Getenv("GB_SKEW") != "" {
		n.codec, _ = bond.NewCodec(key, session, "server")
		n.seen = map[[2]uint64][2]time.Time{}
	}
	srv := net.UDPAddrFromAddrPort(server)
	for i := range up {
		back, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		back.SetReadBuffer(8 << 20)
		back.SetWriteBuffer(8 << 20)
		n.back = append(n.back, back)
		i := i
		n.up = append(n.up, newShaper(up[i], func(p []byte) { back.WriteToUDP(p, srv) }))
		n.down = append(n.down, newShaper(down[i], func(p []byte) {
			n.mu.Lock()
			to := n.client[i]
			n.mu.Unlock()
			if to.IsValid() {
				front.WriteToUDPAddrPort(p, to)
			}
		}))
		go func() { // server -> client direction
			buf := make([]byte, 65536)
			for {
				k, _, err := back.ReadFromUDP(buf)
				if err != nil {
					return
				}
				n.down[i].in(append([]byte(nil), buf[:k]...))
			}
		}()
	}
	go func() { // client -> server direction; the uplink's source address says which line it is
		buf := make([]byte, 65536)
		for {
			k, from, err := front.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			line := int(from.Addr().As4()[3]) - 1 // 127.0.0.1 is line 0, 127.0.0.2 line 1
			if line < 0 || line >= len(n.up) {
				continue
			}
			now := time.Now()
			n.mu.Lock()
			n.client[line] = from
			if n.codec != nil && line < 2 {
				if pk, err := n.codec.Decode(buf[:k]); err == nil && (pk.Header.Kind == bond.Data || pk.Header.Kind == bond.Striped || pk.Header.Kind == bond.DataCopy) && len(pk.Payload) >= 16 {
					id := [2]uint64{binary.BigEndian.Uint64(pk.Payload), binary.BigEndian.Uint64(pk.Payload[8:])}
					at := n.seen[id]
					if at[line].IsZero() {
						at[line] = now
						n.seen[id] = at
					}
				}
			}
			n.mu.Unlock()
			n.up[line].in(append([]byte(nil), buf[:k]...))
		}
	}()
	return n
}

func (n *emuNet) close() {
	n.front.Close()
	for _, b := range n.back {
		b.Close()
	}
	for _, s := range append(append([]*shaper{}, n.up...), n.down...) {
		close(s.done)
	}
}

type emuCase struct {
	name     string
	up, down []emuLine
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

var emuCases = []emuCase{
	{"single80_20ms_loss1pct", []emuLine{{80, ms(20), ms(5), .01, ms(60)}}, []emuLine{{80, ms(20), ms(5), .01, ms(60)}}},
	{"sym80_15ms_loss1pct", []emuLine{{80, ms(15), ms(1), .01, ms(60)}, {80, ms(15), ms(1), .01, ms(60)}}, []emuLine{{80, ms(15), ms(1), .01, ms(60)}, {80, ms(15), ms(1), .01, ms(60)}}},
	{"slow20x2", []emuLine{{20, ms(30), ms(3), 0, ms(80)}, {20, ms(30), ms(3), 0, ms(80)}}, []emuLine{{20, ms(30), ms(3), 0, ms(80)}, {20, ms(30), ms(3), 0, ms(80)}}},
	{"fast80_mobile15", []emuLine{{80, ms(20), ms(5), 0, ms(60)}, {15, ms(50), ms(20), 0, ms(100)}}, []emuLine{{80, ms(20), ms(5), 0, ms(60)}, {15, ms(50), ms(20), 0, ms(100)}}},
	{"single80_20ms", []emuLine{{80, ms(20), ms(5), 0, ms(60)}}, []emuLine{{80, ms(20), ms(5), 0, ms(60)}}},
	{"single80_45ms", []emuLine{{80, ms(45), ms(15), 0, ms(60)}}, []emuLine{{80, ms(45), ms(15), 0, ms(60)}}},
	{"sym80_15ms", []emuLine{{80, ms(15), ms(1), 0, ms(60)}, {80, ms(15), ms(1), 0, ms(60)}}, []emuLine{{80, ms(15), ms(1), 0, ms(60)}, {80, ms(15), ms(1), 0, ms(60)}}},
	{"fast20j5_slow45j15", []emuLine{{80, ms(20), ms(5), 0, ms(60)}, {80, ms(45), ms(15), 0, ms(60)}}, []emuLine{{80, ms(20), ms(5), 0, ms(60)}, {80, ms(45), ms(15), 0, ms(60)}}},
	{"fast20j5_slow45j15_loss1pct", []emuLine{{80, ms(20), ms(5), .01, ms(60)}, {80, ms(45), ms(15), .01, ms(60)}}, []emuLine{{80, ms(20), ms(5), .01, ms(60)}, {80, ms(45), ms(15), .01, ms(60)}}},
}

// tcpInfo reads the congestion state of a gVisor TCP connection (gonet keeps the endpoint private).
// hopLat measures how long TCP segments take between two points of the rig, keyed by sequence (data) or ack number.
type hopLat struct {
	mu        sync.Mutex
	at        map[uint32]time.Time
	n         int
	sum, max  time.Duration
	reordered int
	lastKey   uint32
}

func newHopLat() *hopLat { return &hopLat{at: map[uint32]time.Time{}} }

func (h *hopLat) start(k uint32, now time.Time) {
	h.mu.Lock()
	if _, ok := h.at[k]; !ok {
		h.at[k] = now
	}
	if len(h.at) > 200000 {
		h.at = map[uint32]time.Time{}
	}
	h.mu.Unlock()
}

func (h *hopLat) end(k uint32, now time.Time) {
	h.mu.Lock()
	if t, ok := h.at[k]; ok {
		d := now.Sub(t)
		h.n++
		h.sum += d
		if d > h.max {
			h.max = d
		}
		delete(h.at, k)
	}
	if int32(k-h.lastKey) < 0 {
		h.reordered++
	} else {
		h.lastKey = k
	}
	h.mu.Unlock()
}

// take returns and resets the window: n, mean, max (ms) and packets that arrived behind a higher key.
func (h *hopLat) take() (int, float64, float64, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	mean := 0.
	if h.n > 0 {
		mean = float64(h.sum) / float64(h.n) / 1e6
	}
	n, mx, ro := h.n, float64(h.max)/1e6, h.reordered
	h.n, h.sum, h.max, h.reordered = 0, 0, 0, 0
	return n, mean, mx, ro
}

// tcpKeys returns the sequence number of a data segment, or the ack number of a pure ACK.
func tcpKeys(p []byte) (seq uint32, ack uint32, data bool, ok bool) {
	if len(p) < 40 || p[0]>>4 != 4 || p[9] != 6 {
		return
	}
	ihl := int(p[0]&15) * 4
	if len(p) < ihl+20 {
		return
	}
	doff := int(p[ihl+12]>>4) * 4
	total := int(p[2])<<8 | int(p[3])
	seq = uint32(p[ihl+4])<<24 | uint32(p[ihl+5])<<16 | uint32(p[ihl+6])<<8 | uint32(p[ihl+7])
	ack = uint32(p[ihl+8])<<24 | uint32(p[ihl+9])<<16 | uint32(p[ihl+10])<<8 | uint32(p[ihl+11])
	return seq, ack, total-ihl-doff > 0, true
}

func tcpInfo(c net.Conn) string {
	f := reflect.ValueOf(c).Elem().FieldByName("ep")
	if !f.IsValid() {
		return "no endpoint"
	}
	ep := reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Interface().(tcpip.Endpoint)
	var i tcpip.TCPInfoOption
	if err := ep.GetSockOpt(&i); err != nil {
		return err.String()
	}
	return fmt.Sprintf("cwnd=%d ssthresh=%d rtt=%v rttvar=%v rto=%v reorderSeen=%v ca=%v %s", i.SndCwnd, i.SndSsthresh, i.RTT.Round(time.Millisecond), i.RTTVar.Round(time.Millisecond), i.RTO.Round(time.Millisecond), i.ReorderSeen, i.CcState, sndInternals(ep))
}

// sndInternals reads gVisor's private tcp.Endpoint.snd.TCPSenderState via reflect (racy read, diagnostics only).
func sndInternals(ep tcpip.Endpoint) (out string) {
	defer func() {
		if r := recover(); r != nil {
			out = fmt.Sprint("snd?", r)
		}
	}()
	v := reflect.ValueOf(ep)
	for v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface {
		v = v.Elem()
	}
	sf := v.FieldByName("snd")
	if !sf.IsValid() {
		return "snd=none"
	}
	sp := reflect.NewAt(sf.Type(), unsafe.Pointer(sf.UnsafeAddr())).Elem()
	if sp.IsNil() {
		return "snd=nil"
	}
	st := sp.Elem().FieldByName("TCPSenderState")
	g := func(n string) int64 {
		f := st.FieldByName(n)
		switch f.Kind() {
		case reflect.Int, reflect.Int64:
			return f.Int()
		default:
			return int64(f.Uint())
		}
	}
	fr := st.FieldByName("FastRecovery")
	return fmt.Sprintf("out=%d sacked=%d sndWnd=%d inflightB=%d dupAcks=%d inFR=%v maxPayload=%d",
		g("Outstanding"), g("SackedOut"), g("SndWnd"), g("SndNxt")-g("SndUna"), g("DupAckCount"), fr.FieldByName("Active").Bool(), g("MaxPayloadSize"))
}

func envFloat(name string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(name), 64); err == nil {
		return v
	}
	return def
}

func TestEmuBond(t *testing.T) {
	if os.Getenv("GB_EMU") == "" {
		t.Skip("set GB_EMU=1 to run the end-to-end line emulation")
	}
	for _, tc := range emuCases {
		if f := os.Getenv("GB_CASE"); f != "" && !strings.Contains(tc.name, f) {
			continue
		}
		for _, dir := range []string{"upload", "download"} {
			tc, dir := tc, dir
			t.Run(tc.name+"/"+dir, func(t *testing.T) { emuRun(t, tc, dir == "download") })
		}
	}
}

func emuRun(t *testing.T, tc emuCase, download bool) {
	dataLat, ackLat := newHopLat(), newHopLat() // app->exit data, exit->app ACKs (upload test)
	var nAppTx, nInject, nExitTx, nDeliver atomic.Int64 // packets at each hop, per direction of the test
	secs := int(envFloat("GB_SECS", 10))
	lane := envFloat("GB_FASTLANE", 0)
	stripe := envFloat("GB_STRIPE", 0)
	key, session := make([]byte, 32), make([]byte, 16)
	rand.New(rand.NewSource(7)).Read(key)
	rand.New(rand.NewSource(8)).Read(session)

	// Two gVisor stacks, as the production netstack builds them.
	appDev, appNet, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("10.77.0.2")}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	exitDev, exitNet, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	defer appDev.Close()
	defer exitDev.Close()
	cc := os.Getenv("GB_CC")
	if cc == "" {
		cc = "cubic" // gVisor defaults to reno; the devices behind the bond run cubic or similar
	}
	for _, n := range []*netstack.Net{appNet, exitNet} {
		st, err := stackOf(n)
		if err != nil {
			t.Fatal(err)
		}
		opt := tcpip.CongestionControlOption(cc)
		if e := st.SetTransportProtocolOption(tcp.ProtocolNumber, &opt); e != nil {
			t.Fatalf("congestion control %q: %v", cc, e)
		}
	}
	js := envFloat("GB_JITTER_SCALE", 1)
	jsUp, jsDown := envFloat("GB_JITTER_UP", js), envFloat("GB_JITTER_DOWN", js) // client->server, server->client
	scale := func(l []emuLine, f float64) []emuLine {
		o := append([]emuLine(nil), l...)
		for i := range o {
			o[i].Jitter = time.Duration(float64(o[i].Jitter) * f)
		}
		return o
	}
	tc.up, tc.down = scale(tc.up, jsUp), scale(tc.down, jsDown)

	// Server: the real session engine on a real socket, driven the way edge/runtime_linux.go drives it.
	opts := bond.DefaultSessionOptions()
	initial := envFloat("GB_INITIAL", 1) // bonding_initial_rate_mbps; the example config uses 1
	opts.MTU, opts.InitialRate, opts.MaximumRate = 1280, initial, 100
	opts.FastLaneAbove, opts.StripeAbove = lane, stripe
	strict := os.Getenv("GB_STRICT") != ""
	opts.StrictDuplication = strict
	evidence := os.Getenv("GB_EVIDENCE") != ""
	opts.EvidenceHold = evidence
	opts.PolicySeed = envFloat("GB_SEED", 0)
	opts.RepairFastDup = os.Getenv("GB_FASTDUP") != ""
	opts.ShortStriped = os.Getenv("GB_SHORT") != ""
	failover := os.Getenv("GB_FAILOVER") != ""
	opts.FailoverReplay = failover
	engine, err := bond.NewSession(key, session, opts)
	if err != nil {
		t.Fatal(err)
	}
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	sock.SetReadBuffer(8 << 20)
	sock.SetWriteBuffer(8 << 20)
	defer sock.Close()
	var emu sync.Mutex
	write := func(d bond.Datagram) error { _, err := sock.WriteToUDPAddrPort(d.Frame, d.Endpoint); return err }
	inject := func(p []byte) error {
		nInject.Add(1)
		if seq, _, data, ok := tcpKeys(p); ok && data {
			dataLat.end(seq, time.Now())
		}
		_, err := exitDev.Write([][]byte{p}, 0); return err }
	stop := make(chan struct{})
	defer close(stop)
	wake := make(chan struct{}, 1)
	poke := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			k, from, err := sock.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			emu.Lock()
			engine.UDP(buf[:k], from, time.Now(), write)
			emu.Unlock()
			poke()
		}
	}()
	// The pump loop mirrors edge/runtime_linux.go: pump, then wait ceil((next-now)/1ms) milliseconds clamped to 0..2,
	// woken early by any socket or TUN event (the epoll wait). GB_SRV_SPIN=1 replaces the wait with polling, to show
	// what the timer granularity costs.
	go func() {
		next := time.Now()
		for {
			select {
			case <-stop:
				return
			default:
			}
			wait := int((time.Until(next) + time.Millisecond - 1) / time.Millisecond)
			if wait < 0 {
				wait = 0
			}
			if wait > 2 {
				wait = 2
			}
			if os.Getenv("GB_SRV_SPIN") != "" && wait == 1 {
				wait = 0
			}
			if wait > 0 {
				select {
				case <-wake:
				case <-time.After(time.Duration(wait) * time.Millisecond):
				}
			} else {
				select {
				case <-wake:
				default:
				}
			}
			emu.Lock()
			next, _ = engine.Pump(time.Now(), write, inject)
			emu.Unlock()
		}
	}()
	go func() {
		buf, sizes := make([]byte, 65535), make([]int, 1)
		for {
			k, err := exitDev.Read([][]byte{buf}, sizes, 0)
			if err != nil {
				return
			}
			if k == 1 {
				nExitTx.Add(1)
				if _, ack, data, ok := tcpKeys(buf[:sizes[0]]); ok && !data {
					ackLat.start(ack, time.Now())
				}
				emu.Lock()
				engine.TUN(append([]byte(nil), buf[:sizes[0]]...), time.Now())
				emu.Unlock()
				poke()
			}
		}
	}()

	// The lines.
	en := newEmuNet(t, sock.LocalAddr().(*net.UDPAddr).AddrPort(), tc.up, tc.down, key, session)
	if k := os.Getenv("GB_KILL"); k != "" { // "line:seconds": that line fails (all packets lost) after that many seconds
		var line int
		var at float64
		if _, err := fmt.Sscanf(k, "%d:%f", &line, &at); err == nil && line < len(en.up) {
			dir := os.Getenv("GB_KILL_DIR") // "up" or "down" kills one direction only (default both)
			time.AfterFunc(time.Duration(at*float64(time.Second)), func() {
				if dir != "down" {
					en.up[line].dead.Store(true)
				}
				if dir != "up" {
					en.down[line].dead.Store(true)
				}
			})
		}
	}
	defer en.close()

	// Client: the real bond client, uplinks on 127.0.0.1 and 127.0.0.2 so the emulator can tell the lines apart.
	pol := bond.PathPolicy{Role: bond.Primary, UploadMbps: 80, DownloadMbps: 80}
	var specs []uplink.Spec
	var pols []bond.PathPolicy
	for i := range tc.up {
		specs = append(specs, uplink.Spec{Addr: netip.MustParseAddr(fmt.Sprintf("127.0.0.%d", i+1)), Buffer: 8 << 20})
		pols = append(pols, pol)
	}
	c, err := client.New(client.Config{Key: key, Session: session, Server: en.front.LocalAddr().(*net.UDPAddr).AddrPort(),
		Uplinks:  specs,
		Policies: pols, MTU: 1280 + bond.Overhead + 24, InitialMbps: initial, MaxMbps: 100, StripeAbove: stripe, FastLaneAbove: lane, StrictDuplication: strict, EvidenceHold: evidence, PolicySeed: envFloat("GB_SEED", 0), HousekeepingInterval: time.Duration(envFloat("GB_HOUSE_US", 0)) * time.Microsecond, SendBatch: os.Getenv("GB_SENDMMSG") != "", RepairFastDup: os.Getenv("GB_FASTDUP") != "", ShortStriped: os.Getenv("GB_SHORT") != "", Failover: failover,
		Deliver: func(p []byte) {
			nDeliver.Add(1)
			if _, ack, data, ok := tcpKeys(p); ok && !data {
				ackLat.end(ack, time.Now())
			}
			 appDev.Write([][]byte{append([]byte(nil), p...)}, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	go func() {
		buf, sizes := make([]byte, 65535), make([]int, 1)
		for {
			k, err := appDev.Read([][]byte{buf}, sizes, 0)
			if err != nil {
				return
			}
			if k == 1 {
				nAppTx.Add(1)
				if seq, _, data, ok := tcpKeys(buf[:sizes[0]]); ok && data {
					dataLat.start(seq, time.Now())
				}
				for !c.Send(append([]byte(nil), buf[:sizes[0]]...), "emu-tcp", 5*time.Second) {
					time.Sleep(200 * time.Microsecond)
				}
			}
		}
	}()
	for deadline := time.Now().Add(15 * time.Second); c.Snapshot().Ready < len(tc.up); {
		if time.Now().After(deadline) {
			t.Fatalf("lines never became ready: %+v", c.Snapshot().Paths)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)

	// The TCP flow: the sender pushes as fast as TCP allows for secs seconds; the receiver counts per second.
	ln, err := exitNet.ListenTCPAddrPort(netip.MustParseAddrPort("203.0.113.9:5201"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var got atomic.Int64
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	app, err := appNet.DialContextTCPAddrPort(ctx, netip.MustParseAddrPort("203.0.113.9:5201"))
	if err != nil {
		t.Fatal(err)
	}
	exit := <-accepted
	sender, receiver := net.Conn(app), net.Conn(exit)
	if download {
		sender, receiver = exit, app
	}
	go func() {
		chunk := make([]byte, 64<<10)
		end := time.Now().Add(time.Duration(secs) * time.Second)
		for time.Now().Before(end) {
			if _, err := sender.Write(chunk); err != nil {
				return
			}
		}
		sender.Close()
	}()
	go func() {
		buf := make([]byte, 64<<10)
		for {
			k, err := receiver.Read(buf)
			got.Add(int64(k))
			if err != nil {
				if err != io.EOF {
					return
				}
				return
			}
		}
	}()
	var rates []float64
	var hop [4]int64
	last := int64(0)
	for i := 0; i < secs; i++ {
		time.Sleep(time.Second)
		now := got.Load()
		rates = append(rates, float64(now-last)*8/1e6)
		last = now
		if os.Getenv("GB_TRACE") != "" {
			a, b, c2, d := nAppTx.Load(), nInject.Load(), nExitTx.Load(), nDeliver.Load()
			fmt.Printf("      t=%2ds %6.1f Mbit/s  pkts/s: appTx=%d serverInject=%d exitTx=%d clientDeliver=%d | sender: %s\n", i+1, rates[len(rates)-1], a-hop[0], b-hop[1], c2-hop[2], d-hop[3], tcpInfo(sender))
			hop = [4]int64{a, b, c2, d}
			dn, dm, dx, dr := dataLat.take()
			an, am, ax, ar := ackLat.take()
			fmt.Printf("         latency: data app->exit n=%d mean=%.1fms max=%.1fms behind=%d | ack exit->app n=%d mean=%.1fms max=%.1fms behind=%d\n", dn, dm, dx, dr, an, am, ax, ar)
			if os.Getenv("GB_TRACE") == "paths" {
				sn := c.Snapshot()
				line := fmt.Sprintf("         client queued=%d", sn.Queue.QueuedPackets)
				for pi, p := range sn.Paths {
					line += fmt.Sprintf(" | p%d ready=%v suspect=%v rtt=%.0fms rate=%v window=%v inflight=%v", pi, p.Ready, p.Suspect, p.RTTMilliseconds, p.Budget["rate_mbps"], p.Budget["window_bytes"], p.Budget["inflight_bytes"])
				}
				fmt.Println(line)
				emu.Lock()
				sp := engine.Sender.Paths(time.Now())
				tq := engine.Transmit.Stats()
				emu.Unlock()
				sl := fmt.Sprintf("         server queued=%d", tq.QueuedPackets)
				for pi, p := range sp {
					sl += fmt.Sprintf(" | s%d ready=%v suspect=%v rtt=%.0fms inflight=%v window=%v", pi, p.Ready, p.Suspect, p.RTTMilliseconds, p.Budget["inflight_bytes"], p.Budget["window_bytes"])
				}
				fmt.Println(sl)
			}
		}
	}
	total := float64(got.Load()) * 8 / 1e6 / float64(secs)
	fmt.Printf("\n=== %s %s lane=%.0f stripe=%.0f cc=%s jitter up x%.1f down x%.1f: %.1f Mbit/s mean; per second %.1f\n", tc.name, map[bool]string{false: "upload", true: "download"}[download], lane, stripe, cc, jsUp, jsDown, total, rates)
	for i := range en.up {
		fmt.Printf("    line %d up: sent %d dropQueue %d dropRandom %d maxQueue %.1fms | down: sent %d dropQueue %d dropRandom %d maxQueue %.1fms\n", i,
			en.up[i].sent.Load(), en.up[i].dropQ.Load(), en.up[i].dropR.Load(), float64(en.up[i].maxBack.Load())/1000,
			en.down[i].sent.Load(), en.down[i].dropQ.Load(), en.down[i].dropR.Load(), float64(en.down[i].maxBack.Load())/1000)
	}
	emu.Lock()
	srvRecv, srvReorder, srvSend := engine.Receiver.Stats(), engine.Receiver.ReorderStats(), engine.Sender.Stats()
	emu.Unlock()
	snap := c.Snapshot()
	sndStack := func(n *netstack.Net) string {
		st, err := stackOf(n)
		if err != nil {
			return err.Error()
		}
		x := st.Stats().TCP
		return fmt.Sprintf("retransmits=%d fastRetransmit=%d timeouts=%d slowStartRetx=%d sackRecovery=%d fastRecovery=%d tlp=%d dsack=%d spuriousRecovery=%d",
			x.Retransmits.Value(), x.FastRetransmit.Value(), x.Timeouts.Value(), x.SlowStartRetransmits.Value(), x.SACKRecovery.Value(), x.FastRecovery.Value(), x.TLPRecovery.Value(), x.SegmentsAckedWithDSACK.Value(), x.SpuriousRecovery.Value())
	}
	if download {
		fmt.Printf("    TCP sender (exit): %s\n", sndStack(exitNet))
	} else {
		fmt.Printf("    TCP sender (app):  %s\n", sndStack(appNet))
	}
	fmt.Printf("    client reorder: timeout=%.1fms udp=%.1fms delivered=%d late=%d skipped=%d deadlineFlushes=%d dups=%d\n", snap.Reorder.TimeoutMS, snap.Reorder.UDPTimeoutMS, snap.Reorder.Delivered, snap.Reorder.Late, snap.Reorder.Skipped, snap.Reorder.DeadlineFlushes, snap.Reorder.Duplicates)
	fmt.Printf("    server reorder: timeout=%.1fms udp=%.1fms delivered=%d late=%d skipped=%d lost=%d deadlineFlushes=%d dups=%d | recv dataReordered=%d over5ms=%d over20ms=%d max=%.1fms\n", srvReorder.TimeoutMS, srvReorder.UDPTimeoutMS, srvReorder.Delivered, srvReorder.Late, srvReorder.Skipped, srvReorder.Lost, srvReorder.DeadlineFlushes, srvReorder.Duplicates, srvRecv.DataReordered, srvRecv.DataReorderedOver5ms, srvRecv.DataReorderedOver20ms, srvRecv.DataReorderMaxMS)
	fmt.Printf("    late distance (numbers behind cursor) 1:%d 2:%d 3:%d 4-7:%d 8-15:%d 16-63:%d 64+:%d\n", bond.LateDistSnapshot()[1], bond.LateDistSnapshot()[2], bond.LateDistSnapshot()[3], bond.LateDistSnapshot()[4], bond.LateDistSnapshot()[5], bond.LateDistSnapshot()[6], bond.LateDistSnapshot()[7])
	fmt.Printf("    server sender: payload=%d copies=%d lanePackets=%d laneSwitches=%d laneFull=%d bulkDup=%d striped=%d parity=%d sackLost=%d resent=%d expired(queue)=see below\n", srvSend.PayloadPackets, srvSend.Copies, srvSend.LanePackets, srvSend.LaneSwitches, srvSend.LaneFull, srvSend.BulkDuplicates, srvSend.StripedPackets, srvSend.ParitySent, srvSend.SackLost, srvSend.SackResent)
	fmt.Printf("    client sender: payload=%d copies=%d lanePackets=%d laneSwitches=%d laneFull=%d bulkDup=%d striped=%d parity=%d sackLost=%d resent=%d\n", snap.Sender.PayloadPackets, snap.Sender.Copies, snap.Sender.LanePackets, snap.Sender.LaneSwitches, snap.Sender.LaneFull, snap.Sender.BulkDuplicates, snap.Sender.StripedPackets, snap.Sender.ParitySent, snap.Sender.SackLost, snap.Sender.SackResent)
	en.skewReport()
	emu.Lock()
	tq := engine.Transmit.Stats()
	srvPaths := engine.Sender.Paths(time.Now())
	emu.Unlock()
	fmt.Printf("    server queue: admitted=%d completed=%d expired=%d expiredInWait=%d rejected=%d evictedBulk=%d codelDropped=%d peakPackets=%d queued=%d\n", tq.Admitted, tq.Completed, tq.Expired, tq.ExpiredInWait, tq.Rejected, tq.EvictedBulk, tq.CoDelDropped, tq.PeakPackets, tq.QueuedPackets)
	for i, p := range srvPaths {
		b := p.Budget
		fmt.Printf("    server path %d: rtt=%.1fms | budget rate=%v deliveryRate=%v window=%v inflight=%v queueDelay=%v startup=%v appLimited=%v pacingWait=%v sackLost=%v tailLost=%v backoffs=%v delayBackoffs=%v acked=%v sent=%v\n", i,
			p.RTTMilliseconds, b["rate_mbps"], b["delivery_rate_mbps"], b["window_bytes"], b["inflight_bytes"], b["queue_delay_ms"], b["startup"], b["app_limited"], b["pacing_wait_ratio"], b["sack_lost"], b["tail_lost"], b["backoffs"], b["delay_backoffs"], b["acked_packets"], b["sent_packets"])
	}
	q := snap.Queue
	fmt.Printf("    client queue: admitted=%d completed=%d expired=%d expiredInWait=%d rejected=%d evictedBulk=%d codelDropped=%d peakPackets=%d queued=%d\n", q.Admitted, q.Completed, q.Expired, q.ExpiredInWait, q.Rejected, q.EvictedBulk, q.CoDelDropped, q.PeakPackets, q.QueuedPackets)
	for i, p := range snap.Paths {
		b := p.Budget
		fmt.Printf("    client path %d: rtt=%.1fms jitter=%.1fms | budget rate=%v deliveryRate=%v window=%v inflight=%v queueDelay=%v startup=%v appLimited=%v pacingWait=%v sackLost=%v tailLost=%v backoffs=%v delayBackoffs=%v congestionEpochs=%v lateCopies=%v firstWins=%v\n", i,
			p.RTTMilliseconds, p.JitterMilliseconds, b["rate_mbps"], b["delivery_rate_mbps"], b["window_bytes"], b["inflight_bytes"], b["queue_delay_ms"], b["startup"], b["app_limited"], b["pacing_wait_ratio"], b["sack_lost"], b["tail_lost"], b["backoffs"], b["delay_backoffs"], b["congestion_epochs"], b["late_copies"], b["first_wins"])
	}
}

// TestEmuTCPOnly is the control: the same two gVisor TCP endpoints joined directly (no bond) through a path where a
// fraction of packets (GB_LATE) takes a longer route, like the second line's copy winning a race. It shows how much
// reordering the endpoints themselves tolerate before throughput falls.
func TestEmuTCPOnly(t *testing.T) {
	if os.Getenv("GB_EMU") == "" {
		t.Skip("set GB_EMU=1")
	}
	for _, late := range []float64{0, .01, .03, .10, .30} {
		for _, rack := range []bool{true, false} {
			t.Run(fmt.Sprintf("late%.0fpct_rack%v", late*100, rack), func(t *testing.T) { emuTCPOnly(t, late, rack) })
		}
	}
}

func emuTCPOnly(t *testing.T, late float64, rack bool) {
	appDev, appNet, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("10.77.0.2")}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	exitDev, exitNet, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	defer appDev.Close()
	defer exitDev.Close()
	for _, n := range []*netstack.Net{appNet, exitNet} {
		st, _ := stackOf(n)
		cc := tcpip.CongestionControlOption("cubic")
		st.SetTransportProtocolOption(tcp.ProtocolNumber, &cc)
		if !rack {
			rec := tcpip.TCPRecovery(0)
			st.SetTransportProtocolOption(tcp.ProtocolNumber, &rec)
		}
	}
	rng := rand.New(rand.NewSource(1))
	var rmu sync.Mutex
	mk := func(dst interface {
		Write([][]byte, int) (int, error)
	}) func([]byte) {
		fast := newShaper(emuLine{Mbps: 80, Delay: ms(20), Queue: ms(100)}, func(p []byte) { dst.Write([][]byte{p}, 0) })
		slow := newShaper(emuLine{Mbps: 80, Delay: ms(45), Queue: ms(100)}, func(p []byte) { dst.Write([][]byte{p}, 0) })
		return func(p []byte) {
			rmu.Lock()
			l := rng.Float64() < late
			rmu.Unlock()
			if l {
				slow.in(p)
			} else {
				fast.in(p)
			}
		}
	}
	toExit, toApp := mk(exitDev), mk(appDev)
	pump := func(d interface {
		Read([][]byte, []int, int) (int, error)
	}, out func([]byte)) {
		buf, sizes := make([]byte, 65535), make([]int, 1)
		for {
			k, err := d.Read([][]byte{buf}, sizes, 0)
			if err != nil {
				return
			}
			if k == 1 {
				out(append([]byte(nil), buf[:sizes[0]]...))
			}
		}
	}
	go pump(appDev, toExit)
	go pump(exitDev, toApp)
	ln, _ := exitNet.ListenTCPAddrPort(netip.MustParseAddrPort("203.0.113.9:5201"))
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			acc <- c
		}
	}()
	app, err := appNet.DialContextTCPAddrPort(context.Background(), netip.MustParseAddrPort("203.0.113.9:5201"))
	if err != nil {
		t.Fatal(err)
	}
	exit := <-acc
	go func() {
		chunk := make([]byte, 64<<10)
		end := time.Now().Add(8 * time.Second)
		for time.Now().Before(end) {
			if _, err := app.Write(chunk); err != nil {
				return
			}
		}
		app.Close()
	}()
	var got atomic.Int64
	go func() {
		buf := make([]byte, 64<<10)
		for {
			k, err := exit.Read(buf)
			got.Add(int64(k))
			if err != nil {
				return
			}
		}
	}()
	var rates []float64
	var last int64
	for i := 0; i < 8; i++ {
		time.Sleep(time.Second)
		n := got.Load()
		rates = append(rates, float64(n-last)*8/1e6)
		last = n
	}
	fmt.Printf("=== TCP only, %.0f%% of packets 25ms late, RACK=%v: %.1f Mbit/s mean; per second %.1f | %s\n", late*100, rack, float64(got.Load())*8/1e6/8, rates, tcpInfo(app))
}

// skewReport prints how far apart in time the two copies of each data packet left the client (line 1 minus line 0).
func (n *emuNet) skewReport() {
	if n.seen == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	var d []float64
	only0, only1, total := 0, 0, 0
	for _, at := range n.seen {
		total++
		switch {
		case at[0].IsZero():
			only1++
		case at[1].IsZero():
			only0++
		default:
			d = append(d, float64(at[1].Sub(at[0]))/1e6)
		}
	}
	sort.Float64s(d)
	pct := func(q float64) float64 {
		if len(d) == 0 {
			return 0
		}
		return d[int(q*float64(len(d)-1))]
	}
	over := func(th float64) int {
		c := 0
		for _, v := range d {
			if v < -th {
				c++
			}
		}
		return c
	}
	fmt.Printf("    copy skew (line1 send time - line0 send time, ms): packets=%d both=%d only line0=%d only line1=%d | p1=%.2f p50=%.2f p99=%.2f p99.9=%.2f min=%.2f max=%.2f | line0 sent >5ms later than line1: %d, >15ms: %d, >25ms: %d\n",
		total, len(d), only0, only1, pct(.01), pct(.5), pct(.99), pct(.999), pct(0), pct(1), over(5), over(15), over(25))
}
