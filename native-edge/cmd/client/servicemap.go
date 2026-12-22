package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"time"

	"gamebond.local/nativeedge/atomicio"
	"gamebond.local/nativeedge/gvisorlink"
	"gamebond.local/nativeedge/svcmap"
)

// parseServiceTarget reads "svc:ROLE:PORT" with an optional "|FALLBACK" (any other forward target) that is used when the
// service cannot be found, so adopting a role never leaves a forward worse off than the address it had.
func parseServiceTarget(target string) (role string, port uint16, fallback string, isSvc bool, err error) {
	target, fallback, _ = strings.Cut(strings.TrimSpace(target), "|")
	fallback = strings.TrimSpace(fallback)
	rest, ok := strings.CutPrefix(strings.TrimSpace(target), "svc:")
	if !ok {
		return "", 0, "", false, nil
	}
	i := strings.LastIndex(rest, ":")
	if i <= 0 {
		return "", 0, "", true, fmt.Errorf("bad service target %q (want svc:ROLE:PORT)", target)
	}
	var n int
	if _, e := fmt.Sscanf(rest[i+1:], "%d", &n); e != nil || n < 1 || n > 65535 {
		return "", 0, "", true, fmt.Errorf("bad port in %q", target)
	}
	known := false
	for _, r := range svcmap.HomeNetRoles() {
		known = known || r.Name == rest[:i]
	}
	if !known {
		return "", 0, "", true, fmt.Errorf("unknown service role %q (archer, wr3602be, devolo, dish)", rest[:i])
	}
	return rest[:i], uint16(n), fallback, true, nil
}

// newServiceMap builds the map over the live neighbor table and leases (the bridged LAN) and this PC's own private
// networks, probes through the same dial paths the forwards use, and publishes the verified picture to
// service-map.json whenever a service appears or moves, and every few minutes.
func newServiceMap(ctx context.Context, link *gvisorlink.Link, dir string, logf func(string, ...any)) *svcmap.Map {
	env := svcmap.Env{
		Candidates: func() []svcmap.Candidate { return serviceCandidates(link) },
		Dial: func(ctx context.Context, via svcmap.Via, to netip.AddrPort) (net.Conn, error) {
			if via == svcmap.ViaHost {
				return (&net.Dialer{}).DialContext(ctx, "tcp", to.String())
			}
			return link.DialLAN(ctx, to)
		},
	}
	m := svcmap.New(env, svcmap.HomeNetRoles())
	path := filepath.Join(dir, "service-map.json")
	publish := func(s svcmap.Snapshot) {
		raw, _ := json.MarshalIndent(s, "", " ")
		if err := atomicio.WriteFileAtomic(path, raw, 0o600); err != nil {
			logf("service-map: write %s: %v", path, err)
		}
	}
	m.OnChange = func(s svcmap.Snapshot) {
		for _, t := range s.Services {
			if t.Previous != "" && time.Since(t.MovedAt) < time.Minute {
				logf("service-map: %s moved from %s to %s (%s)", t.Role, t.Previous, t.Addr, t.Evidence)
			}
		}
		publish(s)
	}
	go func() {
		t := time.NewTicker(3 * time.Minute)
		defer t.Stop()
		for first := true; ; first = false {
			if !first {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
			rctx, cancel := context.WithTimeout(ctx, 40*time.Second)
			m.Refresh(rctx)
			cancel()
			s := m.Snapshot()
			publish(s)
			for _, t := range s.Services {
				logf("service-map: %s at %s via %s (%s)", t.Role, t.Addr, t.Via, t.Evidence)
			}
			for role, why := range s.Missing {
				logf("service-map: %s not found: %s", role, why)
			}
		}
	}()
	return m
}

// serviceCandidates lists every address worth asking "are you the router?": what the bridged LAN knows, and the
// neighbourhood of this PC's own private networks. Public addresses never appear.
func serviceCandidates(link *gvisorlink.Link) []svcmap.Candidate {
	seen := map[netip.Addr]bool{}
	var out []svcmap.Candidate
	add := func(c svcmap.Candidate) {
		if c.Addr.IsValid() && c.Addr.Is4() && c.Addr.IsPrivate() && !seen[c.Addr] {
			seen[c.Addr] = true
			out = append(out, c)
		}
	}
	dhcp := dhcpView(link)
	names := map[string]string{}
	for _, r := range dhcp.Reservations {
		names[strings.ToLower(r.MAC)] = r.Name
	}
	for _, l := range dhcp.Leases {
		if _, ok := names[strings.ToLower(l.MAC)]; !ok {
			names[strings.ToLower(l.MAC)] = l.Name
		}
	}
	for _, e := range neighborEntries(link) {
		if a, err := netip.ParseAddr(e.IP); err == nil && e.State != "failed" && e.State != "incomplete" {
			add(svcmap.Candidate{Addr: a, MAC: strings.ToLower(e.MAC), Via: svcmap.ViaLAN, Name: names[strings.ToLower(e.MAC)]})
		}
	}
	for _, r := range dhcp.Reservations {
		if a, err := netip.ParseAddr(r.IP); err == nil {
			add(svcmap.Candidate{Addr: a, MAC: strings.ToLower(r.MAC), Via: svcmap.ViaLAN, Name: r.Name})
		}
	}
	// this PC's own networks: the router is conventionally the first or last host, and the dish is at a fixed address
	if ifs, err := net.Interfaces(); err == nil {
		for _, ifc := range ifs {
			if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, _ := ifc.Addrs()
			for _, a := range addrs {
				p, err := netip.ParsePrefix(a.String())
				if err != nil || !p.Addr().Is4() || !p.Addr().IsPrivate() || p.Bits() < 16 || p.Bits() > 30 {
					continue
				}
				if gameBondNet(p.Addr()) {
					continue // the virtual adapters are the bond's own; their devices are the bridged LAN above
				}
				base := p.Masked().Addr().As4()
				first, last := base, base
				first[3]++
				if p.Bits() == 24 {
					last[3] = 254
				}
				add(svcmap.Candidate{Addr: netip.AddrFrom4(first), Via: svcmap.ViaHost})
				add(svcmap.Candidate{Addr: netip.AddrFrom4(last), Via: svcmap.ViaHost})
			}
		}
	}
	add(svcmap.Candidate{Addr: netip.MustParseAddr("192.168.100.1"), Via: svcmap.ViaHost, Name: "starlink dish default"})
	return out
}

// dialFallback dials a fallback forward target: "mac:AA:..:PORT", "host:ADDR:PORT" or "ADDR:PORT".
func dialFallback(ctx context.Context, link *gvisorlink.Link, target string) (net.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if mac, port, isMAC, err := parseMACTarget(target); isMAC {
		if err != nil {
			return nil, err
		}
		var last error = fmt.Errorf("no known address for %s", mac)
		for _, addr := range candidateAddrs(neighborEntries(link), dhcpView(link), mac) {
			c, err := link.DialLAN(dctx, netip.AddrPortFrom(addr, port))
			if err == nil {
				return c, nil
			}
			last = err
		}
		return nil, last
	}
	to, direct, err := parseForwardTarget(target)
	if err != nil {
		return nil, err
	}
	if direct {
		return (&net.Dialer{}).DialContext(dctx, "tcp", to.String())
	}
	return link.DialLAN(dctx, to)
}

// gameBondNet is the bond's own virtual networks (10.77.0.0/24 host side, 10.78.0.0/24 LAN side by default).
func gameBondNet(a netip.Addr) bool {
	b := a.As4()
	return b[0] == 10 && (b[1] == 77 || b[1] == 78)
}

func acceptServiceForwards(ctx context.Context, ln net.Listener, link *gvisorlink.Link, m *svcmap.Map, role string, port uint16, fallback string, logf func(string, ...any)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			rctx, cancel := context.WithTimeout(ctx, 14*time.Second)
			t, err := m.Resolve(rctx, role)
			cancel()
			if err != nil {
				if fallback != "" {
					if remote, ferr := dialFallback(ctx, link, fallback); ferr == nil {
						logf("lan-forward: %v; using the configured fallback %s", err, fallback)
						defer remote.Close()
						pipeConns(c, remote)
						return
					}
				}
				logf("lan-forward: %v", err)
				fmt.Fprintf(c, "HTTP/1.0 502 Bad Gateway\r\nContent-Type: text/plain\r\n\r\ncould not find the %s: %v\r\n", role, err)
				return
			}
			dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
			defer dcancel()
			to := netip.AddrPortFrom(t.Addr, port)
			var remote net.Conn
			if t.Via == svcmap.ViaHost {
				remote, err = (&net.Dialer{}).DialContext(dctx, "tcp", to.String())
			} else {
				remote, err = link.DialLAN(dctx, to)
			}
			if err != nil {
				logf("lan-forward: %s at %s: dial port %d: %v", role, t.Addr, port, err)
				fmt.Fprintf(c, "HTTP/1.0 502 Bad Gateway\r\nContent-Type: text/plain\r\n\r\n%s is at %s but did not accept port %d: %v\r\n", role, t.Addr, port, err)
				return
			}
			defer remote.Close()
			pipeConns(c, remote)
		}()
	}
}
