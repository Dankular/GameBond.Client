package client

import (
	"fmt"
	"strings"
	"time"
)

// heardAt records, per local uplink, when an authenticated frame from one exit last arrived on it.
// Silence from an exit is only evidence against that exit when it is silent on the very uplinks where
// another exit is audible: a dead line, or a busy client, makes every exit look quiet on that line.
type heardAt []time.Time

func (h *heardAt) note(local int, now time.Time) {
	if local < 0 {
		return
	}
	for len(*h) <= local {
		*h = append(*h, time.Time{})
	}
	(*h)[local] = now
}

// age is how long ago the exit was last heard on the uplink; a very large value when never.
func (h heardAt) age(local int, now time.Time) time.Duration {
	if local < 0 || local >= len(h) || h[local].IsZero() {
		return time.Hour
	}
	return now.Sub(h[local])
}

// sameWayEvidence finds a live uplink on which the standby was heard within standbyWithin while the
// active exit has been silent for at least activeSilent. ok=false means the silence cannot be blamed
// on the active exit: either nothing else is audible, or the active exit is audible where it counts.
func sameWayEvidence(active, standby heardAt, live []int, now time.Time, activeSilent, standbyWithin time.Duration) (uplink int, ok bool) {
	for _, l := range live {
		if standby.age(l, now) <= standbyWithin && active.age(l, now) >= activeSilent {
			return l, true
		}
	}
	return -1, false
}

// describeHearing is the per-uplink evidence in words, for the failover reason and the log.
func describeHearing(active, standby heardAt, live []int, now time.Time) string {
	var b strings.Builder
	for _, l := range live {
		if b.Len() > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "uplink %d: active %s, standby %s", l, ageText(active.age(l, now)), ageText(standby.age(l, now)))
	}
	return b.String()
}

func ageText(d time.Duration) string {
	if d >= time.Minute {
		return "never"
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

// loopStallTolerance is how late a failover pass may run before the lateness is put down to this
// process (a socket being rebuilt after a line dropped, a GC pause) and not to the exit.
const loopStallTolerance = 100 * time.Millisecond
