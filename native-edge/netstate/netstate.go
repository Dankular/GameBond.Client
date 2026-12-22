// Package netstate overlays a stateful model on the connection. The status document is one moment; this package watches
// it every second and keeps what a person watching would keep in their head: which state each line is in, what normal looks
// like for it (a moving baseline), what has been going wrong, and whether it has stopped. State changes become typed events
// (a link going down, a burst of loss, a latency spike, an exit change, the link returning to normal), events are grouped
// into incidents with a before-and-after, and each incident gets a ranked list of probable underlying faults from rules
// that need no model. The assistant is woken by incidents instead of being asked, and reads the same state through tools.
package netstate

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// Severity orders events. Only Warn and above open an incident.
type Severity int

const (
	Info Severity = iota
	Warn
	Critical
)

func (s Severity) String() string { return [...]string{"info", "warn", "critical"}[s] }

// MarshalText makes severities readable in JSON.
func (s Severity) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// Event kinds.
const (
	LinkDown        = "link_down"
	LinkUp          = "link_up"
	LinkFlapping    = "link_flapping"
	LinkStable      = "link_stable"
	FullOutage      = "full_outage"
	OutageEnded     = "outage_ended"
	LatencySpike    = "latency_spike"
	LatencyNormal   = "latency_normal"
	LossBurst       = "loss_burst"
	NeverArrived    = "packets_never_arrived"
	QueueExpiry     = "queue_expiry_burst"
	InternetLost    = "internet_unreachable"
	InternetBack    = "internet_restored"
	ExitSwitched    = "exit_switched"
	ProcessStall    = "process_stall"
	AdapterEvent    = "adapter_event"
	ComponentFailed = "component_failed"
)

// Event is one thing that happened.
type Event struct {
	ID       uint64         `json:"id"`
	At       time.Time      `json:"at"`
	Kind     string         `json:"kind"`
	Line     int            `json:"line"` // -1 when it concerns the whole connection
	Severity Severity       `json:"severity"`
	Summary  string         `json:"summary"`
	Detail   map[string]any `json:"detail,omitempty"`
}

// Hypothesis is one probable underlying fault.
type Hypothesis struct {
	Fault      string   `json:"fault"`
	Confidence string   `json:"confidence"` // high, medium or low
	Evidence   []string `json:"evidence"`
	Check      string   `json:"check"` // what would confirm or rule it out
}

// Incident is a stretch of trouble, from the first warning to the connection being normal again.
type Incident struct {
	ID          uint64         `json:"id"`
	Opened      time.Time      `json:"opened"`
	Closed      time.Time      `json:"closed,omitempty"`
	Severity    Severity       `json:"severity"`
	Lines       []int          `json:"lines"`
	Events      []Event        `json:"events"`
	Hypotheses  []Hypothesis   `json:"hypotheses"`
	Stats       map[string]any `json:"stats,omitempty"`
	Analysis    string         `json:"analysis,omitempty"` // the assistant's conclusion, once it has one
	AnalysedAt  time.Time      `json:"analysed_at,omitempty"`
	droppedInfo int
	start       counters
}

// Open reports whether the incident is still going.
func (i *Incident) Open() bool { return i.Closed.IsZero() }

// NoticeKind says what a Notice is about.
type NoticeKind string

const (
	NoticeEvent    NoticeKind = "event"
	NoticeOpened   NoticeKind = "incident_opened"
	NoticeUpdate   NoticeKind = "incident_update"
	NoticeClosed   NoticeKind = "incident_closed"
	NoticeRecurred NoticeKind = "incident_reopened"
)

// Notice is what subscribers receive.
type Notice struct {
	Kind     NoticeKind `json:"kind"`
	Event    *Event     `json:"event,omitempty"`
	Incident *Incident  `json:"incident,omitempty"`
}

type counters struct {
	lost, never, neverTCP, neverUDP, expired, stalls float64
	exit                                             string
}

type lineState struct {
	Slot       int       `json:"line"`
	Name       string    `json:"name"`
	State      string    `json:"state"` // up, down, flapping, degraded
	Since      time.Time `json:"since"`
	RTTBase    float64   `json:"rtt_baseline_ms"`
	JitterBase float64   `json:"jitter_baseline_ms"`
	RTT        float64   `json:"rtt_ms"`
	Jitter     float64   `json:"jitter_ms"`
	Downs      int       `json:"downs_last_5min"`

	downs       []time.Time
	slowSamples int
	fastSamples int
	spiking     bool
	flapping    bool
	lastBad     time.Time
	samples     int
}

// Engine is safe for concurrent use.
type Engine struct {
	mu   sync.Mutex
	now  time.Time
	seq  uint64
	subs []chan Notice

	lines       map[int]*lineState
	incidents   []*Incident
	nextID      uint64
	lastJournal uint64 // newest outage-journal sequence consumed
	lastAdapter uint64
	prev        counters
	havePrev    bool
	lossBase    float64
	expBase     float64
	lossHot     int
	expHot      int
	pingBad     int
	pingLost    bool
	exit        string
	noLinks     bool
	lastWarn    time.Time
	started     time.Time
	// Quiet is how long nothing may go wrong before an incident is closed.
	Quiet time.Duration
	// Merge is how soon after one closed a new warning reopens it instead of starting another.
	Merge time.Duration
	// InterimEvery re-notifies an incident that is still open and critical.
	InterimEvery time.Duration
	lastInterim  time.Time
	servers      []serverState
	ring         []Event // the newest events whether or not an incident held them
}

type serverState struct {
	Address string
	State   string
	Failed  float64
	RTT     float64
}

// New returns an engine with the default timings.
func New() *Engine {
	return &Engine{lines: map[int]*lineState{}, Quiet: 30 * time.Second, Merge: 45 * time.Second, InterimEvery: 90 * time.Second}
}

// Subscribe returns a channel of notices. A subscriber that does not keep up loses notices rather than blocking the engine.
func (e *Engine) Subscribe() <-chan Notice {
	e.mu.Lock()
	defer e.mu.Unlock()
	ch := make(chan Notice, 64)
	e.subs = append(e.subs, ch)
	return ch
}

func (e *Engine) publish(n Notice) {
	for _, ch := range e.subs {
		select {
		case ch <- n:
		default:
		}
	}
}

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }
func list(v any) []any         { l, _ := v.([]any); return l }
func f64(v any) float64        { x, _ := v.(float64); return x }
func str(v any) string         { x, _ := v.(string); return x }

func ewma(base *float64, v, alpha float64, n int) {
	if n < 5 || *base == 0 {
		*base = v
		return
	}
	*base += alpha * (v - *base)
}

// emit records an event, attaches it to the incident and tells subscribers.
func (e *Engine) emit(kind string, line int, sev Severity, summary string, detail map[string]any) *Event {
	e.seq++
	ev := Event{ID: e.seq, At: e.now, Kind: kind, Line: line, Severity: sev, Summary: summary, Detail: detail}
	e.ring = append(e.ring, ev)
	if len(e.ring) > 500 {
		e.ring = e.ring[len(e.ring)-500:]
	}
	cur := e.current()
	switch {
	case cur == nil && sev >= Warn:
		cur = e.open(ev)
	case cur != nil:
		if sev >= Warn {
			e.lastWarn = e.now
		}
		cur.addEvent(ev)
	}
	e.publish(Notice{Kind: NoticeEvent, Event: &ev})
	return &ev
}

func (e *Engine) current() *Incident {
	if n := len(e.incidents); n > 0 && e.incidents[n-1].Open() {
		return e.incidents[n-1]
	}
	return nil
}

func (e *Engine) open(first Event) *Incident {
	e.lastWarn = e.now
	if n := len(e.incidents); n > 0 && !e.incidents[n-1].Open() && e.now.Sub(e.incidents[n-1].Closed) < e.Merge {
		in := e.incidents[n-1]
		in.Closed = time.Time{}
		in.addEvent(first)
		e.publish(Notice{Kind: NoticeRecurred, Incident: in.clone()})
		return in
	}
	e.nextID++
	in := &Incident{ID: e.nextID, Opened: e.now, Severity: first.Severity, start: e.prev}
	in.start.exit = e.exit
	in.addEvent(first)
	e.incidents = append(e.incidents, in)
	if len(e.incidents) > 200 {
		e.incidents = e.incidents[len(e.incidents)-200:]
	}
	e.publish(Notice{Kind: NoticeOpened, Incident: in.clone()})
	return in
}

const maxIncidentEvents = 300

func (in *Incident) addEvent(ev Event) {
	if ev.Severity > in.Severity {
		in.Severity = ev.Severity
	}
	if ev.Line >= 0 {
		found := false
		for _, l := range in.Lines {
			found = found || l == ev.Line
		}
		if !found {
			in.Lines = append(in.Lines, ev.Line)
			sort.Ints(in.Lines)
		}
	}
	if len(in.Events) >= maxIncidentEvents {
		if ev.Severity == Info {
			in.droppedInfo++
			return
		}
		for i, old := range in.Events { // make room by dropping the oldest info event
			if old.Severity == Info {
				in.Events = append(in.Events[:i], in.Events[i+1:]...)
				in.droppedInfo++
				break
			}
		}
		if len(in.Events) >= maxIncidentEvents {
			return
		}
	}
	in.Events = append(in.Events, ev)
}

func (in *Incident) clone() *Incident {
	c := *in
	c.Events = append([]Event(nil), in.Events...)
	c.Hypotheses = append([]Hypothesis(nil), in.Hypotheses...)
	c.Lines = append([]int(nil), in.Lines...)
	return &c
}

// Observe feeds one status document. Call it about once a second.
func (e *Engine) Observe(doc map[string]any, now time.Time) {
	if doc == nil || doc["state"] != "running" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = now
	if e.started.IsZero() {
		e.started = now
	}
	tr := obj(doc["transport"])
	e.observeLines(tr)
	e.observeJournal(obj(tr["outages"]))
	e.observeCounters(doc)
	e.observePing(doc)
	e.observeExit(doc)
	e.lifecycle(doc)
}

func (e *Engine) observeLines(tr map[string]any) {
	for _, p := range list(tr["paths"]) {
		m := obj(p)
		slot := int(f64(m["slot"]))
		ls := e.lines[slot]
		if ls == nil {
			ls = &lineState{Slot: slot, State: "up", Since: e.now}
			e.lines[slot] = ls
		}
		ls.Name = str(m["name"])
		b := obj(m["bfd"])
		detector := str(b["state"])
		rtt, jit := f64(m["rtt_ms"]), f64(m["rtt_jitter_ms"])
		ls.RTT, ls.Jitter = rtt, jit
		ls.samples++
		// trim the down history to five minutes
		cut := e.now.Add(-5 * time.Minute)
		for len(ls.downs) > 0 && ls.downs[0].Before(cut) {
			ls.downs = ls.downs[1:]
		}
		ls.Downs = len(ls.downs)
		if detector == "down" {
			e.setLine(ls, "down")
			continue
		}
		if rtt > 0 {
			slow := rtt > math.Max(ls.RTTBase*1.8, ls.RTTBase+30) || jit > math.Max(ls.JitterBase*4, 15)
			if ls.samples > 30 && slow {
				ls.slowSamples++
				ls.fastSamples = 0
			} else {
				ls.fastSamples++
				ls.slowSamples = 0
				ewma(&ls.RTTBase, rtt, 0.01, ls.samples)
				ewma(&ls.JitterBase, jit, 0.01, ls.samples)
			}
			if !ls.spiking && ls.slowSamples >= 3 {
				ls.spiking = true
				e.emit(LatencySpike, slot, Warn, fmt.Sprintf("line %d (%s) latency up: RTT %.0f ms (normally %.0f), jitter %.1f ms (normally %.1f)", slot, ls.Name, rtt, ls.RTTBase, jit, ls.JitterBase),
					map[string]any{"rtt_ms": rtt, "rtt_baseline_ms": ls.RTTBase, "jitter_ms": jit, "jitter_baseline_ms": ls.JitterBase})
			}
			if ls.spiking && ls.fastSamples >= 10 {
				ls.spiking = false
				e.emit(LatencyNormal, slot, Info, fmt.Sprintf("line %d (%s) latency back to normal: RTT %.0f ms", slot, ls.Name, rtt), map[string]any{"rtt_ms": rtt})
			}
		}
		switch {
		case ls.flapping:
			e.setLine(ls, "flapping")
		case ls.spiking:
			e.setLine(ls, "degraded")
		default:
			e.setLine(ls, "up")
		}
		if ls.flapping && !ls.lastBad.IsZero() && e.now.Sub(ls.lastBad) > 60*time.Second {
			ls.flapping = false
			e.emit(LinkStable, slot, Info, fmt.Sprintf("line %d (%s) has been stable for a minute", slot, ls.Name), nil)
		}
	}
}

func (e *Engine) setLine(ls *lineState, state string) {
	if ls.State != state {
		ls.State, ls.Since = state, e.now
	}
}

// observeJournal turns the outage journal's new entries into events. The journal has the exact moment, cause and length,
// which polling the detector state once a second cannot see.
func (e *Engine) observeJournal(o map[string]any) {
	if o == nil {
		return
	}
	for _, raw := range list(o["events"]) {
		m := obj(raw)
		seq := uint64(f64(m["seq"]))
		if seq <= e.lastJournal {
			continue
		}
		e.lastJournal = seq
		line := int(f64(m["slot"]))
		if m["slot"] == nil {
			line = -1
		}
		cause, down := str(m["cause"]), f64(m["down_ms"])
		switch str(m["kind"]) {
		case "link_down":
			ls := e.lines[line]
			e.setBad(ls)
			name := fmt.Sprintf("line %d", line)
			if ls != nil {
				ls.downs = append(ls.downs, e.now)
				ls.Downs = len(ls.downs)
				name += " (" + ls.Name + ")"
			}
			e.emit(LinkDown, line, Warn, fmt.Sprintf("%s went down: %s", name, causeText(cause)), map[string]any{"cause": cause})
			if ls != nil && !ls.flapping && recent(ls.downs, e.now, time.Minute) >= 4 {
				ls.flapping = true
				e.emit(LinkFlapping, line, Warn, fmt.Sprintf("%s is flapping: %d failures in the last minute", name, recent(ls.downs, e.now, time.Minute)), map[string]any{"downs_last_minute": recent(ls.downs, e.now, time.Minute)})
			}
		case "link_up":
			e.setBad(e.lines[line])
			e.emit(LinkUp, line, Info, fmt.Sprintf("line %d back after %.0f ms", line, down), map[string]any{"down_ms": down})
		case "no_links":
			e.noLinks = true
			e.emit(FullOutage, -1, Critical, "no line is carrying traffic", nil)
		case "links_restored":
			e.noLinks = false
			e.emit(OutageEnded, -1, Info, fmt.Sprintf("traffic flows again after %.1f s with no line", down/1000), map[string]any{"length_ms": down})
		case "process_stall":
			sev := Info
			if down >= 300 {
				sev = Warn
			}
			e.emit(ProcessStall, -1, sev, fmt.Sprintf("the client process did not run for %.0f ms", down), map[string]any{"stall_ms": down})
		case "component_down":
			e.emit(ComponentFailed, -1, Warn, fmt.Sprintf("%s failed: %s", str(m["source"]), str(m["note"])), map[string]any{"source": m["source"], "note": m["note"]})
		}
	}
	for _, raw := range list(o["adapter_events"]) {
		m := obj(raw)
		seq := uint64(f64(m["seq"]))
		if seq <= e.lastAdapter {
			continue
		}
		e.lastAdapter = seq
		sev := Info
		if strings.HasPrefix(str(m["source"]), "evt:ports") {
			sev = Warn
		}
		e.emit(AdapterEvent, -1, sev, fmt.Sprintf("Windows logged (%s): %s", str(m["source"]), str(m["note"])), map[string]any{"source": m["source"], "note": m["note"]})
	}
}

func (e *Engine) setBad(ls *lineState) {
	if ls != nil {
		ls.lastBad = e.now
	}
}

func recent(ts []time.Time, now time.Time, d time.Duration) int {
	n := 0
	for _, t := range ts {
		if now.Sub(t) <= d {
			n++
		}
	}
	return n
}

func causeText(c string) string {
	switch c {
	case "silence":
		return "nothing was heard from the exit on it (silence)"
	case "peer_not_hearing_us":
		return "the exit stopped hearing us on it (our frames were not arriving)"
	case "local_stall":
		return "this client process did not run for a moment"
	case "handshake_restart":
		return "its handshake restarted"
	case "":
		return "no cause recorded"
	}
	return c
}

func (e *Engine) observeCounters(doc map[string]any) {
	lc := obj(doc["loss_causes"])
	q := obj(obj(doc["transport"])["queue"])
	c := counters{
		lost:     f64(obj(lc["upload"])["frames_lost_on_wire"]),
		never:    f64(obj(lc["download"])["never_arrived"]),
		neverTCP: f64(obj(lc["download"])["never_arrived_tcp"]),
		neverUDP: f64(obj(lc["download"])["never_arrived_udp"]),
		expired:  f64(q["Expired"]),
		stalls:   f64(obj(lc["local"])["loop_stalls"]),
	}
	if !e.havePrev || c.lost < e.prev.lost || c.expired < e.prev.expired {
		e.prev, e.havePrev = c, true // first sample, or the counters restarted
		return
	}
	dLost, dNever, dExp := c.lost-e.prev.lost, c.never-e.prev.never, c.expired-e.prev.expired
	dTCP, dUDP := c.neverTCP-e.prev.neverTCP, c.neverUDP-e.prev.neverUDP
	e.prev = c
	n := int(e.now.Sub(e.started) / time.Second)
	// a burst is far above the moving baseline and above a floor, for two samples in a row
	hot := dLost > math.Max(30, e.lossBase*8)
	if hot {
		e.lossHot++
	} else {
		e.lossHot = 0
		ewma(&e.lossBase, dLost, 0.02, n)
	}
	if e.lossHot == 2 {
		e.emit(LossBurst, -1, Warn, fmt.Sprintf("burst of upload loss: %.0f copies lost in a second (normally %.1f)", dLost, e.lossBase), map[string]any{"lost_per_s": dLost, "baseline": e.lossBase})
	}
	if dNever > 0 && (dTCP > 0 || dUDP > 0) {
		e.emit(NeverArrived, -1, Warn, fmt.Sprintf("%.0f download packets never arrived even after repair (TCP %.0f, UDP %.0f)", dNever, dTCP, dUDP), map[string]any{"never_arrived": dNever, "tcp": dTCP, "udp": dUDP})
	}
	hotExp := dExp > math.Max(40, e.expBase*8)
	if hotExp {
		e.expHot++
	} else {
		e.expHot = 0
		ewma(&e.expBase, dExp, 0.02, n)
	}
	if e.expHot == 2 {
		d := map[string]any{"expired_per_s": dExp, "baseline": e.expBase}
		if flows := list(obj(lc["local"])["queue_expired_top_flows"]); len(flows) > 0 {
			d["top_flows"] = flows
		}
		e.emit(QueueExpiry, -1, Warn, fmt.Sprintf("burst of send-queue expiries: %.0f packets dropped in a second (normally %.1f)", dExp, e.expBase), d)
	}
}

func (e *Engine) observePing(doc map[string]any) {
	res := list(obj(doc["internet_ping"])["results"])
	if len(res) == 0 {
		return
	}
	ok := 0
	for _, r := range res {
		if obj(r)["ok"] == true {
			ok++
		}
	}
	linesUp := 0
	for _, ls := range e.lines {
		if ls.State != "down" {
			linesUp++
		}
	}
	if ok == 0 && linesUp > 0 {
		e.pingBad++
	} else {
		e.pingBad = 0
	}
	if e.pingBad == 3 && !e.pingLost {
		e.pingLost = true
		e.emit(InternetLost, -1, Critical, "internet pings are all failing although a line is up", map[string]any{"lines_up": linesUp})
	}
	if e.pingLost && ok > 0 {
		e.pingLost = false
		e.emit(InternetBack, -1, Info, fmt.Sprintf("internet pings work again (%d of %d)", ok, len(res)), nil)
	}
}

func (e *Engine) observeExit(doc map[string]any) {
	ex := obj(doc["exit"])
	active := str(ex["active"])
	e.servers = e.servers[:0]
	for _, s := range list(ex["servers"]) {
		m := obj(s)
		e.servers = append(e.servers, serverState{Address: str(m["address"]), State: str(m["state"]), Failed: f64(m["failures"]), RTT: f64(m["rtt_ms"])})
	}
	if active == "" {
		return
	}
	if e.exit != "" && active != e.exit {
		e.emit(ExitSwitched, -1, Warn, fmt.Sprintf("the connection moved from exit %s to %s: %s", e.exit, active, str(ex["last_reason"])), map[string]any{"from": e.exit, "to": active, "reason": ex["last_reason"]})
	}
	e.exit = active
}

// lifecycle closes an incident that has been quiet, normal and healthy for Quiet, and renews one that drags on.
func (e *Engine) lifecycle(doc map[string]any) {
	cur := e.current()
	if cur == nil {
		return
	}
	normal := !e.noLinks && !e.pingLost
	for _, ls := range e.lines {
		if ls.State == "down" || ls.State == "flapping" {
			normal = false
		}
	}
	if normal && e.now.Sub(e.lastWarn) >= e.Quiet {
		cur.Closed = e.now
		e.summarise(cur, doc)
		e.publish(Notice{Kind: NoticeClosed, Incident: cur.clone()})
		return
	}
	if cur.Severity == Critical && e.now.Sub(e.lastInterim) >= e.InterimEvery && e.now.Sub(cur.Opened) >= e.InterimEvery {
		e.lastInterim = e.now
		e.summarise(cur, doc)
		e.publish(Notice{Kind: NoticeUpdate, Incident: cur.clone()})
	}
}

// Summarise builds the incident's numbers and fault hypotheses from what it holds. It is called at close and on updates.
func (e *Engine) summarise(in *Incident, doc map[string]any) {
	lc := obj(doc["loss_causes"])
	stats := map[string]any{
		"duration_s":             round(e.now.Sub(in.Opened).Seconds()),
		"events":                 len(in.Events),
		"upload_copies_lost":     round(f64(obj(lc["upload"])["frames_lost_on_wire"]) - in.start.lost),
		"download_never_arrived": round(f64(obj(lc["download"])["never_arrived"]) - in.start.never),
		// what a user can notice: TCP and UDP only; the remainder is other protocols
		"download_never_arrived_tcp_udp": round(f64(obj(lc["download"])["never_arrived_tcp"]) + f64(obj(lc["download"])["never_arrived_udp"]) - in.start.neverTCP - in.start.neverUDP),
		"send_queue_expired":             round(f64(obj(obj(doc["transport"])["queue"])["Expired"]) - in.start.expired),
		"client_loop_stalls":             round(f64(obj(lc["local"])["loop_stalls"]) - in.start.stalls),
		"exit_when_it_opened":            in.start.exit,
		"exit_now":                       e.exit,
		"info_events_not_kept":           in.droppedInfo,
		"line_baselines_ms":              e.baselines(),
		"downs_by_line":                  downsByLine(in),
		"longest_line_down_ms":           longestDown(in),
		"longest_full_outage_ms":         longestOutage(in),
		"ping_ok_targets_now":            pingOK(doc),
	}
	stats["absorption"] = absorption(in, stats)
	in.Stats = stats
	in.Hypotheses = e.hypotheses(in, doc)
}

func round(v float64) float64 { return math.Round(v*10) / 10 }

func (e *Engine) baselines() map[string]any {
	out := map[string]any{}
	for slot, ls := range e.lines {
		out[fmt.Sprintf("line %d", slot)] = map[string]any{"rtt_ms": round(ls.RTTBase), "jitter_ms": round(ls.JitterBase)}
	}
	return out
}

func downsByLine(in *Incident) map[string]int {
	out := map[string]int{}
	for _, ev := range in.Events {
		if ev.Kind == LinkDown {
			out[fmt.Sprintf("line %d", ev.Line)]++
		}
	}
	return out
}

func longestDown(in *Incident) float64 {
	var m float64
	for _, ev := range in.Events {
		if ev.Kind == LinkUp {
			m = math.Max(m, f64(ev.Detail["down_ms"]))
		}
	}
	return m
}

func longestOutage(in *Incident) float64 {
	var m float64
	for _, ev := range in.Events {
		if ev.Kind == OutageEnded {
			m = math.Max(m, f64(ev.Detail["length_ms"]))
		}
	}
	return m
}

func pingOK(doc map[string]any) int {
	n := 0
	for _, r := range list(obj(doc["internet_ping"])["results"]) {
		if obj(r)["ok"] == true {
			n++
		}
	}
	return n
}

// LineView is a line's current state for tools.
type LineView = lineState

// State is the current model, for tools.
type State struct {
	At           time.Time          `json:"at"`
	Lines        []*lineState       `json:"lines"`
	Exit         string             `json:"exit"`
	OpenIncident *uint64            `json:"open_incident,omitempty"`
	Baselines    map[string]float64 `json:"baselines"`
	NoLinks      bool               `json:"no_line_carrying"`
	Internet     string             `json:"internet"`
}

// State returns the current state of every line and the connection.
func (e *Engine) State() State {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := State{At: e.now, Exit: e.exit, NoLinks: e.noLinks, Internet: "ok", Baselines: map[string]float64{"upload_copies_lost_per_s": round(e.lossBase), "queue_expired_per_s": round(e.expBase)}}
	if e.pingLost {
		st.Internet = "unreachable"
	}
	for _, ls := range e.lines {
		c := *ls
		c.downs = nil
		c.Downs = len(ls.downs)
		st.Lines = append(st.Lines, &c)
	}
	sort.Slice(st.Lines, func(i, j int) bool { return st.Lines[i].Slot < st.Lines[j].Slot })
	if cur := e.current(); cur != nil {
		id := cur.ID
		st.OpenIncident = &id
	}
	return st
}

// Incidents returns the newest incidents, newest first.
func (e *Engine) Incidents(limit int) []*Incident {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []*Incident
	for i := len(e.incidents) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, e.incidents[i].clone())
	}
	return out
}

// Incident returns one incident by id.
func (e *Engine) Incident(id uint64) *Incident {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, in := range e.incidents {
		if in.ID == id {
			return in.clone()
		}
	}
	return nil
}

// SetAnalysis records the assistant's conclusion about an incident.
func (e *Engine) SetAnalysis(id uint64, text string, at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, in := range e.incidents {
		if in.ID == id {
			in.Analysis, in.AnalysedAt = text, at
		}
	}
}

// EventsAfter returns the events with an id above id, oldest first, and the newest id seen.
func (e *Engine) EventsAfter(id uint64) ([]Event, uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Event
	for _, ev := range e.ring {
		if ev.ID > id {
			out = append(out, ev)
		}
	}
	return out, e.seq
}

// Periodic reports whether the moments repeat at a steady interval, and that interval.
func Periodic(ts []time.Time) (time.Duration, bool) { return periodic(append([]time.Time(nil), ts...)) }

// Events returns events newer than since with at least the given severity, oldest first, at most limit (the newest ones).
func (e *Engine) Events(since time.Time, min Severity, limit int) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Event
	for _, ev := range e.ring {
		if ev.At.After(since) && ev.Severity >= min {
			out = append(out, ev)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}
