package gatewaycfg

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateBaseIsValid(t *testing.T) {
	if errs := Validate(validCfg()); len(errs) != 0 {
		t.Fatalf("base config invalid: %v", errs)
	}
	if errs := Validate(EffectiveDefault(fakeDefaults{})); len(errs) != 0 {
		t.Fatalf("defaults invalid: %v", errs)
	}
}

type fakeDefaults struct{}

func (fakeDefaults) DHCPDefaults() (string, string, int, []StaticLease) {
	return "10.78.0.100", "10.78.0.249", 86400, []StaticLease{{MAC: "C0-15-1B-B2-80-AC", IP: "10.78.0.10", Name: "PS5"}}
}
func (fakeDefaults) DNSUpstreams() []string { return []string{"1.1.1.1"} }
func (fakeDefaults) LocalDomain() string    { return "lan" }

func TestEffectiveDefault(t *testing.T) {
	c := EffectiveDefault(fakeDefaults{})
	if c.Firewall.Zones[0].Name != "lan" || c.Firewall.Zones[1].NICs[0] != "bond" || !c.Firewall.Zones[1].Masq {
		t.Fatalf("zones: %+v", c.Firewall.Zones)
	}
	if c.Firewall.Forwardings[0] != (Forwarding{Src: "lan", Dest: "wan"}) {
		t.Fatal("forwarding")
	}
	if c.DHCP.Leases[0].MAC != "c0:15:1b:b2:80:ac" || c.DNS.Upstreams[0] != "1.1.1.1" {
		t.Fatalf("dhcp/dns not copied/normalised: %+v %+v", c.DHCP, c.DNS)
	}
	if EffectiveDefault(nil) != nil {
		t.Fatal("nil source must give nil")
	}
}

func TestValidateRules(t *testing.T) {
	tests := []struct {
		name string
		mut  func(c *Config)
		path string // expected error path ("" = no error expected)
	}{
		{"wrong version", func(c *Config) { c.Version = 2 }, "version"},
		{"duplicate rule id", func(c *Config) { c.Firewall.Rules[1].ID = "r1" }, "firewall.rules[1].id"},
		{"bad rule id", func(c *Config) { c.Firewall.Rules[0].ID = "a b" }, "firewall.rules[0].id"},
		{"duplicate pf id", func(c *Config) {
			c.Firewall.PortForwards = append(c.Firewall.PortForwards, c.Firewall.PortForwards[0])
		}, "firewall.port_forwards[1].id"},
		{"same id in different lists is fine", func(c *Config) { c.Firewall.NAT[0].ID = "r1" }, ""},
		{"unknown rule src zone", func(c *Config) { c.Firewall.Rules[0].Src = "dmz" }, "firewall.rules[0].src"},
		{"gateway dest ok", func(c *Config) { c.Firewall.Rules[0].Dest = "gateway" }, ""},
		{"unknown forwarding zone", func(c *Config) { c.Firewall.Forwardings[0].Dest = "nope" }, "firewall.forwardings[0].dest"},
		{"duplicate forwarding", func(c *Config) { c.Firewall.Forwardings = append(c.Firewall.Forwardings, c.Firewall.Forwardings[0]) }, "firewall.forwardings[1]"},
		{"nic in two zones", func(c *Config) { c.Firewall.Zones[1].NICs = []string{"bond", "lan"} }, "firewall.zones[1].nics[1]"},
		{"duplicate zone", func(c *Config) { c.Firewall.Zones[1].Name = "lan" }, "firewall.zones[1].name"},
		{"reserved zone", func(c *Config) { c.Firewall.Zones[1].Name = "gateway" }, "firewall.zones[1].name"},
		{"zone without nic", func(c *Config) { c.Firewall.Zones[1].NICs = nil }, "firewall.zones[1].nics"},
		{"bad default verdict", func(c *Config) { c.Firewall.Defaults.Forward = "maybe" }, "firewall.defaults.forward"},
		{"bad target", func(c *Config) { c.Firewall.Rules[0].Target = "allow" }, "firewall.rules[0].target"},
		{"bad proto", func(c *Config) { c.Firewall.Rules[0].Proto = "gre" }, "firewall.rules[0].proto"},
		{"port range ok", func(c *Config) { c.Firewall.Rules[0].DestPort = "1-65535" }, ""},
		{"port too big", func(c *Config) { c.Firewall.Rules[0].DestPort = "70000" }, "firewall.rules[0].dest_port"},
		{"port zero", func(c *Config) { c.Firewall.Rules[0].DestPort = "0" }, "firewall.rules[0].dest_port"},
		{"port range reversed", func(c *Config) { c.Firewall.Rules[0].DestPort = "90-80" }, "firewall.rules[0].dest_port"},
		{"port garbage", func(c *Config) { c.Firewall.Rules[0].DestPort = "80,,443" }, "firewall.rules[0].dest_port"},
		{"src port bad", func(c *Config) { c.Firewall.Rules[0].SrcPort = "x" }, "firewall.rules[0].src_port"},
		{"ports with icmp", func(c *Config) { c.Firewall.Rules[0].Proto = "icmp" }, "firewall.rules[0].proto"},
		{"bad src ip", func(c *Config) { c.Firewall.Rules[0].SrcIP = "10.0.0.300" }, "firewall.rules[0].src_ip"},
		{"cidr ok", func(c *Config) { c.Firewall.Rules[0].SrcIP = "10.78.0.0/24" }, ""},
		{"bad cidr", func(c *Config) { c.Firewall.Rules[0].DestIP = "10.78.0.0/33" }, "firewall.rules[0].dest_ip"},
		{"ipv6 ok", func(c *Config) { c.Firewall.Rules[0].DestIP = "fd00::/8" }, ""},
		{"bad mac", func(c *Config) { c.Firewall.Rules[1].SrcMAC = "c0:15:1b" }, "firewall.rules[1].src_mac"},
		{"upper mac accepted before normalisation", func(c *Config) { c.Firewall.Rules[1].SrcMAC = "C0-15-1B-B2-80-AC" }, ""},
		{"pf unknown zone", func(c *Config) { c.Firewall.PortForwards[0].SrcZone = "x" }, "firewall.port_forwards[0].src_zone"},
		{"pf bad proto", func(c *Config) { c.Firewall.PortForwards[0].Proto = "icmp" }, "firewall.port_forwards[0].proto"},
		{"pf missing dest ip", func(c *Config) { c.Firewall.PortForwards[0].DestIP = "" }, "firewall.port_forwards[0].dest_ip"},
		{"pf v6 dest", func(c *Config) { c.Firewall.PortForwards[0].DestIP = "::1" }, "firewall.port_forwards[0].dest_ip"},
		{"pf missing port", func(c *Config) { c.Firewall.PortForwards[0].SrcDPort = "" }, "firewall.port_forwards[0].src_dport"},
		{"nat bad type", func(c *Config) { c.Firewall.NAT[0].Type = "dnat" }, "firewall.nat[0].type"},
		{"snat needs ip", func(c *Config) { c.Firewall.NAT[0].Type = "snat" }, "firewall.nat[0].snat_ip"},
		{"nat unknown zone", func(c *Config) { c.Firewall.NAT[0].DestZone = "zz" }, "firewall.nat[0].dest_zone"},
		{"dns upstream bad", func(c *Config) { c.DNS.Upstreams[0] = "dns.example" }, "dns.upstreams[0]"},
		{"dns upstream port ok", func(c *Config) { c.DNS.Upstreams[0] = "1.1.1.1:5353" }, ""},
		{"dns bad name underscore", func(c *Config) { c.DNS.Records[0].Name = "my_host.lan" }, "dns.records[0].name"},
		{"dns name leading hyphen", func(c *Config) { c.DNS.Records[0].Name = "-a.lan" }, "dns.records[0].name"},
		{"dns name long label", func(c *Config) { c.DNS.Records[0].Name = strings.Repeat("a", 64) + ".lan" }, "dns.records[0].name"},
		{"dns name too long", func(c *Config) { c.DNS.Records[0].Name = strings.Repeat("abcdefgh.", 31) + "lan" }, "dns.records[0].name"},
		{"dns duplicate id", func(c *Config) { c.DNS.Records[1].ID = "d1" }, "dns.records[1].id"},
		{"dns A needs ipv4", func(c *Config) { c.DNS.Records[0].Value = "fe80::1" }, "dns.records[0].value"},
		{"dns bad type", func(c *Config) { c.DNS.Records[0].Type = "MX" }, "dns.records[0].type"},
		{"dns negative ttl", func(c *Config) { c.DNS.Records[0].TTL = -1 }, "dns.records[0].ttl"},
		{"cname next to A", func(c *Config) {
			c.DNS.Records = append(c.DNS.Records, DNSRecord{ID: "d3", Name: "ps5.lan", Type: "CNAME", Value: "x.lan"})
		}, "dns.records[2].name"},
		{"cname self loop", func(c *Config) { c.DNS.Records[1].Value = "console.lan" }, "dns.records[1].value"},
		{"cname two loop", func(c *Config) {
			c.DNS.Records = []DNSRecord{{ID: "a", Name: "a.lan", Type: "CNAME", Value: "b.lan"}, {ID: "b", Name: "b.lan", Type: "CNAME", Value: "a.lan"}}
		}, "dns.records[0].value"},
		{"cname chain no loop", func(c *Config) {
			c.DNS.Records = []DNSRecord{{ID: "a", Name: "a.lan", Type: "CNAME", Value: "b.lan"}, {ID: "b", Name: "b.lan", Type: "CNAME", Value: "ps5.example"}}
		}, ""},
		{"dns local domain bad", func(c *Config) { c.DNS.LocalDomain = "bad domain" }, "dns.local_domain"},
		{"dhcp range reversed", func(c *Config) { c.DHCP.RangeEnd = "10.78.0.50" }, "dhcp.range_end"},
		{"dhcp range bad ip", func(c *Config) { c.DHCP.RangeStart = "nope" }, "dhcp.range_start"},
		{"dhcp lease seconds low", func(c *Config) { c.DHCP.LeaseSeconds = 10 }, "dhcp.lease_seconds"},
		{"lease duplicate mac", func(c *Config) {
			c.DHCP.Leases = append(c.DHCP.Leases, StaticLease{MAC: "C0:15:1B:B2:80:AC", IP: "10.78.0.11"})
		}, "dhcp.leases[1].mac"},
		{"lease duplicate ip", func(c *Config) {
			c.DHCP.Leases = append(c.DHCP.Leases, StaticLease{MAC: "aa:bb:cc:dd:ee:ff", IP: "10.78.0.10"})
		}, "dhcp.leases[1].ip"},
		{"lease bad mac", func(c *Config) { c.DHCP.Leases[0].MAC = "zz" }, "dhcp.leases[0].mac"},
		{"lease broadcast", func(c *Config) { c.DHCP.Leases[0].IP = "255.255.255.255" }, "dhcp.leases[0].ip"},
		{"lease v6", func(c *Config) { c.DHCP.Leases[0].IP = "fd00::1" }, "dhcp.leases[0].ip"},
		{"absent sections ok", func(c *Config) { c.Firewall, c.DNS, c.DHCP = nil, nil, nil }, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := validCfg()
			tc.mut(c)
			errs := Validate(c)
			if tc.path == "" {
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				return
			}
			for _, e := range errs {
				if e.Path == tc.path {
					return
				}
			}
			t.Fatalf("want error at %q, got %v", tc.path, errs)
		})
	}
}

func TestNormalize(t *testing.T) {
	c := validCfg()
	c.Firewall.Rules[1].SrcMAC = "C0-15-1B-B2-80-AC"
	c.Firewall.Rules[0].DestPort = " 80 , 443,8000 - 8100"
	c.Firewall.Rules[0].Proto = "TCP"
	c.Firewall.Rules[0].SrcIP = "10.78.0.5"
	c.DHCP.Leases[0].MAC = "C0:15:1B:B2:80:AC"
	c.DNS.Records[0].Name = "PS5.LAN"
	c.Firewall.Rules[0].Target = "ACCEPT"
	c.Firewall.PortForwards = nil
	Normalize(c)
	if c.Firewall.Rules[1].SrcMAC != "c0:15:1b:b2:80:ac" || c.DHCP.Leases[0].MAC != "c0:15:1b:b2:80:ac" {
		t.Fatal("mac not normalised")
	}
	if c.Firewall.Rules[0].DestPort != "80,443,8000-8100" || c.Firewall.Rules[0].Proto != "tcp" || c.Firewall.Rules[0].Target != "accept" {
		t.Fatalf("rule not normalised: %+v", c.Firewall.Rules[0])
	}
	if c.DNS.Records[0].Name != "ps5.lan" {
		t.Fatal("dns name not lower-cased")
	}
	if c.Firewall.PortForwards == nil {
		t.Fatal("nil list must become empty list")
	}
	if errs := Validate(c); len(errs) != 0 {
		t.Fatal(errs)
	}
}

func TestDecodeStrict(t *testing.T) {
	good, _ := json.Marshal(validCfg())
	if _, errs := DecodeStrict(good); errs != nil {
		t.Fatalf("good doc rejected: %v", errs)
	}
	tests := []struct{ name, doc, wantPath string }{
		{"unknown top field", `{"version":1,"bogus":1}`, "bogus"},
		{"unknown nested field", `{"version":1,"dhcp":{"range_start":"1.1.1.1","range_end":"1.1.1.2","lease_seconds":100,"leases":[],"extra":true}}`, "extra"},
		{"type mismatch", `{"version":"one"}`, "version"},
		{"trailing data", `{"version":1} {}`, ""},
		{"not json", `{`, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, errs := DecodeStrict([]byte(tc.doc))
			if c != nil || len(errs) != 1 {
				t.Fatalf("want one error, got %v %v", c, errs)
			}
			if errs[0].Path != tc.wantPath {
				t.Fatalf("path = %q, want %q (%v)", errs[0].Path, tc.wantPath, errs)
			}
		})
	}
}
