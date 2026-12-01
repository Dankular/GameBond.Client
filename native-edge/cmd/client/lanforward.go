package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gamebond.local/nativeedge/gvisorlink"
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
// Each accepted connection is dialed from the client's own gVisor stack through the virtual LAN NIC, so it
// works while the tunnel is up and needs nothing from the Windows network stack. The listener must be a
// loopback address: the forward is for this machine, never the open network. The device's own login is
// untouched; nothing is read from or sent into it beyond relaying the bytes.
func startLANForwards(ctx context.Context, link *gvisorlink.Link, dir string, logf func(string, ...any)) {
	raw, err := os.ReadFile(filepath.Join(dir, "lan-forward.txt"))
	if err != nil {
		return
	}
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
		to, direct, err := parseForwardTarget(target)
		if err != nil {
			logf("lan-forward: ignored %q: %v", line, err)
			continue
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
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go forwardLAN(ctx, link, c, to, direct, logf)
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

func forwardLAN(ctx context.Context, link *gvisorlink.Link, local net.Conn, to netip.AddrPort, direct bool, logf func(string, ...any)) {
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
	done := make(chan struct{}, 2)
	go func() { io.Copy(remote, local); done <- struct{}{} }()
	go func() { io.Copy(local, remote); done <- struct{}{} }()
	<-done
}
