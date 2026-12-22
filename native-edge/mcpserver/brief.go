package mcpserver

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"gamebond.local/nativeedge/nethistory"
	"gamebond.local/nativeedge/sensors"
	"github.com/Dankular/GameBond.Core/bond"
)

// Brief is the connection summarised from data alone, with no model in the loop: a headline, one card per line with its
// own recent history, heuristic findings, the newest incidents. The sidebar shows it as soon as it opens and refreshes it,
// and the assistant is handed it with every question so it starts from the facts instead of going to look for them.
func Brief(src Sources) map[string]any {
	now := src.now()
	out := map[string]any{"at": clock(now)}
	if src.State == nil {
		out["headline"] = map[string]any{"level": "unknown", "text": "The state engine is not running."}
		return out
	}
	st := src.State.State()
	series := func(metric string, minutes, rows int) [][3]float64 {
		if src.History == nil {
			return nil
		}
		s, err := src.History.Query(metric, now.Add(-time.Duration(minutes)*time.Minute), now, rows)
		if err != nil {
			return nil
		}
		pts := make([][3]float64, 0, len(s.Rows))
		for _, r := range s.Rows {
			pts = append(pts, [3]float64{r[0], r[1], r[3]})
		}
		return pts
	}
	// failures per line from the durable log: 1 h and 24 h, with the causes
	type tally struct {
		h1, h24 int
		causes  map[string]int
	}
	tallies := map[int]*tally{}
	var ab absorbed
	if src.OutageDir != "" {
		since := now.Add(-24 * time.Hour).UnixMilli()
		hour := now.Add(-time.Hour).UnixMilli()
		evs, _ := bond.ReadOutageLog(src.OutageDir, 100000, func(e bond.OutageEvent) bool {
			return e.AtMS >= since && (e.Kind == "link_down" || e.Kind == "link_up" || e.Kind == "no_links" || e.Kind == "links_restored")
		})
		for _, e := range evs {
			switch e.Kind {
			case "link_up":
				ab.lineOutMS24 += e.DownMS
				if e.AtMS >= hour {
					ab.lineOutMS1 += e.DownMS
				}
				continue
			case "no_links":
				ab.full24++
				if e.AtMS >= hour {
					ab.full1++
				}
				continue
			case "links_restored":
				if e.DownMS > ab.longestFullMS {
					ab.longestFullMS = e.DownMS
				}
				continue
			}
			t := tallies[e.Slot]
			if t == nil {
				t = &tally{causes: map[string]int{}}
				tallies[e.Slot] = t
			}
			t.h24++
			if e.AtMS >= hour {
				t.h1++
			}
			c := e.Cause
			if c == "" {
				c = "unknown"
			}
			t.causes[c]++
		}
	}
	var lines []map[string]any
	for _, l := range st.Lines {
		t := tallies[l.Slot]
		if t == nil {
			t = &tally{causes: map[string]int{}}
		}
		name := l.Name
		if name == "" {
			name = fmt.Sprintf("Line %d", l.Slot)
		}
		lines = append(lines, map[string]any{
			"slot": l.Slot, "name": name, "state": l.State, "state_for_s": int(now.Sub(l.Since).Seconds()),
			"rtt_ms": round1(l.RTT), "rtt_normal_ms": round1(l.RTTBase), "jitter_ms": round1(l.Jitter), "jitter_normal_ms": round1(l.JitterBase),
			"failures_1h": t.h1, "failures_24h": t.h24, "failure_causes_24h": t.causes,
			"rtt_series": series(fmt.Sprintf("rtt_ms.%d", l.Slot), 30, 60), "down_mbps_series": series(fmt.Sprintf("down_mbps.%d", l.Slot), 30, 60),
			"up_mbps_series": series(fmt.Sprintf("up_mbps.%d", l.Slot), 30, 60),
		})
	}
	out["lines"] = lines
	out["traffic"] = map[string]any{"queue_expired_per_s": series("queue_expired_per_s", 30, 60), "upload_copies_lost_per_s": series("upload_copies_lost_per_s", 30, 60)}
	out["exit"] = map[string]any{"active": st.Exit, "changes_24h": exitChanges(src, now)}
	ab.lost24, ab.lost1 = lostForGood(src, now, 24*60), lostForGood(src, now, 60)
	out["absorption"] = ab.view(lines)
	out["findings"] = findings(src, st.Internet, lines, now, ab)
	out["headline"] = headline(st.NoLinks, st.Internet, lines, st.OpenIncident != nil)
	var inc []map[string]any
	for _, in := range src.State.Incidents(5) {
		inc = append(inc, IncidentView(in, false))
	}
	out["incidents"] = inc
	out["sensors"] = sensorRows(src, now)
	return out
}

func exitChanges(src Sources, now time.Time) int {
	if src.History == nil {
		return 0
	}
	n := 0
	for _, c := range src.History.Exits() {
		if c.At >= now.Add(-24*time.Hour).Unix() {
			n++
		}
	}
	if n > 0 {
		n-- // the first entry is the starting exit, not a change
	}
	return n
}

func round1(v float64) float64 { return float64(int(v*10+0.5)) / 10 }

func headline(noLinks bool, internet string, lines []map[string]any, open bool) map[string]any {
	down, bad := []string{}, []string{}
	for _, l := range lines {
		switch l["state"] {
		case "down":
			down = append(down, l["name"].(string))
		case "flapping", "degraded":
			bad = append(bad, fmt.Sprintf("%s (%s)", l["name"], l["state"]))
		}
	}
	switch {
	case noLinks:
		return map[string]any{"level": "down", "text": "No line is carrying traffic."}
	case internet == "unreachable":
		return map[string]any{"level": "down", "text": "Lines are up but the internet is not answering."}
	case len(down) > 0:
		return map[string]any{"level": "degraded", "text": strings.Join(down, ", ") + " down; traffic is on the other line."}
	case len(bad) > 0:
		return map[string]any{"level": "degraded", "text": strings.Join(bad, ", ")}
	case open:
		return map[string]any{"level": "degraded", "text": "Recovering from an incident."}
	}
	return map[string]any{"level": "ok", "text": "All lines up and normal."}
}

// findings are plain rules over the numbers: what a person scanning the dashboard would conclude. Each says what, how
// bad, and how it compares with the other line or with normal.
func findings(src Sources, internet string, lines []map[string]any, now time.Time, ab absorbed) []map[string]any {
	var out []map[string]any
	add := func(level, text string) { out = append(out, map[string]any{"level": level, "text": text}) }
	fail24, fail1 := 0, 0
	for _, l := range lines {
		fail24 += l["failures_24h"].(int)
		fail1 += l["failures_1h"].(int)
	}
	// The first finding is the verdict on what the product is for: did it hide the failures?
	switch {
	case ab.full24 > 0:
		add("bad", fmt.Sprintf("%d time(s) in 24 h every line was out at once (longest %.1f s): the bond did not absorb those.", ab.full24, ab.longestFullMS/1000))
	case ab.lost24 > 0:
		add("warn", fmt.Sprintf("About %.0f download packets were lost for good in 24 h across %d line failures; the rest were fully absorbed.", ab.lost24, fail24))
	case fail24 > 0:
		add("ok", fmt.Sprintf("%d line failures in 24 h (%d in the last hour), all absorbed: no outage, nothing lost for good. Each left traffic on the other line for %.1f s on average.", fail24, fail1, avgOutS(ab, fail24)))
	default:
		add("ok", "No line failures in 24 h.")
	}
	for _, l := range lines {
		name := l["name"].(string)
		if l["state"] == "up" {
			if r, n := l["rtt_ms"].(float64), l["rtt_normal_ms"].(float64); n > 0 && r > n*1.5 && r > n+15 {
				add("warn", fmt.Sprintf("%s round trip is %.0f ms, normally %.0f.", name, r, n))
			}
		}
	}
	if len(lines) >= 2 && fail24 >= 20 {
		worst := lines[0]
		for _, l := range lines {
			if l["failures_24h"].(int) > worst["failures_24h"].(int) {
				worst = l
			}
		}
		if w := worst["failures_24h"].(int); w*10 >= fail24*8 {
			add("info", fmt.Sprintf("%s is the weak line: %d of the %d failures, so for those moments you were on a single line. Worth fixing for headroom, not an outage.", worst["name"], w, fail24))
		}
	}
	if src.History != nil {
		recent := avgOf(src.History, "queue_expired_per_s", now, 5)
		longer := avgOf(src.History, "queue_expired_per_s", now, 60)
		if recent > 20 && recent > longer*3 {
			add("warn", fmt.Sprintf("Send-queue expiries are running at %.0f/s, %.0fx the last hour's average.", recent, recent/maxF(longer, 0.1)))
		}
		if lost := avgOf(src.History, "upload_copies_lost_per_s", now, 5); lost > 50 {
			add("warn", fmt.Sprintf("Upload copies are being lost at %.0f/s (the other line usually covers them).", lost))
		}
	}
	if internet == "unreachable" {
		add("bad", "Internet pings are failing although a line is up.")
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]["level"].(string)) < rank(out[j]["level"].(string)) })
	return out
}

func rank(l string) int {
	return map[string]int{"bad": 0, "warn": 1, "info": 2, "ok": 3}[l]
}

func maxF(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func avgOf(h *nethistory.Store, metric string, now time.Time, minutes int) float64 {
	s, err := h.Query(metric, now.Add(-time.Duration(minutes)*time.Minute), now, 60)
	if err != nil || len(s.Rows) == 0 {
		return 0
	}
	sum := 0.0
	for _, r := range s.Rows {
		sum += r[1]
	}
	return sum / float64(len(s.Rows))
}

// BriefText is the brief without the chart series, as compact JSON for the model's context.
func BriefText(src Sources) string {
	b := Brief(src)
	delete(b, "traffic")
	delete(b, "sensors") // the model gets the evidence board instead
	if lines, ok := b["lines"].([]map[string]any); ok {
		for _, l := range lines {
			for k := range l {
				if strings.HasSuffix(k, "_series") {
					delete(l, k)
				}
			}
		}
	}
	raw, _ := json.Marshal(b)
	return string(raw)
}

// absorbed is what the durable log says about how the bond coped over the last day.
type absorbed struct {
	full1, full24           int
	longestFullMS           float64
	lineOutMS1, lineOutMS24 float64
	lost1, lost24           float64
}

func avgOutS(a absorbed, failures int) float64 {
	if failures == 0 {
		return 0
	}
	return a.lineOutMS24 / float64(failures) / 1000
}

func (a absorbed) view(lines []map[string]any) map[string]any {
	f1, f24 := 0, 0
	for _, l := range lines {
		f1 += l["failures_1h"].(int)
		f24 += l["failures_24h"].(int)
	}
	verdict := "absorbed"
	switch {
	case a.full24 > 0:
		verdict = "not absorbed"
	case a.lost24 > 0:
		verdict = "partly absorbed"
	}
	return map[string]any{"verdict_24h": verdict, "line_failures_1h": f1, "line_failures_24h": f24,
		"all_lines_out_events_1h": a.full1, "all_lines_out_events_24h": a.full24, "longest_all_lines_out_s": a.longestFullMS / 1000,
		"line_out_seconds_total_24h": a.lineOutMS24 / 1000, "packets_lost_for_good_1h": a.lost1, "packets_lost_for_good_24h": a.lost24}
}

// lostForGood estimates the download packets that never arrived over the window from the history's per-second rate.
func lostForGood(src Sources, now time.Time, minutes int) float64 {
	if src.History == nil {
		return 0
	}
	s, err := src.History.Query("download_never_arrived_per_s", now.Add(-time.Duration(minutes)*time.Minute), now, 600)
	if err != nil {
		return 0
	}
	sum := 0.0
	for _, r := range s.Rows {
		sum += r[1] * float64(s.StepS)
	}
	return sum
}

// sensorRows is one row per sensor for the sidebar: how many items in the last 30 minutes at each level, and the most
// important claim, so a glance shows which part of the system is quiet and which has something to say.
func sensorRows(src Sources, now time.Time) []map[string]any {
	if src.Sensors == nil {
		return nil
	}
	since := now.Add(-sensors.Window)
	tally := src.Sensors.Board.Tally(since)
	var rows []map[string]any
	for _, sn := range src.Sensors.Sensors() {
		t := tally[sn.Name()]
		row := map[string]any{"name": sn.Name(), "role": sn.Role(), "info": t["info"], "notable": t["notable"], "concerning": t["concerning"]}
		if top := src.Sensors.Board.Query(sensors.Filter{Sensor: sn.Name(), Since: since, Min: sensors.Notable, Limit: 1}); len(top) > 0 {
			row["latest"] = top[len(top)-1].Claim
		}
		rows = append(rows, row)
	}
	return rows
}
