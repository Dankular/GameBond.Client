package main

import (
	"gamebond.local/nativeedge/pppoeline"
	"gamebond.local/nativeedge/uplink"
)

// overlayPPPoE forces the availability of PPPoE slots to follow their session
// (a line without a session cannot carry traffic) and leaves other slots as the
// adapter planner decided. A nil avail means "all available".
func overlayPPPoE(m *pppoeline.Manager, lines []pppoeline.Line, avail []bool, n int) []bool {
	if m == nil || len(lines) == 0 {
		return avail
	}
	if avail == nil {
		avail = make([]bool, n)
		for i := range avail {
			avail[i] = true
		}
	}
	for _, l := range lines {
		if l.Slot < len(avail) {
			avail[l.Slot] = m.Up(l.Slot)
		}
	}
	return avail
}

func pppoeOpen(m *pppoeline.Manager) func(string) (uplink.Conn, error) {
	if m == nil {
		return nil
	}
	return m.Open
}
