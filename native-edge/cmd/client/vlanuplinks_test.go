package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseVLANUplinksAcceptsAStarlinkPlusISPTrunk(t *testing.T) {
	c, err := parseVLANUplinks(json.RawMessage(`{
		"trunk_interface_id": "{ABC}",
		"ports": [
			{"name": "GB-Starlink", "vlan_id": 10, "priority": 5, "addresses": ["192.168.100.2/24"]},
			{"name": "GB-ISP2", "vlan_id": 20}
		]}`))
	if err != nil || c == nil {
		t.Fatalf("want a valid config, got %v", err)
	}
	if c.MTU != 1500 || len(c.Ports) != 2 || c.Ports[0].Addresses[0] != "192.168.100.2/24" {
		t.Fatalf("unexpected config %+v", c)
	}
}

func TestParseVLANUplinksAbsentMeansDisabled(t *testing.T) {
	for _, raw := range []string{``, `null`, `  `} {
		if c, err := parseVLANUplinks(json.RawMessage(raw)); c != nil || err != nil {
			t.Fatalf("%q: want nil,nil got %v,%v", raw, c, err)
		}
	}
}

func TestParseVLANUplinksRejectsMistakes(t *testing.T) {
	cases := map[string]string{
		"no trunk":      `{"ports":[{"name":"a","vlan_id":10}]}`,
		"no ports":      `{"trunk_interface_id":"x","ports":[]}`,
		"no name":       `{"trunk_interface_id":"x","ports":[{"vlan_id":10}]}`,
		"vlan zero":     `{"trunk_interface_id":"x","ports":[{"name":"a","vlan_id":0}]}`,
		"vlan 4095":     `{"trunk_interface_id":"x","ports":[{"name":"a","vlan_id":4095}]}`,
		"dup vlan":      `{"trunk_interface_id":"x","ports":[{"name":"a","vlan_id":10},{"name":"b","vlan_id":10}]}`,
		"dup name":      `{"trunk_interface_id":"x","ports":[{"name":"a","vlan_id":10},{"name":"A","vlan_id":20}]}`,
		"bad priority":  `{"trunk_interface_id":"x","ports":[{"name":"a","vlan_id":10,"priority":9}]}`,
		"bad address":   `{"trunk_interface_id":"x","ports":[{"name":"a","vlan_id":10,"addresses":["192.168.100.2"]}]}`,
		"v6 address":    `{"trunk_interface_id":"x","ports":[{"name":"a","vlan_id":10,"addresses":["fd00::1/64"]}]}`,
		"bad mtu":       `{"trunk_interface_id":"x","mtu":9000,"ports":[{"name":"a","vlan_id":10}]}`,
		"unknown field": `{"trunk_interface_id":"x","prots":[],"ports":[{"name":"a","vlan_id":10}]}`,
	}
	for name, raw := range cases {
		if _, err := parseVLANUplinks(json.RawMessage(raw)); err == nil {
			t.Errorf("%s: want an error", name)
		} else if !strings.Contains(err.Error(), "vlan_uplinks") {
			t.Errorf("%s: error %q should name vlan_uplinks", name, err)
		}
	}
}
