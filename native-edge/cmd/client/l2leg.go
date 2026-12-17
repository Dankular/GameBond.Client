package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/gvisorlink"
	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/segstate"
	"github.com/Dankular/GameBond.Core/bond"
)

// l2BridgeConfig is the optional "l2_bridge" section: one adapter whose device is bridged onto
// the exit's network as is (own MAC, own DHCP) instead of terminated by the LAN gateway. The
// adapter must not also appear in lan_devices or uplinks.
type l2BridgeConfig struct {
	Enabled       bool   `json:"enabled"`
	Name          string `json:"name"`
	InterfaceID   string `json:"interface_id"`
	InterfaceName string `json:"interface_name"`
	// InterfaceDescription, InterfaceAlias and InterfaceMAC describe the adapter without its GUID (Windows). When
	// the adapter named by interface_id disappears (a replaced or re-enumerated USB adapter gets a new GUID) the
	// client rebinds to the one adapter that matches them, instead of retrying a dead GUID forever.
	InterfaceDescription string            `json:"interface_description,omitempty"`
	InterfaceAlias       string            `json:"interface_alias,omitempty"`
	InterfaceMAC         string            `json:"interface_mac,omitempty"`
	FrameMTU             int               `json:"frame_mtu"`
	MACLimit             int               `json:"mac_limit"`
	BroadcastPPS         float64           `json:"broadcast_pps"`
	MulticastPPS         float64           `json:"multicast_pps"`
	UnknownUnicastPPS    float64           `json:"unknown_unicast_pps"`
	TunnelVLAN           bond.L2VLANPolicy `json:"tunnel_vlan,omitempty"`
	LANVLAN              bond.L2VLANPolicy `json:"lan_vlan,omitempty"`
	// DHCP makes the client's gVisor link answer DHCP for the bridged device (fixed reservations
	// only) instead of the exit. Omit it to leave DHCP to the exit.
	DHCP *l2DHCPConfig `json:"dhcp,omitempty"`
	// RouteLAN makes the client the bridged devices' router: their traffic is forwarded and masqueraded by the
	// client's own stack and leaves as one client address, so no exit holds LAN state. Needs the DHCP section's
	// virtual LAN NIC (a delegated or local DHCP). Default off; see docs/client-routed-nat-and-exits.md.
	RouteLAN bool `json:"route_lan,omitempty"`
	// SegmentID names the segment in the declared segment-state document (default "home-lan").
	SegmentID string `json:"segment_id,omitempty"`
	// SegmentStatePush, when it has a url, PUTs the segment-state document to a control plane. Off by default.
	SegmentStatePush *l2SegmentPush `json:"segment_state_push,omitempty"`
}

// l2SegmentPush is the "l2_bridge.segment_state_push" section.
type l2SegmentPush struct {
	URL             string `json:"url"`
	TokenFile       string `json:"token_file,omitempty"`
	IntervalSeconds int    `json:"interval_seconds,omitempty"` // default 60
}

// l2DHCPConfig is the "l2_bridge.dhcp" section.
type l2DHCPConfig struct {
	Reservations []l2Reservation `json:"reservations"`
	DNS          []string        `json:"dns,omitempty"`
	LeaseSeconds int             `json:"lease_seconds,omitempty"` // default 86400
	// RangeStart and RangeEnd are the dynamic pool for devices without a reservation (default:
	// host numbers 100-249 of the provisioned subnet).
	RangeStart string `json:"range_start,omitempty"`
	RangeEnd   string `json:"range_end,omitempty"`
	// ProxySources are the Ethernet source addresses of Wi-Fi client bridges (repeaters, powerline adapters that joined
	// the access point). They rewrite the source MAC of the device behind them, so its DHCP request would otherwise be
	// dropped as a spoof. Only these exact addresses are exempt.
	ProxySources []string `json:"proxy_sources,omitempty"`
	// SkipChaddrCheck disables the DHCP client-address (anti-spoof) check for all sources. Off by default.
	SkipChaddrCheck bool `json:"skip_chaddr_check,omitempty"`
}

type l2Reservation struct {
	MAC  string `json:"mac"`
	IP   string `json:"ip"`
	Name string `json:"name,omitempty"`
}

// gvisorDHCP converts the section into the link's DHCP settings (nil when absent).
func (c *l2BridgeConfig) gvisorDHCP() (*gvisorlink.DHCPConfig, error) {
	if c == nil {
		return nil, nil
	}
	if c.DHCP == nil {
		// No local override: still serve whatever the exit delegates in its provisioning.
		return &gvisorlink.DHCPConfig{}, nil
	}
	out := &gvisorlink.DHCPConfig{LeaseSeconds: c.DHCP.LeaseSeconds, SkipChaddrCheck: c.DHCP.SkipChaddrCheck}
	for i, r := range c.DHCP.Reservations {
		mac, err := net.ParseMAC(r.MAC)
		if err != nil || len(mac) != 6 {
			return nil, fmt.Errorf("l2_bridge.dhcp.reservations[%d].mac is not an Ethernet address", i)
		}
		ip, err := netip.ParseAddr(r.IP)
		if err != nil || !ip.Is4() {
			return nil, fmt.Errorf("l2_bridge.dhcp.reservations[%d].ip is not an IPv4 address", i)
		}
		var m [6]byte
		copy(m[:], mac)
		out.Reservations = append(out.Reservations, lan.Reservation{MAC: m, IP: ip, Name: r.Name})
	}
	for i, p := range c.DHCP.ProxySources {
		mac, err := net.ParseMAC(p)
		if err != nil || len(mac) != 6 || mac[0]&1 != 0 {
			return nil, fmt.Errorf("l2_bridge.dhcp.proxy_sources[%d] is not a unicast Ethernet address", i)
		}
		if out.ProxySources == nil {
			out.ProxySources = map[[6]byte]bool{}
		}
		var m [6]byte
		copy(m[:], mac)
		out.ProxySources[m] = true
	}
	for i, d := range c.DHCP.DNS {
		a, err := netip.ParseAddr(d)
		if err != nil || !a.Is4() {
			return nil, fmt.Errorf("l2_bridge.dhcp.dns[%d] is not an IPv4 address", i)
		}
		out.DNS = append(out.DNS, a)
	}
	if (c.DHCP.RangeStart == "") != (c.DHCP.RangeEnd == "") {
		return nil, errors.New("l2_bridge.dhcp.range_start and range_end must be set together")
	}
	if c.DHCP.RangeStart != "" {
		var err error
		if out.RangeStart, err = netip.ParseAddr(c.DHCP.RangeStart); err != nil || !out.RangeStart.Is4() {
			return nil, errors.New("l2_bridge.dhcp.range_start is not an IPv4 address")
		}
		if out.RangeEnd, err = netip.ParseAddr(c.DHCP.RangeEnd); err != nil || !out.RangeEnd.Is4() {
			return nil, errors.New("l2_bridge.dhcp.range_end is not an IPv4 address")
		}
	}
	if len(out.Reservations) == 0 && len(out.DNS) == 0 && !out.RangeStart.IsValid() {
		return nil, errors.New("l2_bridge.dhcp needs a reservation, a dns server or a range (omit the section to use the exit's delegation)")
	}
	if err := out.Validate(); err != nil {
		return nil, fmt.Errorf("l2_bridge.dhcp: %w", err)
	}
	return out, nil
}

func tunnelClientMTU(outerMTU int, l2cfg *l2BridgeConfig) int {
	mtu := outerMTU + bond.Overhead + 24
	if l2cfg != nil {
		mtu += l2cfg.EgressTagOverhead()
	}
	return mtu
}

func (c *l2BridgeConfig) EgressTagOverhead() int {
	if c == nil {
		return 0
	}
	return max(c.TunnelVLAN.EgressTagOverhead(), c.LANVLAN.EgressTagOverhead())
}

func parseL2Bridge(raw json.RawMessage) (*l2BridgeConfig, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var c l2BridgeConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("l2_bridge: %w", err)
	}
	if !c.Enabled {
		return nil, nil
	}
	if c.InterfaceID == "" && c.InterfaceName == "" && c.InterfaceDescription == "" && c.InterfaceAlias == "" && c.InterfaceMAC == "" {
		return nil, errors.New("l2_bridge needs interface_id, interface_description, interface_alias or interface_mac (Windows), or interface_name (Linux)")
	}
	if c.Name == "" {
		c.Name = "l2-bridge"
	}
	if c.FrameMTU == 0 {
		c.FrameMTU = bond.DefaultL2FrameMTU
	}
	if c.FrameMTU < 600 || c.FrameMTU > 1500 {
		return nil, errors.New("l2_bridge frame_mtu must be 600-1500")
	}
	if c.MACLimit < 0 || c.MACLimit > 4096 || c.BroadcastPPS < 0 || c.MulticastPPS < 0 || c.UnknownUnicastPPS < 0 {
		return nil, errors.New("l2_bridge limits must not be negative (mac_limit <= 4096)")
	}
	if err := c.TunnelVLAN.Validate(); err != nil {
		return nil, fmt.Errorf("l2_bridge.tunnel_vlan: %w", err)
	}
	if err := c.LANVLAN.Validate(); err != nil {
		return nil, fmt.Errorf("l2_bridge.lan_vlan: %w", err)
	}
	if _, err := c.gvisorDHCP(); err != nil {
		return nil, err
	}
	if c.SegmentID == "" {
		c.SegmentID = "home-lan"
	}
	if p := c.SegmentStatePush; p != nil && p.URL != "" {
		u, err := url.Parse(p.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, errors.New("l2_bridge.segment_state_push.url must be an http(s) URL")
		}
		if p.IntervalSeconds < 0 || p.IntervalSeconds > 86400 {
			return nil, errors.New("l2_bridge.segment_state_push.interval_seconds must be 0-86400")
		}
	}
	return &c, nil
}

// l2LinkBounced is signalled when the bridged adapter's link went down and came back.
var l2LinkBounced = make(chan struct{}, 1)

var (
	activeL2         atomic.Pointer[lan.L2Bridge]
	l2Configured     atomic.Bool
	l2Promiscuous    atomic.Bool   // the adapter's hardware receive filter is held open
	l2PromiscuousWhy atomic.Value  // string: why it is not
	l2Orphans        atomic.Uint64 // L2 payloads that arrived while no bridge was up
	l2LastError      atomic.Value  // string
	l2SegState       atomic.Pointer[segstate.Store]
	l2SegPusher      atomic.Pointer[segstate.Pusher]
)

// startSegmentState runs the segment-state store (debounced persistence), keeps its device table
// in step with the bridge's learned MACs, and starts the optional pusher. Nothing here is on the
// data path: the pusher has its own goroutine and only ever reads a snapshot.
func startSegmentState(ctx context.Context, c *l2BridgeConfig, store *segstate.Store, logf func(string, ...any)) {
	l2SegState.Store(store)
	go store.Run(ctx)
	go func() {
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			if b := activeL2.Load(); b != nil {
				for _, d := range b.Devices() {
					store.Seen(d.MAC, c.Name)
				}
			}
			store.Prune(24 * time.Hour)
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	if p := c.SegmentStatePush; p != nil && p.URL != "" {
		pusher := segstate.NewPusher(segstate.PushConfig{URL: p.URL, TokenFile: p.TokenFile, Interval: time.Duration(p.IntervalSeconds) * time.Second}, store, nil, logf)
		l2SegPusher.Store(pusher)
		go pusher.Run(ctx)
	}
}

func segmentStatus() map[string]any {
	store := l2SegState.Load()
	if store == nil {
		return nil
	}
	d := store.Snapshot()
	m := map[string]any{"segment_id": d.SegmentID, "revision": d.Revision, "devices": len(d.Devices), "reservations": len(d.Reservations), "write_errors": store.WriteErrors()}
	if p := l2SegPusher.Load(); p != nil {
		m["push"] = p.Stats()
	}
	return m
}

// deliverL2 hands an L2 payload to the running bridge. It reports whether the payload was L2, so
// the caller never passes a frame to the IP stack even when the adapter is down.
func deliverL2(p []byte) bool {
	if len(p) == 0 || p[0] != bond.L2Marker {
		return false
	}
	if b := activeL2.Load(); b != nil {
		b.Deliver(p)
	} else {
		l2Orphans.Add(1)
	}
	return true
}

// l2Status is the panel's l2_bridge block.
func l2Status() any {
	if !l2Configured.Load() {
		return nil
	}
	st := map[string]any{"up": false, "orphans": l2Orphans.Load()}
	if b := activeL2.Load(); b != nil {
		st = b.Stats()
		st["up"], st["orphans"] = true, l2Orphans.Load()
		st["devices"] = b.Devices()
	}
	if seg := segmentStatus(); seg != nil {
		st["segment_state"] = seg
	}
	st["promiscuous"] = l2Promiscuous.Load()
	if why, _ := l2PromiscuousWhy.Load().(string); why != "" {
		st["promiscuous_error"] = why
	}
	if e, _ := l2LastError.Load().(string); e != "" {
		st["error"] = e
	}
	return st
}

// deafTapAfter is how long a tap may stay silent before it is reopened. A tap that has never
// delivered a frame since it opened is the deaf-after-restart case and is reopened quickly. One that
// has been delivering is merely on a quiet segment (a PS5 idling on a menu sends less than a frame
// every 15 s), and reopening it is itself disruptive: it takes the packet driver out of tunnel mode,
// the USB adapter's link bounces, and every device behind it loses its connection.
func deafTapAfter(framesRead uint64) time.Duration {
	if framesRead == 0 {
		return 15 * time.Second
	}
	return 3 * time.Minute
}

// l2RetryDelay is how long the supervisor waits before opening the adapter again: a failing or unplugged
// adapter is retried every five seconds, but a reopen the bridge asked for itself starts at once, so a link
// flap costs the devices behind it well under a second of bridge downtime rather than five.
func l2RetryDelay(deliberate bool) time.Duration {
	if deliberate {
		return 300 * time.Millisecond
	}
	return 5 * time.Second
}

// tapIsDeaf reports a window in which the adapter received frames but the bridge read none of them.
// Thirty frames rules out a quiet segment: ARP and DHCP chatter alone exceeds that in ten seconds.
func tapIsDeaf(nicDelta, tapDelta uint64, haveBaseline bool) bool {
	return haveBaseline && nicDelta >= 30 && tapDelta == 0
}

var lastDeafFix, lastCycle time.Time

// linkBounceGrace is how long the bridge waits after an adapter link bounce before judging the tap.
const linkBounceGrace = 4 * time.Second

// linkBounceNeedsReopen reports whether the tap went deaf across a bounce: no frame was read since it.
func linkBounceNeedsReopen(framesBefore, framesAfter uint64) bool { return framesAfter == framesBefore }

// l2CaptureWait and l2CaptureGen tie the bridge's driver handle to application capture. ProxiFyre also opens the
// Windows Packet Filter driver, and the driver serves the handle opened last: a bridge handle older than ProxiFyre's
// is starved of IPv4 (ARP still arrives, unicast DHCP renewals and replies to the client never do). The bridge therefore
// opens after ProxiFyre attaches and reopens whenever ProxiFyre attaches again.
var (
	l2CaptureWait func(context.Context)
	l2CaptureGen  func() int64
)

// startL2Bridge keeps the bridged adapter open: an unplugged or failing adapter is retried every
// five seconds and never stops the tunnel.
func startL2Bridge(ctx context.Context, c *l2BridgeConfig, excludeAdapters []string, classifier *bond.Classifier, submit func(bond.QueuedPacket) bool, local lan.LocalHandler, counters *lan.LocalCounters, out func(map[string]any)) {
	l2Configured.Store(true)
	adapter := newBridgeAdapter(c, excludeAdapters)
	go holdPromiscuous(ctx, adapter.ID, out)
	go func() {
		lastHealErr := ""
		for ctx.Err() == nil {
			// The configured adapter may have been replaced since the last attempt: find its successor.
			if to, from, changed, herr := adapter.heal(); changed {
				lastHealErr = ""
				out(map[string]any{"status": "l2_bridge_adapter_rebound", "name": c.Name, "from": from, "to": to.ID, "alias": to.Alias, "description": to.Description})
			} else if herr != nil && herr.Error() != lastHealErr {
				lastHealErr = herr.Error()
				out(map[string]any{"status": "l2_bridge_adapter_unresolved", "name": c.Name, "error": herr.Error()})
			}
			var reopenNow atomic.Bool // a deliberate reopen (link bounce, deaf tap) retries at once
			if l2CaptureWait != nil {
				l2CaptureWait(ctx)
			}
			captureGen := int64(0)
			if l2CaptureGen != nil {
				captureGen = l2CaptureGen()
			}
			io, err := openFrameIO(lan.DeviceConfig{Name: c.Name, InterfaceID: adapter.ID(), InterfaceName: c.InterfaceName})
			if err == nil {
				io = lan.NewThreadedIO(io, 0) // driver ioctls on their own goroutines, off the bridge's loop
				b := lan.NewL2Bridge(lan.L2BridgeConfig{Name: c.Name, FrameMTU: c.FrameMTU, MACLimit: c.MACLimit,
					TunnelVLAN: c.TunnelVLAN, LANVLAN: c.LANVLAN,
					BroadcastPPS: c.BroadcastPPS, MulticastPPS: c.MulticastPPS, UnknownUnicastPPS: c.UnknownUnicastPPS}, io, classifier, submit)
				b.SetLocalHandler(local)
				b.SetLocalCounters(counters)
				activeL2.Store(b)
				l2LastError.Store("")
				out(map[string]any{"status": "l2_bridge_up", "name": c.Name})
				// An adapter restart invalidates the driver's tap on it: the handle stays open but never
				// delivers another frame. The promiscuous watcher signals each link-down then link-up, and
				// the bridge reopens the adapter.
				runCtx, stopRun := context.WithCancel(ctx)
				// A tap that has delivered nothing for 15 s while the link is up is deaf (the driver can lose
				// its binding on a client restart); reopen it, at most every 15 s. A quiet segment still
				// carries ARP and DHCP chatter, so silence is a fault, not idleness. This must not depend on
				// promiscuous mode: an unelevated client cannot enable it, and would then keep a deaf tap forever.
				go func() {
					tick := time.NewTicker(5 * time.Second)
					defer tick.Stop()
					lastRead, since := uint64(0), time.Now()
					var lastNIC, lastTap uint64
					lastNICOK := false
					deafWindows := 0
					for {
						select {
						case <-runCtx.Done():
							return
						case <-tick.C:
							if l2CaptureGen != nil && l2CaptureGen() != captureGen {
								out(map[string]any{"status": "l2_bridge_reopen", "name": c.Name, "reason": "application capture attached after the bridge"})
								reopenNow.Store(true)
								stopRun()
								return
							}
							// The adapter's own receive counter keeps moving while a deaf tap delivers nothing: the
							// driver lost its binding although the wire is busy. Two silent windows in a row is
							// proof, so reopen at once; if that was needed again soon after, the driver itself is
							// wedged and the adapter is cycled.
							if nic, ok := adapterRxPackets(adapter.ID()); ok {
								n := b.FramesRead()
								if tapIsDeaf(nic-lastNIC, n-lastTap, lastNICOK) {
									deafWindows++
								} else {
									deafWindows = 0
								}
								lastNIC, lastTap, lastNICOK = nic, n, true
								if deafWindows >= 2 {
									reason := "adapter receiving but tap deaf"
									if time.Since(lastDeafFix) < 2*time.Minute && time.Since(lastCycle) > 3*time.Minute {
										lastCycle = time.Now()
										if err := cycleBridgeAdapter(adapter.ID()); err != nil {
											reason += "; adapter cycle failed: " + err.Error()
										} else {
											reason += "; adapter cycled"
										}
									}
									lastDeafFix = time.Now()
									out(map[string]any{"status": "l2_bridge_reopen", "name": c.Name, "reason": reason})
									reopenNow.Store(true)
									stopRun()
									return
								}
							}
							if n := b.FramesRead(); n != lastRead {
								lastRead, since = n, time.Now()
							} else if time.Since(since) >= deafTapAfter(n) {
								out(map[string]any{"status": "l2_bridge_reopen", "name": c.Name, "reason": "no frames read for 15 s"})
								reopenNow.Store(true)
								stopRun()
								return
							}
						}
					}
				}()
				go func() {
					for {
						select {
						case <-l2LinkBounced:
							// A bounce only matters if it left the tap deaf. Reopening is itself disruptive (the packet
							// driver leaves tunnel mode and the USB link bounces again), so a bounce the tap survived,
							// frames still arriving afterwards, must not trigger another reopen.
							before := b.FramesRead()
							select {
							case <-runCtx.Done():
								return
							case <-time.After(linkBounceGrace):
							}
							if linkBounceNeedsReopen(before, b.FramesRead()) {
								out(map[string]any{"status": "l2_bridge_reopen", "name": c.Name, "reason": "adapter link bounced"})
								reopenNow.Store(true)
								stopRun()
								return
							}
							out(map[string]any{"status": "l2_bridge_bounce_survived", "name": c.Name})
						case <-runCtx.Done():
							return
						}
					}
				}()
				err = b.Run(runCtx)
				stopRun()
				activeL2.Store(nil)
				io.Close()
			}
			if err != nil {
				if prev, _ := l2LastError.Load().(string); prev != err.Error() {
					out(map[string]any{"status": "l2_bridge_down", "name": c.Name, "error": err.Error()})
				}
				l2LastError.Store(err.Error())
			}
			select {
			case <-ctx.Done():
			case <-time.After(l2RetryDelay(reopenNow.Load())):
			}
		}
	}()
}
