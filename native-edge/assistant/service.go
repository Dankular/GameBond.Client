package assistant

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/mcpserver"
	"gamebond.local/nativeedge/netstate"
	"gamebond.local/nativeedge/sensors"
)

// Completer is the model call; the real one is *LLM, tests use a fake.
type Completer interface {
	Complete(ctx context.Context, messages []Message, tools []ToolDef, onText func(string)) (Message, error)
}

// Post is something the assistant puts in the sidebar on its own: an analysis, a timeline entry, a scheduled follow-up.
type Post struct {
	ID         uint64    `json:"id"`
	At         time.Time `json:"at"`
	Kind       string    `json:"kind"` // analysis, followup, followup_scheduled, event, notice
	Title      string    `json:"title"`
	Text       string    `json:"text"`
	IncidentID uint64    `json:"incident_id,omitempty"`
	// The report form of the post: what the sidebar draws.
	Headline   string          `json:"headline,omitempty"`
	Facts      []Fact          `json:"facts,omitempty"`
	Detail     string          `json:"detail,omitempty"`
	Charts     []ChartRef      `json:"charts,omitempty"`
	Next       string          `json:"next,omitempty"`
	Cites      []uint64        `json:"cites,omitempty"`
	Confidence string          `json:"confidence,omitempty"`
	Basis      string          `json:"basis,omitempty"`
	Level      string          `json:"level,omitempty"` // ok, warn or bad
	Device     *sensors.Device `json:"device,omitempty"`
}

// reportPost builds a post from an agent report.
// ground checks a report against what the assistant was actually shown: every figure in a fact tile must appear in the
// prompt, the brief, or a tool result (otherwise it is marked unverified), and each cited evidence id must exist.
func (s *Service) ground(r *Report, prompt string, added []Message) {
	var b strings.Builder
	b.WriteString(prompt)
	b.WriteString(s.briefContext())
	for _, m := range added {
		b.WriteString("\n")
		b.WriteString(m.Content)
	}
	unchecked := verifyFacts(r, b.String())
	var cited []sensors.Evidence
	var dissent []string
	if s.sensors != nil {
		all := s.sensors.Board.Query(sensors.Filter{})
		by := map[uint64]sensors.Evidence{}
		for _, e := range all {
			by[e.ID] = e
		}
		r.Cites = validCites(r.Cites, func(id uint64) bool { _, ok := by[id]; return ok })
		for _, id := range r.Cites {
			cited = append(cited, by[id])
		}
		// dissent is kept: any recent sub-agent that reported something against its own finding is shown, whatever the headline says
		for _, e := range all {
			if a := str1(e.Data["against"]); e.Kind == "consult" && a != "" && s.now().Sub(e.At) < sensors.Window {
				dissent = append(dissent, e.Sensor+": "+a)
			}
		}
	}
	r.Confidence, r.Basis = confidence(cited, unchecked, dissent)
	s.health.reports.Add(1)
	if unchecked > 0 {
		s.health.unchecked.Add(1)
	}
	if r.Confidence == "low" {
		s.health.low.Add(1)
	}
}

func reportPost(kind, title string, r Report, incident uint64, level string) Post {
	text := r.Headline
	if r.Detail != "" {
		text += "\n" + r.Detail
	}
	return Post{Kind: kind, Title: title, Text: text, IncidentID: incident, Headline: r.Headline, Facts: r.Facts, Detail: r.Detail, Charts: r.Charts, Next: r.Next, Cites: r.Cites, Confidence: r.Confidence, Basis: r.Basis, Level: level}
}

// Hub keeps the newest posts and streams new ones to open sidebars.
type Hub struct {
	mu    sync.Mutex
	posts []Post
	next  uint64
	subs  map[chan Post]struct{}
	now   func() time.Time
}

func newHub() *Hub { return &Hub{subs: map[chan Post]struct{}{}, now: time.Now} }

// Publish stores and fans out a post.
func (h *Hub) Publish(p Post) Post {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	p.ID, p.At = h.next, h.now()
	h.posts = append(h.posts, p)
	if len(h.posts) > 100 {
		h.posts = h.posts[len(h.posts)-100:]
	}
	for ch := range h.subs {
		select {
		case ch <- p:
		default:
		}
	}
	return p
}

// Since returns the stored posts newer than id.
func (h *Hub) Since(id uint64) []Post {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Post
	for _, p := range h.posts {
		if p.ID > id {
			out = append(out, p)
		}
	}
	return out
}

// Subscribe returns a channel of new posts and a function that ends the subscription.
func (h *Hub) Subscribe() (<-chan Post, func()) {
	ch := make(chan Post, 32)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

// Options builds a Service.
type Options struct {
	MCP      *mcpserver.Server
	Engine   *netstate.Engine
	Config   func() Config // read each time, so a changed key or model applies at once
	StateDir string        // where follow-ups are kept ("" keeps them in memory)
	NewLLM   func(Config) Completer
	// Brief, BriefText and Series come from the data side: the sidebar summary, its compact form for the model, and a metric
	// series for charts. Any may be nil.
	Brief     func() map[string]any
	Sensors   *sensors.Manager // evidence board, insight rules and sub-agent scopes
	BriefText func() string
	Series    func(metric string, minutes int) ([][3]float64, error)
	Now       func() time.Time
	// MinGap is the least time between automatic runs.
	MinGap time.Duration
}

// Service is the assistant: it answers questions, reacts to incidents and runs the follow-ups it scheduled.
type Service struct {
	mcp    *mcpserver.Server
	engine *netstate.Engine
	cfg    func() Config
	sched  *Scheduler
	cases  *CaseFiles
	health struct{ reports, errors, consults, unchecked, low atomic.Int64 }
	hub    *Hub
	newLLM func(Config) Completer
	now    func() time.Time
	minGap time.Duration

	runMu     sync.Mutex // one model run at a time
	histMu    sync.Mutex
	history   []Message
	proactive *bool // runtime override of the config
	lastAuto  time.Time
	jobs      chan job
	closed    chan struct{}

	sensors   *sensors.Manager
	running   map[uint64]string // investigations being checked right now
	brief     func() map[string]any
	briefText func() string
	series    func(metric string, minutes int) ([][3]float64, error)
}

type job struct {
	incident *netstate.Incident
	update   bool
	followup *Followup
}

// New returns a service. Call Run to start reacting to events.
func New(o Options) *Service {
	s := &Service{mcp: o.MCP, engine: o.Engine, cfg: o.Config, hub: newHub(), now: o.Now, minGap: o.MinGap,
		sensors: o.Sensors, brief: o.Brief, briefText: o.BriefText, series: o.Series, newLLM: o.NewLLM, jobs: make(chan job, 16), closed: make(chan struct{})}
	if s.now == nil {
		s.now = time.Now
	}
	if s.minGap == 0 {
		s.minGap = 60 * time.Second
	}
	if s.newLLM == nil {
		s.newLLM = func(c Config) Completer {
			return &LLM{BaseURL: c.BaseURL, APIKey: c.APIKey, Model: c.Model}
		}
	}
	path := ""
	if o.StateDir != "" {
		path = o.StateDir + "/followups.json"
	}
	s.sched = NewScheduler(path)
	s.cases = newCaseFiles(o.StateDir, s.now)
	s.sched.now = s.now
	return s
}

// Hub exposes the posts for the sidebar.
func (s *Service) Hub() *Hub { return s.hub }

// Scheduler exposes the follow-ups.
func (s *Service) Scheduler() *Scheduler { return s.sched }

// SetProactive switches reacting to incidents on or off until the client restarts.
func (s *Service) SetProactive(on bool) {
	s.histMu.Lock()
	s.proactive = &on
	s.histMu.Unlock()
}

func (s *Service) isProactive(cfg Config) bool {
	s.histMu.Lock()
	defer s.histMu.Unlock()
	if s.proactive != nil {
		return *s.proactive
	}
	return cfg.Proactive
}

// Status is what the sidebar shows about the assistant itself.
type Status struct {
	Ready     bool       `json:"ready"`
	Problem   string     `json:"problem,omitempty"`
	Model     string     `json:"model,omitempty"`
	Gateway   string     `json:"gateway,omitempty"`
	Proactive bool       `json:"proactive"`
	Redact    bool       `json:"redact_macs"`
	Followups []Followup `json:"followups"`
	// Investigating are the chips: what is being looked into and when it is next checked.
	Investigating []Chip `json:"investigating"`
	LastPost      uint64 `json:"last_post"`
	// Agent is how the assistant layer itself is behaving, so a model that is failing or inventing numbers is visible.
	Agent AgentHealth `json:"agent"`
}

// AgentHealth counts what the assistant has done since the tray started.
type AgentHealth struct {
	Reports       int64 `json:"reports"`
	ModelErrors   int64 `json:"model_errors"`
	Consults      int64 `json:"consults"`
	UncheckedRuns int64 `json:"reports_with_unchecked_figures"`
	LowConfidence int64 `json:"low_confidence_reports"`
}

// Status reports readiness without revealing the key.
func (s *Service) Status() Status {
	cfg := s.cfg()
	host := cfg.BaseURL
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	if i := strings.Index(host, "/"); i >= 0 {
		host = host[:i]
	}
	h := &s.health
	st := Status{Agent: AgentHealth{Reports: h.reports.Load(), ModelErrors: h.errors.Load(), Consults: h.consults.Load(), UncheckedRuns: h.unchecked.Load(), LowConfidence: h.low.Load()}, Ready: cfg.Ready(), Problem: cfg.Problem, Model: cfg.Model, Gateway: host, Proactive: s.isProactive(cfg), Redact: cfg.Redact, Followups: s.sched.Pending(), Investigating: s.chips()}
	s.hub.mu.Lock()
	st.LastPost = s.hub.next
	s.hub.mu.Unlock()
	return st
}

// Chat answers one question in the running conversation, reporting steps through emit.
func (s *Service) Chat(ctx context.Context, question string, emit func(Event)) error {
	cfg := s.cfg()
	if !cfg.Ready() {
		return fmt.Errorf("%s", cfg.Problem)
	}
	question = strings.TrimSpace(question)
	if question == "" {
		return fmt.Errorf("ask something")
	}
	if len(question) > 4000 {
		question = question[:4000]
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.histMu.Lock()
	hist := append(append([]Message(nil), s.history...), Message{Role: "user", Content: question})
	s.histMu.Unlock()
	hist = trim(hist)
	added, text, err := s.runAgent(ctx, cfg, hist, runContext{}, emit)
	if err == nil {
		rep := parseReport(text)
		s.ground(&rep, question, added)
		emit(Event{Type: "report", Report: &rep})
	}
	// keep the exchange even on error so the next question has the context; drop a dangling tool call
	for len(added) > 0 && (added[len(added)-1].Role == "tool" || len(added[len(added)-1].ToolCalls) > 0) && err != nil {
		added = added[:len(added)-1]
	}
	s.histMu.Lock()
	s.history = append(hist, added...)
	s.histMu.Unlock()
	return err
}

// Reset forgets the conversation.
func (s *Service) Reset() {
	s.histMu.Lock()
	s.history = nil
	s.histMu.Unlock()
}

// remember tells the conversation what the assistant posted by itself, so the user can ask about it.
func (s *Service) remember(title, text string) {
	s.histMu.Lock()
	s.history = append(s.history, Message{Role: "user", Content: "(automatic note, not typed by the user) " + title + "\n" + text})
	s.history = append(s.history, Message{Role: "assistant", Content: "Noted."})
	s.history = trim(s.history)
	s.histMu.Unlock()
}

// Run reacts to the state engine's notices and runs due follow-ups until ctx ends.
func (s *Service) Run(ctx context.Context) {
	defer close(s.closed)
	notices := s.engine.Subscribe()
	go s.worker(ctx)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.queueDue("", -1)
			s.postInsights()
		case n := <-notices:
			s.onNotice(n)
		}
	}
}

func (s *Service) queueDue(kind string, line int) {
	if !s.cfg().Ready() {
		return
	}
	for _, f := range s.sched.Due(kind, line) {
		f := f
		select {
		case s.jobs <- job{followup: &f}:
		default:
		}
	}
}

func (s *Service) onNotice(n netstate.Notice) {
	switch n.Kind {
	case netstate.NoticeEvent:
		ev := n.Event
		if ev.Severity >= netstate.Warn {
			s.hub.Publish(Post{Kind: "event", Title: ev.Kind, Text: ev.Summary})
		}
		s.queueDue(ev.Kind, ev.Line)
	case netstate.NoticeOpened:
		// Only a critical incident is worth a model run while it is still going; the rest wait for their end.
		if n.Incident.Severity == netstate.Critical {
			s.enqueue(job{incident: n.Incident, update: true})
		}
	case netstate.NoticeUpdate:
		s.enqueue(job{incident: n.Incident, update: true})
	case netstate.NoticeClosed:
		// An incident the bond absorbed completely needs no model run and no card: it is in the incident list. Only
		// partial or failed absorption is worth the user's attention.
		in := n.Incident
		if verdictOf(in) != "absorbed" {
			s.enqueue(job{incident: in})
		} else if p, ok := handledPost(in); ok {
			s.hub.Publish(p) // a compact line in the report, no model run
		}
	}
}

func verdictOf(in *netstate.Incident) string {
	if a, ok := in.Stats["absorption"].(map[string]any); ok {
		if v, ok := a["verdict"].(string); ok {
			return v
		}
	}
	return "unknown"
}

func (s *Service) enqueue(j job) {
	cfg := s.cfg()
	if !cfg.Ready() || !s.isProactive(cfg) {
		return
	}
	select {
	case s.jobs <- j:
	default:
	}
}

// worker runs automatic jobs one at a time, at least minGap apart.
func (s *Service) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-s.jobs:
			if wait := s.minGap - s.now().Sub(s.lastAuto); wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
			s.lastAuto = s.now()
			s.runJob(ctx, j)
		}
	}
}

func (s *Service) runJob(ctx context.Context, j job) {
	cfg := s.cfg()
	if !cfg.Ready() {
		return
	}
	var (
		prompt string
		rc     runContext
		title  string
		inc    uint64
	)
	if j.followup != nil {
		s.runFollowup(ctx, cfg, *j.followup)
		return
	}
	{
		if !s.sched.Spend() {
			s.hub.Publish(Post{Kind: "notice", Title: "Analysis skipped", Text: fmt.Sprintf("incident %d was not analysed: the automatic budget of %d runs an hour is used up. Ask in the chat if you want it looked at.", j.incident.ID, MaxAutoRunsPerHour)})
			return
		}
		// refresh: the incident may have moved on while this waited its turn
		in := j.incident
		if cur := s.engine.Incident(in.ID); cur != nil {
			in = cur
		}
		prompt, rc, inc = IncidentPrompt(in, j.update), runContext{incident: in.ID}, in.ID
		title = fmt.Sprintf("Incident %d", in.ID)
		if j.update {
			title += " (still going)"
		}
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	added, text, err := s.runAgent(rctx, cfg, []Message{{Role: "user", Content: prompt}}, rc, func(Event) {})
	if err != nil {
		s.hub.Publish(Post{Kind: "notice", Title: title + " could not be analysed", Text: err.Error(), IncidentID: inc})
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if inc != 0 {
		if in := s.engine.Incident(inc); in != nil && in.Analysis == "" {
			t := text
			if len(t) > 1500 {
				t = t[:1500]
			}
			s.engine.SetAnalysis(inc, t, s.now())
		}
	}
	rep := parseReport(text)
	s.ground(&rep, prompt, added)
	level := "warn"
	if in := s.engine.Incident(inc); in != nil && verdictOf(in) == "failed" {
		level = "bad"
	}
	s.hub.Publish(reportPost("analysis", title, rep, inc, level))
	s.remember(title, text)
}

// runFollowup carries out one check of an open investigation. It is work between the orchestrator and its sensors: the
// user sees a chip while the investigation is open and a card only when there is a decision (resolved, worse, or out of
// checks still unresolved).
func (s *Service) runFollowup(ctx context.Context, cfg Config, f Followup) {
	title := f.Title
	if title == "" {
		title = "Investigation"
	}
	s.setRunning(f.Root, title, true)
	defer s.setRunning(f.Root, title, false)
	earlier := ""
	if f.IncidentID != 0 {
		if in := s.engine.Incident(f.IncidentID); in != nil {
			earlier = in.Analysis
		}
	}
	s.runMu.Lock()
	defer s.runMu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	fprompt := FollowupPrompt(f, earlier)
	added, text, err := s.runAgent(rctx, cfg, []Message{{Role: "user", Content: fprompt}}, runContext{depth: f.Depth, incident: f.IncidentID, root: f.Root, title: f.Title}, func(Event) {})
	if err != nil {
		if !s.sched.OpenInRoot(f.Root) {
			s.hub.Publish(Post{Kind: "notice", Title: title + ": check failed", Text: err.Error(), IncidentID: f.IncidentID})
		}
		return
	}
	rep := parseReport(text)
	s.ground(&rep, fprompt, added)
	status, body := rep.Status, text
	switch status {
	case "resolved":
		s.sched.CancelRoot(f.Root)
		s.hub.Publish(reportPost("resolved", "Resolved: "+title, rep, f.IncidentID, "ok"))
		s.remember("Resolved: "+title, body)
	case "worse":
		s.hub.Publish(reportPost("escalation", "Getting worse: "+title, rep, f.IncidentID, "bad"))
		s.remember("Getting worse: "+title, body)
	default:
		if !s.sched.OpenInRoot(f.Root) { // nothing further is planned: say where it stands
			s.hub.Publish(reportPost("unresolved", "Still open: "+title, rep, f.IncidentID, "warn"))
			s.remember("Still open: "+title, body)
		}
	}
}

// parseStatus splits the agent's reply into its STATUS line (resolved, ongoing or worse) and the text for the user.
func parseStatus(text string) (string, string) {
	status := "ongoing"
	var keep []string
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		t := strings.TrimSpace(strings.Trim(line, "*_ "))
		if len(t) >= 7 && strings.EqualFold(t[:7], "STATUS:") {
			v := strings.ToLower(strings.TrimSpace(strings.Trim(t[7:], "*_ ")))
			switch {
			case strings.HasPrefix(v, "resolved"):
				status = "resolved"
			case strings.HasPrefix(v, "worse"):
				status = "worse"
			}
			continue
		}
		keep = append(keep, line)
	}
	return status, strings.TrimSpace(strings.Join(keep, "\n"))
}

func (s *Service) setRunning(root uint64, title string, on bool) {
	s.histMu.Lock()
	defer s.histMu.Unlock()
	if s.running == nil {
		s.running = map[uint64]string{}
	}
	if on {
		s.running[root] = title
	} else {
		delete(s.running, root)
	}
}

// Chip is an investigation in progress as the user sees it: a label and when the next check is.
type Chip struct {
	Root    uint64    `json:"id"`
	Title   string    `json:"title"`
	Sensor  string    `json:"sensor,omitempty"`
	Next    time.Time `json:"next,omitempty"`
	Running bool      `json:"running,omitempty"`
}

func (s *Service) chips() []Chip {
	byRoot := map[uint64]*Chip{}
	var order []uint64
	for _, f := range s.sched.Pending() {
		c := byRoot[f.Root]
		if c == nil {
			title := f.Title
			if title == "" {
				title = "Investigating"
			}
			c = &Chip{Root: f.Root, Title: title, Sensor: f.Sensor, Next: f.Due}
			byRoot[f.Root] = c
			order = append(order, f.Root)
		}
		if f.Due.Before(c.Next) {
			c.Next = f.Due
		}
	}
	s.histMu.Lock()
	for root, title := range s.running {
		if c := byRoot[root]; c != nil {
			c.Running = true
		} else {
			byRoot[root] = &Chip{Root: root, Title: title, Running: true}
			order = append(order, root)
		}
	}
	s.histMu.Unlock()
	out := make([]Chip, 0, len(order))
	for _, r := range order {
		out = append(out, *byRoot[r])
	}
	return out
}

// postInsights publishes what the insight rules concluded since the last look. They cost nothing. An insight that wants a
// re-check becomes an investigation (a chip, no card) when the assistant may act on its own; otherwise, and for insights
// that need no re-check, it is a card.
func (s *Service) postInsights() {
	if s.sensors == nil {
		return
	}
	cfg := s.cfg()
	for _, in := range s.sensors.Insights(s.now()) {
		s.remember(in.Title, in.Text)
		if in.Followup != nil && cfg.Ready() && s.isProactive(cfg) {
			f := in.Followup
			if _, err := s.sched.AddSpec(Spec{After: f.After, Instruction: f.Instruction, Title: in.Title, Sensor: f.Sensor, WakeOn: f.WakeOn}); err == nil {
				continue
			}
		}
		kind := "insight"
		if in.Kind != "" {
			kind = in.Kind
		}
		p := Post{Kind: kind, Device: in.Device, Cites: in.Evidence, Title: in.Title, Text: in.Text, Headline: in.Headline, Detail: in.Text, Level: map[sensors.Level]string{sensors.Info: "ok", sensors.Notable: "warn", sensors.Concerning: "bad"}[in.Level]}
		for _, f := range in.Facts {
			p.Facts = append(p.Facts, Fact{Label: f.Label, Value: f.Value, Level: f.Level})
		}
		if len(p.Facts) > 0 && kind != "security" {
			p.Detail = "" // the figures say it; the headline is enough. A security card always keeps its reason.
		}
		s.hub.Publish(p)
	}
}

// handledPost is the one-line record of an incident the bond absorbed completely, built from the numbers alone.
func handledPost(in *netstate.Incident) (Post, bool) {
	a, ok := in.Stats["absorption"].(map[string]any)
	if !ok {
		return Post{}, false
	}
	failures, _ := a["line_failures"].(int)
	if failures == 0 {
		return Post{}, false
	}
	exposed, _ := a["time_without_redundancy_ms"].(int64)
	longest, _ := in.Stats["longest_line_down_ms"].(float64)
	d := func(ms float64) string {
		if ms >= 1000 {
			return fmt.Sprintf("%.1f s", ms/1000)
		}
		return fmt.Sprintf("%.0f ms", ms)
	}
	return Post{Kind: "handled", Title: fmt.Sprintf("Incident %d", in.ID), IncidentID: in.ID, Level: "ok",
		Headline: fmt.Sprintf("%d line failure(s) absorbed, nothing lost.", failures),
		Facts:    []Fact{{Label: "Failures", Value: fmt.Sprint(failures)}, {Label: "On one line", Value: d(float64(exposed)), Level: "ok"}, {Label: "Slowest recovery", Value: d(longest), Level: "ok"}, {Label: "Lost for good", Value: "0", Level: "ok"}},
		Text:     fmt.Sprintf("%d line failure(s) absorbed", failures)}, true
}
