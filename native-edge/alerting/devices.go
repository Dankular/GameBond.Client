package alerting

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// DeviceRow is the part of a stack-view device the watcher needs.
type DeviceRow struct {
	MAC       string
	IP        string
	Name      string
	Vendor    string
	Kind      string
	Port      string
	FirstSeen int64 // unix seconds
	LastSeen  int64 // unix seconds
}

// DeviceWatcher raises a notice when a device joins the network or leaves it.
//
// A device is present while it has sent a frame recently and absent once it has been silent for
// LeaveAfter; between the two it keeps its last verdict, so a phone that naps for a minute does not
// produce a leave/join pair. The first observation, and any observation after Reset, only records
// who is there: starting the tray or restarting the client must not announce the whole house.
type DeviceWatcher struct {
	// PresentWithin is how recent a frame must be to count as present (default 90s).
	PresentWithin time.Duration
	// LeaveAfter is how long a device must be silent to count as gone (default 5 minutes).
	LeaveAfter time.Duration
	// Cooldown is the minimum gap between two notices about the same device (default 2 minutes).
	Cooldown time.Duration
	// MaxIndividual is how many notices one observation may show before they are merged into a single
	// summary (default 3).
	MaxIndividual int

	present map[string]bool
	last    map[string]time.Time
	seeded  bool
}

// NewDeviceWatcher returns a watcher with the default windows.
func NewDeviceWatcher() *DeviceWatcher {
	return &DeviceWatcher{
		PresentWithin: 90 * time.Second, LeaveAfter: 5 * time.Minute, Cooldown: 2 * time.Minute, MaxIndividual: 3,
		present: map[string]bool{}, last: map[string]time.Time{},
	}
}

// Reset forgets the current picture; the next Observe only records it. Call it when the data is not
// trustworthy (the client restarted, the snapshot is stale).
func (w *DeviceWatcher) Reset() { w.seeded = false }

func (r DeviceRow) label() string {
	switch {
	case r.Name != "":
		return r.Name
	case r.Vendor != "":
		return r.Vendor + " device"
	}
	return r.MAC
}

func (r DeviceRow) detail() string {
	var parts []string
	if r.IP != "" {
		parts = append(parts, r.IP)
	}
	if r.Vendor != "" && r.Name != "" {
		parts = append(parts, r.Vendor)
	}
	if r.Name == "" { // an unnamed device is only identifiable by its MAC
		parts = append(parts, r.MAC)
	}
	return strings.Join(parts, " · ")
}

// Observe compares rows with the previous picture and returns the notices to show.
func (w *DeviceWatcher) Observe(now time.Time, rows []DeviceRow) []Notice {
	var events []deviceEvent
	seen := map[string]bool{}
	for _, r := range rows {
		if r.MAC == "" || r.LastSeen == 0 || r.Port == "" {
			continue // known only from configuration, or not on a LAN port
		}
		seen[r.MAC] = true
		age := now.Sub(time.Unix(r.LastSeen, 0))
		was, known := w.present[r.MAC]
		switch {
		case age <= w.PresentWithin:
			w.present[r.MAC] = true
			if w.seeded && (!known || !was) {
				events = append(events, deviceEvent{r, true})
			}
		case age >= w.LeaveAfter:
			w.present[r.MAC] = false
			if w.seeded && known && was {
				events = append(events, deviceEvent{r, false})
			}
		default: // in between: keep the last verdict
			if !known {
				w.present[r.MAC] = false
			}
		}
	}
	for mac := range w.present {
		if !seen[mac] {
			delete(w.present, mac) // dropped from the table entirely
		}
	}
	first := !w.seeded
	w.seeded = true
	if first {
		return nil
	}

	var notices []deviceEvent
	for _, e := range events {
		if t, ok := w.last[e.row.MAC]; ok && now.Sub(t) < w.Cooldown {
			continue
		}
		w.last[e.row.MAC] = now
		notices = append(notices, e)
	}
	if len(notices) == 0 {
		return nil
	}
	if len(notices) <= w.MaxIndividual {
		out := make([]Notice, 0, len(notices))
		for _, e := range notices {
			out = append(out, w.notice(now, e.row, e.joined))
		}
		return out
	}
	return w.summary(notices)
}

type deviceEvent struct {
	row    DeviceRow
	joined bool
}

func (w *DeviceWatcher) notice(now time.Time, r DeviceRow, joined bool) Notice {
	if joined {
		title := "Device joined: " + r.label()
		if r.Kind == "unknown" && r.Name == "" && r.FirstSeen != 0 && now.Sub(time.Unix(r.FirstSeen, 0)) < w.PresentWithin+30*time.Second {
			title = "New device on your network"
		}
		return Notice{Key: "device:" + r.MAC, Severity: Info, Title: title, Body: r.detail()}
	}
	return Notice{Key: "device:" + r.MAC, Severity: Info, Title: "Device left: " + r.label(),
		Body: strings.TrimSpace(fmt.Sprintf("%s · not seen for %d min", r.detail(), int(w.LeaveAfter.Minutes())))}
}

// summary merges a burst into one notice per direction, so a switch rebooting does not raise a dozen balloons.
func (w *DeviceWatcher) summary(es []deviceEvent) []Notice {
	var joined, left []string
	for _, e := range es {
		if e.joined {
			joined = append(joined, e.row.label())
		} else {
			left = append(left, e.row.label())
		}
	}
	var out []Notice
	merge := func(verb string, names []string) {
		if len(names) == 0 {
			return
		}
		sort.Strings(names)
		shown := names
		more := ""
		if len(shown) > 4 {
			more = fmt.Sprintf(" +%d more", len(shown)-4)
			shown = shown[:4]
		}
		out = append(out, Notice{Key: "devices:" + verb, Severity: Info,
			Title: fmt.Sprintf("%d devices %s", len(names), verb), Body: strings.Join(shown, ", ") + more})
	}
	merge("joined", joined)
	merge("left", left)
	return out
}
