package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gamebond.local/nativeedge/gvisorlink"
	"gamebond.local/nativeedge/svcmap"
)

// startLANForwards exposes web pages of bridged LAN devices on this PC only. The file lan-forward.txt in the
// runtime directory holds one "listen=target" line per forward, for example
//
//	127.0.0.1:8080=10.78.0.11:80
//
// A target written "host:ADDR:PORT" is dialed by this process through the Windows network stack instead of the
// bridged LAN, for a device on the PC's own network such as the line-0 router (127.0.0.1:8083=host:192.168.0.1:80).
// Only private addresses are accepted. The client is excluded from application capture, so that dial is direct.
//
// A target written "mac:AA:BB:CC:DD:EE:FF:PORT" follows the device instead of an address: every connection looks the
// MAC up in the live neighbor table and dials whatever address that MAC currently answers on, so a device that
// renews onto another lease is still reached without editing this file or restarting the client.
//
// A target written "svc:ROLE:PORT" (roles: archer, wr3602be, devolo, dish) follows the service itself: the client
// recognises the device by what it answers (see package svcmap), on whatever address or subnet it is on now, and
// dials that. The verified map is published in service-map.json next to this file.
//
// Each accepted connection is dialed from the client's own gVisor stack through the virtual LAN NIC, so it
// works while the tunnel is up and needs nothing from the Windows network stack. The listener must be a
// loopback address: the forward is for this machine, never the open network. The device's own login is
// untouched; nothing is read from or sent into it beyond relaying the bytes.
func startLANForwards(ctx context.Context, link *gvisorlink.Link, dir string, logf func(string, ...any)) {
	raw, err := os.ReadFile(filepath.Join(dir, "lan-forward.txt"))
	if err != nil {
		return
	}
	var services *svcmap.Map
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		listen, target, ok := strings.Cut(line, "=")
		if !ok {
			logf("lan-forward: ignored %q (want listen=target)", line)
			continue
		}
		if role, port, fallback, isSvc, err := parseServiceTarget(target); isSvc {
			if err != nil {
				logf("lan-forward: ignored %q: %v", line, err)
				continue
			}
			if services == nil {
				services = newServiceMap(ctx, link, dir, logf)
			}
			if ln := listenForward(ctx, strings.TrimSpace(listen), line, logf); ln != nil {
				logf("lan-forward: %s -> service %s port %d (found by what it answers, wherever it is)", ln.Addr(), role, port)
				go acceptServiceForwards(ctx, ln, link, services, role, port, fallback, logf)
			}
			continue
		}
		if mac, port, isMAC, err := parseMACTarget(target); isMAC {
			if err != nil {
				logf("lan-forward: ignored %q: %v", line, err)
				continue
			}
			if ln := listenForward(ctx, strings.TrimSpace(listen), line, logf); ln != nil {
				logf("lan-forward: %s -> %s:%d (resolved by MAC at connect time)", ln.Addr(), mac, port)
				go acceptMACForwards(ctx, ln, link, mac, port, logf)
			}
			continue
		}
		rewrite, target := cutRewrite(target)
		to, direct, err := parseForwardTarget(target)
		if err != nil {
			logf("lan-forward: ignored %q: %v", line, err)
			continue
		}
		deviceHost := ""
		if rewrite {
			deviceHost = hostHeader(to)
		}
		host, _, err := net.SplitHostPort(strings.TrimSpace(listen))
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			logf("lan-forward: ignored %q: the listener must be a loopback address", line)
			continue
		}
		ln, err := net.Listen("tcp", strings.TrimSpace(listen))
		if err != nil {
			logf("lan-forward: listen %s: %v", listen, err)
			continue
		}
		if direct {
			logf("lan-forward: %s -> %s through the host network", ln.Addr(), to)
		} else {
			logf("lan-forward: %s -> %s through the bridged LAN", ln.Addr(), to)
		}
		go func() {
			<-ctx.Done()
			ln.Close()
		}()
		listenAddr := ln.Addr().String()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go forwardLAN(ctx, link, c, to, direct, deviceHost, listenAddr, logf)
			}
		}()
	}
}

// parseForwardTarget reads "ADDR:PORT" (bridged LAN) or "host:ADDR:PORT" (this PC's network, private addresses only).
func parseForwardTarget(target string) (to netip.AddrPort, direct bool, err error) {
	target = strings.TrimSpace(target)
	if rest, ok := strings.CutPrefix(target, "host:"); ok {
		direct, target = true, rest
	}
	to, err = netip.ParseAddrPort(target)
	if err != nil || !to.Addr().Is4() {
		return netip.AddrPort{}, false, fmt.Errorf("bad target %q", target)
	}
	if direct && !to.Addr().IsPrivate() {
		return netip.AddrPort{}, false, fmt.Errorf("host target %s is not a private address", to.Addr())
	}
	return to, direct, nil
}

func forwardLAN(ctx context.Context, link *gvisorlink.Link, local net.Conn, to netip.AddrPort, direct bool, deviceHost, listenAddr string, logf func(string, ...any)) {
	defer local.Close()
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	var remote net.Conn
	var err error
	if direct {
		remote, err = (&net.Dialer{}).DialContext(dctx, "tcp", to.String())
	} else {
		remote, err = link.DialLAN(dctx, to)
	}
	cancel()
	if err != nil {
		logf("lan-forward: dial %s: %v", to, err)
		fmt.Fprintf(local, "HTTP/1.0 502 Bad Gateway\r\nContent-Type: text/plain\r\n\r\ncould not reach %s through the bridged LAN: %v\r\n", to, err)
		return
	}
	defer remote.Close()
	if deviceHost != "" {
		pipeRewritten(local, remote, deviceHost, listenAddr)
		return
	}
	pipeConns(local, remote)
}

// pipeConns relays bytes both ways until either side closes.
func pipeConns(local, remote net.Conn) {
	done := make(chan struct{}, 2)
	go func() { io.Copy(remote, local); done <- struct{}{} }()
	go func() { io.Copy(local, remote); done <- struct{}{} }()
	<-done
}

// listenForward opens a loopback-only listener for one forward line, or returns nil after logging why not.
func listenForward(ctx context.Context, listen, line string, logf func(string, ...any)) net.Listener {
	host, _, err := net.SplitHostPort(listen)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		logf("lan-forward: ignored %q: the listener must be a loopback address", line)
		return nil
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		logf("lan-forward: listen %s: %v", listen, err)
		return nil
	}
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	return ln
}

// dhcpView reads the reservations and leases; a variable so tests can supply one.
var dhcpView = func(link *gvisorlink.Link) gvisorlink.DHCPView { return link.View().DHCP() }

// neighborEntries reads the live neighbor table; a variable so tests can supply one.
var neighborEntries = func(link *gvisorlink.Link) []gvisorlink.ARPEntry { return link.View().ARP().Entries }

func acceptMACForwards(ctx context.Context, ln net.Listener, link *gvisorlink.Link, mac string, port uint16, logf func(string, ...any)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			cands := candidateAddrs(neighborEntries(link), dhcpView(link), mac)
			if len(cands) == 0 {
				logf("lan-forward: no known address for %s", mac)
				fmt.Fprintf(c, "HTTP/1.0 502 Bad Gateway\r\nContent-Type: text/plain\r\n\r\nno known address for %s on the bridged LAN\r\n", mac)
				return
			}
			// A MAC can answer on several addresses (a Wi-Fi station bridge presents the devices behind it under its
			// own MAC), so try each candidate and keep the first that accepts the connection.
			var lastErr error
			for _, addr := range cands {
				dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
				remote, err := link.DialLAN(dctx, netip.AddrPortFrom(addr, port))
				cancel()
				if err != nil {
					lastErr = err
					continue
				}
				defer remote.Close()
				pipeConns(c, remote)
				return
			}
			logf("lan-forward: %s: no candidate accepted port %d (%d tried): %v", mac, port, len(cands), lastErr)
			fmt.Fprintf(c, "HTTP/1.0 502 Bad Gateway\r\nContent-Type: text/plain\r\n\r\n%s did not accept port %d on any of %d known addresses: %v\r\n", mac, port, len(cands), lastErr)
		}()
	}
}

// parseMACTarget recognizes "mac:AA:BB:CC:DD:EE:FF:PORT". isMAC is false for every other target form.
func parseMACTarget(target string) (mac string, port uint16, isMAC bool, err error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(target), "mac:")
	if !ok {
		return "", 0, false, nil
	}
	i := strings.LastIndex(rest, ":")
	if i < 0 {
		return "", 0, true, fmt.Errorf("bad mac target %q (want mac:AA:BB:CC:DD:EE:FF:PORT)", target)
	}
	hw, err := net.ParseMAC(strings.ReplaceAll(rest[:i], "-", ":"))
	if err != nil || len(hw) != 6 {
		return "", 0, true, fmt.Errorf("bad MAC in %q", target)
	}
	var n int
	if _, err := fmt.Sscanf(rest[i+1:], "%d", &n); err != nil || n < 1 || n > 65535 {
		return "", 0, true, fmt.Errorf("bad port in %q", target)
	}
	return hw.String(), uint16(n), true, nil
}

// rankMAC lists the addresses a MAC answers on in the neighbor table, best first: reachable, then delay/probe, then
// stale, freshest first within a state. Failed and incomplete entries never appear.
func rankMAC(entries []gvisorlink.ARPEntry, mac string) []netip.Addr {
	rank := func(state string) int {
		switch state {
		case "reachable", "permanent", "static":
			return 0
		case "delay", "probe":
			return 1
		case "stale":
			return 2
		}
		return -1
	}
	type cand struct {
		addr netip.Addr
		rank int
		age  int64
	}
	var cands []cand
	for _, e := range entries {
		if e.NIC != "lan" || !strings.EqualFold(strings.ReplaceAll(e.MAC, "-", ":"), mac) {
			continue
		}
		addr, err := netip.ParseAddr(e.IP)
		if r := rank(e.State); err == nil && addr.Is4() && r >= 0 {
			cands = append(cands, cand{addr, r, e.AgeSeconds})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].rank != cands[j].rank {
			return cands[i].rank < cands[j].rank
		}
		return cands[i].age < cands[j].age
	})
	out := make([]netip.Addr, len(cands))
	for i, c := range cands {
		out[i] = c.addr
	}
	return out
}

// resolveMAC is the single best neighbor-table address for a MAC.
func resolveMAC(entries []gvisorlink.ARPEntry, mac string) (netip.Addr, bool) {
	if all := rankMAC(entries, mac); len(all) > 0 {
		return all[0], true
	}
	return netip.Addr{}, false
}

// candidateAddrs lists every address a MAC may be reached on, best first: neighbor entries (reachable, then
// delay/probe, then stale; freshest first), then its DHCP reservation, then its leases newest first. The fallback
// keeps a forward working while the neighbor table is cold. Duplicates are dropped.
func candidateAddrs(entries []gvisorlink.ARPEntry, dhcp gvisorlink.DHCPView, mac string) []netip.Addr {
	var out []netip.Addr
	seen := map[netip.Addr]bool{}
	add := func(ip string) {
		if addr, err := netip.ParseAddr(ip); err == nil && addr.Is4() && !seen[addr] {
			seen[addr] = true
			out = append(out, addr)
		}
	}
	for _, addr := range rankMAC(entries, mac) {
		add(addr.String())
	}
	same := func(m string) bool { return strings.EqualFold(strings.ReplaceAll(m, "-", ":"), mac) }
	for _, r := range dhcp.Reservations {
		if same(r.MAC) {
			add(r.IP)
		}
	}
	leases := append([]gvisorlink.LeaseRow(nil), dhcp.Leases...)
	sort.SliceStable(leases, func(i, j int) bool { return leases[i].Issued > leases[j].Issued })
	for _, l := range leases {
		if same(l.MAC) {
			add(l.IP)
		}
	}
	return out
}
