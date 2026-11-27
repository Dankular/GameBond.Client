package gatewaycfg

// DefaultsSource is implemented by the daemon (gvisorlink.Link.GatewayDefaults) to describe
// today's behaviour so the first unmodified apply is a no-op.
type DefaultsSource interface {
	// DHCPDefaults returns the current pool, lease time and static reservations.
	DHCPDefaults() (rangeStart, rangeEnd string, leaseSeconds int, leases []StaticLease)
	// DNSUpstreams returns the upstream resolvers currently used (IP or ip:port).
	DNSUpstreams() []string
	// LocalDomain returns the local DNS domain, "" when none.
	LocalDomain() string
}

// EffectiveDefault builds the document describing the behaviour in force when no gateway-config
// has ever been confirmed: zones lan/bond, forwarding lan to wan, masquerade, the current DHCP
// pool and reservations and the current DNS upstreams. It returns nil for a nil source.
//
// The wan zone is input=accept / forward=accept on purpose (not OpenWrt's drop): the gVisor link has no
// firewall today, so exit-originated traffic (a ping or a connection to the client address, traffic
// forwarded to the application or to a bridged LAN device) works, and the first unmodified apply must
// not change that. Replies to outbound traffic are accepted by the conntrack rule in either case.
func EffectiveDefault(src DefaultsSource) *Config {
	if src == nil {
		return nil
	}
	c := &Config{
		Version: 1,
		Note:    "effective defaults (today's behaviour)",
		Firewall: &Firewall{
			Defaults: FirewallDefaults{Input: "accept", Forward: "accept", Output: "accept"},
			Zones: []Zone{
				{Name: "lan", NICs: []string{"lan"}, Input: "accept", Forward: "accept"},
				{Name: "wan", NICs: []string{"bond"}, Input: "accept", Forward: "accept", Masq: true, MSSClamp: true},
			},
			Forwardings:  []Forwarding{{Src: "lan", Dest: "wan"}},
			Rules:        []Rule{},
			PortForwards: []PortForward{},
			NAT:          []NATRule{{ID: "default-masq", Name: "Masquerade lan to wan", Enabled: true, Type: "masquerade", SrcZone: "lan", DestZone: "wan"}},
		},
		DNS: &DNS{LocalDomain: src.LocalDomain(), Upstreams: append([]string{}, src.DNSUpstreams()...), Records: []DNSRecord{}},
	}
	rs, re, ls, leases := src.DHCPDefaults()
	c.DHCP = &DHCP{RangeStart: rs, RangeEnd: re, LeaseSeconds: ls, Leases: append([]StaticLease{}, leases...)}
	Normalize(c)
	return c
}
