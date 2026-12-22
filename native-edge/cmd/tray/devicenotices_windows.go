package main

import (
	"os"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/alerting"
	"gamebond.local/nativeedge/atomicio"
)

// deviceNotices turns the client's published device list into balloons when a device joins the network
// or leaves it. It polls off the UI thread and queues the notices; the tray's tick shows them.
type deviceNotices struct {
	stackPath string
	offFile   string // present = the person turned the notices off
	sample    func() map[string]any
	watcher   *alerting.DeviceWatcher
	queue     chan alerting.Notice
	stop      atomic.Bool
}

type stackDevice struct {
	MAC       string `json:"mac"`
	IP        string `json:"ip"`
	Name      string `json:"name"`
	Vendor    string `json:"vendor"`
	Kind      string `json:"kind"`
	Port      string `json:"port"`
	FirstSeen int64  `json:"first_seen"`
	LastSeen  int64  `json:"last_seen"`
}

// The published file nests the list: {"devices": {"generated": ..., "devices": [...]}}. It was read as a flat list, which
// failed to parse, so the join/leave balloons never fired.
type stackDocument struct {
	Generated int64 `json:"generated"`
	Devices   struct {
		Devices []stackDevice `json:"devices"`
	} `json:"devices"`
}

func startDeviceNotices(stackPath, offFile string, sample func() map[string]any) *deviceNotices {
	d := &deviceNotices{stackPath: stackPath, offFile: offFile, sample: sample,
		watcher: alerting.NewDeviceWatcher(), queue: make(chan alerting.Notice, 32)}
	go d.loop()
	return d
}

// Enabled reports whether the notices are on (the default).
func (d *deviceNotices) Enabled() bool {
	_, err := os.Stat(d.offFile)
	return err != nil
}

// Toggle flips the setting and remembers it across restarts.
func (d *deviceNotices) Toggle() error {
	if d.Enabled() {
		return os.WriteFile(d.offFile, []byte("device join/leave notices are off; delete this file to turn them on\n"), 0o600)
	}
	return os.Remove(d.offFile)
}

// Drain returns the notices waiting to be shown.
func (d *deviceNotices) Drain() []alerting.Notice {
	var out []alerting.Notice
	for {
		select {
		case n := <-d.queue:
			out = append(out, n)
		default:
			return out
		}
	}
}

func (d *deviceNotices) loop() {
	var lastPID float64
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for range tick.C {
		if d.stop.Load() {
			return
		}
		if !d.Enabled() {
			d.watcher.Reset() // turning it back on must not announce everyone already here
			continue
		}
		doc := d.sample()
		pid, _ := doc["pid"].(float64)
		running := doc["state"] == "running"
		if !running || pid != lastPID {
			// The client is stopped or has just (re)started: its device list is about to be rebuilt, and
			// every device would look new or gone. Record the next picture quietly.
			d.watcher.Reset()
			lastPID = pid
			continue
		}
		var sv stackDocument
		if err := atomicio.ReadJSONShared(d.stackPath, 4<<20, &sv); err != nil || sv.Generated == 0 ||
			time.Since(time.Unix(sv.Generated, 0)) > 20*time.Second {
			d.watcher.Reset() // missing or stale: do not guess
			continue
		}
		rows := make([]alerting.DeviceRow, 0, len(sv.Devices.Devices))
		for _, x := range sv.Devices.Devices {
			rows = append(rows, alerting.DeviceRow{MAC: x.MAC, IP: x.IP, Name: x.Name, Vendor: x.Vendor,
				Kind: x.Kind, Port: x.Port, FirstSeen: x.FirstSeen, LastSeen: x.LastSeen})
		}
		for _, n := range d.watcher.Observe(time.Now(), rows) {
			select {
			case d.queue <- n:
			default: // the person is not looking; drop rather than pile up
			}
		}
	}
}
