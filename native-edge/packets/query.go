package packets

import (
	"sort"
	"strings"
)

// Query is the tshark-style filter the packet-expert tool accepts. Empty fields match everything.
type Query struct {
	Device   string `json:"device"`    // MAC, IP or name fragment; "pc" for this PC's own applications
	Dst      string `json:"dst"`       // destination address fragment
	Port     int    `json:"port"`      // destination port
	Proto    string `json:"proto"`     // tcp or udp
	State    string `json:"state"`     // e.g. established, reset
	MinBytes int64  `json:"min_bytes"` // up + down
	GroupBy  string `json:"group_by"`  // "", device, destination or port
	Sort     string `json:"sort"`      // bytes (default), up, down, age
	Limit    int    `json:"limit"`
}

type Row struct {
	Device string `json:"device"`
	Proto  string `json:"proto"`
	Dst    string `json:"dst"`
	State  string `json:"state"`
	AgeS   int64  `json:"age_s"`
	Up     int64  `json:"bytes_up"`
	Down   int64  `json:"bytes_down"`
	Flows  int    `json:"flows,omitempty"`
}

type Result struct {
	Matched  int            `json:"matched"`
	Total    int            `json:"total_flows"`
	ByProto  map[string]int `json:"by_proto"`
	ByState  map[string]int `json:"by_state"`
	BytesUp  int64          `json:"bytes_up"`
	BytesDwn int64          `json:"bytes_down"`
	Rows     []Row          `json:"rows"`
}

func (a *Analyzer) Query(q Query) Result {
	a.mu.Lock()
	defer a.mu.Unlock()
	if q.Limit <= 0 || q.Limit > 50 {
		q.Limit = 20
	}
	res := Result{Total: len(a.flows), ByProto: map[string]int{}, ByState: map[string]int{}}
	groups := map[string]*Row{}
	var rows []Row
	dev := strings.ToLower(q.Device)
	for _, f := range a.flows {
		d := a.device(f.MAC)
		label := d.Label()
		if dev != "" {
			if dev == "pc" {
				if f.MAC != "" {
					continue
				}
			} else if !strings.Contains(strings.ToLower(f.MAC+" "+d.IP+" "+d.Name+" "+d.Vendor), dev) {
				continue
			}
		}
		ip, port := split(f.Dst)
		if (q.Dst != "" && !strings.Contains(f.Dst, q.Dst)) || (q.Port != 0 && port != q.Port) || (q.Proto != "" && f.Proto != q.Proto) ||
			(q.State != "" && f.State != q.State) || f.Up+f.Down < q.MinBytes {
			continue
		}
		res.Matched++
		res.ByProto[f.Proto]++
		res.ByState[f.State]++
		res.BytesUp += f.Up
		res.BytesDwn += f.Down
		r := Row{Device: label, Proto: f.Proto, Dst: f.Dst, State: f.State, AgeS: f.Age, Up: f.Up, Down: f.Down}
		switch q.GroupBy {
		case "device", "destination", "port":
			k := label
			switch q.GroupBy {
			case "destination":
				k = ip
			case "port":
				k = f.Proto + "/" + itoa(port)
			}
			g := groups[k]
			if g == nil {
				g = &Row{Device: k}
				if q.GroupBy == "device" {
					g.Device = label
				}
				groups[k] = g
			}
			g.Up += f.Up
			g.Down += f.Down
			g.Flows++
		default:
			rows = append(rows, r)
		}
	}
	for _, g := range groups {
		rows = append(rows, *g)
	}
	sort.Slice(rows, func(i, j int) bool {
		switch q.Sort {
		case "up":
			return rows[i].Up > rows[j].Up
		case "down":
			return rows[i].Down > rows[j].Down
		case "age":
			return rows[i].AgeS > rows[j].AgeS
		}
		return rows[i].Up+rows[i].Down > rows[j].Up+rows[j].Down
	})
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
	}
	res.Rows = rows
	return res
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
