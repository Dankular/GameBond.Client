package gatewaycfg

import (
	"reflect"
	"testing"
)

func paths(ch []Change) []string {
	out := []string{}
	for _, c := range ch {
		out = append(out, c.Op+" "+c.Path)
	}
	return out
}

func TestDiff(t *testing.T) {
	tests := []struct {
		name string
		mut  func(c *Config)
		want []string
	}{
		{"identical", func(c *Config) {}, []string{}},
		{"metadata ignored", func(c *Config) { c.Revision = 9; c.Note = "x"; c.UpdatedAt = "now" }, []string{}},
		{"rule field change", func(c *Config) { c.Firewall.Rules[0].DestPort = "443" }, []string{"change firewall.rules[r1].dest_port"}},
		{"rule add", func(c *Config) {
			c.Firewall.Rules = append(c.Firewall.Rules, Rule{ID: "r3", Name: "n", Proto: "any", Target: "drop"})
		}, []string{"add firewall.rules[r3]"}},
		{"rule remove", func(c *Config) { c.Firewall.Rules = c.Firewall.Rules[:1] }, []string{"remove firewall.rules[r2]"}},
		{"rule reorder", func(c *Config) {
			c.Firewall.Rules[0], c.Firewall.Rules[1] = c.Firewall.Rules[1], c.Firewall.Rules[0]
		}, []string{"change firewall.rules"}},
		{"zone masq change", func(c *Config) { c.Firewall.Zones[0].Masq = true }, []string{"change firewall.zones[lan].masq"}},
		{"defaults change", func(c *Config) { c.Firewall.Defaults.Input = "drop" }, []string{"change firewall.defaults.input"}},
		{"forwarding add", func(c *Config) {
			c.Firewall.Forwardings = append(c.Firewall.Forwardings, Forwarding{Src: "wan", Dest: "lan"})
		}, []string{"add firewall.forwardings[wan>lan]"}},
		{"nat and pf", func(c *Config) { c.Firewall.NAT[0].Enabled = false; c.Firewall.PortForwards[0].DestPort = "1" },
			[]string{"change firewall.port_forwards[pf1].dest_port", "change firewall.nat[n1].enabled"}},
		{"dns record and upstream", func(c *Config) { c.DNS.Records[0].Value = "10.78.0.11"; c.DNS.Upstreams = []string{"9.9.9.9"} },
			[]string{"change dns.upstreams", "change dns.records[d1].value"}},
		{"lease keyed by mac", func(c *Config) { c.DHCP.Leases[0].IP = "10.78.0.20" }, []string{"change dhcp.leases[c0:15:1b:b2:80:ac].ip"}},
		{"lease replace", func(c *Config) { c.DHCP.Leases[0].MAC = "aa:aa:aa:aa:aa:aa" },
			[]string{"remove dhcp.leases[c0:15:1b:b2:80:ac]", "add dhcp.leases[aa:aa:aa:aa:aa:aa]"}},
		{"dhcp scalar", func(c *Config) { c.DHCP.LeaseSeconds = 120; c.DHCP.RangeEnd = "10.78.0.200" },
			[]string{"change dhcp.range_end", "change dhcp.lease_seconds"}},
		{"section removed", func(c *Config) { c.DNS = nil }, []string{"remove dns"}},
		{"section added", func(c *Config) { c.DHCP = nil }, []string{"remove dhcp"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, b := validCfg(), validCfg()
			tc.mut(b)
			got := paths(Diff(a, b))
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %v\nwant %v", got, tc.want)
			}
			// determinism
			if again := paths(Diff(a, b)); !reflect.DeepEqual(got, again) {
				t.Fatalf("not deterministic: %v vs %v", got, again)
			}
		})
	}
}

func TestDiffAddSectionAndNil(t *testing.T) {
	a := &Config{Version: 1}
	b := validCfg()
	got := paths(Diff(a, b))
	want := []string{"add firewall", "add dns", "add dhcp"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if len(Diff(nil, nil)) != 0 {
		t.Fatal("nil/nil must be empty")
	}
}

func TestDiffBeforeAfterValues(t *testing.T) {
	a, b := validCfg(), validCfg()
	b.Firewall.Rules[0].DestPort = "443"
	ch := Diff(a, b)
	if len(ch) != 1 || ch[0].Before != "80,443,8000-8100" || ch[0].After != "443" {
		t.Fatalf("%+v", ch)
	}
}
