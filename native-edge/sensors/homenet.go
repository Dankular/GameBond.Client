package sensors

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"gamebond.local/nativeedge/homenet"
)

// homenetSensor reports what HomeNet knows about the home network beyond the tunnel: whether the routers, gateways, the
// dish and the other infrastructure are up, HomeNet's own alerts, whether HomeNet can manage each device, and whether a
// service moved to another address. It reads the watcher's cached snapshot and a small file; it never waits on the
// network, so it cannot slow the status loop.
type homenetSensor struct {
	w        *homenet.Watcher
	mapPath  string
	started  time.Time
	downSaid bool
	state    map[string]string
	alerts   map[string]bool
	proposed map[string]bool
	moved    map[string]time.Time
	unhealth map[string]bool
}

// NewHomeNetSensor wraps the watcher; mapPath is the client's service-map.json ("" to skip it).
func NewHomeNetSensor(w *homenet.Watcher, mapPath string) Sensor {
	return &homenetSensor{w: w, mapPath: mapPath, state: map[string]string{}, alerts: map[string]bool{}, proposed: map[string]bool{}, moved: map[string]time.Time{}, unhealth: map[string]bool{}}
}

func (*homenetSensor) Name() string { return "homenet" }
func (*homenetSensor) Role() string {
	return "the home network beyond the tunnel via HomeNet: routers, gateways, the Starlink dish, the devolo unit, every end device, HomeNet's alerts, and where each service was found"
}
func (*homenetSensor) Tools() []string {
	return []string{"homenet_overview", "homenet_devices", "homenet_device", "homenet_clients", "homenet_topology", "homenet_alerts", "homenet_events", "homenet_device_health", "homenet_gamebond_lan", "homenet_metric_history", "service_map", "current_time"}
}
func (*homenetSensor) Prompt() string {
	return commonRules + "\nYour part: the home network beyond the tunnel. Start with homenet_overview and service_map (where each router, the devolo and the dish are right now, found by probing, so trust it over any address in a config). Use homenet_clients for end devices, homenet_topology for what sits behind what, homenet_alerts and homenet_events for history. If HomeNet is not running, say so and what that blinds you to; do not guess about devices you cannot see."
}

func isInfra(kind string) bool {
	k := strings.ToLower(kind)
	for _, w := range []string{"router", "gateway", "mesh", "dish", "modem", "powerline", "access"} {
		if strings.Contains(k, w) {
			return true
		}
	}
	return false
}

func (s *homenetSensor) Observe(o Obs) []Evidence {
	if s.started.IsZero() {
		s.started = o.Now
	}
	snap := s.w.Snapshot()
	if snap.At.IsZero() {
		return nil
	}
	var out []Evidence
	if !snap.Up {
		if !s.downSaid && o.Now.Sub(s.started) > 90*time.Second {
			s.downSaid = true
			out = append(out, Evidence{Subject: "homenet", Kind: "homenet_down", Level: Info,
				Claim: "HomeNet is not running, so the routers, the dish and the end devices cannot be seen",
				Data:  map[string]any{"why": snap.Problem}})
		}
		return append(out, s.serviceMoves(o)...)
	}
	if s.downSaid {
		s.downSaid = false
		out = append(out, Evidence{Subject: "homenet", Kind: "homenet_up", Level: Info, Claim: "HomeNet is reachable again"})
	}
	for _, d := range snap.Devices {
		prev, seen := s.state[d.ID]
		s.state[d.ID] = d.State
		if !seen || prev == d.State {
			continue
		}
		name := firstNonEmpty(d.Name, d.ID)
		switch {
		case d.State != "online" && prev == "online":
			lvl := Notable
			why := "HomeNet could not reach it on its last poll; the device may be off, unplugged or have lost its link."
			if isInfra(d.Kind) {
				lvl = Concerning
				why = "this is network infrastructure: " + why
			}
			out = append(out, Evidence{Subject: "device " + d.ID, Kind: "infra_offline", Level: lvl, Claim: fmt.Sprintf("%s (%s) went offline", name, d.Kind), Data: map[string]any{"why": why, "device": d.ID}})
		case d.State == "online" && prev != "online":
			out = append(out, Evidence{Subject: "device " + d.ID, Kind: "infra_online", Level: Info, Claim: fmt.Sprintf("%s (%s) is back online", name, d.Kind)})
		}
	}
	for _, a := range snap.Alerts {
		key := fmt.Sprint(a["device"], "|", a["message"])
		if s.alerts[key] {
			continue
		}
		s.alerts[key] = true
		lvl := Notable
		if sev := strings.ToLower(fmt.Sprint(a["severity"])); sev == "critical" || sev == "error" {
			lvl = Concerning
		}
		out = append(out, Evidence{Subject: "homenet alert", Kind: "homenet_alert", Level: lvl, Claim: fmt.Sprintf("HomeNet alert on %v: %v", a["device"], a["message"]), Data: map[string]any{"why": "raised by HomeNet's availability and signal checks"}})
	}
	if len(s.alerts) > 200 {
		s.alerts = map[string]bool{}
	}
	for _, p := range snap.Proposals {
		id := fmt.Sprint(p["id"])
		if s.proposed[id] {
			continue
		}
		s.proposed[id] = true
		out = append(out, Evidence{Subject: "proposal " + id, Kind: "change_proposed", Level: Notable,
			Claim: fmt.Sprintf("A change is waiting for your decision: %v", p["summary"]),
			Data:  map[string]any{"why": fmt.Sprint(p["reason"]), "operation": p["operation"], "device": p["device_id"]}})
	}
	if len(s.proposed) > 200 {
		s.proposed = map[string]bool{}
	}
	cur := map[string]bool{}
	for _, id := range snap.Unhealthy {
		cur[id] = true
		if !s.unhealth[id] {
			out = append(out, Evidence{Subject: "device " + id, Kind: "unmanageable", Level: Notable, Claim: fmt.Sprintf("HomeNet cannot currently manage %s (its session breaker is open)", id), Data: map[string]any{"why": "repeated failures talking to the device; it may be down, its address may have changed, or its login may have changed"}})
		}
	}
	s.unhealth = cur
	return append(out, s.serviceMoves(o)...)
}

// serviceMoves reports a service the client found at a different address than before: the subnet or lease changed.
func (s *homenetSensor) serviceMoves(o Obs) []Evidence {
	if s.mapPath == "" {
		return nil
	}
	raw, err := os.ReadFile(s.mapPath)
	if err != nil {
		return nil
	}
	var doc struct {
		Services []struct {
			Role     string    `json:"role"`
			Title    string    `json:"title"`
			Addr     string    `json:"addr"`
			Via      string    `json:"via"`
			Previous string    `json:"previous"`
			MovedAt  time.Time `json:"moved_at"`
		} `json:"services"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	var out []Evidence
	for _, t := range doc.Services {
		if t.Previous == "" || t.MovedAt.IsZero() || o.Now.Sub(t.MovedAt) > 30*time.Minute || s.moved[t.Role].Equal(t.MovedAt) {
			continue
		}
		s.moved[t.Role] = t.MovedAt
		out = append(out, Evidence{Subject: "service " + t.Role, Kind: "service_moved", Level: Notable,
			Claim: fmt.Sprintf("%s moved from %s to %s (reached via the %s)", t.Title, t.Previous, t.Addr, map[string]string{"lan": "bridged LAN", "host": "PC's own network"}[t.Via]),
			Data:  map[string]any{"why": "its address or subnet changed (a new lease, a replaced unit or a reconfigured router); GameBond found it again by what it answers, so forwards that name the service keep working, but anything pointing at the old address does not."}})
	}
	return out
}

// ruleHomeNet turns the notable HomeNet evidence into cards.
func ruleHomeNet(ev []Evidence) []Insight {
	var out []Insight
	for _, e := range ev {
		if e.Sensor != "homenet" || e.Level < Notable {
			continue
		}
		title := map[string]string{"infra_offline": "Home network device offline", "homenet_alert": "HomeNet alert", "unmanageable": "HomeNet cannot manage a device", "service_moved": "A home network service changed address", "change_proposed": "A change needs your approval"}[e.Kind]
		if title == "" {
			title = "Home network"
		}
		out = append(out, Insight{Key: "homenet:" + e.Subject + ":" + e.Kind, Level: e.Level, Title: title, Headline: e.Claim, Text: str(e.Data["why"]), Evidence: []uint64{e.ID}})
	}
	return out
}
