package main

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
)

// A bridged adapter is pinned by GUID, and a USB adapter that is replaced or re-enumerated gets a new one. The
// bridge then retried a GUID that no longer existed until someone edited the config by hand. The resolver lets
// the config also describe the adapter ("ASIX", an alias, a MAC) so the client finds the replacement itself.

// adapterInfo is what the resolver needs to know about one network adapter.
type adapterInfo struct {
	ID          string // "{GUID}" as the packet driver wants it
	Alias       string // friendly name, e.g. "Ethernet 5"
	Description string // driver description, e.g. "ASIX AX88179 USB 3.0 to Gigabit Ethernet Adapter"
	MAC         string
	Up          bool
	HasGateway  bool // carries a default route: an uplink, never the bridged device's port
}

// adapterMatch describes the bridge adapter independently of its GUID. Every field that is set must match.
type adapterMatch struct {
	Description string // case-insensitive substring
	Alias       string // case-insensitive substring
	MAC         string // exact, any separator
}

func (m adapterMatch) empty() bool { return m.Description == "" && m.Alias == "" && m.MAC == "" }

func (m adapterMatch) matches(a adapterInfo) bool {
	if m.Description != "" && !strings.Contains(strings.ToLower(a.Description), strings.ToLower(m.Description)) {
		return false
	}
	if m.Alias != "" && !strings.Contains(strings.ToLower(a.Alias), strings.ToLower(m.Alias)) {
		return false
	}
	if m.MAC != "" && normMAC(a.MAC) != normMAC(m.MAC) {
		return false
	}
	return true
}

func normMAC(s string) string {
	return strings.ToLower(strings.NewReplacer(":", "", "-", "", ".", "", " ", "").Replace(s))
}

func normAdapterID(s string) string { return strings.ToLower(strings.Trim(strings.TrimSpace(s), "{}")) }

var errNoAdapterMatch = errors.New("no adapter matches the l2_bridge description")

// pickAdapter chooses the adapter that matches m. Uplinks and other bridge/LAN adapters (exclude), and any adapter
// that carries a default route, are never candidates. If several match it prefers the single one that is up, and
// refuses to guess when that is still ambiguous: bridging the wrong port would put the LAN on the wrong network.
func pickAdapter(list []adapterInfo, m adapterMatch, exclude map[string]bool) (adapterInfo, error) {
	var cands, up []adapterInfo
	for _, a := range list {
		if a.HasGateway || exclude[normAdapterID(a.ID)] || !m.matches(a) {
			continue
		}
		cands = append(cands, a)
		if a.Up {
			up = append(up, a)
		}
	}
	switch {
	case len(cands) == 0:
		return adapterInfo{}, errNoAdapterMatch
	case len(cands) == 1:
		return cands[0], nil
	case len(up) == 1:
		return up[0], nil
	}
	names := make([]string, 0, len(cands))
	for _, a := range cands {
		names = append(names, a.Alias)
	}
	return adapterInfo{}, fmt.Errorf("%d adapters match the l2_bridge description (%s); tighten interface_description, interface_alias or interface_mac", len(cands), strings.Join(names, ", "))
}

// bridgeAdapter holds the adapter ID the bridge currently uses and re-resolves it when that adapter disappears.
type bridgeAdapter struct {
	id      atomic.Value // string
	match   adapterMatch
	exclude map[string]bool
	list    func() ([]adapterInfo, error)
}

func newBridgeAdapter(c *l2BridgeConfig, exclude []string) *bridgeAdapter {
	b := &bridgeAdapter{
		match:   adapterMatch{Description: c.InterfaceDescription, Alias: c.InterfaceAlias, MAC: c.InterfaceMAC},
		exclude: map[string]bool{},
		list:    listAdapters,
	}
	for _, id := range exclude {
		if id != "" {
			b.exclude[normAdapterID(id)] = true
		}
	}
	b.id.Store(c.InterfaceID)
	return b
}

// ID is the adapter ID to use right now.
func (b *bridgeAdapter) ID() string {
	s, _ := b.id.Load().(string)
	return s
}

// heal checks that the adapter still exists and, when it is gone, rebinds to the one that matches the description.
// It never swaps away from an adapter that is merely down or disabled: that is the adapter doing its job being
// repaired elsewhere, not a replacement. Without a description there is nothing to resolve and it does nothing.
func (b *bridgeAdapter) heal() (to adapterInfo, from string, changed bool, err error) {
	if b.match.empty() {
		return adapterInfo{}, "", false, nil
	}
	adapters, err := b.list()
	if err != nil {
		return adapterInfo{}, "", false, err
	}
	from = b.ID()
	if cur := normAdapterID(from); cur != "" {
		for _, a := range adapters {
			if normAdapterID(a.ID) == cur {
				return adapterInfo{}, from, false, nil
			}
		}
	}
	to, err = pickAdapter(adapters, b.match, b.exclude)
	if err != nil {
		return adapterInfo{}, from, false, err
	}
	b.id.Store(to.ID)
	return to, from, true, nil
}
