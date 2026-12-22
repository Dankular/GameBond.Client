package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Dankular/GameBond.Core/bond"

	"gamebond.local/nativeedge/homenet"
	"gamebond.local/nativeedge/nethistory"
	"gamebond.local/nativeedge/netstate"
	"gamebond.local/nativeedge/packets"
	"gamebond.local/nativeedge/sensors"
)

// Sources is where the tools read from. Every field may be nil; the tools that need it then say it is not available.
type Sources struct {
	Snapshot       func() map[string]any // the live status document
	Log            func() []string       // the client's recent log lines
	OutageDir      string                // the durable outage log (.runtime/outages)
	History        *nethistory.Store
	State          *netstate.Engine  // the stateful overlay: line states, events, incidents
	Sensors        *sensors.Manager  // the evidence board, when sensors are running
	Packets        *packets.Analyzer // the flow table analyzer (the packet expert)
	HomeNet        *homenet.Client   // HomeNet's read-only MCP service, when configured
	ServiceMapPath string            // service-map.json written by the client
	StackPath      string            // stack-view.json: the client netstack's ARP, DHCP, routes, NAT and device views
	Now            func() time.Time  // tests
}

func (s Sources) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s Sources) doc() map[string]any {
	if s.Snapshot == nil {
		return nil
	}
	return s.Snapshot()
}

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }
func list(v any) []any         { l, _ := v.([]any); return l }
func f64(v any) float64        { x, _ := v.(float64); return x }
func str(v any) string         { x, _ := v.(string); return x }

func clock(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") }
func unixClock(sec float64) string {
	if sec <= 0 {
		return ""
	}
	return clock(time.Unix(int64(sec), 0))
}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

var macRE = regexp.MustCompile(`(?i)\b([0-9a-f]{2}[:-][0-9a-f]{2}[:-][0-9a-f]{2})[:-][0-9a-f]{2}[:-][0-9a-f]{2}[:-][0-9a-f]{2}\b`)

// MaskMACs hides the device part of every MAC address (the vendor prefix stays), for when results leave the machine.
func MaskMACs(s string) string { return macRE.ReplaceAllString(s, "${1}:xx:xx:xx") }

// shrink returns v with long lists and strings cut, so a section fits a model's context.
func shrink(v any, depth int) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = shrink(e, depth+1)
		}
		return out
	case []any:
		const keep = 25
		if len(x) > keep {
			out := make([]any, 0, keep+1)
			for _, e := range x[:keep] {
				out = append(out, shrink(e, depth+1))
			}
			return append(out, fmt.Sprintf("... %d more items; ask for a path like .%d to read them", len(x)-keep, keep))
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = shrink(e, depth+1)
		}
		return out
	case string:
		if len(x) > 400 {
			return x[:400] + "..."
		}
	}
	return v
}

func walk(v any, path string) (any, error) {
	if path == "" {
		return v, nil
	}
	for _, part := range strings.Split(path, ".") {
		switch x := v.(type) {
		case map[string]any:
			next, ok := x[part]
			if !ok {
				keys := make([]string, 0, len(x))
				for k := range x {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				return nil, fmt.Errorf("no key %q here; keys: %s", part, strings.Join(keys, ", "))
			}
			v = next
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(x) {
				return nil, fmt.Errorf("index %q out of range (0..%d)", part, len(x)-1)
			}
			v = x[i]
		default:
			return nil, fmt.Errorf("%q is a value, not a section", part)
		}
	}
	return v, nil
}

// Tools returns the read-only tool set.
func Tools(src Sources) []Tool {
	return append(append(append(packetTools(src), homenetTools(src)...), netstackTools(src)...), []Tool{
		{Name: "current_time", Description: "The client's local time now. Call it before reasoning about 'an hour ago' or 'this morning'.",
			Schema: schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				n := src.now()
				return map[string]any{"local": clock(n), "zone": n.Local().Format("MST -07:00"), "unix": n.Unix()}, nil
			}},
		{Name: "network_overview", Description: "One-screen summary of the connection right now: state, the active exit and why it was chosen, every line (RTT, jitter, public IP, failure-detector state), internet pings, outage totals, loss headline numbers and send-queue headline. Start here.",
			Schema: schema(map[string]any{}),
			Run:    func(context.Context, json.RawMessage) (any, error) { return overview(src) }},
		{Name: "network_state", Description: "The stateful model of the connection: each line's state (up, down, flapping, degraded) and for how long, its learned normal RTT and jitter, recent failure counts, the exit, whether an incident is open, and the learned baselines for loss and queue expiry. Use it to judge whether a number is normal for this connection.",
			Schema: schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				if src.State == nil {
					return nil, fmt.Errorf("the state engine is not running")
				}
				return src.State.State(), nil
			}},
		{Name: "recent_events", Description: "Events the state engine detected, oldest first: link down and up, flapping, latency spikes, loss and queue-expiry bursts, never-arrived packets, exit switches, client stalls, Windows adapter events, internet loss and recovery.",
			Schema: schema(map[string]any{"minutes": map[string]any{"type": "integer", "description": "default 30"}, "min_severity": map[string]any{"type": "string", "enum": []string{"info", "warn", "critical"}}, "limit": map[string]any{"type": "integer", "description": "default 60"}}),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				var p struct {
					Minutes     int    `json:"minutes"`
					MinSeverity string `json:"min_severity"`
					Limit       int    `json:"limit"`
				}
				if err := decode(a, &p); err != nil {
					return nil, err
				}
				if src.State == nil {
					return nil, fmt.Errorf("the state engine is not running")
				}
				if p.Minutes <= 0 {
					p.Minutes = 30
				}
				if p.Limit <= 0 {
					p.Limit = 60
				}
				sev := netstate.Info
				switch p.MinSeverity {
				case "warn":
					sev = netstate.Warn
				case "critical":
					sev = netstate.Critical
				}
				var rows []map[string]any
				for _, ev := range src.State.Events(src.now().Add(-time.Duration(p.Minutes)*time.Minute), sev, min(p.Limit, 200)) {
					rows = append(rows, map[string]any{"at": clock(ev.At), "kind": ev.Kind, "line": ev.Line, "severity": ev.Severity.String(), "summary": ev.Summary})
				}
				return rows, nil
			}},
		{Name: "incidents", Description: "Incidents the state engine grouped from events: each runs from the first warning until the connection was normal again, with the lines involved, ranked probable faults with their evidence and what would confirm them, numbers before/during, and the conclusion the assistant recorded earlier. With no id, lists the newest; with an id, gives the full detail and events.",
			Schema: schema(map[string]any{"id": map[string]any{"type": "integer"}, "limit": map[string]any{"type": "integer", "description": "default 10"}}),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				var p struct {
					ID    uint64 `json:"id"`
					Limit int    `json:"limit"`
				}
				if err := decode(a, &p); err != nil {
					return nil, err
				}
				if src.State == nil {
					return nil, fmt.Errorf("the state engine is not running")
				}
				if p.ID != 0 {
					in := src.State.Incident(p.ID)
					if in == nil {
						return nil, fmt.Errorf("no incident %d", p.ID)
					}
					return IncidentView(in, true), nil
				}
				if p.Limit <= 0 {
					p.Limit = 10
				}
				var out []map[string]any
				for _, in := range src.State.Incidents(min(p.Limit, 50)) {
					out = append(out, IncidentView(in, false))
				}
				return out, nil
			}},
		{Name: "status_section", Description: "Read part of the live status document. With no name it lists the top-level sections and their sizes. With a name (and an optional dotted path such as transport.paths.0) it returns that part, with long lists cut. Use it for anything the other tools do not cover (lan_devices, application_traffic, link_usage, qos, slo, l2_bridge, peer, ...).",
			Schema: schema(map[string]any{"name": map[string]any{"type": "string", "description": "top-level section"}, "path": map[string]any{"type": "string", "description": "dotted path inside the section"}}),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				var p struct{ Name, Path string }
				if err := decode(a, &p); err != nil {
					return nil, err
				}
				doc := src.doc()
				if doc == nil {
					return nil, fmt.Errorf("status is not available")
				}
				if p.Name == "" {
					type sec struct {
						Name  string `json:"name"`
						Bytes int    `json:"bytes"`
					}
					var out []sec
					for k, v := range doc {
						raw, _ := json.Marshal(v)
						out = append(out, sec{k, len(raw)})
					}
					sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
					return out, nil
				}
				section, ok := doc[p.Name]
				if !ok {
					return nil, fmt.Errorf("no section %q; call status_section with no name to list them", p.Name)
				}
				sub, err := walk(section, p.Path)
				if err != nil {
					return nil, err
				}
				return shrink(sub, 0), nil
			}},
		{Name: "loss_report", Description: "Why packets were lost or dropped, upload and download, each counted once: copies lost on a link, recovered by the other copy, resent, never arrived (split TCP, UDP, other), repairs, parity rebuilds, send-queue expiries by class and by flow, loop stalls, plus the reorder buffer and send-queue counters. The counters are totals since the client started.",
			Schema: schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				doc := src.doc()
				if doc == nil {
					return nil, fmt.Errorf("status is not available")
				}
				tr := obj(doc["transport"])
				return map[string]any{"since_client_start": true, "loss_causes": doc["loss_causes"], "reorder": tr["reorder"], "send_queue": tr["queue"], "receive": tr["receive"], "send": tr["send"]}, nil
			}},
		{Name: "error_history", Description: "Transport errors and the recovery that absorbed them over the last N minutes (up to 24 hours): totals per error type, the worst moments, how long all links were healthy, degraded or down. Uses 5-second resolution for the last hour, 1-minute beyond.",
			Schema: schema(map[string]any{"minutes": map[string]any{"type": "integer", "description": "window, default 60, max 1440"}, "peaks": map[string]any{"type": "integer", "description": "how many worst moments to list, default 8"}}),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				var p struct{ Minutes, Peaks int }
				if err := decode(a, &p); err != nil {
					return nil, err
				}
				return errorHistory(src, p.Minutes, p.Peaks)
			}},
		{Name: "outage_events", Description: "The durable journal of every link failure, recovery and full outage (no line carrying traffic), read from disk, so it reaches back days. Returns counts by line and cause, the full outages with their length, and the newest events. Causes: silence (no frames heard), peer_not_hearing_us (the exit stopped hearing us), handshake_restart, local_stall (this process did not run).",
			Schema: schema(map[string]any{"minutes": map[string]any{"type": "integer", "description": "window, default 60"}, "kinds": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "only these kinds, e.g. link_down, no_links, process_stall, adapter_event"}, "slot": map[string]any{"type": "integer", "description": "only this line (0 is the first); omit for all"}, "limit": map[string]any{"type": "integer", "description": "newest events to list, default 60"}}),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				var p struct {
					Minutes int
					Kinds   []string
					Slot    *int
					Limit   int
				}
				if err := decode(a, &p); err != nil {
					return nil, err
				}
				return outageEvents(src, p.Minutes, p.Kinds, p.Slot, p.Limit)
			}},
		{Name: "metrics_history", Description: "A time series of one metric, sampled every 5 s for the last 6 hours and per minute for a week: rtt_ms.N and jitter_ms.N per line, down_mbps.N and up_mbps.N per line (wire rate), lines_up, ping_ms, ping_ok, queue_expired_per_s, upload_copies_lost_per_s, download_never_arrived_per_s, loop_stalls_per_s. Call with no metric to list what exists. Rows are [time, average, min, max].",
			Schema: schema(map[string]any{"metric": map[string]any{"type": "string"}, "minutes": map[string]any{"type": "integer", "description": "window, default 60, max 10080"}, "max_rows": map[string]any{"type": "integer", "description": "default 60"}}),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				var raw struct {
					Metric  string `json:"metric"`
					Minutes int    `json:"minutes"`
					MaxRows int    `json:"max_rows"`
				}
				if err := decode(a, &raw); err != nil {
					return nil, err
				}
				if src.History == nil {
					return nil, fmt.Errorf("history is not available")
				}
				if raw.Metric == "" {
					return map[string]any{"metrics": src.History.Metrics()}, nil
				}
				if raw.Minutes <= 0 {
					raw.Minutes = 60
				}
				raw.Minutes = min(raw.Minutes, 7*24*60)
				if raw.MaxRows <= 0 {
					raw.MaxRows = 60
				}
				now := src.now()
				ser, err := src.History.Query(raw.Metric, now.Add(-time.Duration(raw.Minutes)*time.Minute), now, min(raw.MaxRows, 200))
				if err != nil {
					return nil, err
				}
				rows := make([][]any, 0, len(ser.Rows))
				for _, r := range ser.Rows {
					rows = append(rows, []any{unixClock(r[0]), r[1], r[2], r[3]})
				}
				return map[string]any{"metric": ser.Metric, "step_seconds": ser.StepS, "rows": rows}, nil
			}},
		{Name: "exit_history", Description: "Which exit carried the traffic and when it changed (kept for the last days), the reason for the latest change, and every exit's current state: RTT, CPU, load, failures.",
			Schema: schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				doc := src.doc()
				out := map[string]any{}
				if src.History != nil {
					var changes []map[string]any
					for _, c := range src.History.Exits() {
						changes = append(changes, map[string]any{"at": unixClock(float64(c.At)), "exit": c.Exit})
					}
					out["changes"] = changes
				}
				if doc != nil {
					ex := obj(doc["exit"])
					out["active"], out["primary"], out["on_backup"], out["last_reason"], out["last_switch"], out["switches"] = ex["active"], ex["primary"], ex["on_backup"], ex["last_reason"], unixClock(f64(ex["last_switch"])), ex["switches"]
					var servers []map[string]any
					for _, sv := range list(ex["servers"]) {
						m := obj(sv)
						servers = append(servers, map[string]any{"address": m["address"], "state": m["state"], "active": m["active"], "rtt_ms": m["rtt_ms"], "failures": m["failures"], "effective_mbps": m["effective_mbps"], "load": m["load"], "health_error_rate": m["health_error_rate"]})
					}
					out["servers"] = servers
				}
				return out, nil
			}},
		{Name: "client_log", Description: "The most recent lines of the client's own log, optionally only those containing a word.",
			Schema: schema(map[string]any{"tail": map[string]any{"type": "integer", "description": "default 80, max 300"}, "contains": map[string]any{"type": "string"}}),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				var p struct {
					Tail     int    `json:"tail"`
					Contains string `json:"contains"`
				}
				if err := decode(a, &p); err != nil {
					return nil, err
				}
				if src.Log == nil {
					return nil, fmt.Errorf("the log is not available")
				}
				if p.Tail <= 0 {
					p.Tail = 80
				}
				p.Tail = min(p.Tail, 300)
				var out []string
				for _, l := range src.Log() {
					if p.Contains == "" || strings.Contains(strings.ToLower(l), strings.ToLower(p.Contains)) {
						out = append(out, l)
					}
				}
				if len(out) > p.Tail {
					out = out[len(out)-p.Tail:]
				}
				return strings.Join(out, "\n"), nil
			}},
	}...)
}

func overview(src Sources) (any, error) {
	doc := src.doc()
	if doc == nil {
		return nil, fmt.Errorf("status is not available")
	}
	now := src.now()
	out := map[string]any{"now": clock(now), "state": doc["state"], "build": doc["build"]}
	if at := f64(doc["updated_at"]); at > 0 {
		out["status_age_s"] = now.Sub(time.Unix(int64(at), 0)).Round(time.Second).Seconds()
	}
	ex := obj(doc["exit"])
	out["exit"] = map[string]any{"active": ex["active"], "primary": ex["primary"], "on_backup": ex["on_backup"], "last_reason": ex["last_reason"], "last_switch": unixClock(f64(ex["last_switch"])), "switches": ex["switches"]}
	tr := obj(doc["transport"])
	var lines []map[string]any
	for _, p := range list(tr["paths"]) {
		m := obj(p)
		b := obj(m["bfd"])
		lines = append(lines, map[string]any{"slot": m["slot"], "name": m["name"], "role": m["role"], "local_addr": m["local_addr"], "public_ip": m["public_ip"], "rtt_ms": m["rtt_ms"], "jitter_ms": m["rtt_jitter_ms"], "healthy": m["healthy"], "ready": m["ready"],
			"detector": b["state"], "downs": b["downs"], "last_down_cause": b["last_cause"], "last_down_s_ago": b["last_down_s_ago"], "detect_ms": b["detect_ms"], "quality": m["quality"], "wire_rx_bytes": m["wire_rx_bytes"], "wire_tx_bytes": m["wire_tx_bytes"]})
	}
	out["lines"] = lines
	out["internet_ping"] = doc["internet_ping"]
	if o := obj(tr["outages"]); o != nil {
		out["outages"] = map[string]any{"total_events": o["total_events"], "link_downs": o["link_downs"], "downs_per_line": o["slot_downs"], "down_ms_per_line": o["slot_down_ms"], "full_outages": o["no_links_count"], "longest_full_outage_ms": o["no_links_max_ms"], "no_links_now": o["no_links_now"], "downs_last_hour": o["downs_last_hour"], "downs_last_day": o["downs_last_day"]}
	}
	if q := obj(tr["queue"]); q != nil {
		out["send_queue"] = map[string]any{"admitted": q["Admitted"], "expired": q["Expired"], "expired_bulk": q["ExpiredBulk"], "rejected": q["Rejected"], "peak_packets": q["PeakPackets"], "queued_now": q["QueuedPackets"]}
	}
	if lc := obj(doc["loss_causes"]); lc != nil {
		out["loss_headline"] = map[string]any{"upload_unrecoverable": obj(lc["upload"])["unrecoverable"], "download_never_arrived": obj(lc["download"])["never_arrived"], "never_arrived_tcp": obj(lc["download"])["never_arrived_tcp"], "never_arrived_udp": obj(lc["download"])["never_arrived_udp"], "never_arrived_other": obj(lc["download"])["never_arrived_other"], "loop_stalls": obj(lc["local"])["loop_stalls"], "loop_stall_max_ms": obj(lc["local"])["loop_stall_max_ms"]}
	}
	return out, nil
}

func errorHistory(src Sources, minutes, peaks int) (any, error) {
	doc := src.doc()
	eh := obj(doc["error_history"])
	if eh == nil {
		return nil, fmt.Errorf("error history is not available")
	}
	if minutes <= 0 {
		minutes = 60
	}
	minutes = min(minutes, 1440)
	if peaks <= 0 {
		peaks = 8
	}
	rows, step, recRows, stab := list(eh["minutes"]), 60, list(eh["recovery"]), list(eh["stability"])
	if minutes <= 60 {
		if fine := obj(eh["fine"]); fine != nil {
			rows, recRows, stab, step = list(fine["minutes"]), list(fine["recovery"]), list(fine["stability"]), int(f64(fine["seconds"]))
		}
	}
	cut := src.now().Add(-time.Duration(minutes) * time.Minute).Unix()
	name := func(key string) []string {
		var out []string
		for _, k := range list(eh[key]) {
			out = append(out, str(obj(k)["label"]))
		}
		return out
	}
	kinds, recKinds := name("kinds"), name("recovery_kinds")
	totals := func(rs []any, labels []string) map[string]float64 {
		out := map[string]float64{}
		for _, r := range rs {
			row := list(r)
			if len(row) == 0 || int64(f64(row[0])) < cut {
				continue
			}
			for i := 1; i < len(row) && i-1 < len(labels); i++ {
				if v := f64(row[i]); v > 0 {
					out[labels[i-1]] += v
				}
			}
		}
		return out
	}
	type moment struct {
		At     string             `json:"at"`
		Total  float64            `json:"errors"`
		ByKind map[string]float64 `json:"by_kind"`
	}
	var worst []moment
	for _, r := range rows {
		row := list(r)
		if len(row) < 2 || int64(f64(row[0])) < cut {
			continue
		}
		m := moment{At: unixClock(f64(row[0])), ByKind: map[string]float64{}}
		for i := 1; i < len(row) && i-1 < len(kinds); i++ {
			if v := f64(row[i]); v > 0 {
				m.Total += v
				m.ByKind[kinds[i-1]] = v
			}
		}
		if m.Total > 0 {
			worst = append(worst, m)
		}
	}
	sort.Slice(worst, func(i, j int) bool { return worst[i].Total > worst[j].Total })
	if len(worst) > peaks {
		worst = worst[:peaks]
	}
	var healthy, degraded, none float64
	for _, r := range stab {
		row := list(r)
		if len(row) >= 4 && int64(f64(row[0])) >= cut {
			healthy, degraded, none = healthy+f64(row[1]), degraded+f64(row[2]), none+f64(row[3])
		}
	}
	return map[string]any{"window_minutes": minutes, "resolution_seconds": step, "errors_by_type": totals(rows, kinds), "recovery_by_type": totals(recRows, recKinds),
		"worst_moments": worst, "seconds_all_links_healthy": healthy, "seconds_degraded": degraded, "seconds_no_healthy_link": none}, nil
}

func outageEvents(src Sources, minutes int, kinds []string, slot *int, limit int) (any, error) {
	if src.OutageDir == "" {
		return nil, fmt.Errorf("the outage log is not available")
	}
	if minutes <= 0 {
		minutes = 60
	}
	if limit <= 0 {
		limit = 60
	}
	limit = min(limit, 200)
	since := src.now().Add(-time.Duration(minutes) * time.Minute).UnixMilli()
	want := map[string]bool{}
	for _, k := range kinds {
		want[k] = true
	}
	events, err := bond.ReadOutageLog(src.OutageDir, 50000, func(e bond.OutageEvent) bool {
		return e.AtMS >= since && (len(want) == 0 || want[e.Kind]) && (slot == nil || e.Slot == *slot)
	})
	if err != nil {
		return nil, err
	}
	byKind, byLine, byCause := map[string]int{}, map[string]int{}, map[string]int{}
	var full []map[string]any
	var longest float64
	for _, e := range events {
		byKind[e.Kind]++
		if e.Kind == bond.OutageLinkDown {
			byLine[fmt.Sprintf("line %d", e.Slot)]++
			byCause[e.Cause]++
		}
		if e.Kind == bond.OutageLinksRestored {
			full = append(full, map[string]any{"ended": clock(time.UnixMilli(e.AtMS)), "length_ms": e.DownMS})
			longest = max(longest, e.DownMS)
		}
	}
	shown := events
	if len(shown) > limit {
		shown = shown[len(shown)-limit:]
	}
	rows := make([]map[string]any, 0, len(shown))
	for _, e := range shown {
		row := map[string]any{"at": clock(time.UnixMilli(e.AtMS)), "kind": e.Kind}
		if e.Slot >= 0 && e.Slot < 250 {
			row["line"] = e.Slot
		}
		if e.Cause != "" {
			row["cause"] = e.Cause
		}
		if e.DownMS > 0 {
			row["ms"] = e.DownMS
		}
		if e.Source != "" {
			row["source"] = e.Source
		}
		if e.Note != "" {
			row["note"] = e.Note
		}
		rows = append(rows, row)
	}
	if len(full) > 40 {
		full = full[len(full)-40:]
	}
	return map[string]any{"window_minutes": minutes, "events_matched": len(events), "count_by_kind": byKind, "link_downs_by_line": byLine, "link_downs_by_cause": byCause,
		"full_outages": full, "longest_full_outage_ms": longest, "newest_events": rows}, nil
}

// IncidentView is an incident as the model reads it: times in local clock, events cut to the newest ones.
func IncidentView(in *netstate.Incident, full bool) map[string]any {
	out := map[string]any{"id": in.ID, "opened": clock(in.Opened), "open": in.Open(), "severity": in.Severity.String(), "lines": in.Lines,
		"hypotheses": in.Hypotheses, "stats": in.Stats, "analysis": in.Analysis}
	if a, ok := in.Stats["absorption"].(map[string]any); ok {
		out["absorption"] = a["verdict"]
		if r, _ := a["reasons"].([]string); len(r) > 0 {
			out["absorption_summary"] = strings.Join(r, "; ")
		}
	}
	if !in.Open() {
		out["closed"] = clock(in.Closed)
		out["duration_s"] = in.Closed.Sub(in.Opened).Round(time.Second).Seconds()
	}
	if !in.AnalysedAt.IsZero() {
		out["analysed_at"] = clock(in.AnalysedAt)
	}
	if full {
		evs := in.Events
		if len(evs) > 80 {
			out["events_not_shown"] = len(evs) - 80
			evs = evs[len(evs)-80:]
		}
		rows := make([]map[string]any, 0, len(evs))
		for _, ev := range evs {
			rows = append(rows, map[string]any{"at": clock(ev.At), "kind": ev.Kind, "line": ev.Line, "severity": ev.Severity.String(), "summary": ev.Summary})
		}
		out["events"] = rows
	} else {
		out["event_count"] = len(in.Events)
		if len(in.Hypotheses) > 0 {
			out["top_fault"] = in.Hypotheses[0].Fault
		}
	}
	return out
}
