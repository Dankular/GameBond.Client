package gvisorlink

import (
	"sync"
	"time"
)

// Per-device event history. The L2 views are rebuilt from scratch on every request, so what changed between two
// builds is kept here: a device appearing, its state moving between online / idle / offline, its address changing.
const (
	maxEventsPerDevice = 100
	maxEventDevices    = 1024
)

// DeviceEvent is one change seen on a device.
type DeviceEvent struct {
	At     int64  `json:"at"`
	Kind   string `json:"kind"` // appeared | state | ip
	Detail string `json:"detail"`
}

type deviceSnap struct{ state, ip string }

// deviceEvents is the ring of recent events per MAC. The zero value is ready to use.
type deviceEvents struct {
	mu    sync.Mutex
	prev  map[string]deviceSnap
	ring  map[string][]DeviceEvent
	first bool
}

// observe compares the devices of a freshly built model with the previous build and records what differs. The
// first build only establishes the baseline: every device would otherwise "appear" at once on startup.
func (e *deviceEvents) observe(now time.Time, devices map[string]*Device) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.prev == nil {
		e.prev, e.ring = map[string]deviceSnap{}, map[string][]DeviceEvent{}
	}
	baseline := !e.first
	e.first = true
	at := now.Unix()
	for mac, d := range devices {
		cur := deviceSnap{state: d.State, ip: d.IP}
		old, known := e.prev[mac]
		e.prev[mac] = cur
		if baseline {
			continue
		}
		switch {
		case !known:
			e.add(mac, DeviceEvent{At: at, Kind: "appeared", Detail: "first seen as " + cur.state})
		default:
			if old.state != cur.state {
				e.add(mac, DeviceEvent{At: at, Kind: "state", Detail: old.state + " -> " + cur.state})
			}
			if old.ip != cur.ip {
				e.add(mac, DeviceEvent{At: at, Kind: "ip", Detail: showAddr(old.ip) + " -> " + showAddr(cur.ip)})
			}
		}
	}
	// Forget devices the model no longer carries, so a device that comes back is reported as appearing again.
	for mac := range e.prev {
		if _, ok := devices[mac]; !ok {
			delete(e.prev, mac)
		}
	}
	// Bound memory: drop the history of the devices that have gone longest without an event.
	for len(e.ring) > maxEventDevices {
		oldest, oldestAt := "", int64(1<<62)
		for mac, evs := range e.ring {
			if _, live := e.prev[mac]; live {
				continue
			}
			if last := evs[len(evs)-1].At; last < oldestAt {
				oldest, oldestAt = mac, last
			}
		}
		if oldest == "" {
			break
		}
		delete(e.ring, oldest)
	}
}

func showAddr(ip string) string {
	if ip == "" {
		return "none"
	}
	return ip
}

func (e *deviceEvents) add(mac string, ev DeviceEvent) {
	evs := append(e.ring[mac], ev)
	if len(evs) > maxEventsPerDevice {
		evs = append([]DeviceEvent(nil), evs[len(evs)-maxEventsPerDevice:]...)
	}
	e.ring[mac] = evs
}

// list returns the device's events, newest last, as a copy.
func (e *deviceEvents) list(mac string) []any {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]any, 0, len(e.ring[mac]))
	for _, ev := range e.ring[mac] {
		out = append(out, ev)
	}
	return out
}
