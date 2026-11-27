package gvisorlink

import "gamebond.local/nativeedge/gatewaycfg"

// GatewayDefaults describes today's DHCP and DNS behaviour to the gateway-config manager, so that the
// first unmodified apply is a no-op (gatewaycfg.EffectiveDefault). It reports what is in force now,
// including a confirmed gateway-config override. The firewall side of the defaults is fixed (zones
// lan/bond, masquerade) and lives in gatewaycfg.EffectiveDefault itself.
func (l *Link) GatewayDefaults() gatewaycfg.DefaultsSource {
	if l == nil {
		return nil
	}
	return linkDefaults{l}
}

type linkDefaults struct{ l *Link }

func (d linkDefaults) DHCPDefaults() (rangeStart, rangeEnd string, leaseSeconds int, leases []gatewaycfg.StaticLease) {
	start, end, lease, res := d.l.EffectiveDHCP()
	for _, r := range res {
		leases = append(leases, gatewaycfg.StaticLease{MAC: r.MAC, IP: r.IP, Name: r.Name})
	}
	return start, end, lease, leases
}

func (d linkDefaults) DNSUpstreams() []string {
	upstreams, _ := d.l.EffectiveDNS()
	return upstreams
}

func (d linkDefaults) LocalDomain() string {
	_, domain := d.l.EffectiveDNS()
	return domain
}

var _ gatewaycfg.DefaultsSource = linkDefaults{}
