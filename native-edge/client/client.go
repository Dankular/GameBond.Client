// Package client is the Go client run loop: one pinned UDP socket per uplink,
// the GB03 client Receiver and Sender, a bounded transmit queue, and a single
// goroutine that owns all protocol state. Callers feed packets in with Send and
// get delivered packets from the Deliver callback.
package client

import (
	"context"
	"errors"
	"fmt"
	"gamebond.local/nativeedge/hrclock"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/carrier"
	"gamebond.local/nativeedge/uplink"
	"github.com/Dankular/GameBond.Core/bond"
)

// spinWindow is how close to the next paced release the loop stops sleeping.
const spinWindow = time.Millisecond

type Config struct {
	Key, Session []byte
	Server       netip.AddrPort
	Uplinks      []uplink.Spec
	// Available parks initially offline slots; nil means all are available.
	Available []bool
	// OpenVirtual opens an uplink whose Spec.Virtual is set: a userspace line
	// such as a PPPoE session. It must return a socket that survives the line
	// reconnecting. Nil means virtual uplinks are refused.
	OpenVirtual func(id string) (uplink.Conn, error)
	// Policies has one entry per uplink; nil means no LINK_POLICY is sent.
	Policies []bond.PathPolicy
	// Groups places uplinks into scheduling groups and binds traffic classes to them
	// (client side only). Zero value keeps today's role-based behaviour.
	Groups GroupConfig
	// GroupApplier overrides how Groups reach the sender (tests); nil uses the sender's own methods.
	GroupApplier func(sender any, g GroupConfig, uplinks int) error
	MTU          int  // 0 means 1400
	Discover     bool // per-path MTU discovery
	Failover     bool // suspect-path tracking and replay
	FlowPinning  bool // pin bulk flows to one path with fast reroute
	// StripeAbove is the sustained Mbit/s above which a bulk flow is striped, not duplicated.
	StripeAbove float64
	// FastLaneAbove is the sustained Mbit/s above which a bulk flow rides the best line alone with parity as the
	// other line's reserve, instead of being duplicated on both (0 = off). First-packet-wins is unchanged.
	FastLaneAbove float64
	// StrictDuplication holds a duplicated bulk packet until its second copy fits on another line (see bond.Sender.SetStrictDuplication). Off by default.
	StrictDuplication bool
	// EvidenceHold makes TCP wait behind a hole for its twin on the other line and release it once every active line has
	// delivered past it (see bond.Reorder.PushVia). Off by default.
	EvidenceHold bool
	// PolicySeed starts each path budget at this fraction of its link policy rate (0 = off, 0.5 recommended).
	PolicySeed float64
	// HousekeepingInterval limits how often the loop runs its timers, receiver tick and sender maintenance. Zero runs
	// them on every pass, which on a fast line spins the loop; 250us keeps them far finer than the 1 ms wake while
	// freeing CPU for the data path (measured +14% at the CPU ceiling in the rig).
	HousekeepingInterval time.Duration
	// SendBatch sends plain UDP uplink frames with one sendmmsg call per uplink per loop pass instead of one write per
	// frame (Linux only; other platforms ignore it). Frames wait at most until the end of the pass.
	SendBatch bool
	// RepairFastDup sends each repair request and resend twice so one lost one does not cost a round trip.
	RepairFastDup bool
	// ShortStriped advertises the 16-byte striped header; it is used once the server advertises it too.
	ShortStriped bool
	// ECN enables RFC 6040 outer-header ECN on raw UDP uplinks. Support is
	// advertised in the existing version exchange; legacy exits receive no ECT.
	ECN bool
	// ParityRowsMin and ParityRowsMax bound the adaptive Reed-Solomon parity rows per group
	// of 8 packets (1 row = 12.5%, 3 rows = 37.5%); zero means 1 and 3.
	ParityRowsMin, ParityRowsMax int
	// InitialMbps and MaxMbps seed the per-uplink congestion budget.
	InitialMbps, MaxMbps float64
	QueuePackets         int // 0 means 40000
	QueueBytes           int // 0 means 64 MiB
	// Deliver receives each payload the server sends, in reordered sequence; it runs on a dedicated delivery
	// goroutine, so it may block briefly but must not be shared with the loop.
	Deliver func(payload []byte)
	// Outer, when set, wraps every usable uplink in a carrier.Socket: after
	// FallbackAfter seconds without authenticated UDP the path moves to a
	// stream carrier and tries UDP again every RecoveryInterval.
	Outer *carrier.Settings
	// QoS enables adaptive duplication of tagged traffic (nil: off, as a
	// client built without adaptive_qos settings).
	QoS *bond.QoSSettings
	// LossTracking sends replicated packets as DATA_COPY (config loss_tracking).
	LossTracking bool
	// LabMode disables adaptive loss protection and jitter-based reordering.
	LabMode bool
	// CompactFrames sends payload frames in the 30-byte wire form (config compact_frames). Peers always accept both.
	CompactFrames bool
	// DelayControl cuts a path's bulk rate when a standing queue builds (config delay_control).
	DelayControl bool
	// LastResort lists exits that carry traffic only when no other exit is ready. They lose every preference
	// contest (failover target, flow assignment, the gateway-role pull-back), and the client leaves one as soon as
	// another exit has been ready for a few seconds.
	LastResort []netip.Addr
	// Backups are standby exit servers tried, in order, when Server stops answering (see failover.go).
	// They cannot be combined with Outer.
	Backups []netip.AddrPort
	// ExitCapacityMbps is the configured maximum egress capacity of Server; zero means unknown.
	ExitCapacityMbps float64
	// BackupCapacitiesMbps aligns with Backups; zero entries mean unknown.
	BackupCapacitiesMbps []float64
	// ExitHopCount is the measured route length to Server; zero means unknown.
	ExitHopCount int
	// BackupHopCounts aligns with Backups; zero entries mean unknown.
	BackupHopCounts []int
	// ExitFlowBalance pins each IP flow to one healthy exit. The exits must accept
	// the same client session and tunnel address; ordinary failover remains the fallback.
	ExitFlowBalance bool
	// FailoverAfter is how long the active server may be silent before the slow failover path may move to a standby; 0 means 1 s. The fast path adapts below it.
	FailoverAfter time.Duration
	// AutoBestExit moves to a better standby exit, using configured capacity and measured RTT when both
	// are known, and picks the best available one when failing over.
	AutoBestExit bool
	// OnSwitch is called on the loop goroutine after the active server changed.
	OnSwitch func(from, to netip.AddrPort, reason string)
	// OnProvisioning is called on the loop goroutine when the active exit's
	// authenticated topology assignment changes. Hand values to a nonblocking
	// owner when applying the client gVisor link can take time.
	OnProvisioning func(*bond.GatewayProvisioning)
	// OnDeafRecycle is called on the loop goroutine when an uplink that has a link and an address but has
	// received nothing for DeafRecycleAfter was moved to a fresh source port.
	OnDeafRecycle func(uplink int, silent time.Duration)
}

type inbound struct {
	local    int
	frame    []byte
	endpoint netip.AddrPort
	rx       *carrier.Received // set when the datagram came through a carrier socket
	outerECN byte
	hasECN   bool
}

type Client struct {
	cfg         Config
	batch       *sendBatcher // non-nil only inside Run with Config.SendBatch
	recv        *bond.Receiver
	sender      *bond.Sender
	queue       *bond.TransmitQueue
	qos         *bond.AdaptiveQoS
	conns       []uplink.Conn
	ecnConns    []bool
	socks       []*carrier.Socket // nil entry: plain UDP
	lastRec     []time.Time
	lastRx      []time.Time // last frame of any kind from each uplink's socket; zero until the first one
	lastRecycle []time.Time
	forceRebind map[int]bool
	loop        LoopStats
	incoming    chan inbound
	submit      chan bond.QueuedPacket
	policies    chan []bond.PathPolicy
	hints       chan pathHintMsg
	stripe      chan float64 // runtime stripe threshold changes, applied by the loop
	once        sync.Once
	mu          sync.Mutex
	snapshot    Snapshot
	specs       []uplink.Spec
	avail       []bool
	rebind      chan rebindRequest
	runCtx      context.Context
	done        chan struct{}
	// beat is the wall time (UnixNano) of the engine loop's last pass. The loop wakes every millisecond, so a beat
	// that stops moving means the loop is blocked: see LoopBeat and the hang watchdog in cmd/client.
	beat atomic.Int64
	// deliverBegin is the wall time (UnixNano) the delivery goroutine started its current Deliver call; 0 while idle.
	// One goroutine hands every inbound packet to the LAN and the stack, so a Deliver that never returns silences the
	// whole inbound side while the engine loop (BFD, probes, status) keeps beating: see DeliverBeat.
	deliverBegin     atomic.Int64
	rebinds          uint64
	serverPtr        atomic.Pointer[netip.AddrPort]
	fo               failoverState
	flows            *flowRouteTable // loop-goroutine owned; nil unless exit flow balancing is enabled
	flowExits        []flowExit      // scratch slice reused by the loop while selecting exits
	flowLastExpire   time.Time
	outageDir        string                    // guarded by mu
	provisioningLast *bond.GatewayProvisioning // loop goroutine owned
}

// Snapshot is a copy of the loop's counters, safe to read from any goroutine.
// LoopStats counts slow work inside the client loop (milliseconds).
type LoopStats struct {
	Iterations, BusyOver5, BusyOver20      uint64
	BusyMaxMS                              float64
	Delivered, DeliverOver2, DeliverOver10 uint64
	DeliverDropped                         uint64 // delivery queue full: the consumer (netstack pipe) fell behind
	DeliverMaxMS                           float64
}

type Snapshot struct {
	Ready    int
	Uplinks  int
	Receiver bond.ReceiverStats
	Sender   bond.SenderStats
	Reorder  bond.ReorderStats
	// Loop times how long the single protocol loop is busy per wakeup and how
	// long handing a packet to the device takes; anything slow here delays every packet.
	Loop     LoopStats
	Queue    bond.TransmitQueueStats
	Paths    []bond.PathSnapshot
	Rejected uint64
	// Rebinds counts uplinks rebound by UpdateUplinks (Python path_rebinds).
	Rebinds uint64
	// Carrier has one entry per uplink; Mode is empty for a plain UDP uplink.
	Carrier []carrier.Stats
	// QoS is AdaptiveQoS.Stats; nil when adaptive QoS is not configured.
	QoS map[string]any
	// Outages is the timestamped journal of line failures and full outages.
	Outages bond.OutageSummary
	// ClientVersion is this build's commit; ServerVersion is what the server reported (empty
	// until it answers, or forever for a server built before the version frames).
	ClientVersion, ServerVersion string
	// ServerState is what the server announced ("updating" just before a planned restart).
	ServerState string
	// Provisioning is the active exit's authenticated gateway and link assignment.
	Provisioning *bond.GatewayProvisioning
	// Exit describes the exit servers and failovers.
	Exit ExitStatus
}

var ErrConfig = errors.New("client: invalid configuration")

// New opens the uplink sockets and builds the protocol state. Nothing is sent
// until Run.
func New(cfg Config) (*Client, error) {
	if len(cfg.Uplinks) == 0 || len(cfg.Uplinks) > 8 || !cfg.Server.IsValid() || cfg.Deliver == nil {
		return nil, ErrConfig
	}
	if cfg.Policies != nil && len(cfg.Policies) != len(cfg.Uplinks) {
		return nil, fmt.Errorf("%w: %d policies for %d uplinks", ErrConfig, len(cfg.Policies), len(cfg.Uplinks))
	}
	if cfg.Available != nil && len(cfg.Available) != len(cfg.Uplinks) {
		return nil, ErrConfig
	}
	if cfg.MTU == 0 {
		cfg.MTU = 1400
	}
	if cfg.QueuePackets == 0 {
		cfg.QueuePackets = 40000
	}
	if cfg.QueueBytes == 0 {
		cfg.QueueBytes = 64 << 20
	}
	if cfg.InitialMbps == 0 {
		cfg.InitialMbps = 10
	}
	if cfg.MaxMbps == 0 {
		cfg.MaxMbps = 100
	}
	if len(cfg.Backups) > 0 {
		if cfg.Outer != nil {
			return nil, fmt.Errorf("%w: backup exit servers cannot be combined with the stream carrier", ErrConfig)
		}
		for _, b := range cfg.Backups {
			if !b.IsValid() || !b.Addr().Is4() || b == cfg.Server {
				return nil, fmt.Errorf("%w: invalid backup server %v", ErrConfig, b)
			}
		}
	}
	if cfg.ExitFlowBalance && len(cfg.Backups) == 0 {
		return nil, fmt.Errorf("%w: exit flow balancing requires at least one backup exit", ErrConfig)
	}
	c := &Client{cfg: cfg, incoming: make(chan inbound, 1024), submit: make(chan bond.QueuedPacket, 4096), policies: make(chan []bond.PathPolicy, 4), hints: make(chan pathHintMsg, 16), stripe: make(chan float64, 4), rebind: make(chan rebindRequest), done: make(chan struct{}), specs: append([]uplink.Spec(nil), cfg.Uplinks...)}
	c.ecnConns = make([]bool, len(cfg.Uplinks))
	now := hrclock.Now()
	c.initFailover(now)
	for i, spec := range cfg.Uplinks {
		live := cfg.Available == nil || cfg.Available[i]
		spec.DontFragment = cfg.Discover
		if !live {
			spec = uplink.Spec{Addr: netip.MustParseAddr("127.0.0.1")}
		}
		conn, err := c.openUplink(spec)
		if err != nil {
			c.closeConns()
			return nil, fmt.Errorf("uplink %d: %w", i, err)
		}
		c.conns = append(c.conns, conn)
		var sock *carrier.Socket
		if live && cfg.Outer != nil && spec.Virtual == "" && spec.Addr.IsValid() && !spec.Addr.IsUnspecified() {
			sock, err = carrier.NewSocket(udpOf(conn), net.UDPAddrFromAddrPort(cfg.Server), cfg.Key, cfg.Session, *cfg.Outer, uplink.Control(spec))
			if err != nil {
				c.closeConns()
				return nil, fmt.Errorf("uplink %d carrier: %w", i, err)
			}
		}
		c.socks = append(c.socks, sock)
		if cfg.ECN && sock == nil && udpOf(conn) != nil {
			if err := enableECNReceive(udpOf(conn)); err != nil {
				c.closeConns()
				return nil, fmt.Errorf("uplink %d ECN receive metadata: %w", i, err)
			}
			c.ecnConns[i] = true
		}
		c.avail = append(c.avail, live)
		c.lastRec = append(c.lastRec, time.Time{})
		c.lastRx = append(c.lastRx, time.Time{})
		c.lastRecycle = append(c.lastRecycle, time.Time{})
	}
	st, err := c.buildStack(cfg.Server, now, false)
	if err != nil {
		c.closeConns()
		return nil, err
	}
	c.adopt(st)
	return c, nil
}

// udpOf returns the kernel UDP socket behind an uplink, or nil when the uplink
// is a userspace one (PPPoE). ECN/DSCP marking, sendmmsg batching and the
// stream carrier need the kernel socket and are skipped for userspace lines.
func udpOf(conn uplink.Conn) *net.UDPConn {
	u, _ := conn.(*net.UDPConn)
	return u
}

func udpConns(conns []uplink.Conn) []*net.UDPConn {
	out := make([]*net.UDPConn, len(conns))
	for i, conn := range conns {
		out[i] = udpOf(conn)
	}
	return out
}

// openUplink opens a spec: a kernel socket, or a userspace line named by
// spec.Virtual through Config.OpenVirtual.
func (c *Client) openUplink(spec uplink.Spec) (uplink.Conn, error) {
	if spec.Virtual != "" {
		if c.cfg.OpenVirtual == nil {
			return nil, fmt.Errorf("%w: uplink %q is a userspace line but no OpenVirtual is configured", ErrConfig, spec.Virtual)
		}
		return c.cfg.OpenVirtual(spec.Virtual)
	}
	return uplink.OpenConn(spec)
}

func (c *Client) closeConns() {
	for _, s := range c.socks {
		if s != nil {
			s.Close()
		}
	}
	for _, conn := range c.conns {
		conn.Close()
	}
}

// Send queues a payload for the server. It never blocks: false means the
// submission buffer is full and the packet was dropped.
func (c *Client) Send(payload []byte, flow string, ttl time.Duration) bool {
	return c.Submit(bond.QueuedPacket{Payload: payload, Flow: flow, Expires: hrclock.Now().Add(ttl)})
}

// Submit queues a fully described packet (priority, replication, tag, expiry).
func (c *Client) Submit(p bond.QueuedPacket) bool {
	p.Payload = append([]byte(nil), p.Payload...)
	select {
	case c.submit <- p:
		return true
	default:
		c.mu.Lock()
		c.snapshot.Rejected++
		c.mu.Unlock()
		return false
	}
}

// OpenOutageLog starts the durable, size-capped outage log in dir (see bond.OpenOutageLog).
func (c *Client) OpenOutageLog(dir string) error {
	c.mu.Lock()
	c.outageDir = dir
	c.mu.Unlock()
	return c.receiver().OpenOutageLog(dir)
}

// NoteComponent journals a driver, adapter or process state change; polling it with an
// unchanged state records nothing. NoteComponentError journals error-counter growth.
func (c *Client) NoteComponent(source string, ok bool, note string) {
	c.receiver().NoteComponent(source, ok, note)
}
func (c *Client) NoteComponentError(source, note string) {
	c.receiver().NoteComponentError(source, note)
}

// CloseOutageLog flushes and stops the durable outage log.
func (c *Client) CloseOutageLog() {
	c.mu.Lock()
	c.outageDir = ""
	c.mu.Unlock()
	c.receiver().CloseOutageLog()
}

func (c *Client) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshot
}

func (c *Client) write(d bond.Datagram) error {
	if d.Local < 0 || d.Local >= len(c.conns) {
		return fmt.Errorf("client: datagram for unknown uplink %d", d.Local)
	}
	if s := c.socks[d.Local]; s != nil {
		var err error
		if d.DirectUDP {
			err = s.SendUDPProbe(d.Frame)
		} else {
			err = s.Send(d.Frame)
		}
		if errors.Is(err, carrier.ErrWouldBlock) {
			return nil // reconnecting or queue full: dropped and counted by the carrier
		}
		return err
	}
	if d.Local < len(c.ecnConns) && c.ecnConns[d.Local] {
		return writeUDPWithECN(udpOf(c.conns[d.Local]), d.Frame, d.Endpoint, d.TrafficClass)
	}
	if dscp := d.TrafficClass & 0xfc; dscp != 0 && udpOf(c.conns[d.Local]) != nil {
		return writeUDPWithDSCP(udpOf(c.conns[d.Local]), d.Frame, d.Endpoint, dscp)
	}
	if c.batch != nil {
		if queued, err := c.batch.add(d.Local, d.Frame, d.Endpoint); queued || err != nil {
			return err
		}
	}
	_, err := c.conns[d.Local].WriteToUDPAddrPort(d.Frame, d.Endpoint)
	return err
}

// DeliverBeat is when the Deliver call now in progress began; zero when delivery is idle. A value that stays old means
// the consumer of delivered packets is blocked. Safe from any goroutine.
func (c *Client) DeliverBeat() time.Time {
	n := c.deliverBegin.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// LoopBeat is when the engine loop last completed a wake-up pass; zero before Run starts. Safe from any goroutine.
func (c *Client) LoopBeat() time.Time {
	n := c.beat.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// Run drives the protocol until ctx ends, then closes the sockets.
func (c *Client) Run(ctx context.Context) error {
	defer c.closeConns()
	c.runCtx = ctx
	defer close(c.done)
	for i := range c.conns {
		c.startReader(ctx, i, c.conns[i], c.socks[i])
	}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	closed := make(chan time.Time) // always ready: used to poll instead of sleeping
	close(closed)
	nextBulk := hrclock.Now()
	lastSnap := time.Time{}
	var lastHouse time.Time
	if c.cfg.SendBatch {
		c.batch = newSendBatcher(udpConns(c.conns))
	}
	// Delivery runs on its own goroutine: handing a packet to the application
	// side can block (a full pipe to the netstack), and the loop must keep
	// reading the uplinks, pacing and answering feedback meanwhile. One
	// consumer keeps the reordered sequence intact.
	deliverQ := make(chan []byte, 4096)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case p := <-deliverQ:
				t0 := hrclock.Now()
				c.deliverBegin.Store(time.Now().UnixNano())
				c.cfg.Deliver(p)
				c.deliverBegin.Store(0)
				ms := float64(hrclock.Now().Sub(t0)) / float64(time.Millisecond)
				c.mu.Lock()
				l := &c.loop
				l.Delivered++
				if ms > l.DeliverMaxMS {
					l.DeliverMaxMS = ms
				}
				if ms > 2 {
					l.DeliverOver2++
				}
				if ms > 10 {
					l.DeliverOver10++
				}
				c.mu.Unlock()
			}
		}
	}()
	handle := func(res bond.ReceiveResult, now time.Time) {
		c.sender.Controls(res, now, c.write)
		for _, p := range res.Deliver {
			if c.flows != nil {
				if flow, ok := packetFlowInfo(p); ok {
					c.flows.observeInbound(flow, c.fo.servers[c.fo.active], len(p), now)
				}
			}
			select {
			case deliverQ <- p:
			default:
				c.mu.Lock()
				c.loop.DeliverDropped++
				c.mu.Unlock()
			}
		}
	}
	for {
		// A paced backlog whose next release is under a millisecond away is
		// waited for by polling: sleeping on a timer would overshoot by the OS
		// timer granularity and cap throughput at the pacer's burst per wakeup.
		spin := c.queue.Stats().QueuedPackets > 0 && nextBulk.Sub(hrclock.Now()) < spinWindow
		var idle <-chan time.Time = tick.C
		if spin {
			idle = closed
		}
		select {
		case <-ctx.Done():
			return nil
		case d := <-c.incoming:
			if d.local >= 0 && d.local < len(c.lastRx) {
				c.lastRx[d.local] = hrclock.Now()
			}
			if handled, err := c.standbyInbound(d, hrclock.Now(), deliverQ); handled {
				if err != nil {
					return err
				}
				continue
			}
			if len(c.fo.servers) > 1 && d.rx == nil && d.endpoint != c.serverAddr() {
				continue // a late reply from a standby whose probe has ended
			}
			var res bond.ReceiveResult
			var err error
			if d.hasECN && d.rx == nil {
				res, err = c.recv.ReceiveViaECN(d.local, d.frame, d.endpoint, hrclock.Now(), true, d.outerECN)
			} else {
				res, err = c.recv.ReceiveVia(d.local, d.frame, d.endpoint, hrclock.Now(), d.rx == nil || d.rx.Transport == "udp")
			}
			if err != nil {
				return err
			}
			if res.Authenticated {
				c.noteAuth(hrclock.Now())
				c.fo.activeHeard.note(d.local, hrclock.Now())
			}
			if d.rx != nil {
				if res.Authenticated {
					c.socks[d.local].NoteAuthenticated(*d.rx)
				}
				if res.ReturnToUDP {
					c.socks[d.local].ReturnToUDP()
				}
			}
			handle(res, hrclock.Now())
		case p := <-c.submit:
			c.enqueueFlowPacket(p, hrclock.Now(), &nextBulk)
		case policies := <-c.policies:
			if err := c.recv.SetClientLinkPolicies(policies, hrclock.Now()); err != nil {
				return err
			}
		case mbps := <-c.stripe:
			c.sender.SetStripeAbove(mbps)
		case req := <-c.rebind:
			req.reply <- c.doRebind(req)
		case <-idle:
		}
		now := hrclock.Now()
		c.beat.Store(time.Now().UnixNano())
		busyFrom := now
		var err error
		if c.cfg.HousekeepingInterval <= 0 || now.Sub(lastHouse) >= c.cfg.HousekeepingInterval {
			lastHouse = now
			if err = c.carrierTick(now); err != nil {
				return err
			}
			var res bond.ReceiveResult
			if res, err = c.recv.Tick(now); err != nil {
				return err
			}
			handle(res, now)
			if err = c.failoverTick(now); err != nil {
				return err
			}
			c.deafWatchdog(now)
			if err = c.sender.Maintenance(now, c.write); err != nil {
				return err
			}
		}
		if c.cfg.ExitFlowBalance {
			if err = c.maintainFlowExitQueues(now); err != nil {
				return err
			}
			if c.flowLastExpire.IsZero() || now.Sub(c.flowLastExpire) >= time.Second {
				c.flows.expire(now)
				c.flowLastExpire = now
			}
		}
		if c.queue.Stats().QueuedPackets > 0 && !now.Before(nextBulk) {
			if nextBulk, err = c.queue.Pump(now, c.write); err != nil {
				return err
			}
		}
		if c.batch != nil {
			if err = c.batch.flush(); err != nil {
				return err
			}
		}
		{
			l := &c.loop
			l.Iterations++
			if ms := float64(hrclock.Now().Sub(busyFrom)) / float64(time.Millisecond); ms > 5 {
				l.BusyOver5++
				if ms > 20 {
					l.BusyOver20++
				}
				if ms > l.BusyMaxMS {
					l.BusyMaxMS = ms
				}
			}
		}
		if now.Sub(lastSnap) >= 100*time.Millisecond {
			lastSnap = now
			provisioning := c.recv.GatewayProvisioning()
			provisioningChanged := !sameProvisioning(c.provisioningLast, provisioning)
			if provisioningChanged {
				c.provisioningLast = cloneProvisioning(provisioning)
			}
			c.mu.Lock()
			c.snapshot.Ready, c.snapshot.Uplinks = c.recv.ReadyPaths(now), len(c.conns)
			c.snapshot.Receiver, c.snapshot.Sender = c.recv.Stats(), c.sender.Stats()
			c.snapshot.Reorder = c.recv.ReorderStats()
			c.snapshot.Outages = c.recv.Outages()
			c.snapshot.ClientVersion, c.snapshot.ServerVersion = c.recv.Versions()
			c.snapshot.ServerState = c.recv.PeerState()
			c.snapshot.Provisioning = cloneProvisioning(provisioning)
			c.snapshot.Loop = c.loop
			c.snapshot.Exit = c.exitStatus()
			c.snapshot.Queue, c.snapshot.Paths = c.queue.Stats(), c.sender.Paths(now)
			if c.qos != nil {
				c.snapshot.QoS = c.qos.Stats(now)
			}
			if c.cfg.Outer != nil {
				c.snapshot.Carrier = make([]carrier.Stats, len(c.socks))
				for i, s := range c.socks {
					if s != nil {
						c.snapshot.Carrier[i] = s.Stats()
					}
				}
			}
			c.mu.Unlock()
			if provisioningChanged && c.cfg.OnProvisioning != nil {
				c.cfg.OnProvisioning(cloneProvisioning(provisioning))
			}
		}
	}
}

func sameProvisioning(a, b *bond.GatewayProvisioning) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Revision == b.Revision && a.TopologyID == b.TopologyID && a.SegmentID == b.SegmentID &&
		a.ExitID == b.ExitID && a.Mode == b.Mode && a.Link == b.Link && a.GatewayAddress == b.GatewayAddress &&
		a.DHCPAuthorityID == b.DHCPAuthorityID && slices.Equal(a.Routes, b.Routes)
}

func cloneProvisioning(p *bond.GatewayProvisioning) *bond.GatewayProvisioning {
	if p == nil {
		return nil
	}
	copy := *p
	copy.Routes = append([]string(nil), p.Routes...)
	return &copy
}

// carrierTick asks each carrier socket to consider falling back and, while one
// is on a stream, probes UDP with a recovery HELLO every RecoveryInterval.
func (c *Client) carrierTick(now time.Time) error {
	if c.cfg.Outer == nil {
		return nil
	}
	interval := time.Duration(c.cfg.Outer.RecoveryInterval * float64(time.Second))
	for i, s := range c.socks {
		if s == nil {
			continue
		}
		s.Tick(now)
		if now.Sub(c.lastRec[i]) < interval || s.Stats().Mode == "udp" {
			continue
		}
		c.lastRec[i] = now
		d, err := c.recv.StartRecovery(i, now)
		if err != nil {
			continue // path not configured or no entropy: try again next interval
		}
		_ = c.write(d) // a failed probe is simply retried next interval
	}
	return nil
}

// SetPolicies installs a new per-uplink policy set (one entry per uplink, by
// index). The server must acknowledge it before an uplink carries payload
// again, exactly as at start-up.
func (c *Client) SetPolicies(policies []bond.PathPolicy) error {
	if len(policies) != len(c.conns) {
		return ErrConfig
	}
	select {
	case c.policies <- append([]bond.PathPolicy(nil), policies...):
		return nil
	default:
		return errors.New("client: policy update queue full")
	}
}

// SetStripeAbove changes, while running, the sustained Mbit/s above which a bulk flow is striped across lines
// instead of duplicated (0 duplicates everything). The loop applies it, so the sender is never touched from
// another goroutine; duplication, dedup and recovery are unchanged.
func (c *Client) SetStripeAbove(mbps float64) error {
	if mbps < 0 {
		return ErrConfig
	}
	select {
	case c.stripe <- mbps:
		return nil
	default:
		return errors.New("client: stripe update queue full")
	}
}

type pathHintMsg struct {
	uplink   int
	degraded bool
	ttl      time.Duration
	reason   string
}

// SetPathHint tells the sender an uplink is degraded (or recovered) according
// to an outside signal, for example the Starlink dish's own statistics. Bulk
// avoids a hinted uplink while another works and adaptive redundancy turns on;
// the hint expires after ttl so a silent monitor cannot pin it forever.
func (c *Client) SetPathHint(uplink int, degraded bool, ttl time.Duration, reason string) {
	select {
	case c.hints <- pathHintMsg{uplink, degraded, ttl, reason}:
	default:
	}
}

// startReader forwards what one uplink receives into the loop. It ends when
// its socket is closed (including when the slot is rebound).
func (c *Client) startReader(ctx context.Context, i int, conn uplink.Conn, sock *carrier.Socket) {
	if sock != nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case r, ok := <-sock.Recv():
					if !ok {
						return
					}
					select {
					case c.incoming <- inbound{local: i, frame: r.Packet, endpoint: c.serverAddr(), rx: &r}:
					case <-ctx.Done():
						return
					}
				}
			}
		}()
		return
	}
	go func() {
		buf := make([]byte, 65536)
		if i < len(c.ecnConns) && c.ecnConns[i] {
			for {
				n, from, ecn, hasECN, err := readUDPWithECN(udpOf(conn), buf)
				if err != nil {
					return
				}
				noteRxRead(i)
				sent := time.Now()
				select {
				case c.incoming <- inbound{local: i, frame: append([]byte(nil), buf[:n]...), endpoint: from, outerECN: ecn, hasECN: hasECN}:
					noteRxBlock(i, time.Since(sent))
				case <-ctx.Done():
					return
				}
			}
		}
		for {
			n, from, err := conn.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			noteRxRead(i)
			sent := time.Now()
			select {
			case c.incoming <- inbound{local: i, frame: append([]byte(nil), buf[:n]...), endpoint: from}:
				noteRxBlock(i, time.Since(sent))
			case <-ctx.Done():
				return
			}
		}
	}()
}

// RebindError reports an uplink that could not be bound by UpdateUplinks.
type RebindError struct {
	Slot  int
	Error string
}

type rebindRequest struct {
	specs []uplink.Spec
	avail []bool
	reply chan rebindResult
}

type rebindResult struct {
	errs []RebindError
	err  error
}

// ErrNotRunning is returned by UpdateUplinks when Run is not active.
var ErrNotRunning = errors.New("client: not running")

// UpdateUplinks follows adapter changes (update_client_paths): only uplinks
// whose spec or availability changed get a new socket and a restarted path;
// the peer session and the other uplinks keep running. An unavailable or
// unbindable uplink is parked on a loopback socket, so it never handshakes,
// and a bind failure is reported per slot. available may be nil (all up).
// The slot count must not change.
func (c *Client) UpdateUplinks(specs []uplink.Spec, available []bool) ([]RebindError, error) {
	if len(specs) != len(c.specs) || (available != nil && len(available) != len(specs)) {
		return nil, fmt.Errorf("%w: client path slots must remain stable", ErrConfig)
	}
	if available == nil {
		available = make([]bool, len(specs))
		for i := range available {
			available[i] = true
		}
	}
	req := rebindRequest{append([]uplink.Spec(nil), specs...), append([]bool(nil), available...), make(chan rebindResult, 1)}
	select {
	case c.rebind <- req:
	case <-c.done:
		return nil, ErrNotRunning
	case <-time.After(5 * time.Second):
		return nil, ErrNotRunning
	}
	r := <-req.reply
	return r.errs, r.err
}

// Deaf-line recovery. A line can have its link and address yet hear nothing for a minute (an upstream NAT or
// firewall keeps ignoring the old source port after a link blip). HELLO keeps going from that port and never
// gets an answer, so the line stays down until the stale state times out. A fresh socket is a fresh source
// port. It only fires while another line is being heard, at most once per DeafRecycleInterval per line, and
// never on a line that is parked, so the bond's last working line is never touched.
const (
	DeafRecycleAfter     = 5 * time.Second
	DeafRecycleInterval  = 15 * time.Second
	deafOtherHeardWithin = time.Second
)

// lineWantsTraffic reports whether uplink i is meant to carry traffic yet is not healthy: a line the policy
// disables, or that is ready and heard within the silence limit, is left alone.
func (c *Client) lineWantsTraffic(i int, now time.Time) bool {
	for _, p := range c.sender.Paths(now) {
		if p.Local != i {
			continue
		}
		if p.Policy != nil && (p.Policy.Blocked || p.Policy.Role == bond.Never) {
			return false
		}
		return !p.Healthy
	}
	return false
}

func (c *Client) deafWatchdog(now time.Time) {
	for i := range c.conns {
		if !c.avail[i] || c.lastRx[i].IsZero() || now.Sub(c.lastRx[i]) < DeafRecycleAfter ||
			(!c.lastRecycle[i].IsZero() && now.Sub(c.lastRecycle[i]) < DeafRecycleInterval) {
			continue
		}
		other := false
		for j := range c.conns {
			if j != i && c.avail[j] && !c.lastRx[j].IsZero() && now.Sub(c.lastRx[j]) < deafOtherHeardWithin {
				other = true
				break
			}
		}
		if !other || !c.lineWantsTraffic(i, now) {
			continue
		}
		silent := now.Sub(c.lastRx[i])
		c.lastRecycle[i], c.lastRx[i] = now, now
		if c.forceRebind == nil {
			c.forceRebind = map[int]bool{}
		}
		c.forceRebind[i] = true
		res := c.doRebind(rebindRequest{specs: append([]uplink.Spec(nil), c.specs...), avail: append([]bool(nil), c.avail...)})
		if res.err == nil && len(res.errs) == 0 && c.cfg.OnDeafRecycle != nil {
			c.cfg.OnDeafRecycle(i, silent)
		}
	}
}

// doRebind runs on the loop goroutine, which owns the socket slices.
func (c *Client) doRebind(req rebindRequest) rebindResult {
	var res rebindResult
	now := hrclock.Now()
	c.fo.standby = nil // its paths were built for the old adapter set; the next pass rebuilds it
	for i, spec := range req.specs {
		forced := c.forceRebind[i]
		delete(c.forceRebind, i)
		if !forced && spec == c.specs[i] && req.avail[i] == c.avail[i] {
			continue
		}
		live := req.avail[i]
		var conn uplink.Conn
		var sock *carrier.Socket
		ecnEnabled := false
		if live {
			var err error
			dfSpec := spec
			dfSpec.DontFragment = c.cfg.Discover
			if conn, err = c.openUplink(dfSpec); err != nil {
				res.errs = append(res.errs, RebindError{i, err.Error()})
				live = false
			} else if c.cfg.Outer != nil && spec.Virtual == "" && spec.Addr.IsValid() && !spec.Addr.IsUnspecified() {
				if sock, err = carrier.NewSocket(udpOf(conn), net.UDPAddrFromAddrPort(c.serverAddr()), c.cfg.Key, c.cfg.Session, *c.cfg.Outer, uplink.Control(spec)); err != nil {
					conn.Close()
					res.errs = append(res.errs, RebindError{i, err.Error()})
					live = false
				}
			}
			if live && c.cfg.ECN && sock == nil && udpOf(conn) != nil {
				var err error
				if err = enableECNReceive(udpOf(conn)); err != nil {
					conn.Close()
					res.errs = append(res.errs, RebindError{i, err.Error()})
					live = false
				} else {
					ecnEnabled = true
				}
			}
		}
		if !live {
			var err error
			if conn, err = uplink.OpenConn(uplink.Spec{Addr: netip.MustParseAddr("127.0.0.1")}); err != nil {
				res.err = err
				return res
			}
			sock = nil
		}
		oldConn, oldSock := c.conns[i], c.socks[i]
		c.conns[i], c.socks[i], c.specs[i], c.avail[i] = conn, sock, spec, live
		c.ecnConns[i] = ecnEnabled
		if c.batch != nil {
			c.batch.rebind(i, udpOf(conn))
		}
		c.lastRec[i] = time.Time{}
		if err := c.recv.RebindClientPath(i, now, !live); err != nil {
			res.err = err
			return res
		}
		if oldSock != nil {
			oldSock.Close()
		}
		oldConn.Close()
		c.startReader(c.runCtx, i, conn, sock)
		c.mu.Lock()
		c.rebinds++
		c.snapshot.Rebinds = c.rebinds
		c.mu.Unlock()
	}
	return res
}

// DFEnforced reports, per uplink, whether don't-fragment is set (Python's
// mtu.df_enforced). False for an unavailable uplink or when discovery is off.
func (c *Client) DFEnforced() []bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]bool, len(c.conns))
	for i, conn := range c.conns {
		out[i] = conn != nil && c.cfg.Discover && uplink.DFEnforced(conn)
	}
	return out
}
