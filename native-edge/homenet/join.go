package homenet

import (
	"sort"
	"strings"
)

// Client is an end device as HomeNet lists it (list_clients).
type EndDevice struct {
	MAC      string  `json:"mac"`
	Active   bool    `json:"active"`
	LastSeen float64 `json:"last_seen"`
	Default  string  `json:"default_name"`
	Display  string  `json:"display_name"`
	Notes    string  `json:"notes"`
}

// ServiceAt is one entry of the client's service map: a role found at an address with a hardware address.
type ServiceAt struct {
	Role string `json:"role"`
	Addr string `json:"addr"`
	MAC  string `json:"mac"`
	Via  string `json:"via"`
}

// Row is one device as the GUI shows it, with GameBond's and HomeNet's knowledge of it joined by hardware address.
type Row struct {
	MAC         string `json:"mac,omitempty"`
	IP          string `json:"ip,omitempty"`
	Name        string `json:"name"`
	NameFrom    string `json:"name_from"` // homenet (a name someone gave it), gamebond, or the best generic one
	Vendor      string `json:"vendor,omitempty"`
	Infra       bool   `json:"infra,omitempty"`
	Role        string `json:"role,omitempty"`
	State       string `json:"state"` // online, offline or unknown
	Notes       string `json:"notes,omitempty"`
	GameBond    bool   `json:"in_gamebond"`
	HomeNet     bool   `json:"in_homenet"`
	Mismatch    string `json:"mismatch,omitempty"` // plain words when only one side knows it
	Note        string `json:"note,omitempty"`
	LastSeen    int64  `json:"last_seen,omitempty"` // unix seconds, from GameBond's neighbor table, 0 if never
	BytesDown   any    `json:"bytes_down,omitempty"`
	BytesUp     any    `json:"bytes_up,omitempty"`
	Attention   string `json:"attention,omitempty"`
	LastSeenAge any    `json:"-"`
}

var roleToHomeNet = map[string]string{"archer": "ax73", "wr3602be": "wr3602be", "devolo": "devolo", "dish": "starlink"}

// macTail is the middle of a hardware address (octets 2 to 5). A unit with several radios gives each its own address but
// they share these, which is how the devolo's 2.4 GHz, 5 GHz and LAN addresses are recognised as one box.
func macTail(m string) string {
	p := strings.Split(normMAC(m), ":")
	if len(p) != 6 {
		return ""
	}
	return strings.Join(p[1:5], ":")
}

func normMAC(m string) string { return strings.ToLower(strings.TrimSpace(m)) }

// generic names carry no information: HomeNet's placeholders and a bare hardware address.
func generic(n string) bool {
	n = strings.ToLower(strings.TrimSpace(n))
	return n == "" || n == "network device" || strings.HasPrefix(n, "mac:") || n == "unknown" || n == "none"
}

// Join lines up what GameBond sees on the LAN (its neighbor and DHCP view, from stack-view.json), what HomeNet knows
// (clients and infrastructure) and where the client found each service. The key is the hardware address; infrastructure
// HomeNet lists without one is matched through the service map's role. Nothing is invented: a device only one side knows
// is said so, in words, so a gap in either view is visible.
func Join(gb []map[string]any, clients []EndDevice, infra []Device, svc []ServiceAt) []Row {
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	byMAC := map[string]*Row{}
	var rows []*Row
	add := func(r *Row) {
		rows = append(rows, r)
		if r.MAC != "" {
			byMAC[r.MAC] = r
		}
	}

	for _, d := range gb {
		r := &Row{MAC: normMAC(str(d, "mac")), IP: str(d, "ip"), Vendor: str(d, "vendor"), GameBond: true,
			BytesDown: d["bytes_down"], BytesUp: d["bytes_up"], State: "online"}
		if n := str(d, "name"); !generic(n) {
			r.Name, r.NameFrom = n, "gamebond"
		}
		switch strings.ToLower(str(d, "state")) {
		case "gone", "offline", "stale", "expired":
			r.State = "offline"
		}
		switch v := d["last_seen"].(type) {
		case float64:
			r.LastSeen = int64(v)
		case int64:
			r.LastSeen = v
		}
		if a, _ := d["attention"].(string); a != "" {
			r.Attention = a
		}
		add(r)
	}
	for _, c := range clients {
		mac := normMAC(c.MAC)
		r := byMAC[mac]
		if r == nil {
			r = &Row{MAC: mac, State: "offline"}
			add(r)
		}
		r.HomeNet = true
		r.Notes = c.Notes
		if c.Active {
			if !r.GameBond {
				r.State = "online"
			}
		} else if !r.GameBond {
			r.State = "offline"
		}
		switch {
		case !generic(c.Display) && c.Display != c.Default: // someone named it in HomeNet: that wins
			r.Name, r.NameFrom = c.Display, "homenet"
		case r.Name == "" && !generic(c.Display):
			r.Name, r.NameFrom = c.Display, "homenet"
		case r.Name == "" && !generic(c.Default):
			r.Name, r.NameFrom = c.Default, "homenet"
		}
	}
	// infrastructure: the service map says which hardware address a role has; HomeNet's device id for the role says its state
	hn := map[string]Device{}
	for _, d := range infra {
		hn[d.ID] = d
	}
	used := map[string]bool{}
	for _, s := range svc {
		id := roleToHomeNet[s.Role]
		d, known := hn[id]
		mac := normMAC(s.MAC)
		r := byMAC[mac]
		if r == nil {
			r = &Row{MAC: mac, IP: s.Addr, GameBond: s.Addr != "" && s.Via == "lan"}
			add(r)
		}
		r.Infra, r.Role = true, s.Role
		if known {
			used[id] = true
			r.HomeNet = true
			r.Name, r.NameFrom = d.Name, "homenet"
			r.State = map[bool]string{true: "online", false: "offline"}[d.State == "online"]
			if r.Vendor == "" {
				r.Vendor = d.Vendor
			}
		}
	}
	for _, s := range svc {
		base := macTail(s.MAC)
		if base == "" {
			continue
		}
		var host *Row
		for _, r := range rows {
			if r.Infra && r.Role == s.Role {
				host = r
			}
		}
		for _, r := range rows {
			if host != nil && r != host && !r.Infra && macTail(r.MAC) == base {
				r.Infra, r.Role, r.HomeNet = true, s.Role+" radio", true
				r.Name, r.NameFrom = host.Name, host.NameFrom
				r.State = host.State
			}
		}
	}
	for _, d := range infra { // infrastructure with no hardware address on the client's side (dish, workstation NIC, light)
		if used[d.ID] {
			continue
		}
		add(&Row{Name: d.Name, NameFrom: "homenet", Vendor: d.Vendor, Infra: true, Role: d.Kind, HomeNet: true,
			State: map[bool]string{true: "online", false: "offline"}[d.State == "online"]})
	}
	out := make([]Row, 0, len(rows))
	for _, r := range rows {
		if r.Name == "" {
			if r.Vendor != "" {
				r.Name, r.NameFrom = r.Vendor+" device", "generic"
			} else {
				r.Name, r.NameFrom = "unnamed device", "generic"
			}
		}
		switch {
		case clients == nil && r.GameBond && !r.Infra:
			// HomeNet's client list is not available (not read yet, or the last read failed): say nothing rather than
			// call every device unknown to HomeNet
		case r.GameBond && !r.HomeNet && !r.Infra && r.State != "online":
			// remembered by GameBond, not on the network now: nothing for HomeNet to know yet
		case r.GameBond && !r.HomeNet && !r.Infra:
			r.Mismatch = "GameBond sees it on the LAN; HomeNet does not list it (it is not behind a router HomeNet polls)"
		case r.HomeNet && !r.GameBond && !r.Infra:
			r.Note = "on another network than the bridged LAN (for example this PC's own)"
		}
		out = append(out, *r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Infra != b.Infra {
			return a.Infra
		}
		if (a.State == "online") != (b.State == "online") {
			return a.State == "online"
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	return out
}

// GivenNames maps hardware address to the name (and note) a person gave the device in HomeNet, for the widget's device
// chips. Placeholder names are left out, so a chip only changes when HomeNet knows something GameBond does not.
func GivenNames(clients []EndDevice) map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, c := range clients {
		if generic(c.Display) || c.Display == c.Default {
			if c.Notes == "" {
				continue
			}
		}
		e := map[string]string{}
		if !generic(c.Display) && c.Display != c.Default {
			e["name"] = c.Display
		}
		if c.Notes != "" {
			e["notes"] = c.Notes
		}
		out[normMAC(c.MAC)] = e
	}
	return out
}
