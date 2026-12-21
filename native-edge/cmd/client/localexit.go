package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/localexit"
	"gamebond.local/nativeedge/uplink"
)

// localExitStatus is the running feature, for the status document (nil when off).
var localExitStatus atomic.Pointer[localExit]

// localExitConfig is the optional "local_exit" section: bridged devices whose internet traffic leaves this PC
// through one of its own lines (NAT'd to that line's public address) instead of through the tunnel and exit.
// Traffic to the virtual LAN itself still goes where it did. Off unless devices are listed.
type localExitConfig struct {
	Devices     []string `json:"devices"`      // device IPv4 addresses on the virtual LAN
	UplinkIndex int      `json:"uplink_index"` // line the traffic exits through (slot in bind)
	LAN         string   `json:"lan"`          // virtual LAN prefix kept on the tunnel (default 10.78.0.0/24)
	// Domains sends only matching sites out of the local line, for every device on the virtual LAN (or just
	// DomainDevices): a name ending in one of these is resolved through the local line, and the addresses it
	// returns are reached through the local line. Everything else stays on the tunnel and exit nodes.
	Domains       []string `json:"domains"`
	DomainDevices []string `json:"domain_devices"`
	DNS           string   `json:"dns"` // resolver for matching names, through the local line (default 1.1.1.1:53)
}

func parseLocalExit(raw json.RawMessage) (*localExitConfig, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var c localExitConfig
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("local_exit: %w", err)
	}
	if len(c.Devices) == 0 && len(c.Domains) == 0 {
		return nil, nil
	}
	if c.DNS != "" {
		if _, err := netip.ParseAddrPort(c.DNS); err != nil {
			return nil, fmt.Errorf("local_exit: bad dns %q (want ADDR:PORT)", c.DNS)
		}
	}
	for _, d := range append(append([]string{}, c.Devices...), c.DomainDevices...) {
		if a, err := netip.ParseAddr(d); err != nil || !a.Is4() {
			return nil, fmt.Errorf("local_exit: bad device %q", d)
		}
	}
	if c.LAN != "" {
		if _, err := netip.ParsePrefix(c.LAN); err != nil {
			return nil, fmt.Errorf("local_exit: bad lan %q", c.LAN)
		}
	}
	return &c, nil
}

// exitRules is the immutable rule set a localExit matches against; reconfiguring swaps the whole value.
type exitRules struct {
	devices       map[netip.Addr]bool
	lan           netip.Prefix
	sites         *siteRules          // nil unless domains are configured
	domainDevices map[netip.Addr]bool // empty: every device on the LAN
	resolver      netip.AddrPort
}

// localExit diverts the listed devices' TCP and UDP frames to the NAT engine. Its rules and exit line can be
// replaced while running; the engine, and so every open flow, stays up.
type localExit struct {
	engine *localexit.Engine
	rules  atomic.Pointer[exitRules]
	spec   atomic.Pointer[uplink.Spec]

	mu       sync.Mutex
	macs     map[netip.Addr][2][6]byte // device -> {device MAC, gateway MAC the device addressed}
	diverted uint64
}

func buildRules(c *localExitConfig, prev *exitRules) *exitRules {
	r := &exitRules{devices: map[netip.Addr]bool{}, lan: netip.MustParsePrefix("10.78.0.0/24")}
	if c.LAN != "" {
		r.lan = netip.MustParsePrefix(c.LAN)
	}
	for _, d := range c.Devices {
		r.devices[netip.MustParseAddr(d)] = true
	}
	if len(c.Domains) > 0 {
		r.sites = newSiteRules(c.Domains)
		if prev != nil && prev.sites != nil && sameStrings(prev.sites.domains, r.sites.domains) {
			r.sites = prev.sites // unchanged list: keep the addresses already learned
		}
		r.domainDevices = map[netip.Addr]bool{}
		for _, d := range c.DomainDevices {
			r.domainDevices[netip.MustParseAddr(d)] = true
		}
		r.resolver = netip.MustParseAddrPort("1.1.1.1:53")
		if c.DNS != "" {
			r.resolver = netip.MustParseAddrPort(c.DNS)
		}
	}
	return r
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func newLocalExit(c *localExitConfig, spec uplink.Spec) (*localExit, error) {
	x := &localExit{macs: map[netip.Addr][2][6]byte{}}
	x.rules.Store(buildRules(c, nil))
	x.spec.Store(&spec)
	dial := func(ctx context.Context, network string, dst netip.AddrPort) (net.Conn, error) {
		r := x.rules.Load()
		if r.sites != nil && network == "udp" && dst.Port() == 53 && r.lan.Contains(dst.Addr()) {
			dst = r.resolver // a matching name asked of the virtual gateway is asked of the local resolver instead
		}
		if x.spec.Load().Virtual != "" {
			return nil, errors.New("local exit cannot use a PPPoE line: pick a kernel-socket uplink")
		}
		// The adapter pin selects the line; the configured bind address can be stale after a DHCP change.
		d := &net.Dialer{Control: uplink.Control(*x.spec.Load())}
		return d.DialContext(ctx, network, dst.String())
	}
	e, err := localexit.New(localexit.Config{MTU: 1400, Dial: dial, Out: x.toDevice, OnDatagram: x.tap})
	if err != nil {
		return nil, err
	}
	x.engine = e
	return x, nil
}

// reconfigure replaces the rules and the exit line without touching open flows.
func (x *localExit) reconfigure(c *localExitConfig, spec uplink.Spec) {
	x.rules.Store(buildRules(c, x.rules.Load()))
	x.spec.Store(&spec)
}

// divert hands a matching frame's IP packet to the NAT engine and remembers how to address replies.
func (x *localExit) divert(frame, ip []byte, src netip.Addr) {
	x.mu.Lock()
	var m [2][6]byte
	copy(m[0][:], frame[6:12])
	copy(m[1][:], frame[0:6])
	x.macs[src] = m
	x.diverted++
	x.mu.Unlock()
	x.engine.Input(ip)
}

// tap learns the addresses of matching names from the local resolver's answers.
func (x *localExit) tap(dst netip.AddrPort, fromRemote bool, payload []byte) {
	if r := x.rules.Load(); r.sites != nil && fromRemote && dst.Port() == 53 {
		r.sites.learn(payload, time.Now())
	}
}

// match reports whether frame is a unicast TCP or UDP packet that should leave through the local line: from a
// listed device to anywhere outside the LAN, or (with domains) a lookup of a matching name or a flow to an
// address such a name resolved to.
func (x *localExit) match(frame []byte) (ip []byte, src netip.Addr, ok bool) {
	if len(frame) < 14+20 || frame[0]&1 != 0 || binary.BigEndian.Uint16(frame[12:14]) != 0x0800 {
		return nil, src, false
	}
	p := frame[14:]
	ihl := int(p[0]&0x0f) * 4
	if p[0]>>4 != 4 || ihl < 20 || (p[9] != 6 && p[9] != 17) {
		return nil, src, false
	}
	total := int(binary.BigEndian.Uint16(p[2:4]))
	if total < ihl || total > len(p) {
		return nil, src, false
	}
	src = netip.AddrFrom4([4]byte(p[12:16]))
	r := x.rules.Load()
	dst := netip.AddrFrom4([4]byte(p[16:20]))
	if dst.IsMulticast() || dst == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return nil, src, false
	}
	if r.devices[src] && !r.lan.Contains(dst) {
		return p[:total], src, true
	}
	if r.sites == nil || !r.lan.Contains(src) || (len(r.domainDevices) > 0 && !r.domainDevices[src]) {
		return nil, src, false
	}
	if !r.lan.Contains(dst) {
		if r.sites.has(dst, time.Now()) {
			return p[:total], src, true
		}
		return nil, src, false
	}
	// A lookup sent to the virtual gateway: divert it only when it asks for a matching name.
	if p[9] == 17 && total >= ihl+8 && binary.BigEndian.Uint16(p[ihl+2:ihl+4]) == 53 {
		if name, ok := queryName(p[ihl+8 : total]); ok && r.sites.matchName(name) {
			return p[:total], src, true
		}
	}
	return nil, src, false
}

// toDevice wraps a reply IP packet in an Ethernet frame to the device and writes it to the bridge.
func (x *localExit) toDevice(ip []byte) {
	if len(ip) < 20 {
		return
	}
	dev := netip.AddrFrom4([4]byte(ip[16:20]))
	x.mu.Lock()
	m, ok := x.macs[dev]
	x.mu.Unlock()
	b := activeL2.Load()
	if !ok || b == nil {
		return
	}
	f := make([]byte, 14+len(ip))
	copy(f[0:6], m[0][:])
	copy(f[6:12], m[1][:])
	f[12], f[13] = 0x08, 0x00
	copy(f[14:], ip)
	b.ToAdapter(f)
}

func (x *localExit) status() map[string]any {
	s := x.engine.Stats()
	x.mu.Lock()
	s["diverted_frames"] = x.diverted
	if r := x.rules.Load(); r.sites != nil {
		s["site_addrs"] = r.sites.count()
	}
	x.mu.Unlock()
	return s
}

func localExitStatusDoc() any {
	if x := localExitStatus.Load(); x != nil {
		return x.status()
	}
	return nil
}
