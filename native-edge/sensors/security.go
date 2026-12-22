package sensors

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// security watches the LAN side for things a person would want to know about: a device nobody has seen before, a device
// using an address it was not given, something trying to become the router, a bridge plugged in, a flood or a scan. It only
// reads. Every item names the device when the client knows it, says what was seen and why that is unusual, so the card
// and the balloon can say the same thing.
type security struct {
	prev      map[string]float64
	arpAt     time.Time
	arpPrev   float64
	haveArp   bool
	first     time.Time
	seen      map[string]bool
	announced map[string]bool
}

func (*security) Name() string { return "security" }
func (*security) Role() string {
	return "devices on the LAN and the client's own guards: new or unfamiliar devices, spoofed addresses, rogue router advertisements, bridges, floods and ARP scans"
}
func (*security) Tools() []string {
	return []string{"status_section", "recent_events", "current_time", "network_overview"}
}
func (*security) Prompt() string {
	return commonRules + "\nYour part: security of the LAN side. Use status_section name=l2_bridge (guard counters, frame mix, devices) and recent_events. For a device, say what it is (name, vendor, address), what it did, and why that is or is not unusual. A new phone with a private address is common; frames with someone else's address, router advertisements from a host, or a flood are not. Do not call something an attack without a counter or event that shows it."
}

// guards are the bridge's drop counters that mean a device misbehaved on the LAN.
var guards = []struct {
	key, kind, claim, why string
	level                 Level
}{
	{"drop_source_guard", "spoofed_source", "frames from a LAN device using an address it was not given", "a device sending as another address is how traffic gets impersonated or hijacked", Concerning},
	{"drop_ra_guard", "rogue_router_advert", "IPv6 router advertisements from a LAN device", "only the router should send these; a host sending them is trying to become the gateway", Concerning},
	{"drop_mac_limit", "mac_flood", "one port presenting more hardware addresses than allowed", "that is how a switch table is flooded or a bridge is hidden behind one port", Concerning},
	{"drop_bpdu_guard", "bridge_protocol", "spanning-tree frames from a LAN device", "a switch or bridge was plugged in, which can loop or reroute the LAN", Notable},
	{"drop_storm", "broadcast_storm", "a broadcast storm was limited", "a loop or a misbehaving device is flooding the LAN", Notable},
	{"drop_unauthorized", "unauthorized_device", "frames from a device that is not allowed on the LAN", "the device is blocked by policy but is still trying", Notable},
	{"drop_copp", "control_flood", "too many control requests to the client from the LAN", "a device is hammering the gateway, which looks like a scan or a fault", Notable},
}

func (s *security) Observe(o Obs) []Evidence {
	if s.prev == nil {
		s.prev, s.seen, s.announced = map[string]float64{}, map[string]bool{}, map[string]bool{}
		s.first = o.Now
	}
	var out []Evidence
	br := obj(o.Doc["l2_bridge"])
	for _, g := range guards {
		cur, ok := br[g.key]
		if !ok {
			continue
		}
		c := f64(cur)
		p, had := s.prev[g.key]
		s.prev[g.key] = c
		if !had || c < p { // first sight, or the client restarted
			continue
		}
		if d := c - p; d > 0 {
			out = append(out, Evidence{Subject: "lan", Kind: g.kind, Level: g.level,
				Claim: fmt.Sprintf("%.0f %s", d, g.claim), Data: map[string]any{"count": d, "counter": g.key, "why": g.why}})
		}
	}
	out = append(out, s.arpScan(o, br)...)
	out = append(out, s.devices(o)...)
	return out
}

// arpScan notices a sustained burst of ARP requests, which is what a scan of the subnet looks like.
func (s *security) arpScan(o Obs, br map[string]any) []Evidence {
	fr := obj(br["frames"])
	cur := f64(fr["up arp-request"]) + f64(fr["local arp-request"])
	if !s.haveArp || cur < s.arpPrev {
		s.arpPrev, s.arpAt, s.haveArp = cur, o.Now, true
		return nil
	}
	dt := o.Now.Sub(s.arpAt).Seconds()
	if dt < 10 {
		return nil
	}
	rate := (cur - s.arpPrev) / dt
	s.arpPrev, s.arpAt = cur, o.Now
	if rate < 30 {
		return nil
	}
	return []Evidence{{Subject: "lan", Kind: "arp_scan", Level: Notable,
		Claim: fmt.Sprintf("%.0f ARP requests a second for %.0f s", rate, dt),
		Data:  map[string]any{"per_second": rate, "why": "a device asking who owns many addresses in turn is how a subnet is scanned; ordinary devices ask a few times a minute"}}}
}

// devices reports a device that appears after the sensor has had time to learn who is normally there.
func (s *security) devices(o Obs) []Evidence {
	var out []Evidence
	learning := o.Now.Sub(s.first) < 45*time.Second
	for _, v := range list(o.Doc["lan_view"]) {
		d := obj(v)
		mac := strings.ToLower(str(d["mac"]))
		if mac == "" || s.seen[mac] {
			continue
		}
		s.seen[mac] = true
		if learning {
			continue
		}
		name, vendor, ip := str(d["name"]), str(d["vendor"]), str(d["ip"])
		private := privateMAC(mac)
		var why []string
		level := Info
		switch {
		case name == "" && vendor == "":
			why = append(why, "it has no name and its hardware vendor is not known")
			level = Notable
		case vendor == "":
			why = append(why, "its hardware vendor is not known")
		}
		if private {
			why = append(why, "it uses a private (randomised) hardware address, which phones do for privacy and which is also used to hide a device's identity")
			if name == "" {
				level = Notable
			}
		}
		if len(why) == 0 {
			why = append(why, "it identifies itself normally; shown for awareness")
		}
		label := firstNonEmpty(name, vendor, "unknown device")
		claim := fmt.Sprintf("New device on the network: %s", label)
		if ip != "" {
			claim += " at " + ip
		}
		out = append(out, Evidence{Subject: "device " + mac, Kind: "new_device", Level: level, Claim: claim,
			Data: map[string]any{"mac": mac, "ip": ip, "name": name, "vendor": vendor, "kind": str(d["kind"]), "private_mac": private, "why": strings.Join(why, "; ")}})
	}
	return out
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// privateMAC reports a locally administered address (second-lowest bit of the first octet), which is what randomised
// addresses are.
func privateMAC(mac string) bool {
	if len(mac) < 2 {
		return false
	}
	b, err := strconv.ParseUint(mac[:2], 16, 8)
	return err == nil && b&2 != 0
}

// ruleSecurity turns security evidence into cards that name the device and the reason.
func ruleSecurity(ev []Evidence) []Insight {
	var out []Insight
	for _, e := range ev {
		if (e.Sensor != "security" && e.Sensor != "packet") || e.Level < Notable {
			continue
		}
		why := str(e.Data["why"])
		in := Insight{Key: "security:" + e.Subject + ":" + e.Kind, Kind: "security", Level: e.Level, Title: securityTitle(e), Headline: e.Claim,
			Text: why, Evidence: []uint64{e.ID}}
		if str(e.Data["mac"]) != "" {
			in.Device = &Device{MAC: str(e.Data["mac"]), IP: str(e.Data["ip"]), Name: str(e.Data["name"]), Vendor: str(e.Data["vendor"])}
		}
		if e.Kind == "new_device" {
			in.Facts = []Fact{{Label: "Device", Value: firstNonEmpty(in.Device.Name, in.Device.Vendor, "unknown"), Level: "warn"}}
			if in.Device.IP != "" {
				in.Facts = append(in.Facts, Fact{Label: "Address", Value: in.Device.IP})
			}
			if in.Device.Vendor != "" && in.Device.Vendor != in.Device.Name {
				in.Facts = append(in.Facts, Fact{Label: "Vendor", Value: in.Device.Vendor})
			}
		} else if e.Sensor == "packet" {
			if in.Device != nil {
				in.Facts = append(in.Facts, Fact{Label: "Device", Value: firstNonEmpty(in.Device.Name, in.Device.Vendor, in.Device.IP, "unknown"), Level: "warn"})
			}
			if t := str(e.Data["target"]); t != "" {
				in.Facts = append(in.Facts, Fact{Label: "Target", Value: t})
			}
		} else {
			in.Facts = []Fact{{Label: "Seen", Value: fmt.Sprintf("%.0f", f64(e.Data["count"])), Level: "bad"}}
		}
		if e.Level == Concerning {
			in.Followup = &Followup{Sensor: "security", After: 2 * time.Minute, WakeOn: []string{"component_failed"},
				Instruction: "Earlier: " + e.Claim + ". Check whether it has continued since (the same guard counter rising, the same device behaving the same way) and whether anything else on the LAN changed. Say whether it stopped, and if it did not, which device it is and what it is doing."}
		}
		out = append(out, in)
	}
	return out
}

func securityTitle(e Evidence) string {
	switch e.Kind {
	case "new_device":
		return "Unfamiliar device on your network"
	case "spoofed_source":
		return "A device is using an address it was not given"
	case "rogue_router_advert":
		return "A device is announcing itself as the router"
	case "mac_flood":
		return "A port is presenting too many hardware addresses"
	case "bridge_protocol":
		return "A switch or bridge was plugged in"
	case "arp_scan":
		return "Something is scanning the network"
	case "scan_like":
		return "A device is probing many destinations"
	case "port_sweep":
		return "A device is scanning ports on one host"
	case "one_sided_upload":
		return "A device is uploading a lot and receiving nothing"
	case "risky_port":
		return "A device connected to a remote-access port"
	case "regular_checkin":
		return "A device contacts one server on a fixed timer"
	}
	return "Unusual activity on the LAN"
}
