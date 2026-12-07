package main

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"gamebond.local/nativeedge/gvisorlink"
)

// startLANUDPForwards relays UDP between this PC's loopback and bridged LAN devices. The file lan-udp-forward.txt in
// the runtime directory holds one line per forward:
//
//	127.0.0.1:14003=10.78.0.13:4003 reply=4002
//
// A datagram sent to the loopback address leaves the client stack toward the device from the virtual LAN address with
// source port "reply" (default: the target port), and whatever the device sends to that port goes back to the loopback
// sender that last wrote to that device. This is for devices that answer a fixed port, such as a Govee light on 4002.
// The listener must be loopback and the target must be a private address.
func startLANUDPForwards(ctx context.Context, link *gvisorlink.Link, dir string, logf func(string, ...any)) {
	raw, err := os.ReadFile(filepath.Join(dir, "lan-udp-forward.txt"))
	if err != nil {
		return
	}
	relays := map[uint16]*udpRelay{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		listen, target, reply, err := parseUDPForward(line)
		if err != nil {
			logf("lan-udp-forward: ignored %q: %v", line, err)
			continue
		}
		pc, err := net.ListenPacket("udp4", listen)
		if err != nil {
			logf("lan-udp-forward: listen %s: %v", listen, err)
			continue
		}
		relay := relays[reply]
		if relay == nil {
			relay = &udpRelay{link: link, reply: reply, logf: logf, last: map[netip.Addr]sender{}}
			relays[reply] = relay
		}
		go func() { <-ctx.Done(); pc.Close() }()
		logf("lan-udp-forward: %s -> %s through the bridged LAN (reply port %d)", pc.LocalAddr(), target, reply)
		go relay.outbound(ctx, pc, target)
	}
}

func parseUDPForward(line string) (listen string, target netip.AddrPort, reply uint16, err error) {
	fields := strings.Fields(line)
	listen, tgt, ok := strings.Cut(fields[0], "=")
	if !ok {
		return "", netip.AddrPort{}, 0, net.InvalidAddrError("want listen=target")
	}
	host, _, e := net.SplitHostPort(listen)
	if ip := net.ParseIP(host); e != nil || ip == nil || !ip.IsLoopback() {
		return "", netip.AddrPort{}, 0, net.InvalidAddrError("the listener must be a loopback address")
	}
	target, e = netip.ParseAddrPort(tgt)
	if e != nil || !target.Addr().Is4() || !target.Addr().IsPrivate() {
		return "", netip.AddrPort{}, 0, net.InvalidAddrError("the target must be a private IPv4 address:port")
	}
	reply = target.Port()
	for _, f := range fields[1:] {
		if v, ok := strings.CutPrefix(f, "reply="); ok {
			n, e := strconv.Atoi(v)
			if e != nil || n < 1 || n > 65535 {
				return "", netip.AddrPort{}, 0, net.InvalidAddrError("bad reply port")
			}
			reply = uint16(n)
		}
	}
	return listen, target, reply, nil
}

type sender struct {
	pc   net.PacketConn
	addr net.Addr
}

// udpRelay shares one LAN socket (one reply port) among the loopback listeners aimed at devices on it.
type udpRelay struct {
	link  *gvisorlink.Link
	reply uint16
	logf  func(string, ...any)

	mu   sync.Mutex
	lan  net.PacketConn
	last map[netip.Addr]sender
}

func (r *udpRelay) socket(ctx context.Context) (net.PacketConn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lan != nil {
		return r.lan, nil
	}
	pc, err := r.link.ListenLANUDP(r.reply)
	if err != nil {
		return nil, err
	}
	r.lan = pc
	go r.inbound(ctx, pc)
	return pc, nil
}

func (r *udpRelay) drop(pc net.PacketConn) {
	r.mu.Lock()
	if r.lan == pc {
		r.lan = nil
	}
	r.mu.Unlock()
	pc.Close()
}

func (r *udpRelay) outbound(ctx context.Context, local net.PacketConn, target netip.AddrPort) {
	buf := make([]byte, 2048)
	to := &net.UDPAddr{IP: target.Addr().AsSlice(), Port: int(target.Port())}
	for {
		n, from, err := local.ReadFrom(buf)
		if err != nil {
			return
		}
		lan, err := r.socket(ctx)
		if err != nil {
			r.logf("lan-udp-forward: %v", err)
			continue
		}
		r.mu.Lock()
		r.last[target.Addr()] = sender{pc: local, addr: from}
		r.mu.Unlock()
		if _, err := lan.WriteTo(buf[:n], to); err != nil {
			r.logf("lan-udp-forward: send to %s: %v", target, err)
			r.drop(lan)
		}
	}
}

func (r *udpRelay) inbound(ctx context.Context, lan net.PacketConn) {
	buf := make([]byte, 4096)
	for {
		n, from, err := lan.ReadFrom(buf)
		if err != nil {
			r.drop(lan)
			return
		}
		ua, ok := from.(*net.UDPAddr)
		if !ok {
			continue
		}
		ip, _ := netip.AddrFromSlice(ua.IP.To4())
		r.mu.Lock()
		s, ok := r.last[ip]
		r.mu.Unlock()
		if ok {
			_, _ = s.pc.WriteTo(buf[:n], s.addr)
		}
	}
}
