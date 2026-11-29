package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"

	"gamebond.local/nativeedge/vlanshim"
)

// vlanUplinksConfig describes a single trunk cable carrying several WANs, one VLAN each (a multi-WAN
// router handing Starlink and a second ISP to the client on one port). Every port becomes an ordinary
// Windows adapter that can be listed in interface_ids like any other uplink.
//
//	"vlan_uplinks": {
//	  "trunk_interface_id": "{GUID of the adapter on the trunk cable}",
//	  "ports": [
//	    {"name": "GB-Starlink", "vlan_id": 10, "priority": 5, "addresses": ["192.168.100.2/24"]},
//	    {"name": "GB-ISP2",     "vlan_id": 20}
//	  ]
//	}
//
// A port with no addresses takes DHCP from the router on its VLAN. addresses are extra static
// addresses on the port (for example the Starlink dish's 192.168.100.0/24 management network).
type vlanUplinksConfig struct {
	TrunkInterfaceID string         `json:"trunk_interface_id"`
	MTU              int            `json:"mtu"`
	Ports            []vlanPortConf `json:"ports"`
}

type vlanPortConf struct {
	Name      string   `json:"name"`
	VLANID    int      `json:"vlan_id"`
	Priority  int      `json:"priority"`
	Addresses []string `json:"addresses"`
}

func parseVLANUplinks(raw json.RawMessage) (*vlanUplinksConfig, error) {
	if t := bytes.TrimSpace(raw); len(t) == 0 || string(t) == "null" {
		return nil, nil
	}
	var c vlanUplinksConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("vlan_uplinks: %w", err)
	}
	if c.TrunkInterfaceID == "" {
		return nil, errors.New("vlan_uplinks needs trunk_interface_id")
	}
	if c.MTU == 0 {
		c.MTU = 1500
	}
	if c.MTU < 576 || c.MTU > 1500 {
		return nil, errors.New("vlan_uplinks.mtu must be 576..1500")
	}
	if len(c.Ports) == 0 {
		return nil, errors.New("vlan_uplinks needs at least one port")
	}
	names, vids := map[string]bool{}, map[int]bool{}
	for i := range c.Ports {
		p := &c.Ports[i]
		where := fmt.Sprintf("vlan_uplinks.ports[%d]", i)
		if strings.TrimSpace(p.Name) == "" {
			return nil, fmt.Errorf("%s needs a name (the Windows adapter name)", where)
		}
		if names[strings.ToLower(p.Name)] {
			return nil, fmt.Errorf("%s: name %q is used twice", where, p.Name)
		}
		names[strings.ToLower(p.Name)] = true
		if p.VLANID < 1 || p.VLANID > vlanshim.MaxVID {
			return nil, fmt.Errorf("%s.vlan_id must be 1..%d", where, vlanshim.MaxVID)
		}
		if vids[p.VLANID] {
			return nil, fmt.Errorf("%s: VLAN %d is used twice", where, p.VLANID)
		}
		vids[p.VLANID] = true
		if p.Priority < 0 || p.Priority > 7 {
			return nil, fmt.Errorf("%s.priority must be 0..7", where)
		}
		for _, a := range p.Addresses {
			pf, err := netip.ParsePrefix(a)
			if err != nil || !pf.Addr().Is4() || pf.Addr().IsUnspecified() || pf.Addr().IsMulticast() {
				return nil, fmt.Errorf("%s.addresses: %q must be an IPv4 address with prefix, like 192.168.100.2/24", where, a)
			}
		}
	}
	return &c, nil
}

// vlanStatusValue is the latest shim snapshot for the status document (nil when not configured).
var vlanStatusValue atomic.Pointer[map[string]any]

func vlanStatus() any {
	if p := vlanStatusValue.Load(); p != nil {
		return *p
	}
	return nil
}
