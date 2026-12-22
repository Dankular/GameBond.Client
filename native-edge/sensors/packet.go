package sensors

import (
	"time"

	"gamebond.local/nativeedge/packets"
)

// packet is the packet expert's sensor: it turns the findings of the flow analyzer into evidence. A finding is reported
// again only after half an hour, so a standing situation is one item, not one per second.
type packet struct {
	an       *packets.Analyzer
	reported map[string]time.Time
}

// NewPacketSensor wraps an analyzer as a sensor; register it with Manager.Register.
func NewPacketSensor(an *packets.Analyzer) Sensor {
	return &packet{an: an, reported: map[string]time.Time{}}
}

func (*packet) Name() string { return "packet" }
func (*packet) Role() string {
	return "the flow table: who talks to whom, how much, and whether it looks like scanning, probing, a one-sided upload, a remote-access port or a timer-driven check-in"
}
func (*packet) Tools() []string {
	return []string{"flows", "packet_findings", "current_time", "status_section"}
}
func (*packet) Prompt() string {
	return commonRules + "\nYour part: the packet expert. Work like a forensic analyst with a flow table. Use packet_findings first (rule results with reasons), then flows to filter and group (by device, destination or port; filter by device, destination, port, state, size). Name the device, the destination and the numbers. A flow table shows who connected and how much, not what was inside; never claim content or intent, only what the pattern is consistent with."
}

func (s *packet) Observe(o Obs) []Evidence {
	var out []Evidence
	for _, f := range s.an.Findings(o.Now) {
		if last, ok := s.reported[f.Key]; ok && o.Now.Sub(last) < 30*time.Minute {
			continue
		}
		s.reported[f.Key] = o.Now
		lvl := Notable
		if f.Level >= 2 {
			lvl = Concerning
		}
		subject := "pc"
		if f.Device.MAC != "" {
			subject = "device " + f.Device.MAC
		}
		data := map[string]any{"why": f.Why, "target": f.Target, "mac": f.Device.MAC, "ip": f.Device.IP, "name": f.Device.Name, "vendor": f.Device.Vendor}
		for k, v := range f.Details {
			data[k] = v
		}
		out = append(out, Evidence{Subject: subject, Kind: f.Kind, Level: lvl, Claim: f.Claim, Data: data})
	}
	if len(s.reported) > 500 {
		s.reported = map[string]time.Time{}
	}
	return out
}
