package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"time"

	"gamebond.local/nativeedge/pktfilter"
	"gamebond.local/nativeedge/vlanshim"
)

// startVLANUplinks creates the per-VLAN adapters, applies their static addresses and starts the shim.
// It returns once the adapters exist and are bridged, so the uplinks that name them can bind.
func startVLANUplinks(ctx context.Context, c *vlanUplinksConfig, out func(map[string]any)) error {
	dev, err := pktfilter.OpenDevice()
	if err != nil {
		return fmt.Errorf("vlan_uplinks: packet filter driver: %w", err)
	}
	trunkAdapter, err := pktfilter.Open(c.TrunkInterfaceID, dev)
	if err != nil {
		dev.Close()
		return fmt.Errorf("vlan_uplinks: trunk adapter: %w", err)
	}
	var ports []vlanshim.Port
	closeAll := func() {
		for _, p := range ports {
			p.IO.Close()
		}
		dev.Close()
	}
	for _, pc := range c.Ports {
		if err := vlanshim.EnsureTAP(pc.Name); err != nil {
			closeAll()
			return err
		}
		tap, err := vlanshim.OpenTAP(pc.Name)
		if err != nil {
			closeAll()
			return err
		}
		ports = append(ports, vlanshim.Port{Name: pc.Name, VID: uint16(pc.VLANID), PCP: uint8(pc.Priority), IO: tap})
		if err := applyStaticAddresses(pc.Name, pc.Addresses); err != nil {
			out(map[string]any{"status": "vlan_uplink_address_failed", "port": pc.Name, "error": err.Error()})
		}
	}
	shim, err := vlanshim.New(vlanshim.Config{Trunk: trunkAdapter.OwnDriver(), Ports: ports, MTU: c.MTU})
	if err != nil {
		closeAll()
		return err
	}
	go func() {
		defer closeAll()
		runErr := make(chan error, 1)
		go func() { runErr <- shim.Run(ctx) }()
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		warned := false
		for {
			select {
			case err := <-runErr:
				if err != nil {
					out(map[string]any{"status": "vlan_uplinks_stopped", "error": err.Error()})
				}
				return
			case <-tick.C:
				st := shim.Stats()
				doc := map[string]any{"up": true, "trunk": c.TrunkInterfaceID, "stats": st, "tags_stripped": st.TagsStripped()}
				vlanStatusValue.Store(&doc)
				if st.TagsStripped() && !warned {
					warned = true
					out(map[string]any{"status": "vlan_tags_stripped", "hint": "the trunk adapter driver removes VLAN tags before the client sees them; disable its Priority & VLAN option or use another adapter"})
				}
			}
		}
	}()
	out(map[string]any{"status": "vlan_uplinks_up", "ports": len(ports)})
	return nil
}

// applyStaticAddresses adds the configured addresses to the adapter when they are not already there.
func applyStaticAddresses(name string, addrs []string) error {
	if len(addrs) == 0 {
		return nil
	}
	have := map[netip.Addr]bool{}
	if ifc, err := net.InterfaceByName(name); err == nil {
		if list, err := ifc.Addrs(); err == nil {
			for _, a := range list {
				if p, err := netip.ParsePrefix(a.String()); err == nil {
					have[p.Addr()] = true
				}
			}
		}
	}
	for _, a := range addrs {
		pf, _ := netip.ParsePrefix(a)
		if have[pf.Addr()] {
			continue
		}
		mask := net.CIDRMask(pf.Bits(), 32)
		m := net.IP(mask).String()
		if o, err := exec.Command("netsh", "interface", "ipv4", "add", "address", "name="+name, "address="+pf.Addr().String(), "mask="+m).CombinedOutput(); err != nil {
			return fmt.Errorf("netsh add %s on %q: %v: %s", a, name, err, o)
		}
	}
	return nil
}
