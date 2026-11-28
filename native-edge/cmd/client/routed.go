package main

import (
	"path/filepath"
	"sync/atomic"

	"github.com/Dankular/GameBond.Core/bond"
	"gamebond.local/nativeedge/gvisorlink"
)

// gbUplink is what the routed uplink needs from the GameBond client.
type gbUplink interface{ Submit(bond.QueuedPacket) bool }

// routedUplink is the stackio.Uplink and the client Deliver sink: Ethernet and IP
// frames go to the gVisor link when it is active, everything else to the bond.
type routedUplink struct {
	gb      gbUplink
	deliver func([]byte)
	ready   func() bool
	probe   func([]byte) bool // consumes echo replies to the SLO probe
	gvisor  atomic.Pointer[gvisorlink.Link]
}

// Ready: at least one GameBond path is ready.
func (u *routedUplink) Ready() bool { return u.ready != nil && u.ready() }

// Submit sends one queued packet.
func (u *routedUplink) Submit(q bond.QueuedPacket) bool {
	// Ethernet frames always take the bond: their first bytes are a MAC, not an IP header.
	if len(q.Payload) > 0 && q.Payload[0] == bond.L2Marker {
		if l := u.gvisor.Load(); l != nil && l.Active() {
			return l.SendEthernet(q)
		}
		return u.gb.Submit(q)
	}
	if l := u.gvisor.Load(); l != nil && l.Active() && l.ForwardIP(q) {
		return true
	}
	return u.gb.Submit(q)
}

// Deliver is the client's Deliver callback.
func (u *routedUplink) Deliver(p []byte) {
	if len(p) > 0 && p[0] == bond.L2Marker {
		if l := u.gvisor.Load(); l != nil && l.ReceiveEthernet(p[1:]) {
			return
		}
		u.deliver(p)
		return
	}
	if u.probe != nil && u.probe(p) {
		return
	}
	u.deliver(p)
}

func resolvePath(root, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(root, name)
}
