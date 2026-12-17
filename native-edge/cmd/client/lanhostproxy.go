package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"

	"gamebond.local/nativeedge/gvisorlink"
)

// lanHostProxy publishes something only this PC can reach (the Starlink dish at 192.168.100.1, a line router page)
// to the bridged LAN: devices connect to the client's segment address on ListenPort and the client dials Target
// from the Windows network stack. Target must be a private IPv4 address.
type lanHostProxy struct {
	ListenPort int    `json:"listen_port"`
	Target     string `json:"target"` // "192.168.100.1:80"
}

func (p lanHostProxy) validate() (netip.AddrPort, error) {
	if p.ListenPort < 1 || p.ListenPort > 65535 {
		return netip.AddrPort{}, fmt.Errorf("lan_host_proxies: listen_port %d is not a port", p.ListenPort)
	}
	to, err := netip.ParseAddrPort(p.Target)
	if err != nil || !to.Addr().Is4() || !to.Addr().IsPrivate() || to.Port() == 0 {
		return netip.AddrPort{}, fmt.Errorf("lan_host_proxies: target %q must be a private IPv4 address:port", p.Target)
	}
	return to, nil
}

func startLANHostProxies(ctx context.Context, link *gvisorlink.Link, proxies []lanHostProxy, logf func(string, ...any)) {
	for _, p := range proxies {
		to, err := p.validate()
		if err != nil {
			logf("%v", err)
			continue
		}
		go runLANHostProxy(ctx, link, uint16(p.ListenPort), to, logf)
	}
}

// runLANHostProxy retries until the virtual LAN is provisioned, then relays every accepted connection.
func runLANHostProxy(ctx context.Context, link *gvisorlink.Link, port uint16, to netip.AddrPort, logf func(string, ...any)) {
	for {
		ln, err := link.ListenLAN(port)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		logf("lan-host-proxy: LAN :%s -> %s (dialed from this PC)", strconv.Itoa(int(port)), to)
		go func() { <-ctx.Done(); ln.Close() }()
		for {
			c, err := ln.Accept()
			if err != nil {
				break
			}
			go func() {
				defer c.Close()
				remote, err := net.DialTimeout("tcp", to.String(), 3*time.Second)
				if err != nil {
					logf("lan-host-proxy: %s: %v", to, err)
					return
				}
				defer remote.Close()
				pipeConns(c, remote)
			}()
		}
		if ctx.Err() != nil {
			return
		}
	}
}
