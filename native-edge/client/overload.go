package client

import (
	"encoding/json"
	"fmt"
	"time"
)

// An exit announces its own host load (CPU, load average, pressure stalls). When the active exit stays overloaded
// while a standby is idle, the client moves to the standby instead of riding the overloaded exit until it drops
// packets or goes quiet. The other exits are judged by the same report, so two busy exits never ping-pong.
var (
	overloadPSI        = 25.0 // % of time some task stalled on CPU (avg10)
	overloadCPU        = 85.0 // % busy
	overloadLoadPerCPU = 1.2  // load1 per core
	overloadHold       = 45 * time.Second
	overloadCooldown   = 10 * time.Minute
	overloadFresh      = 30 * time.Second // a load report older than this says nothing
	// headroomPressure is the pressure (1 = overloaded) a standby must be under to take over, and how much
	// quieter than the active exit it must be.
	headroomPressure = 0.6
	headroomRatio    = 0.7
)

type exitLoad struct {
	Cores int     `json:"cores"`
	CPU   float64 `json:"cpu"`
	Load1 float64 `json:"load1"`
	PSI   float64 `json:"psi"`
	Drain bool    `json:"drain"` // the exit is about to be restarted on purpose
}

func parseExitLoad(raw []byte) (exitLoad, bool) {
	var l exitLoad
	if len(raw) == 0 || json.Unmarshal(raw, &l) != nil || l.Cores <= 0 {
		return exitLoad{}, false
	}
	return l, true
}

// pressure is the worst of the three signals scaled so 1 means "at the overload line".
func (l exitLoad) pressure() float64 {
	p := max(l.PSI/overloadPSI, l.CPU/overloadCPU)
	return max(p, l.Load1/float64(l.Cores)/overloadLoadPerCPU)
}

// drainTarget returns the standby to move to when the active exit announces that it is about to be restarted on
// purpose (an upgrade): make before break, so the move happens while the old exit still carries traffic and no
// packet waits for a silence timeout. Standbys that are draining themselves are never chosen. It is a planned move
// and ignores the overload hold and cooldown; with no ready standby the client stays where it is.
func (c *Client) drainTarget(now time.Time) (*candidate, string) {
	f := &c.fo
	if c.recv == nil || f.standby == nil {
		return nil, ""
	}
	raw, at := c.recv.PeerLoad()
	active, ok := parseExitLoad(raw)
	if !ok || !active.Drain || now.Sub(at) > overloadFresh {
		return nil, ""
	}
	var best *candidate
	activeLast := c.isLastResort(f.servers[f.active])
	for _, cand := range f.standby.cands {
		if !cand.ready || cand.st == nil || cand.st.recv == nil || now.Sub(cand.lastAuth) > max(aliveWithin, adaptiveTimeout(cand.rtt, f.after)) {
			continue
		}
		if cand.lastResort && !activeLast {
			continue
		}
		if raw, at := cand.st.recv.PeerLoad(); now.Sub(at) <= overloadFresh {
			if l, ok := parseExitLoad(raw); ok && l.Drain {
				continue
			}
		}
		if best == nil || preferred(cand, best) {
			best = cand
		}
	}
	if best == nil {
		return nil, ""
	}
	return best, fmt.Sprintf("%s announced it is draining for an upgrade; %s is ready", f.servers[f.active].Addr(), best.addr.Addr())
}

// overloadTarget returns the standby to move to when the active exit has been overloaded for overloadHold, or nil.
func (c *Client) overloadTarget(now time.Time) (*candidate, string) {
	f := &c.fo
	if c.recv == nil || f.standby == nil {
		return nil, ""
	}
	raw, at := c.recv.PeerLoad()
	active, ok := parseExitLoad(raw)
	if !ok || now.Sub(at) > overloadFresh || active.pressure() < 1 {
		f.overSince = time.Time{}
		return nil, ""
	}
	if f.overSince.IsZero() {
		f.overSince = now
	}
	if now.Sub(f.overSince) < overloadHold || (!f.lastSwitch.IsZero() && now.Sub(f.lastSwitch) < overloadCooldown) {
		return nil, ""
	}
	var best *candidate
	bestPressure := 0.0
	activeLast := c.isLastResort(f.servers[f.active])
	for _, cand := range f.standby.cands {
		if !cand.ready || cand.st == nil || cand.st.recv == nil || now.Sub(cand.lastAuth) > max(aliveWithin, adaptiveTimeout(cand.rtt, f.after)) {
			continue
		}
		if cand.lastResort && !activeLast {
			continue // overload relief never moves traffic onto a last-resort exit
		}
		raw, at := cand.st.recv.PeerLoad()
		l, ok := parseExitLoad(raw)
		if !ok || now.Sub(at) > overloadFresh {
			continue
		}
		p := l.pressure()
		if p > headroomPressure || p > active.pressure()*headroomRatio {
			continue
		}
		if best == nil || p < bestPressure-0.05 || (p <= bestPressure+0.05 && preferred(cand, best)) {
			best, bestPressure = cand, p
		}
	}
	if best == nil {
		return nil, ""
	}
	return best, fmt.Sprintf("%s has been overloaded for %s (pressure %.2f: cpu %.0f%%, load %.2f on %d cores, stalls %.0f%%); %s has headroom (pressure %.2f)",
		f.servers[f.active].Addr(), now.Sub(f.overSince).Round(time.Second), active.pressure(), active.CPU, active.Load1, active.Cores, active.PSI,
		best.addr.Addr(), bestPressure)
}
