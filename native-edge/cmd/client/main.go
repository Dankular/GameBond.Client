// client runs the userspace GameBond VPN and its optional restart supervisor.
// It bridges the netstack to one or more uplinks, classifies traffic, applies
// application/link policy, meters usage, and hosts optional LAN legs.
// Remaining migration evidence and gaps are in docs/archive/legacy/go-migration-ledger.md.
package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"gamebond.local/nativeedge/launcher"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/adapterwatch"
	"gamebond.local/nativeedge/appconfig"
	"gamebond.local/nativeedge/buildinfo"
	"gamebond.local/nativeedge/carrier"
	"gamebond.local/nativeedge/client"
	"gamebond.local/nativeedge/errhist"
	"gamebond.local/nativeedge/gvisorlink"
	"gamebond.local/nativeedge/hotspot"
	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/linkpolicy"
	"gamebond.local/nativeedge/pppoeline"
	"gamebond.local/nativeedge/procjob"
	"gamebond.local/nativeedge/publicip"
	"gamebond.local/nativeedge/segstate"
	"gamebond.local/nativeedge/stackio"
	"gamebond.local/nativeedge/status"
	"gamebond.local/nativeedge/ttyrelay"
	"gamebond.local/nativeedge/uplink"
	"github.com/Dankular/GameBond.Core/bond"
)

// fileConfig is the subset of configs/local-client.json this daemon reads.
type fileConfig struct {
	Session                string           `json:"session"`
	Bind                   [][]any          `json:"bind"` // [[ip, port], ...] one per uplink; port is ignored (ephemeral)
	Peer                   []any            `json:"peer"`
	PeerBackups            [][]any          `json:"peer_backups"` // standby exit servers [[host, port], ...]
	PeerCapacityMbps       float64          `json:"peer_capacity_mbps"`
	PeerBackupCapacityMbps []float64        `json:"peer_backup_capacity_mbps"`
	PeerHopCount           int              `json:"peer_hop_count"`
	PeerBackupHopCounts    []int            `json:"peer_backup_hop_counts"`
	ExitFlowBalance        bool             `json:"exit_flow_balance"`
	ExitFailoverMS         int              `json:"exit_failover_ms"` // silence before standbys are probed; 0 = 2000
	ExitAutoBest           *bool            `json:"exit_auto_best"`   // move to a better exit; default on
	ReverseDNS             reverseDNSConfig `json:"reverse_dns"`      // keep a DNS name pointed at the active exit node
	MTU                    int              `json:"mtu"`
	InitialMbps            float64          `json:"bonding_initial_rate_mbps"`
	MaxMbps                float64          `json:"bonding_max_rate_mbps"`
	FailoverReplay         bool             `json:"failover_replay"`
	FlowPinning            bool             `json:"flow_pinning"`
	StripeAbove            float64          `json:"stripe_above_mbps"`
	FastLaneAbove          float64          `json:"fast_lane_above_mbps"`
	// ExitLastResort lists exit addresses used only when no other exit is ready (for example an overloaded 1 vCPU box).
	ExitLastResort     []string                     `json:"exit_last_resort"`
	LANHostProxies     []lanHostProxy               `json:"lan_host_proxies"`
	NATFullConeUDP     *bool                        `json:"nat_full_cone_udp"` // endpoint-independent UDP through the client NAT; default on, matching the exit
	CoDel              bool                         `json:"codel"`             // ignored: CoDel was removed; kept so existing configs load
	Protection         string                       `json:"protection"`        // ignored: every packet is always duplicated
	ParityRowsMin      int                          `json:"parity_rows_min"`
	ParityRowsMax      int                          `json:"parity_rows_max"`
	LinkPolicies       map[string]linkpolicy.Policy `json:"link_policies"` // keyed by interface index, as in Python
	GameUDPPorts       []uint16                     `json:"game_udp_ports"`
	PriorityHosts      []string                     `json:"priority_hosts"` // devices (a console behind the L2 bridge) whose UDP is always game-priority and always duplicated
	LossTracking       bool                         `json:"loss_tracking"`
	LabMode            bool                         `json:"lab_mode"`
	CompactFrames      bool                         `json:"compact_frames"`
	StrictDuplication  bool                         `json:"strict_duplication"`  // every line carries every packet; no copy gating (needs two or more lines)
	EvidenceHold       bool                         `json:"evidence_hold"`       // TCP waits behind a hole for its twin on the other line (needs strict_duplication)
	PolicySeed         float64                      `json:"policy_seed"`         // start each line's budget at this fraction of its link policy rate (0 = off, 0.5 recommended)
	HousekeepingMicros int                          `json:"housekeeping_micros"` // minimum microseconds between loop housekeeping passes (0 = every pass, 250 recommended on very fast lines)
	SendBatch          bool                         `json:"send_batch"`          // Linux: one sendmmsg per uplink per loop pass
	ShortStriped       bool                         `json:"short_striped"`       // 16-byte striped header once the server advertises it too
	RepairFastDup      bool                         `json:"repair_fast_dup"`     // send repair requests and resends twice (unproven, see docs)
	DelayControl       bool                         `json:"delay_control"`
	Dish               *dishConfig                  `json:"dish"`
	PathMTU            bool                         `json:"path_mtu_discovery"`
	InterfaceIndex     []int                        `json:"interface_indices"` // pin uplink i to this adapter index
	InterfaceIDs       []string                     `json:"interface_ids"`     // stable adapter identities across reconnects
	InterfaceNames     []string                     `json:"interface_names"`   // display name per line, by slot (status only)
	GameplayGroups     []int                        `json:"gameplay_groups"`   // groups gameplay traffic rides (empty = by role)
	BulkGroups         []int                        `json:"bulk_groups"`       // groups bulk traffic stripes over (empty = by role)
	ParityGroups       []int                        `json:"parity_groups"`     // groups parity rides (empty = bulk, then roles)
	AdaptiveQoS        json.RawMessage              `json:"adaptive_qos"`
	ClientTunnelIP     string                       `json:"client_tunnel_ip"`
	LANDevices         json.RawMessage              `json:"lan_devices"`
	LocalExit          json.RawMessage              `json:"local_exit"`   // optional: listed bridged devices exit through one of this PC's own lines
	L2Bridge           json.RawMessage              `json:"l2_bridge"`    // optional: bridge one adapter onto the exit network as Ethernet frames
	VLANUplinks        json.RawMessage              `json:"vlan_uplinks"` // optional: one trunk cable carrying a WAN per VLAN (multi-WAN router)
	Hotspot            json.RawMessage              `json:"hotspot"`
	LocalNetworks      json.RawMessage              `json:"local_networks"`
	StaticRoutes       json.RawMessage              `json:"static_routes"`
	OuterTransport     json.RawMessage              `json:"outer_transport"` // stream-carrier fallback; null/absent = UDP only
	SLOProbe           bool                         `json:"slo_probe"`       // in-tunnel echo probe: measured loss and SLOs
	SLOProbeMS         int                          `json:"slo_probe_ms"`    // probe interval, default 1000
	SLOTarget          string                       `json:"slo_target"`      // tunnel address of the server, default 10.77.0.1
	PPPoELines         []pppoeline.Line             `json:"pppoe_lines"`     // userspace PPPoE sessions that replace the kernel socket of an uplink slot
	MetricsAddr        string                       `json:"metrics_addr"`    // loopback host:port for Prometheus, empty = off
}

func load(path string) (fileConfig, []uplink.Spec, netip.AddrPort, error) {
	var c fileConfig
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, nil, netip.AddrPort{}, err
	}
	if err = json.Unmarshal(raw, &c); err != nil {
		return c, nil, netip.AddrPort{}, err
	}
	if len(c.Peer) != 2 {
		return c, nil, netip.AddrPort{}, fmt.Errorf("config peer must be [host, port]")
	}
	host, _ := c.Peer[0].(string)
	port, _ := c.Peer[1].(float64)
	addr, err := netip.ParseAddr(host)
	if err != nil || port < 1 || port > 65535 {
		return c, nil, netip.AddrPort{}, fmt.Errorf("invalid peer")
	}
	var specs []uplink.Spec
	for i, b := range c.Bind {
		if len(b) < 1 {
			return c, nil, netip.AddrPort{}, fmt.Errorf("invalid bind %d", i)
		}
		s, _ := b[0].(string)
		a, err := netip.ParseAddr(s)
		if err != nil {
			return c, nil, netip.AddrPort{}, fmt.Errorf("invalid bind %d: %v", i, err)
		}
		spec := uplink.Spec{Addr: a, Buffer: 8 << 20}
		if i < len(c.InterfaceIndex) {
			spec.InterfaceIndex = c.InterfaceIndex[i]
		}
		if spec.InterfaceIndex == 0 && a.IsValid() && !a.IsUnspecified() {
			// No index configured: pin to the adapter that owns the bind address.
			if idx, _, err := uplink.InterfaceFor(a); err == nil {
				spec.InterfaceIndex = idx
			}
		}
		for _, pl := range c.PPPoELines {
			if pl.Slot == i {
				spec = uplink.Spec{Virtual: pppoeline.ID(i), Buffer: spec.Buffer}
			}
		}
		specs = append(specs, spec)
	}
	for _, pl := range c.PPPoELines {
		if err := pl.Validate(len(specs)); err != nil {
			return c, nil, netip.AddrPort{}, err
		}
	}
	if len(c.LocalNetworks) > 0 || len(c.StaticRoutes) > 0 {
		clientIP, err := netip.ParseAddr(c.ClientTunnelIP)
		if err != nil || !clientIP.Is4() {
			return c, nil, netip.AddrPort{}, fmt.Errorf("local networks need a valid client_tunnel_ip")
		}
		legacy, err := lan.LoadDevices(c.LANDevices, clientIP, c.InterfaceIDs, c.InterfaceIndex)
		if err != nil {
			return c, nil, netip.AddrPort{}, err
		}
		var deviceAdapters []string
		var deviceIndices []int
		for _, device := range legacy {
			if device.InterfaceID != "" {
				deviceAdapters = append(deviceAdapters, device.InterfaceID)
			} else if device.InterfaceName != "" {
				deviceAdapters = append(deviceAdapters, "name:"+device.InterfaceName)
			}
			if device.InterfaceIndex > 0 {
				deviceIndices = append(deviceIndices, device.InterfaceIndex)
			}
		}
		if _, err := lan.LoadLocalConfig(c.LocalNetworks, c.StaticRoutes, c.InterfaceIDs, deviceAdapters, c.InterfaceIndex, deviceIndices); err != nil {
			return c, nil, netip.AddrPort{}, err
		}
	}
	return c, specs, netip.AddrPortFrom(addr, uint16(port)), nil
}

// backupPeers reads peer_backups: up to three standby exit servers, each [host, port].
func backupPeers(c fileConfig, primary netip.AddrPort) ([]netip.AddrPort, error) {
	if len(c.PeerBackups) > 3 {
		return nil, fmt.Errorf("peer_backups holds at most 3 servers")
	}
	var out []netip.AddrPort
	for i, b := range c.PeerBackups {
		if len(b) != 2 {
			return nil, fmt.Errorf("peer_backups[%d] must be [host, port]", i)
		}
		h, _ := b[0].(string)
		port, _ := b[1].(float64)
		addr, err := netip.ParseAddr(h)
		if err != nil || !addr.Is4() || addr.IsUnspecified() || addr.IsMulticast() || port < 1 || port > 65535 || port != float64(int(port)) {
			return nil, fmt.Errorf("peer_backups[%d] is not a usable IPv4 [host, port]", i)
		}
		ap := netip.AddrPortFrom(addr, uint16(port))
		if ap == primary {
			return nil, fmt.Errorf("peer_backups[%d] repeats the primary peer", i)
		}
		for _, o := range out {
			if o == ap {
				return nil, fmt.Errorf("peer_backups[%d] is listed twice", i)
			}
		}
		out = append(out, ap)
	}
	return out, nil
}

// exitStatusDoc is the "exit" object of the status file: the active exit server, the standbys and
// their last probe, and the failovers so far.
func exitStatusDoc(e client.ExitStatus) map[string]any {
	servers := make([]map[string]any, 0, len(e.Servers))
	for _, x := range e.Servers {
		m := map[string]any{"address": x.Addr.Addr().String(), "port": x.Addr.Port(), "active": x.Active, "state": x.State, "failures": x.Failures, "wire_tx_bytes": x.WireTX, "wire_rx_bytes": x.WireRX,
			"health_breaker": x.HealthBreaker, "health_samples": x.HealthSamples, "health_error_rate": x.HealthErrorRate, "health_timeout_ms": x.HealthTimeoutMS,
			"capacity_mbps": x.CapacityMbps, "hop_count": x.HopCount, "effective_mbps": x.EffectiveMbps,
			"flow_sessions": x.FlowSessions, "flow_packets_tx": x.FlowTXPackets, "flow_bytes_tx": x.FlowTXBytes,
			"flow_packets_rx": x.FlowRXPackets, "flow_bytes_rx": x.FlowRXBytes, "flow_mbps_offered": x.FlowMbpsOffered,
			"flow_reassignments": x.FlowReassignments, "flow_untracked": x.FlowUntracked}
		if x.Provisioning != nil {
			m["gateway_provisioning"] = x.Provisioning
		}
		if len(x.Load) > 0 && !x.LoadAt.IsZero() {
			// The exit's own report, passed through as it sent it; load_age_s says how fresh it is.
			var report map[string]any
			if json.Unmarshal(x.Load, &report) == nil {
				m["load"] = report
				m["load_age_s"] = time.Since(x.LoadAt).Seconds()
			}
		}
		if !x.CheckedAt.IsZero() {
			m["checked_at"] = float64(x.CheckedAt.UnixNano()) / 1e9
		}
		if x.RTTMS > 0 {
			m["rtt_ms"] = x.RTTMS
		}
		if x.State == "reachable" {
			m["handshake_ms"] = x.HandshakeMS
		}
		servers = append(servers, m)
	}
	doc := map[string]any{"active": e.Active.Addr().String(), "primary": e.Primary.Addr().String(), "on_backup": e.Active != e.Primary,
		"servers": servers, "switches": e.Switches, "silent_ms": e.SilentMS, "searching": e.Probing,
		"flow_balance": e.FlowBalance, "tracked_flows": e.TrackedFlows, "untracked_flows": e.UntrackedFlows}
	if !e.LastSwitch.IsZero() {
		doc["last_switch"], doc["last_reason"] = float64(e.LastSwitch.UnixNano())/1e9, e.LastReason
	}
	return doc
}

// qosFromConfig is QoSSettings(**config.get('adaptive_qos', {})): defaults for
// omitted keys, unknown keys and invalid values rejected.
func qosFromConfig(raw json.RawMessage) (bond.QoSSettings, error) {
	set := bond.DefaultQoSSettings()
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return set, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&set); err != nil {
		return set, fmt.Errorf("adaptive_qos: %w", err)
	}
	if err := set.Validate(); err != nil {
		return set, fmt.Errorf("adaptive_qos: invalid settings")
	}
	return set, nil
}

// outerSettings parses outer_transport like OuterSettings(**dict): defaults for
// omitted timers, unknown keys rejected, the same validation.
func outerSettings(raw json.RawMessage) (*carrier.Settings, error) {
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	set := carrier.DefaultSettings()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&set); err != nil {
		return nil, fmt.Errorf("outer_transport: %w", err)
	}
	if err := set.Validate(); err != nil {
		return nil, fmt.Errorf("outer_transport: %w", err)
	}
	return &set, nil
}

var configPath = flag.String("config", "configs/local-client.json", "client config")
var keyPath = flag.String("key", "secrets/gamebond.key", "shared key file")
var stackPath = flag.String("netstack", "", "path to the netstack executable (required)")
var usagePath = flag.String("usage", ".runtime/link-usage.json", "link usage ledger shared with the Python runtime")
var ttyPath = flag.String("tty", "", "start the read-only log relay with this metadata file and publish daemon logs to it (empty disables)")
var appCaptureFlag = flag.Bool("app-capture", false, "the netstack runs with the owner-attribution capture extension: authorize and record per-application use (default: deny every request to the bulk profile)")
var historyPath = flag.String("app-history", ".runtime/app-history.json", "first-use application history (empty disables)")
var proxifyreFlag = flag.Bool("proxifyre", false, "stage and start ProxiFyre (WinDivert application capture) once the netstack is ready; verifies the attribution extension and enables app authorization when present. Diverts application traffic: never implicit")
var rootFlag = flag.String("root", ".", "project root (build/ and .runtime/ live here) for -proxifyre")
var proxifyreSource = flag.String("proxifyre-source", `C:\Program Files\ProxiFyre`, "installed ProxiFyre directory copied into .runtime/userspace-proxy")
var statusPath = flag.String("status", ".runtime/userspace-status.json", "status file for the control tooling (empty disables)")
var stackViewPath = flag.String("stack-view", ".runtime/stack-view.json", "netstack and L2 snapshot the tray dashboard serves under /api/stack and /api/l2 (empty disables)")
var superviseFlag = flag.Bool("supervise", false, "run under the launcher supervisor: the log relay (-tty) owner accepts stop AND restart, relaunching the tunnel in this process; --stopped/--once as in windows_launcher.py")
var stoppedFlag = flag.Bool("stopped", false, "with -supervise: register the supervisor but wait for an authenticated restart before starting the tunnel")
var onceFlag = flag.Bool("once", false, "with -supervise: exit after one run instead of retaining the restart supervisor")

// session is one tunnel run: everything the Python launcher's app.run does.
// ready is called once the first uplink is ready. A stop requested through
// ctx is a clean end (nil), not an error.
func session(parent context.Context, ready func(), logOut, relayOnly io.Writer) error {
	if *stackPath == "" {
		return fmt.Errorf("-netstack is required")
	}
	if err := enforceStartupGuards(); err != nil {
		return err
	}
	cfg, specs, peer, err := load(*configPath)
	if err != nil {
		return err
	}
	rawCfg, err := os.ReadFile(*configPath)
	if err != nil {
		return err
	}
	if _, err := appconfig.ParseConfig(rawCfg); err != nil {
		return err
	}
	key, err := os.ReadFile(*keyPath)
	if err != nil {
		return err
	}
	session, err := hex.DecodeString(cfg.Session)
	if err != nil {
		return fmt.Errorf("invalid session: %w", err)
	}
	ctx, stop := context.WithCancel(parent)
	defer stop()

	qosSettings, err := qosFromConfig(cfg.AdaptiveQoS)
	if err != nil {
		return err
	}
	classifier, err := bond.NewClassifier(nil, cfg.GameUDPPorts, qosSettings)
	if err != nil {
		return err
	}
	configuredPriorityHosts := make([]netip.Addr, 0, len(cfg.PriorityHosts))
	for _, s := range cfg.PriorityHosts {
		a, perr := netip.ParseAddr(strings.TrimSpace(s))
		if perr != nil || !a.Is4() {
			return fmt.Errorf("priority_hosts: %q is not an IPv4 address", s)
		}
		configuredPriorityHosts = append(configuredPriorityHosts, a)
	}
	classifier.SetPriorityHosts(configuredPriorityHosts)
	gamePorts := map[uint16]bool{}
	for _, p := range cfg.GameUDPPorts {
		gamePorts[p] = true
	}
	stack := exec.CommandContext(ctx, *stackPath, "--proxy-stdio")
	stack.Stderr = logOut
	stdin, err := stack.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := stack.StdoutPipe()
	if err != nil {
		return err
	}
	bridge := &stackio.Bridge{Classifier: classifier, GamePorts: gamePorts, Profiles: &bond.FlowProfiles{}, ClientIP: cfg.ClientTunnelIP, Out: stackio.NewWriter(stdin)}
	runtimeDir, extensionDir := defaultProxifyreDirs(*rootFlag)
	proxy, err := newProxifyre(proxifyreFlags{enabled: *proxifyreFlag, root: *rootFlag, runtimeDir: runtimeDir,
		extensionDir: extensionDir, source: *proxifyreSource}, *stackPath, rawCfg, logOut)
	if err != nil {
		return err
	}
	defer proxy.close()
	stack.Env = proxy.environment(os.Environ())
	proxyFail := make(chan error, 1)
	capture, err := newAppCapture(*appCaptureFlag || proxy.attribution(), *configPath, *historyPath, rawCfg, func(m map[string]any) error { return bridge.Respond(m) })
	if err != nil {
		return err
	}
	defer capture.close()
	bridge.OnEvent = func(m map[string]any) {
		if s, ok := m["socks"].(string); ok {
			fmt.Printf("{\"status\":\"stack_ready\",\"socks\":%q}\n", s)
		}
		_ = capture.onEvent(m)
	}
	onReady := bridge.OnEvent
	bridge.OnEvent = func(m map[string]any) {
		onReady(m)
		if s, ok := m["socks"].(string); ok {
			proxy.onStackReady(ctx, s, func(e error) {
				select {
				case proxyFail <- e:
				default:
				}
			})
		}
	}
	var netProbe *netProbes
	if *statusPath != "" {
		netProbe = newNetProbes(filepath.Dir(*statusPath), bridge.Respond)
		afterReady := bridge.OnEvent
		bridge.OnEvent = func(m map[string]any) {
			if netProbe.onEvent(m) {
				return
			}
			afterReady(m)
		}
	}
	mtu := cfg.MTU
	if mtu == 0 {
		mtu = 1280
	}
	// A bridged Ethernet frame is carried whole inside one datagram, so the limit has to admit the
	// largest frame the bridge may send (1500) plus its marker byte, whatever the L3 mtu is.
	outerMTU := mtu
	if len(cfg.L2Bridge) > 0 {
		outerMTU = max(outerMTU, 1501)
	}
	outer, err := outerSettings(cfg.OuterTransport)
	if err != nil {
		return err
	}
	vlanCfg, err := parseVLANUplinks(cfg.VLANUplinks)
	if err != nil {
		return err
	}
	if vlanCfg != nil {
		// The per-VLAN adapters must exist before the uplinks that name them are opened.
		if err := startVLANUplinks(ctx, vlanCfg, func(m map[string]any) { b, _ := json.Marshal(m); fmt.Println(string(b)) }); err != nil {
			return err
		}
	}
	var lanMgr *lanManager
	var hotspotMgr *hotspot.Manager
	portalURL := ""
	if len(cfg.Hotspot) > 0 && string(cfg.Hotspot) != "null" {
		var hc hotspot.Config
		if err = json.Unmarshal(cfg.Hotspot, &hc); err != nil {
			return fmt.Errorf("hotspot config: %w", err)
		}
		if err = hotspot.ResolveSecretReferences(&hc, filepath.Dir(*configPath)); err != nil {
			return err
		}
		if hc.Enabled {
			if hotspotMgr, err = hotspot.New(hc); err != nil {
				return err
			}
			if *statusPath != "" {
				if err = hotspotMgr.SetStatePath(filepath.Join(filepath.Dir(*statusPath), "hotspot-state.json")); err != nil {
					return err
				}
				hotspotMgr.WatchRevocations(ctx, filepath.Join(filepath.Dir(*statusPath), "hotspot-control.json"))
			}
			portal, perr := hotspotMgr.StartPortal()
			if perr != nil {
				return perr
			}
			defer portal.Close()
			host := hc.Hostname
			if _, _, splitErr := net.SplitHostPort(hc.Listen); splitErr == nil {
				_, port, _ := net.SplitHostPort(hc.Listen)
				if port != "443" {
					host = net.JoinHostPort(host, port)
				}
			}
			portalURL = "https://" + host + "/"
		}
	}
	if len(cfg.LANDevices) > 0 && string(cfg.LANDevices) != "null" && string(cfg.LANDevices) != "[]" {
		clientIP, perr := netip.ParseAddr(cfg.ClientTunnelIP)
		if perr != nil {
			return fmt.Errorf("lan_devices needs a valid client_tunnel_ip: %w", perr)
		}
		if lanMgr, err = newLanManager(cfg.LANDevices, clientIP, cfg.InterfaceIDs, cfg.InterfaceIndex, cfg.MTU); err != nil {
			return err
		}
		if hotspotMgr != nil {
			names := make([]string, 0, len(lanMgr.devices))
			for _, d := range lanMgr.devices {
				names = append(names, d.Name)
			}
			if err = hotspotMgr.ValidateDevices(names); err != nil {
				return err
			}
		}
		lanMgr.outbound = bridge.Send
		if *statusPath != "" {
			lanMgr.useLeaseTable(filepath.Join(filepath.Dir(*statusPath), "lan-leases.json"))
			lanMgr.useAccess(filepath.Dir(*statusPath))
			lanMgr.useUsageStore(filepath.Dir(*statusPath))
		}
		if hotspotMgr != nil {
			lanMgr.useHotspot(hotspotMgr, portalURL)
		}
		for _, d := range lanMgr.devices {
			if d.UDPDirect && len(specs) > 0 {
				spec := specs[0]
				lanMgr.direct = newDirectUDP(func() (*net.UDPConn, error) {
					if spec.Virtual != "" {
						return nil, errors.New("udp_direct cannot use a PPPoE line (uplink 0); put a kernel-socket line in slot 0")
					}
					return uplink.Open(spec)
				}, lanMgr.dispatch)
				break
			}
		}
		classifier.SetPriorityHosts(append(append([]netip.Addr{}, configuredPriorityHosts...), lanMgr.deviceIPs()...))
		lanMgr.out = func(m map[string]any) { b, _ := json.Marshal(m); fmt.Println(string(b)) }
		defer lanMgr.close()
	}
	if hotspotMgr != nil && lanMgr == nil {
		return fmt.Errorf("hotspot requires configured guest lan_devices")
	}
	var localMgr *localNetworkManager
	if len(cfg.LocalNetworks) > 0 || len(cfg.StaticRoutes) > 0 {
		clientIP, perr := localClientAddress(cfg.ClientTunnelIP)
		if perr != nil {
			return perr
		}
		deviceAdapters, deviceIndices, perr := localDeviceAdapterKeys(cfg.LANDevices, clientIP, cfg.InterfaceIDs, cfg.InterfaceIndex)
		if perr != nil {
			return localConfigError(perr)
		}
		if localMgr, err = newLocalNetworkManager(cfg.LocalNetworks, cfg.StaticRoutes, cfg.InterfaceIDs, deviceAdapters, cfg.InterfaceIndex, deviceIndices, cfg.MTU); err != nil {
			return localConfigError(err)
		}
		if localMgr != nil {
			if *statusPath != "" {
				localMgr.useLeaseTable(filepath.Join(filepath.Dir(*statusPath), "local-network-leases.json"))
			}
			localMgr.router.SetOutbound(bridge.Send)
			localMgr.start(ctx)
			defer localMgr.close()
		}
	}
	routed := &routedUplink{deliver: func(p []byte) {
		if deliverL2(p) {
			return
		}
		if localMgr != nil && localMgr.dispatchTunnel(p) {
			return
		}
		if !lanMgr.dispatch(p) {
			bridge.Deliver(p)
		}
	}}
	var sr *sloRuntime
	sloOpts := sloOptions{Probe: cfg.SLOProbe, Interval: time.Second, Metrics: cfg.MetricsAddr}
	if cfg.SLOProbe || cfg.MetricsAddr != "" {
		if cfg.MetricsAddr != "" {
			if err := loopbackAddr(cfg.MetricsAddr); err != nil {
				return err
			}
		}
		if cfg.SLOProbe {
			if cfg.SLOProbeMS > 0 {
				sloOpts.Interval = time.Duration(max(cfg.SLOProbeMS, 100)) * time.Millisecond
			}
			var perr error
			if sloOpts.Src, perr = netip.ParseAddr(cfg.ClientTunnelIP); perr != nil {
				return fmt.Errorf("slo_probe needs a valid client_tunnel_ip: %w", perr)
			}
			target := cfg.SLOTarget
			if target == "" {
				target = "10.77.0.1"
			}
			if sloOpts.Dst, perr = netip.ParseAddr(target); perr != nil {
				return fmt.Errorf("slo_target: %w", perr)
			}
			if *statusPath != "" {
				sloOpts.DBPath = filepath.Join(filepath.Dir(*statusPath), "slo.db")
			}
		}
		var serr error
		if sr, serr = newSLO(sloOpts); serr != nil {
			return serr
		}
		routed.probe = sr.Handle
	}
	var curAlarms atomic.Pointer[[]bond.Alarm]
	slots := make([]adapterwatch.Slot, len(specs))
	useInventory := false
	for i, sp := range specs {
		slots[i] = adapterwatch.Slot{Spec: sp, Pinned: i < len(cfg.InterfaceIndex) && cfg.InterfaceIndex[i] != 0}
		if runtime.GOOS == "windows" && i < len(cfg.InterfaceIDs) && cfg.InterfaceIDs[i] != "" {
			slots[i].Identity = cfg.InterfaceIDs[i]
			useInventory = true
		}
	}
	var available []bool
	if useInventory {
		rows, err := uplink.Adapters()
		if err != nil {
			return fmt.Errorf("adapter discovery: %w", err)
		}
		specs, available = adapterwatch.PlanInventory(slots, rows, uplink.InterfaceFor)
	}
	backups, err := backupPeers(cfg, peer)
	if err != nil {
		return err
	}
	var pppoeMgr *pppoeline.Manager
	if len(cfg.PPPoELines) > 0 {
		if pppoeMgr, err = pppoeline.Start(ctx, cfg.PPPoELines, pppoeline.OpenFrameIO, func(f string, a ...any) { fmt.Fprintf(logOut, f+"\n", a...) }); err != nil {
			return err
		}
		available = overlayPPPoE(pppoeMgr, cfg.PPPoELines, available, len(specs))
	}
	l2cfg, l2err := parseL2Bridge(cfg.L2Bridge)
	if l2err != nil {
		return l2err
	}
	clientMTU := tunnelClientMTU(outerMTU, l2cfg)
	uplinkGroups, groupErr := buildUplinkGroups(cfg, len(specs))
	if groupErr != nil {
		return groupErr
	}
	lastResort, lastErr := parseLastResort(cfg.ExitLastResort)
	if lastErr != nil {
		return lastErr
	}
	clientCfg := client.Config{LastResort: lastResort, Groups: uplinkGroups, AutoBestExit: cfg.ExitAutoBest == nil || *cfg.ExitAutoBest, Backups: backups, ExitFlowBalance: cfg.ExitFlowBalance,
		ExitCapacityMbps: cfg.PeerCapacityMbps, BackupCapacitiesMbps: cfg.PeerBackupCapacityMbps,
		ExitHopCount: cfg.PeerHopCount, BackupHopCounts: cfg.PeerBackupHopCounts, FailoverAfter: time.Duration(cfg.ExitFailoverMS) * time.Millisecond,
		OnSwitch: func(from, to netip.AddrPort, reason string) {
			b, _ := json.Marshal(map[string]any{"status": "exit_failover", "from": from.String(), "to": to.String(), "reason": reason})
			fmt.Println(string(b))
			sr.NoteSwitch(from, to, reason)
		}, OnDeafRecycle: func(line int, silent time.Duration) {
			b, _ := json.Marshal(map[string]any{"status": "deaf_line_recycled", "uplink": line, "silent_ms": silent.Milliseconds()})
			fmt.Println(string(b))
		}, OnProvisioning: func(p *bond.GatewayProvisioning) {
			if link := routed.gvisor.Load(); link != nil {
				if err := link.Configure(p); err != nil {
					fmt.Fprintln(logOut, "gVisor gateway provisioning rejected:", err)
				}
			}
		}, Key: key, Session: session, Server: peer, Uplinks: specs, Available: available, OpenVirtual: pppoeOpen(pppoeMgr),
		MTU: clientMTU, Discover: cfg.PathMTU, Failover: cfg.FailoverReplay, FlowPinning: cfg.FlowPinning, StripeAbove: cfg.StripeAbove, FastLaneAbove: cfg.FastLaneAbove, ParityRowsMin: cfg.ParityRowsMin, ParityRowsMax: cfg.ParityRowsMax,
		InitialMbps: max(cfg.InitialMbps, 1), MaxMbps: max(cfg.MaxMbps, 100), Deliver: routed.Deliver, Outer: outer, QoS: &qosSettings, LossTracking: cfg.LossTracking, LabMode: cfg.LabMode, CompactFrames: cfg.CompactFrames, DelayControl: cfg.DelayControl, StrictDuplication: cfg.StrictDuplication, EvidenceHold: cfg.EvidenceHold, PolicySeed: cfg.PolicySeed, HousekeepingInterval: time.Duration(cfg.HousekeepingMicros) * time.Microsecond, SendBatch: cfg.SendBatch, RepairFastDup: cfg.RepairFastDup, ShortStriped: cfg.ShortStriped}
	c, err := client.New(clientCfg)
	if err != nil {
		return err
	}
	l2dhcp, l2dhcpErr := l2cfg.gvisorDHCP()
	if l2dhcpErr != nil {
		return l2dhcpErr
	}
	var segStore *segstate.Store
	if l2dhcp != nil {
		runtimeDir := filepath.Join(*rootFlag, ".runtime")
		if *statusPath != "" {
			runtimeDir = filepath.Dir(*statusPath)
		}
		segStore = segstate.Open(filepath.Join(runtimeDir, "segment-state.json"), l2cfg.SegmentID, nil)
		l2dhcp.State = segStore
		l2dhcp.LeaseFile = filepath.Join(runtimeDir, "l2-dhcp-leases.json")
		l2dhcp.Logf = func(format string, args ...any) { fmt.Fprintf(logOut, format+"\n", args...) }
	}
	routed.gb = c
	routed.ready = func() bool { return c.Snapshot().Ready > 0 }
	clientIP, err := netip.ParseAddr(cfg.ClientTunnelIP)
	if err != nil {
		return fmt.Errorf("gVisor gateway link needs a valid client_tunnel_ip: %w", err)
	}
	gvisorLink, err := gvisorlink.New(gvisorlink.Options{ClientIP: clientIP, FullConeUDP: cfg.NATFullConeUDP == nil || *cfg.NATFullConeUDP, RouteLAN: l2cfg != nil && l2cfg.RouteLAN, ClassifyFrame: func(frame []byte, now time.Time) (bond.QueuedPacket, bool) {
		return routedFramePolicy(classifier, frame, now)
	}, Send: c.Submit, DeliverIP: bridge.Deliver, DHCP: l2dhcp, LANWrite: func(f []byte) {
		if b := activeL2.Load(); b != nil {
			b.ToAdapter(f)
		}
	}})
	if err != nil {
		return fmt.Errorf("create client gVisor gateway link: %w", err)
	}
	routed.gvisor.Store(gvisorLink)
	startStackView(ctx, gvisorLink, *stackViewPath)
	startGateway(ctx, gvisorLink, *gatewayDirFlag)
	startLANHostProxies(ctx, gvisorLink, cfg.LANHostProxies, func(format string, args ...any) { fmt.Fprintf(logOut, format+"\n", args...) })
	startLANForwards(ctx, gvisorLink, filepath.Join(*rootFlag, ".runtime"), func(format string, args ...any) { fmt.Fprintf(logOut, format+"\n", args...) })
	startLANUDPForwards(ctx, gvisorLink, filepath.Join(*rootFlag, ".runtime"), func(format string, args ...any) { fmt.Fprintf(logOut, format+"\n", args...) })
	defer gvisorLink.Close()
	if sr != nil {
		sr.run(ctx, sloOpts, routed, c.Snapshot, func() []bond.Alarm {
			if a := curAlarms.Load(); a != nil {
				return *a
			}
			return nil
		}, logOut)
	}
	errHist := errhist.New()
	var lostRaw lostMeter
	if *statusPath != "" {
		errHist.Load(errhist.SavePath(*statusPath))
	}
	rdns, rerr := newReverseDNS(filepath.Dir(*statusPath), cfg.ReverseDNS)
	if rerr != nil {
		return rerr
	}
	if rdns != nil {
		go rdns.run(ctx, c.Snapshot, func(m string) { fmt.Fprintln(logOut, m) })
	}
	bridge.Uplink = routed
	localExits := &localExitHolder{}
	if _, lerr := localExits.apply(cfg.LocalExit, specs); lerr != nil {
		return lerr
	}
	defer localExits.close()
	localHandler := func(frame []byte) ([]byte, bool) { return localExits.handle(frame, gvisorLink.HandleLANFrame) }
	hot := &hotReloader{path: *configPath, specs: specs, applied: cfg, lx: localExits, setStrip: c.SetStripeAbove,
		out: func(m map[string]any) { b, _ := json.Marshal(m); fmt.Println(string(b)) }}
	hotReload.Store(hot)
	go hot.run(ctx)
	if l2cfg != nil {
		if segStore != nil {
			startSegmentState(ctx, l2cfg, segStore, func(format string, args ...any) { fmt.Fprintf(logOut, format+"\n", args...) })
		}
		l2CaptureWait, l2CaptureGen = proxy.waitSettled, proxy.generation
		startL2Bridge(ctx, l2cfg, cfg.InterfaceIDs, classifier, routed.Submit, localHandler, gvisorLink.Counters(), func(m map[string]any) { b, _ := json.Marshal(m); fmt.Println(string(b)) })
	}
	// Wire usage is always counted so link_usage in the status file is real; limits (and the policy push) apply
	// only when link_policies is configured.
	var meter *linkpolicy.Meter
	enforcePolicies := len(cfg.LinkPolicies) > 0
	{
		keys := make([]string, len(specs))
		policies := make([]linkpolicy.Policy, len(specs))
		for i := range specs {
			keys[i] = policyKey(cfg, i) // adapter index as in the Python config, else the uplink slot
			if !enforcePolicies {
				policies[i] = linkpolicy.Default()
				continue
			}
			p, ok := cfg.LinkPolicies[keys[i]]
			if !ok {
				return fmt.Errorf("link_policies has no entry for uplink %d (key %q)", i, keys[i])
			}
			if err := p.Validate(); err != nil {
				return fmt.Errorf("link policy %q: %w", keys[i], err)
			}
			policies[i] = p
		}
		ledger, err := linkpolicy.OpenLedger(*usagePath)
		switch {
		case err == nil:
			meter = linkpolicy.NewMeter(ledger, keys, policies)
		case enforcePolicies:
			return err
		default:
			// Counting only: an unreadable ledger must not stop the client from starting.
			fmt.Fprintln(logOut, "link usage ledger unavailable, usage not counted:", err)
		}
	}
	if err = stack.Start(); err != nil {
		return err
	}
	// Windows: tie the netstack child to a kill-on-close job so it cannot
	// outlive a crashed daemon (process_job.py). Elsewhere the call fails and
	// CommandContext cleanup is all there is.
	if job, jerr := procjob.New(); jerr == nil {
		defer job.Close()
		if aerr := job.Add(stack.Process.Pid); aerr != nil {
			fmt.Fprintln(logOut, "netstack job assignment failed:", aerr)
		}
	}
	var readyOnce sync.Once
	created := time.Now()
	errs := make(chan error, 3)
	// The stack stopped draining its stdin: end the session now (which kills the stack and restarts the tunnel)
	// instead of waiting for the hang watchdog to restart the whole client.
	go func() {
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				if beat := bridge.Out.WriteBeat(); !beat.IsZero() && now.Sub(beat) > stackWriteStall {
					errs <- fmt.Errorf("the stack stopped reading its stdin: a write has been blocked for %s", now.Sub(beat).Round(time.Millisecond))
					return
				}
			}
		}
	}()
	go func() {
		select {
		case e := <-proxyFail:
			errs <- e
		case <-ctx.Done():
		}
	}()
	if *statusPath != "" {
		if err := c.OpenOutageLog(absPath(filepath.Join(filepath.Dir(*statusPath), "outages"))); err != nil {
			fmt.Fprintln(os.Stderr, "outage log:", err)
		} else {
			defer c.CloseOutageLog()
		}
	}
	{
		sink := func(source string, ok bool, note string) { c.NoteComponent(source, ok, note) }
		healthSink.Store(&sink)
		ids := append([]string(nil), cfg.InterfaceIDs...)
		var lanIDs []struct {
			ID string `json:"interface_id"`
		}
		if json.Unmarshal(cfg.LANDevices, &lanIDs) == nil {
			for _, d := range lanIDs {
				ids = append(ids, d.ID)
			}
		}
		go startDriverHealth(ctx, c, ids)
	}
	go func() { errs <- c.Run(ctx) }()
	startHangWatch(ctx, filepath.Join(*rootFlag, ".runtime"), func() time.Time {
		return watchBeat(c.LoopBeat(), olderNonZero(c.DeliverBeat(), bridge.Out.WriteBeat()))
	},
		func(f string, a ...any) { fmt.Fprintf(logOut, f+"\n", a...) }, spawnRecovery, os.Exit)
	startDishWatch(ctx, cfg.Dish, c)
	startDishGrid(ctx, cfg.Dish, c)
	linePublicIP := publicip.New(len(specs))
	linePublicIP.Logf = func(f string, a ...any) { fmt.Fprintf(logOut, f+"\n", a...) }
	linePublicIP.SetSpecs(specs, available)
	publicIPs.Store(linePublicIP)
	go linePublicIP.Run(ctx)
	var lastMu sync.Mutex
	lastSpecs, lastAvail := append([]uplink.Spec(nil), specs...), append([]bool(nil), available...)
	var rawUpdate func(sp []uplink.Spec, avail []bool) error
	updateAdapters := func(sp []uplink.Spec, avail []bool) error {
		lastMu.Lock()
		lastSpecs, lastAvail = append([]uplink.Spec(nil), sp...), append([]bool(nil), avail...)
		lastMu.Unlock()
		return rawUpdate(sp, overlayPPPoE(pppoeMgr, cfg.PPPoELines, append([]bool(nil), avail...), len(sp)))
	}
	rawUpdate = func(sp []uplink.Spec, avail []bool) error {
		linePublicIP.SetSpecs(sp, avail)
		failed, err := c.UpdateUplinks(sp, avail)
		for _, f := range failed {
			fmt.Fprintln(logOut, "uplink rebind failed:", f)
		}
		if err == nil && len(failed) > 0 {
			return fmt.Errorf("%d uplinks could not bind; retrying", len(failed))
		}
		return err
	}
	onAdapterError := func(err error) { fmt.Fprintln(logOut, "adapter update failed:", err) }
	if pppoeMgr != nil {
		// A PPPoE session coming up or going down parks or revives its slot like an adapter would.
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-pppoeMgr.Changes():
					lastMu.Lock()
					sp, av := append([]uplink.Spec(nil), lastSpecs...), append([]bool(nil), lastAvail...)
					lastMu.Unlock()
					if err := updateAdapters(sp, av); err != nil {
						onAdapterError(err)
					}
				}
			}
		}()
	}
	if useInventory {
		go adapterwatch.RunInventory(ctx, 2*time.Second, slots, uplink.Adapters, uplink.InterfaceFor, updateAdapters, onAdapterError)
	} else {
		go adapterwatch.Run(ctx, 2*time.Second, slots, uplink.InterfaceFor, updateAdapters, onAdapterError)
	}
	if lanMgr != nil {
		go func() {
			proxy.waitSettled(ctx)
			for ctx.Err() == nil {
				lanMgr.maintain(ctx)
				time.Sleep(time.Second)
			}
		}()
	}
	go func() { errs <- bridge.Pump(stdout) }()
	go func() {
		var health bond.Health
		var metrics *metricsLog
		if *statusPath != "" {
			metrics = newMetricsLog(filepath.Join(filepath.Dir(*statusPath), "metrics.jsonl"))
		}
		lastAlarms := ""
		for tick := 0; ctx.Err() == nil; tick++ {
			time.Sleep(time.Second)
			s := c.Snapshot()
			if s.Ready > 0 {
				readyOnce.Do(ready)
			}
			quality, _ := s.QoS["path_quality"].([]bond.PathQuality)
			timeouts := make([]float64, len(quality))
			for i, q := range quality {
				timeouts[i] = q.FeedbackTimeoutRatio
			}
			alarms := health.Observe(s.Receiver.FeedbackReceived, s.Receiver.FeedbackRejected, timeouts)
			curAlarms.Store(&alarms)
			if text := fmt.Sprint(alarms); text != lastAlarms {
				lastAlarms = text
				if len(alarms) == 0 {
					fmt.Fprintln(logOut, "transport health: alarms cleared")
				}
				for _, a := range alarms {
					fmt.Fprintf(logOut, "transport health ALARM %s link=%d: %s\n", a.Kind, a.Link, a.Detail)
				}
			}
			if tick%5 == 0 {
				if err := metrics.Append(metricsSample(s, time.Now(), alarms)); err != nil {
					fmt.Fprintln(logOut, "metrics write failed:", err)
				}
			}
			if meter != nil {
				wire := make([][2]uint64, len(specs))
				for _, p := range s.Paths {
					if p.Local < len(wire) {
						wire[p.Local] = [2]uint64{p.WireTX, p.WireRX}
					}
				}
				if policies, changed, err := meter.Update(wire); err != nil {
					fmt.Fprintln(logOut, "usage metering failed:", err)
				} else if publishLinkUsage(meter); changed && enforcePolicies {
					if err := c.SetPolicies(policies); err != nil {
						fmt.Fprintln(logOut, "policy update failed:", err)
					}
				}
			}
			if err := capture.flush(); err != nil {
				fmt.Fprintln(logOut, "application history write failed:", err)
			}
			osErrors, osOK := osUDPReceiveErrors()
			ec := errorCounters(s, osErrors, osOK)
			ec["never_arrived"] = lostRaw.step(s.Reorder.Skipped, s.Reorder.Late)
			errHist.Observe(ec)
			errHist.Links(linkHealth(s))
			errHist.Health(linkCounts(s))
			if netProbe != nil {
				netProbe.poll()
			}
			if *statusPath != "" && tick%60 == 0 {
				if err := errHist.Save(errhist.SavePath(*statusPath)); err != nil {
					fmt.Fprintln(logOut, "error history write failed:", err)
				}
			}
			if *statusPath != "" {
				doc := statusDocument(cfg, peer, created, s, bridge, lanMgr, localMgr, capture, c.DFEnforced(), alarms)
				doc["gvisor_link"] = gvisorLink.Status()
				doc["slo"] = sr.status()
				doc["reverse_dns"] = rdns.status()
				doc["error_history"] = errHist.View()
				doc["internet_ping"] = netProbe.pingStatus()
				doc["speedtest"] = netProbe.speedStatus()
				if err := status.WriteJSON(*statusPath, doc); err != nil {
					fmt.Fprintln(logOut, "status write failed:", err)
				}
			}
			line := fmt.Sprintf("{\"status\":\"running\",\"ready\":%d,\"uplinks\":%d,\"outbound\":%d,\"injected\":%d}\n", s.Ready, s.Uplinks, bridge.Outbound.Load(), bridge.Injected.Load())
			fmt.Print(line)
			if *ttyPath != "" {
				io.WriteString(relayOnly, line)
			}
		}
	}()
	err = <-errs
	// Ending a session must not hang. If teardown takes more than teardownLimit (a blocked pipe, a stuck close) the
	// session's own hang watchdog is already gone with its context, so this guard dumps the stacks and restarts the
	// client (2026-12-20 03:13: the stack died, the process stayed up with no tunnel until the user disconnected).
	teardownDone := make(chan struct{})
	defer close(teardownDone)
	go guardTeardown(teardownDone, filepath.Join(*rootFlag, ".runtime"), func(f string, a ...any) { fmt.Fprintf(logOut, f+"\n", a...) })
	stop()
	_ = stack.Wait()
	if parent.Err() != nil {
		return nil // stopped on request
	}
	return err
}

func run() error {
	printVersion := flag.Bool("version", false, "print the build commit and exit")
	flag.Parse()
	if *printVersion {
		fmt.Println(buildinfo.ID())
		return nil
	}
	if *stackPath == "" {
		return fmt.Errorf("-netstack is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var logOut, relayOnly io.Writer = os.Stderr, io.Discard
	if *ttyPath != "" {
		configIdentity, err := filepath.Abs(*configPath)
		if err != nil {
			return err
		}
		relay, err := ttyrelay.Start(ttyrelay.Options{Metadata: *ttyPath, ConfigPath: configIdentity})
		if err != nil {
			return fmt.Errorf("log relay: %w", err)
		}
		defer relay.Close()
		logOut, relayOnly = io.MultiWriter(os.Stderr, relay), relay
	}
	if *superviseFlag {
		if *ttyPath == "" {
			return fmt.Errorf("-supervise needs -tty (the relay is how stop and restart arrive)")
		}
		owner := launcher.NewOwner()
		defer owner.Close()
		go ttyrelay.ServeSupervisor(ctx, *ttyPath, owner, nil)
		status := launcher.Supervise(ctx, owner, func(c context.Context, ready func()) error {
			return session(c, ready, logOut, relayOnly)
		}, launcher.Options{Once: *onceFlag, InitiallyStopped: *stoppedFlag, AutoRestart: true, Log: func(m string) { fmt.Fprintln(logOut, m) }})
		if status != 0 {
			return fmt.Errorf("the tunnel failed (see the log)")
		}
		return nil
	}
	if *ttyPath != "" {
		// Register as the control owner so `ttyrelay control stop` ends the daemon.
		// Restart needs -supervise, which relaunches the tunnel.
		go func() {
			err := ttyrelay.ServeOwner(ctx, *ttyPath, func(command string) (string, error) {
				if command == "stop" {
					stop()
					return "stopping", nil
				}
				return "running", fmt.Errorf("%s needs -supervise: without it the daemon has no supervisor to relaunch it", command)
			})
			if err != nil && ctx.Err() == nil {
				fmt.Fprintln(logOut, "log relay owner ended:", err)
			}
		}()
	}
	return session(ctx, func() {}, logOut, relayOnly)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// statusDocument is the Python-compatible subset of userspace-status.json the
// control tooling reads: identity, state, peer, per-path transport and counters.
func statusDocument(cfg fileConfig, peer netip.AddrPort, created time.Time, s client.Snapshot, b *stackio.Bridge, l *lanManager, localMgr *localNetworkManager, capture *appCapture, df []bool, alarms []bond.Alarm) map[string]any {
	state := "connecting"
	if s.Ready > 0 {
		state = "running"
	}
	paths := make([]map[string]any, 0, len(s.Paths))
	lineIPs := publicIPs.Load().Snapshot()
	quality, _ := s.QoS["path_quality"].([]bond.PathQuality)
	aligned := pathQualities(s.Paths, quality)
	for pi, p := range s.Paths {
		var pub publicip.Info
		if p.Local >= 0 && p.Local < len(lineIPs) {
			pub = lineIPs[p.Local]
		}
		line := lineStatus(cfg, p.Local)
		line["quality"] = qualityStatus(aligned[pi])
		paths = append(paths, map[string]any{"name": line["name"], "role": line["role"], "cap_up_mbps": line["cap_up_mbps"], "cap_down_mbps": line["cap_down_mbps"], "note": line["note"], "groups": line["groups"], "always_copy": line["always_copy"], "quality": line["quality"],
			"public_ip": pub.IP, "public_ip_checked": pub.Checked, "public_ip_error": pub.Error, "local_addr": pub.LocalAddr, "slot": p.Local, "ready": p.Ready, "healthy": p.Healthy, "suspect": p.Suspect,
			"rtt_ms": p.RTTMilliseconds, "rtt_jitter_ms": p.JitterMilliseconds, "wire_tx_bytes": p.WireTX, "wire_rx_bytes": p.WireRX,
			"bfd": p.BFD, "frer": frerStatus(p), "policy_confirmed": p.PolicyConfirmed, "remote": p.Endpoint.String(), "mtu": mtuStatus(p, df)})
	}
	if s.Exit.Active.IsValid() {
		peer = s.Exit.Active
	}
	doc := map[string]any{"pid": os.Getpid(), "created": float64(created.UnixNano()) / 1e9, "updated_at": float64(time.Now().UnixNano()) / 1e9,
		"build": buildinfo.Map("client"), "state": state, "error": nil, "peer": []any{peer.Addr().String(), peer.Port()}, "backend": "go",
		"transport": map[string]any{"paths": paths, "receive": s.Receiver, "send": s.Sender, "reorder": s.Reorder, "queue": s.Queue, "loop": s.Loop, "outages": s.Outages},
		"versions":  map[string]any{"client": s.ClientVersion, "server": s.ServerVersion, "server_state": s.ServerState},
		"runtime":   runtimeStats(), "rx_gaps": client.RxGapStats(), "stack_write": b.Out.Timing(),
		"packets": map[string]any{"outbound": b.Outbound.Load(), "injected": b.Injected.Load(), "dropped": b.Dropped.Load(), "malformed": b.Malformed.Load()},
		"dish":    dishStatusDoc(), "qos": s.QoS, "gateway_provisioning": s.Provisioning, "link_usage": linkUsageDoc(), "lan_devices": l.status(), "l2_bridge": l2Status(), "local_exit": localExitStatusDoc(), "hot_reload": hotReloadStatusDoc(), "vlan_uplinks": vlanStatus(), "local_networks": localMgr.status(), "device_usage": l.usageStatus(), "lan_access": l.accessStatus(), "alarms": alarms, "loss_causes": lossCauses(s), "exit": exitStatusDoc(s.Exit)}
	if l != nil && l.hotspot != nil {
		doc["hotspot"] = l.hotspot.Status(time.Now())
	}
	if capture != nil {
		capture.status(doc)
	}
	return doc
}

// frerStatus is the 802.1CB / IEC 62439-3 view of a path: which path delivered first, how
// far behind the second copy lands, what the peer says about its own paths.
func frerStatus(p bond.PathSnapshot) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"first_wins", "late_copies", "skew_ms", "skew_max_ms", "first_share", "latent_error", "supervision"} {
		if v, ok := p.Budget[k]; ok {
			out[k] = v
		}
	}
	return out
}

// mtuStatus is a path's `mtu` entry (nil without discovery): the prober's
// stats plus skips and whether the socket enforces don't-fragment.
func mtuStatus(p bond.PathSnapshot, df []bool) any {
	if p.MTU == nil {
		return nil
	}
	failed := append([]int{}, p.MTU.FailedSizes...)
	sort.Ints(failed)
	enforced := p.Local >= 0 && p.Local < len(df) && df[p.Local]
	return map[string]any{"path_mtu": p.MTU.PathMTU, "ceiling": p.MTU.Ceiling, "confirmed": p.MTU.Confirmed, "capable": p.MTU.Capable,
		"state": p.MTU.State, "probe_count": p.MTU.ProbeCount, "probe_size": p.MTU.ProbeSize,
		"rounds": p.MTU.Rounds, "acks": p.MTU.Acks, "failed_sizes": failed, "skips": p.MTUSkips, "df_enforced": enforced}
}

func absPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// publicIPs holds the per-line public address prober (nil until the client starts).
var publicIPs atomic.Pointer[publicip.Prober]
