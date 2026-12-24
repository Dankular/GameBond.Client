package gvisorlink

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"gamebond.local/nativeedge/gatewaycfg"
	"gamebond.local/nativeedge/lan"
)

// The gateway-config DHCP applier (docs/gateway-config.md, "dhcp").
//
// Precedence, for every setting (highest first):
//
//  1. gateway-config (dhcp.range_start/range_end, dhcp.lease_seconds, dhcp.leases),
//  2. the exit's provisioning (client_hosts, client_dns): reservations and DNS servers only,
//  3. the static l2_bridge.dhcp configuration,
//  4. the built-in default (host numbers 100-249, 86400 s).
//
// The gateway-config lease list replaces the provisioned or static reservation list as a whole when
// the document has a non-null "leases" array (an empty array removes every reservation); a null or
// absent array, a zero lease time and an absent range keep the lower-precedence value. An absent
// "dhcp" section removes the override altogether, i.e. today's behaviour. The override is kept by the
// link, so a later re-provisioning from the exit does not undo it.
//
// Changes are made on the running server (lan.DHCPServer.Reconfigure) without a restart; leases
// survive. The one exception is when the number of reservations goes from zero to some or back, which
// turns the local DHCP service on or off (it only runs when something is reserved; otherwise the
// exit's own DHCP answers): that rebuilds the server from the same lease table. The reservations,
// range and upstreams are declared to segment-state, so the control plane and the exits see them.

// dhcpOverride is a validated document DHCP section.
type dhcpOverride struct {
	start, end      netip.Addr // both valid, or both zero (keep)
	lease           int        // 0 keeps
	hasReservations bool
	reservations    []lan.Reservation
}

func (o *dhcpOverride) empty() bool {
	return o == nil || (!o.start.IsValid() && o.lease == 0 && !o.hasReservations)
}

// parseDHCPSection validates the section. subnet, gateway and client are the provisioned segment (the
// subnet is invalid while the link is not provisioned, which skips the checks that need it).
func parseDHCPSection(d *gatewaycfg.DHCP, subnet netip.Prefix, gateway, client netip.Addr) (*dhcpOverride, []gatewaycfg.ValidationError) {
	var errs []gatewaycfg.ValidationError
	bad := func(path, format string, args ...any) {
		errs = append(errs, gatewaycfg.ValidationError{Path: path, Message: fmt.Sprintf(format, args...)})
	}
	ov := &dhcpOverride{}
	var broadcast netip.Addr
	if subnet.IsValid() {
		subnet = subnet.Masked()
		broadcast = lanSubnetBroadcast(subnet)
	}
	special := func(a netip.Addr) string {
		switch {
		case !subnet.IsValid():
			return ""
		case !subnet.Contains(a):
			return fmt.Sprintf("is outside the segment subnet %s", subnet)
		case a == gateway:
			return "is the gateway address"
		case a == client:
			return "is the client's own address"
		case a == subnet.Addr():
			return "is the network address"
		case a == broadcast:
			return "is the broadcast address"
		}
		return ""
	}
	if d.LeaseSeconds < 0 || d.LeaseSeconds > 7*24*3600 {
		bad("dhcp.lease_seconds", "must be between 1 and %d (0 keeps the current value)", 7*24*3600)
	}
	ov.lease = d.LeaseSeconds

	s, e := strings.TrimSpace(d.RangeStart), strings.TrimSpace(d.RangeEnd)
	switch {
	case s == "" && e == "":
	case s == "" || e == "":
		bad("dhcp.range_start", "range_start and range_end must be set together")
	default:
		start, err1 := netip.ParseAddr(s)
		end, err2 := netip.ParseAddr(e)
		if err1 != nil || !start.Is4() {
			bad("dhcp.range_start", "%q is not an IPv4 address", d.RangeStart)
		} else if err2 != nil || !end.Is4() {
			bad("dhcp.range_end", "%q is not an IPv4 address", d.RangeEnd)
		} else if end.Less(start) {
			bad("dhcp.range_end", "range_end %s is below range_start %s", end, start)
		} else {
			ok := true
			for _, edge := range []struct {
				path string
				a    netip.Addr
			}{{"dhcp.range_start", start}, {"dhcp.range_end", end}} {
				if subnet.IsValid() && !subnet.Contains(edge.a) {
					bad(edge.path, "%s is outside the segment subnet %s", edge.a, subnet)
					ok = false
				}
			}
			for _, a := range []netip.Addr{gateway, client, subnet.Addr(), broadcast} {
				if ok && subnet.IsValid() && a.IsValid() && !a.Less(start) && !end.Less(a) {
					bad("dhcp.range_start", "the range %s-%s contains %s, which the segment needs for itself", start, end, a)
					ok = false
				}
			}
			if ok {
				ov.start, ov.end = start, end
			}
		}
	}

	if d.Leases != nil {
		ov.hasReservations = true
		seenMAC, seenIP := map[[6]byte]bool{}, map[netip.Addr]bool{}
		for i, r := range d.Leases {
			path := fmt.Sprintf("dhcp.leases[%d]", i)
			hw, err := net.ParseMAC(strings.TrimSpace(r.MAC))
			if err != nil || len(hw) != 6 || hw[0]&1 != 0 || r.MAC == "" {
				bad(path+".mac", "%q is not a unicast Ethernet address", r.MAC)
				continue
			}
			ip, err := netip.ParseAddr(strings.TrimSpace(r.IP))
			if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() {
				bad(path+".ip", "%q is not an IPv4 host address", r.IP)
				continue
			}
			if why := special(ip); why != "" {
				bad(path+".ip", "%s %s", ip, why)
				continue
			}
			mac := [6]byte(hw)
			if seenMAC[mac] {
				bad(path+".mac", "%s has two reservations", macString(mac))
				continue
			}
			if seenIP[ip] {
				bad(path+".ip", "%s is reserved twice", ip)
				continue
			}
			seenMAC[mac], seenIP[ip] = true, true
			ov.reservations = append(ov.reservations, lan.Reservation{MAC: mac, IP: ip, Name: r.Name})
		}
	}
	return ov, errs
}

func lanSubnetBroadcast(subnet netip.Prefix) netip.Addr {
	if subnet.Bits() >= 31 {
		return netip.Addr{}
	}
	b := subnet.Masked().Addr().As4()
	for i := subnet.Bits(); i < 32; i++ {
		b[i/8] |= 1 << (7 - uint(i%8))
	}
	return netip.AddrFrom4(b)
}

// segment reports the provisioned subnet (invalid while the link is not provisioned).
func (l *Link) segment() (subnet netip.Prefix, gateway, client netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.active || !l.clientAddr.IsValid() {
		return netip.Prefix{}, netip.Addr{}, netip.Addr{}
	}
	return l.clientAddr.Masked(), l.exitAddr, l.clientAddr.Addr()
}

var errNoDHCPService = errors.New("the local DHCP service is not running on this client (no l2_bridge)")

// applyDHCPOverride installs ov (nil removes the override) on the link. It changes nothing on error.
func (l *Link) applyDHCPOverride(ov *dhcpOverride) error {
	if ov.empty() {
		ov = nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.dhcpCfg == nil {
		if ov == nil {
			return nil
		}
		return errNoDHCPService
	}
	prev := l.gwDHCP
	if !l.active || l.prov == nil { // applied when the exit provisions the segment
		l.gwDHCP = ov
		return nil
	}
	base, _, err := baseReservations(l.dhcpCfg, l.prov)
	if err != nil {
		return err
	}
	reservations := base
	if ov != nil && ov.hasReservations {
		reservations = ov.reservations
	}
	if (len(reservations) > 0) != (l.dhcp != nil) {
		// The local DHCP service turns on or off: rebuild it (leases live in the shared table).
		l.gwDHCP = ov
		if err := l.configureLocked(l.prov, true, true); err != nil {
			l.gwDHCP = prev
			_ = l.configureLocked(l.prov, true, false)
			return err
		}
		return nil
	}
	if l.dhcp == nil { // still nothing reserved: the exit's DHCP keeps answering
		l.gwDHCP = ov
		return nil
	}
	rc := *l.dhcpCfg
	lease := rc.LeaseSeconds
	if ov != nil {
		if ov.start.IsValid() {
			rc.RangeStart, rc.RangeEnd = ov.start, ov.end
		}
		if ov.lease > 0 {
			lease = ov.lease
		}
	}
	start, end, err := dynamicRange(&rc, l.clientAddr.Masked(), l.exitAddr, l.clientAddr.Addr())
	if err != nil {
		return err
	}
	if lease == 0 {
		lease = defaultLeaseSeconds
	}
	if _, err := l.dhcp.Reconfigure(lan.DHCPReconfig{Start: start, End: end, LeaseSeconds: lease, Reservations: reservations}); err != nil {
		return fmt.Errorf("gvisorlink: %w", err)
	}
	l.gwDHCP = ov
	l.hostRoutes = dhcpHosts(reservations, start, end)
	l.stack.SetRouteTable(composeRoutes(l.fixedRoutes, l.hostRoutes, l.exitAddr))
	l.rebuildDNSLocked()
	l.syncSegStateLocked()
	return nil
}

// EffectiveDHCP is the DHCP configuration in force: the dynamic range, the lease time and the
// reservations, after the precedence above. Range and lease are empty/zero while nothing can be
// derived yet (not provisioned and not configured).
func (l *Link) EffectiveDHCP() (start, end string, lease int, reservations []StaticReservation) {
	// The DHCP server's lock is held while it answers a request. Waiting for it with l.mu held stalled
	// every packet path that takes l.mu (Deliver, Submit, the LAN handler) behind that request, so the
	// server is read with l.mu released.
	l.mu.Lock()
	server := l.dhcp
	l.mu.Unlock()
	if server != nil {
		if d := server.Config().DHCP; d != nil {
			start, end, lease = d.Start.String(), d.End.String(), d.LeaseSeconds
			for _, r := range d.Reservations {
				reservations = append(reservations, StaticReservation{MAC: macString(r.MAC), IP: r.IP.String(), Name: r.Name})
			}
			return
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.dhcpCfg == nil {
		return
	}
	rc := *l.dhcpCfg
	if l.gwDHCP != nil && l.gwDHCP.start.IsValid() {
		rc.RangeStart, rc.RangeEnd = l.gwDHCP.start, l.gwDHCP.end
	}
	lease = rc.LeaseSeconds
	if l.gwDHCP != nil && l.gwDHCP.lease > 0 {
		lease = l.gwDHCP.lease
	}
	if lease == 0 {
		lease = defaultLeaseSeconds
	}
	if l.active && l.clientAddr.IsValid() {
		if s, e, err := dynamicRange(&rc, l.clientAddr.Masked(), l.exitAddr, l.clientAddr.Addr()); err == nil {
			start, end = s.String(), e.String()
		}
	} else if rc.RangeStart.IsValid() {
		start, end = rc.RangeStart.String(), rc.RangeEnd.String()
	}
	res := rc.Reservations
	if l.prov != nil {
		if b, _, err := baseReservations(&rc, l.prov); err == nil {
			res = b
		}
	}
	if l.gwDHCP != nil && l.gwDHCP.hasReservations {
		res = l.gwDHCP.reservations
	}
	for _, r := range res {
		reservations = append(reservations, StaticReservation{MAC: macString(r.MAC), IP: r.IP.String(), Name: r.Name})
	}
	return
}

type dhcpApplier struct {
	l *Link

	mu        sync.Mutex
	lastErr   string
	lastApply time.Time
	applies   int
}

// NewDHCPApplier returns the gateway-config applier for the "dhcp" section.
func NewDHCPApplier(l *Link) gatewaycfg.Applier { return &dhcpApplier{l: l} }

func (a *dhcpApplier) Name() string { return "dhcp" }

func (a *dhcpApplier) Validate(c *gatewaycfg.Config) []gatewaycfg.ValidationError {
	if c == nil || c.DHCP == nil || a.l == nil {
		return nil
	}
	subnet, gateway, client := a.l.segment()
	ov, errs := parseDHCPSection(c.DHCP, subnet, gateway, client)
	if a.l.dhcpCfg == nil && !ov.empty() {
		errs = append(errs, gatewaycfg.ValidationError{Path: "dhcp", Message: errNoDHCPService.Error()})
	}
	return errs
}

func (a *dhcpApplier) Apply(ctx context.Context, c *gatewaycfg.Config) (err error) {
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if err != nil {
			a.lastErr = err.Error()
			return
		}
		a.lastErr, a.lastApply = "", time.Now()
		a.applies++
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.l == nil {
		return errors.New("dhcp: no link")
	}
	var ov *dhcpOverride
	if c != nil && c.DHCP != nil {
		subnet, gateway, client := a.l.segment()
		var errs []gatewaycfg.ValidationError
		if ov, errs = parseDHCPSection(c.DHCP, subnet, gateway, client); len(errs) > 0 {
			return fmt.Errorf("dhcp: %s: %s", errs[0].Path, errs[0].Message)
		}
	}
	if err := a.l.applyDHCPOverride(ov); err != nil {
		return fmt.Errorf("dhcp: %w", err)
	}
	return nil
}

func (a *dhcpApplier) Status() map[string]any {
	a.mu.Lock()
	lastErr, lastApply, applies := a.lastErr, a.lastApply, a.applies
	a.mu.Unlock()
	st := map[string]any{"ok": lastErr == "", "last_error": lastErr, "applies": applies, "last_apply": ""}
	if !lastApply.IsZero() {
		st["last_apply"] = lastApply.UTC().Format(time.RFC3339)
	}
	if a.l == nil {
		return st
	}
	start, end, lease, res := a.l.EffectiveDHCP()
	st["range_start"], st["range_end"], st["lease_seconds"], st["leases"] = start, end, lease, len(res)
	a.l.mu.Lock()
	st["server_active"], st["override"] = a.l.dhcp != nil, a.l.gwDHCP != nil
	a.l.mu.Unlock()
	if a.l.dhcpCfg != nil {
		st["dynamic_leases"] = len(a.l.dhcpCfg.leases.Rows())
	}
	return st
}
