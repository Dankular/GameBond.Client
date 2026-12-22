// Package packets is the packet expert: deterministic analysis of the flows the client's network stack tracks, in the
// way a forensic analyst uses tshark. It does not capture packets; it reads the flow table (protocol, endpoints, state,
// age, bytes each way, the LAN device a flow belongs to) and answers queries over it, and it raises findings from a
// small set of rules: scan-like fan-out, port sweeps, one-sided uploads, remote-access ports and regular check-ins.
// The model never reads raw flows; it asks this package, and every finding carries the reason it was raised.
package packets

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Flow is one tracked connection or exchange, as the stack publishes it.
type Flow struct {
	Proto string `json:"proto"`
	Src   string `json:"src"`
	Dst   string `json:"dst"`
	State string `json:"state"`
	Age   int64  `json:"age_seconds"`
	Up    int64  `json:"bytes_up"`
	Down  int64  `json:"bytes_down"`
	MAC   string `json:"mac"` // the LAN device, "" for the PC's own applications
	NAT   string `json:"nat_to,omitempty"`
}

// Device is what is known about a LAN device.
type Device struct {
	MAC, IP, Name, Vendor string
}

func (d Device) Label() string {
	for _, s := range []string{d.Name, d.Vendor, d.IP, d.MAC} {
		if s != "" {
			return s
		}
	}
	return "this PC"
}

// Finding is something the rules found, with the reason.
type Finding struct {
	Key     string // stable per subject and kind, for de-duplication
	Kind    string
	Level   int // 1 notable, 2 concerning
	Device  Device
	Claim   string
	Why     string
	Target  string
	Details map[string]any
}

type Analyzer struct {
	mu      sync.Mutex
	flows   []Flow
	devs    map[string]Device
	at      time.Time
	starts  map[string][]time.Time // (device, destination ip) -> recent flow start times, for check-in detection
	seenKey map[string]bool
}

func New() *Analyzer {
	return &Analyzer{devs: map[string]Device{}, starts: map[string][]time.Time{}, seenKey: map[string]bool{}}
}

// Update replaces the flow table.
func (a *Analyzer) Update(flows []Flow, devs []Device, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.flows, a.at = flows, now
	a.devs = map[string]Device{}
	for _, d := range devs {
		a.devs[strings.ToLower(d.MAC)] = d
	}
	for _, f := range flows {
		if f.MAC == "" || f.Age < 0 {
			continue
		}
		ip, _ := split(f.Dst)
		if ip == "" || isPrivate(ip) {
			continue
		}
		key := strings.ToLower(f.MAC) + ">" + ip
		start := now.Add(-time.Duration(f.Age) * time.Second).Truncate(time.Second)
		l := a.starts[key]
		if n := len(l); n == 0 || start.Sub(l[n-1]) > 5*time.Second {
			if n >= 12 {
				l = l[1:]
			}
			a.starts[key] = append(l, start)
		}
	}
	if len(a.starts) > 4000 { // bounded: a long-running client must not grow without limit
		a.starts = map[string][]time.Time{}
	}
}

func (a *Analyzer) device(mac string) Device {
	if mac == "" {
		return Device{}
	}
	if d, ok := a.devs[strings.ToLower(mac)]; ok {
		return d
	}
	return Device{MAC: strings.ToLower(mac)}
}

func split(hostport string) (string, int) {
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport, 0
	}
	n, _ := strconv.Atoi(p)
	return h, n
}

func isPrivate(ip string) bool {
	p := net.ParseIP(ip)
	return p == nil || p.IsPrivate() || p.IsLoopback() || p.IsLinkLocalUnicast() || p.IsMulticast() || p.IsUnspecified()
}

// unanswered is a TCP flow where we sent something and heard nothing, or that was reset: what a refused or filtered probe
// looks like from this side.
func unanswered(f Flow) bool {
	if f.Proto != "tcp" {
		return false
	}
	return strings.Contains(f.State, "reset") || strings.Contains(f.State, "syn") || (f.Up > 0 && f.Down == 0 && f.State != "established")
}

// remoteAccess are ports whose use from a LAN device to the internet deserves a second look. They are common in attack
// tooling and in legitimate remote-access software, so the finding says that and does not call it an attack.
var remoteAccess = map[int]string{23: "Telnet", 2323: "Telnet (alternate)", 3389: "Remote Desktop", 5900: "VNC", 6667: "IRC", 4444: "a port common in exploit tooling", 31337: "a port common in backdoors", 1337: "a port common in backdoors"}

// Findings runs the rules over the current flow table.
func (a *Analyzer) Findings(now time.Time) []Finding {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []Finding
	type agg struct {
		dsts, failed, total int
		dstSet              map[string]bool
		portsByIP           map[string]map[int]int // ip -> port -> failed count
	}
	by := map[string]*agg{}
	for _, f := range a.flows {
		ip, port := split(f.Dst)
		g := by[f.MAC]
		if g == nil {
			g = &agg{dstSet: map[string]bool{}, portsByIP: map[string]map[int]int{}}
			by[f.MAC] = g
		}
		g.total++
		g.dstSet[f.Dst] = true
		if unanswered(f) {
			g.failed++
			if g.portsByIP[ip] == nil {
				g.portsByIP[ip] = map[int]int{}
			}
			g.portsByIP[ip][port]++
		}
		if f.MAC != "" && !isPrivate(ip) {
			if name, ok := remoteAccess[port]; ok && f.Proto == "tcp" && f.State == "established" {
				d := a.device(f.MAC)
				out = append(out, Finding{Key: "risky:" + f.MAC + ":" + f.Dst, Kind: "risky_port", Level: 1, Device: d, Target: f.Dst,
					Claim: fmt.Sprintf("%s connected to %s (%s)", d.Label(), f.Dst, name),
					Why:   "this port is used by " + name + "; remote-access software uses it legitimately, and so does attack tooling. Expected only if someone set it up on purpose."})
			}
		}
		if f.MAC != "" && f.Up >= 50<<20 && f.Up >= 20*(f.Down+1) {
			d := a.device(f.MAC)
			out = append(out, Finding{Key: "upload:" + f.MAC + ":" + f.Dst, Kind: "one_sided_upload", Level: 1, Device: d, Target: f.Dst,
				Claim:   fmt.Sprintf("%s has sent %s to %s and received almost nothing back", d.Label(), human(f.Up), f.Dst),
				Why:     "normal for a backup, a camera or a video upload, and also how data leaves a machine; worth a look if the device is not meant to upload.",
				Details: map[string]any{"bytes_up": f.Up, "bytes_down": f.Down}})
		}
	}
	for mac, g := range by {
		d := a.device(mac)
		who := d.Label()
		if mac == "" {
			who = "an application on this PC"
		}
		if len(g.dstSet) >= 20 && g.failed >= 15 && float64(g.failed) >= 0.7*float64(g.total) {
			out = append(out, Finding{Key: "scan:" + mac, Kind: "scan_like", Level: 2, Device: d,
				Claim:   fmt.Sprintf("%s opened connections to %d different destinations and %d of them were refused or unanswered", who, len(g.dstSet), g.failed),
				Why:     "a device that tries many addresses and ports and mostly fails is probing, which is what a scan or worm does; ordinary devices talk to few destinations and succeed.",
				Details: map[string]any{"destinations": len(g.dstSet), "failed": g.failed}})
		}
		for ip, ports := range g.portsByIP {
			n := 0
			for _, c := range ports {
				n += c
			}
			if len(ports) >= 15 {
				out = append(out, Finding{Key: "sweep:" + mac + ":" + ip, Kind: "port_sweep", Level: 2, Device: d, Target: ip,
					Claim:   fmt.Sprintf("%s tried %d different ports on %s, most of them unanswered", who, len(ports), ip),
					Why:     "trying many ports on one host in a short time is a port scan; applications use one or two.",
					Details: map[string]any{"ports": len(ports), "attempts": n}})
			}
		}
	}
	for key, ts := range a.starts {
		if len(ts) < 7 {
			continue
		}
		gaps := make([]float64, 0, len(ts)-1)
		var sum float64
		for i := 1; i < len(ts); i++ {
			g := ts[i].Sub(ts[i-1]).Seconds()
			gaps = append(gaps, g)
			sum += g
		}
		mean := sum / float64(len(gaps))
		if mean < 20 || mean > 900 {
			continue
		}
		var v float64
		for _, g := range gaps {
			v += (g - mean) * (g - mean)
		}
		if cv := sqrt(v/float64(len(gaps))) / mean; cv < 0.12 {
			mac, ip, _ := strings.Cut(key, ">")
			d := a.device(mac)
			out = append(out, Finding{Key: "beacon:" + key, Kind: "regular_checkin", Level: 1, Device: d, Target: ip,
				Claim:   fmt.Sprintf("%s contacts %s about every %.0f s with almost no variation", d.Label(), ip, mean),
				Why:     "software that phones home on a fixed timer (updates, telemetry, cloud sync) does this, and so does malware checking in; the evenness is what is unusual, not the contact.",
				Details: map[string]any{"interval_s": mean, "variation": cv}})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func sqrt(x float64) float64 {
	if x <= 0 {
		return 0
	}
	z := x
	for i := 0; i < 40; i++ {
		z = (z + x/z) / 2
	}
	return z
}

func human(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(b)/(1<<10))
	}
	return fmt.Sprintf("%d B", b)
}
