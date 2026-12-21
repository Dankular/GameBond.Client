// Package pppoeline runs one userspace PPPoE session per configured uplink slot
// and exposes each as a datagram socket the bonding client can use as an
// uplink (client.Config.OpenVirtual).
package pppoeline

import (
	"fmt"
	"strings"

	"github.com/Dankular/GameBond.Core/pppoe"
)

// Line configures one PPPoE uplink. Slot indexes the client's uplink list (the
// matching "bind" entry is ignored; use "0.0.0.0").
type Line struct {
	Slot        int    `json:"slot"`
	Interface   string `json:"interface"`    // Linux interface name (use a VLAN sub-interface such as eth1.911 for tagged lines)
	InterfaceID string `json:"interface_id"` // Windows adapter GUID (Packet Filter driver)
	Username    string `json:"username"`
	Password    string `json:"password"`
	Auth        string `json:"auth"` // "", "any", or a comma list of pap, chap, mschapv2
	ServiceName string `json:"service_name"`
	ACName      string `json:"ac_name"`
	VLAN        int    `json:"vlan"` // in-frame 802.1Q id; 0 for none
	MTU         int    `json:"mtu"`  // 0 = 1492; up to 1500 requests RFC 4638
	IPv6        bool   `json:"ipv6"`
	EchoMS      int    `json:"echo_interval_ms"`
}

// ID is the Spec.Virtual name of a slot.
func ID(slot int) string { return fmt.Sprintf("pppoe:%d", slot) }

// ParseAuth turns the config string into a method mask.
func ParseAuth(s string) (pppoe.AuthMethod, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "any" {
		return pppoe.AuthAny, nil
	}
	var m pppoe.AuthMethod
	for _, p := range strings.Split(s, ",") {
		switch strings.TrimSpace(p) {
		case "pap":
			m |= pppoe.AuthPAP
		case "chap":
			m |= pppoe.AuthCHAP
		case "mschapv2", "ms-chapv2":
			m |= pppoe.AuthMSCHAPv2
		default:
			return 0, fmt.Errorf("pppoe auth %q: want pap, chap or mschapv2", p)
		}
	}
	return m, nil
}

// Validate checks one line against the number of uplink slots.
func (l Line) Validate(slots int) error {
	if l.Slot < 0 || l.Slot >= slots {
		return fmt.Errorf("pppoe line slot %d: only %d uplink slots exist", l.Slot, slots)
	}
	if l.Interface == "" && l.InterfaceID == "" {
		return fmt.Errorf("pppoe line %d needs interface (Linux) or interface_id (Windows)", l.Slot)
	}
	if l.Username == "" {
		return fmt.Errorf("pppoe line %d needs a username", l.Slot)
	}
	if l.VLAN < 0 || l.VLAN > 4094 {
		return fmt.Errorf("pppoe line %d: vlan %d out of range", l.Slot, l.VLAN)
	}
	if l.MTU != 0 && (l.MTU < 576 || l.MTU > 1500) {
		return fmt.Errorf("pppoe line %d: mtu %d out of range 576-1500", l.Slot, l.MTU)
	}
	_, err := ParseAuth(l.Auth)
	return err
}
