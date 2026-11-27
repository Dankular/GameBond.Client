package gvisorlink

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gamebond.local/nativeedge/atomicio"
)

// The dashboard runs in the tray process and the Link in the client daemon, so the daemon publishes
// every read-only view as one JSON document that the tray serves (dashboard.NewFileStack).
const (
	// PublishInterval is how often the document is rebuilt while the link is active.
	PublishInterval = 2 * time.Second
	// MaxPublishedDevices bounds the per-device detail map.
	MaxPublishedDevices = 256
)

// StackDocument is the published file. The section names are the contract with dashboard/stack_file.go.
type StackDocument struct {
	Generated     int64                   `json:"generated"`
	Seq           uint64                  `json:"seq"`
	NICs          NICsView                `json:"nics"`
	Stats         StatsView               `json:"stats"`
	Routes        RoutesView              `json:"routes"`
	NAT           NATView                 `json:"nat"`
	Flows         FlowsView               `json:"flows"`
	Devices       DevicesView             `json:"devices"`
	DHCP          DHCPView                `json:"dhcp"`
	ARP           ARPView                 `json:"arp"`
	Segment       SegmentView             `json:"segment"`
	DeviceDetails map[string]DeviceDetail `json:"device_details"`
}

// Document builds every snapshot. Each accessor copies under its component's own lock and releases it,
// so nothing is locked while the caller marshals. Details are keyed by lower-case MAC for at most
// maxDetails devices, using the same assembly as Device(mac).
func (v *StackView) Document(maxDetails int) StackDocument {
	m := v.build()
	doc := StackDocument{
		NICs: v.NICs(), Stats: v.Stats(), Routes: v.Routes(), NAT: v.NAT(),
		Flows: v.Flows(FlowQuery{}), Devices: v.devicesFrom(m), DHCP: v.DHCP(), ARP: v.ARP(), Segment: v.Segment(),
		DeviceDetails: map[string]DeviceDetail{},
	}
	flows := v.flowRows(m)
	for _, d := range doc.Devices.Devices {
		if len(doc.DeviceDetails) >= maxDetails {
			break
		}
		if det, ok := v.deviceFrom(m, doc.Devices, flows, d.MAC); ok {
			doc.DeviceDetails[strings.ToLower(d.MAC)] = det
		}
	}
	doc.Generated = m.now.Unix()
	return doc
}

// Publish writes the document to path every interval while active() is true (nil means always) until
// ctx ends. The file is replaced atomically (temp file in the same directory, then rename). A rebuild
// is skipped when the existing file is younger than three quarters of the interval, which keeps a
// second publisher or a fast ticker from doing the work twice. It blocks; run it in a goroutine.
func (v *StackView) Publish(ctx context.Context, path string, interval time.Duration, active func() bool) {
	if path == "" {
		return
	}
	if interval <= 0 {
		interval = PublishInterval
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	var seq uint64
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if active == nil || active() {
			if fi, err := os.Stat(path); err != nil || time.Since(fi.ModTime()) >= interval*3/4 {
				seq++
				if err := v.publishOnce(path, seq); err != nil {
					seq--
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (v *StackView) publishOnce(path string, seq uint64) error {
	doc := v.Document(MaxPublishedDevices)
	doc.Seq = seq
	body, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return atomicio.WriteFileAtomic(path, body, 0o644)
}
