package assistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gamebond.local/nativeedge/mcpserver"
	"gamebond.local/nativeedge/netstate"
	"gamebond.local/nativeedge/sensors"
)

func TestThinkFilterHidesReasoningEvenAcrossChunks(t *testing.T) {
	var f thinkFilter
	var out strings.Builder
	for _, c := range []string{"Hel", "lo <th", "ink>secret ", "stuff</thi", "nk> world<", "b>"} {
		out.WriteString(f.Write(c))
	}
	out.WriteString(f.Flush())
	if out.String() != "Hello  world<b>" {
		t.Fatalf("got %q", out.String())
	}
}

func TestSchedulerLimits(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := NewScheduler("")
	s.now = func() time.Time { return now }
	if _, err := s.Add(5*time.Second, "x", 0, 0, nil, nil); err == nil {
		t.Fatal("too soon accepted")
	}
	if _, err := s.Add(48*time.Hour, "x", 0, 0, nil, nil); err == nil {
		t.Fatal("too far accepted")
	}
	if _, err := s.Add(time.Minute, "check line 0", 0, MaxChainDepth, nil, nil); err == nil {
		t.Fatal("chain limit not enforced")
	}
	f, err := s.Add(time.Minute, "check line 0", 7, 0, nil, nil)
	if err != nil || f.Depth != 1 {
		t.Fatal(err, f)
	}
	if _, err := s.Add(time.Minute, "check line 0", 7, 0, nil, nil); err == nil {
		t.Fatal("duplicate accepted")
	}
	for i := 0; i < MaxPending; i++ {
		_, _ = s.Add(time.Minute, "other "+string(rune('a'+i)), 0, 0, nil, nil)
	}
	if _, err := s.Add(time.Minute, "one too many", 0, 0, nil, nil); err == nil {
		t.Fatal("pending limit not enforced")
	}
	if got := s.Due("", -1); len(got) != 0 {
		t.Fatal("ran early", got)
	}
	now = now.Add(2 * time.Minute)
	if got := s.Due("", -1); len(got) != MaxPending {
		t.Fatalf("want %d due, got %d", MaxPending, len(got))
	}
	if got := s.Due("", -1); len(got) != 0 {
		t.Fatal("ran twice")
	}
}

func TestFollowupWakesEarlyOnItsEventAndLineOnly(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := NewScheduler("")
	s.now = func() time.Time { return now }
	line := 1
	if _, err := s.Add(time.Hour, "watch line 1", 0, 0, []string{"link_down"}, &line); err != nil {
		t.Fatal(err)
	}
	if len(s.Due("link_down", 0)) != 0 {
		t.Fatal("woke for the wrong line")
	}
	if len(s.Due("latency_spike", 1)) != 0 {
		t.Fatal("woke for the wrong event")
	}
	got := s.Due("link_down", 1)
	if len(got) != 1 || got[0].Reason != "link_down" {
		t.Fatal("did not wake", got)
	}
}

func TestHourlyBudgetHoldsFollowupsBack(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := NewScheduler("")
	s.now = func() time.Time { return now }
	for i := 0; i < MaxAutoRunsPerHour; i++ {
		if !s.Spend() {
			t.Fatal("budget ended early", i)
		}
	}
	if s.Spend() {
		t.Fatal("budget not enforced")
	}
	_, _ = s.Add(time.Minute, "later", 0, 0, nil, nil)
	now = now.Add(2 * time.Minute)
	if len(s.Due("", -1)) != 0 {
		t.Fatal("ran past the budget")
	}
	now = now.Add(time.Hour)
	if len(s.Due("", -1)) != 1 {
		t.Fatal("did not run once the budget freed")
	}
}

func TestFollowupsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "followups.json")
	a := NewScheduler(path)
	if _, err := a.Add(time.Hour, "still here?", 3, 0, nil, nil); err != nil {
		t.Fatal(err)
	}
	b := NewScheduler(path)
	if p := b.Pending(); len(p) != 1 || p[0].Instruction != "still here?" || p[0].IncidentID != 3 {
		t.Fatal("lost", p)
	}
}

func TestConfigReadsTheOpencodeProviderAtRuntime(t *testing.T) {
	dir := t.TempDir()
	oc := filepath.Join(dir, "oc.json")
	write := func(s string) {
		if err := os.WriteFile(oc, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"model":"cpai/qwen4-35b-a3b","provider":{"cpai":{"options":{"baseURL":"https://gw.example/v1","apiKey":"k1"}}}}`)
	client := map[string]any{"assistant": map[string]any{"opencode_config": oc}}
	c := LoadConfig(client, dir)
	if !c.Ready() || c.Model != "qwen4-35b-a3b" || c.BaseURL != "https://gw.example/v1" || c.APIKey != "k1" || !c.Proactive {
		t.Fatal("config", c)
	}
	write(`{"model":"cpai/qwen4-35b-a3b","provider":{"cpai":{"options":{"baseURL":"https://gw.example/v1","apiKey":"k2"}}}}`)
	if LoadConfig(client, dir).APIKey != "k2" {
		t.Fatal("a changed key was not picked up")
	}
	write(`{"provider":{"cpai":{"options":{"baseURL":"http://gw.example/v1","apiKey":"k"}}}}`)
	if c := LoadConfig(client, dir); c.Ready() {
		t.Fatal("a plain-http gateway was accepted")
	}
	if c := LoadConfig(map[string]any{"assistant": map[string]any{"opencode_config": filepath.Join(dir, "none.json")}}, dir); c.Ready() || c.Problem == "" {
		t.Fatal("a missing config must explain itself")
	}
	if c := LoadConfig(map[string]any{"assistant": map[string]any{"enabled": false}}, dir); c.Ready() {
		t.Fatal("disabled but ready")
	}
}

// fakeLLM answers from a script: each call returns the next message.
type fakeLLM struct {
	mu     sync.Mutex
	script []Message
	seen   [][]Message
}

func (f *fakeLLM) Complete(_ context.Context, msgs []Message, _ []ToolDef, onText func(string)) (Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, append([]Message(nil), msgs...))
	if len(f.script) == 0 {
		return Message{Role: "assistant", Content: "done"}, nil
	}
	m := f.script[0]
	f.script = f.script[1:]
	if onText != nil && m.Content != "" {
		onText(m.Content)
	}
	return m, nil
}

func call(id, name, args string) Message {
	tc := ToolCall{ID: id, Type: "function"}
	tc.Function.Name, tc.Function.Arguments = name, args
	return Message{Role: "assistant", ToolCalls: []ToolCall{tc}}
}

func testService(t *testing.T, llm Completer) (*Service, *netstate.Engine) {
	eng := netstate.New()
	srv := mcpserver.New("t", "1", mcpserver.Tools(mcpserver.Sources{Snapshot: func() map[string]any {
		return map[string]any{"state": "running", "exit": map[string]any{"active": "62.0.0.1"}}
	}, State: eng}), nil)
	s := New(Options{MCP: srv, Engine: eng, MinGap: time.Millisecond,
		Config: func() Config {
			return Config{Enabled: true, Proactive: true, BaseURL: "https://x", APIKey: "k", Model: "m"}
		},
		NewLLM: func(Config) Completer { return llm }})
	return s, eng
}

func TestChatRunsToolsThenAnswers(t *testing.T) {
	llm := &fakeLLM{script: []Message{call("c1", "current_time", `{}`), {Role: "assistant", Content: "You are on 62.0.0.1."}}}
	s, _ := testService(t, llm)
	var steps []string
	if err := s.Chat(context.Background(), "which exit?", func(e Event) { steps = append(steps, e.Type+":"+e.Name) }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(steps, " ") != "tool:current_time tool_result:current_time text: report:" {
		t.Fatal("steps", steps)
	}
	last := llm.seen[1]
	tool := last[len(last)-1]
	if tool.Role != "tool" || tool.ToolCallID != "c1" || !strings.Contains(tool.Content, "20") {
		t.Fatal("tool result not passed back", tool)
	}
	if len(s.history) != 4 {
		t.Fatal("conversation not kept", len(s.history))
	}
}

func TestToolErrorsAreSentBackToTheModelNotFatal(t *testing.T) {
	llm := &fakeLLM{script: []Message{call("c1", "no_such_tool", `{}`), {Role: "assistant", Content: "sorry"}}}
	s, _ := testService(t, llm)
	if err := s.Chat(context.Background(), "x", func(Event) {}); err != nil {
		t.Fatal(err)
	}
	if got := llm.seen[1][len(llm.seen[1])-1].Content; !strings.HasPrefix(got, "error:") {
		t.Fatal(got)
	}
}

func TestRunawayToolLoopStops(t *testing.T) {
	var script []Message
	for i := 0; i < 20; i++ {
		script = append(script, call("c", "current_time", `{}`))
	}
	s, _ := testService(t, &fakeLLM{script: script})
	err := s.Chat(context.Background(), "x", func(Event) {})
	if err == nil || !strings.Contains(err.Error(), "rounds") {
		t.Fatal(err)
	}
}

func TestAgentSchedulesFollowupsWithinTheChain(t *testing.T) {
	args := `{"after_seconds":60,"instruction":"is line 1 still flapping?"}`
	llm := &fakeLLM{script: []Message{call("c1", "schedule_followup", args), {Role: "assistant", Content: "will check"}}}
	s, _ := testService(t, llm)
	if err := s.Chat(context.Background(), "watch line 1", func(Event) {}); err != nil {
		t.Fatal(err)
	}
	p := s.sched.Pending()
	if len(p) != 1 || p[0].Depth != 1 {
		t.Fatal("not scheduled", p)
	}
	// a follow-up already three links deep cannot schedule another
	rc := runContext{depth: MaxChainDepth}
	_, err := s.localTools(rc)["schedule_followup"].run([]byte(args))
	if err == nil {
		t.Fatal("chain limit not applied to the agent")
	}
}

func TestAnIncidentIsAnalysedWithoutBeingAskedAndTheConclusionIsKept(t *testing.T) {
	llm := &fakeLLM{}
	s, eng := testService(t, llm)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	time.Sleep(50 * time.Millisecond)
	now := time.Unix(1_800_000_000, 0)
	doc := func(ping bool) map[string]any {
		ok := ping
		return map[string]any{"state": "running", "exit": map[string]any{"active": "e"},
			"internet_ping": map[string]any{"results": []any{map[string]any{"ok": ok}, map[string]any{"ok": ok}}},
			"transport":     map[string]any{"paths": []any{map[string]any{"slot": 0.0, "name": "Eth", "rtt_ms": 20.0, "bfd": map[string]any{"state": "up"}}}}}
	}
	for i := 0; i < 5; i++ {
		now = now.Add(time.Second)
		eng.Observe(doc(true), now)
	}
	llm.script = []Message{{Role: "assistant", Content: "Internet pings failed for a few seconds; the lines stayed up."}}
	for i := 0; i < 5; i++ { // pings fail while the line is up: critical
		now = now.Add(time.Second)
		eng.Observe(doc(false), now)
	}
	var got []Post
	for i := 0; i < 100 && len(got) == 0; i++ {
		time.Sleep(20 * time.Millisecond)
		for _, p := range s.hub.Since(0) {
			if p.Kind == "analysis" {
				got = append(got, p)
			}
		}
	}
	if len(got) == 0 || !strings.Contains(got[0].Text, "pings failed") {
		t.Fatal("no proactive analysis", s.hub.Since(0))
	}
	if in := eng.Incident(got[0].IncidentID); in == nil || !strings.Contains(in.Analysis, "pings failed") {
		t.Fatal("conclusion not stored with the incident")
	}
	prompt := llm.seen[0][len(llm.seen[0])-1].Content
	if !strings.Contains(prompt, "internet_unreachable") {
		t.Fatal("the model was not given the incident record", prompt)
	}
}

func TestProactiveCanBeSwitchedOff(t *testing.T) {
	s, eng := testService(t, &fakeLLM{})
	s.SetProactive(false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	time.Sleep(50 * time.Millisecond)
	s.onNotice(netstate.Notice{Kind: netstate.NoticeClosed, Incident: &netstate.Incident{Severity: netstate.Critical}})
	time.Sleep(100 * time.Millisecond)
	for _, p := range s.hub.Since(0) {
		if p.Kind == "analysis" {
			t.Fatal("ran while switched off")
		}
	}
	_ = eng
}

func TestEndpointsRequirePostAndStatusHidesTheKey(t *testing.T) {
	s, _ := testService(t, &fakeLLM{})
	h := s.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/assistant/chat", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatal(rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/assistant/status", nil))
	var st map[string]any
	if json.Unmarshal(rec.Body.Bytes(), &st) != nil || strings.Contains(rec.Body.String(), `"k"`) || st["gateway"] != "x" {
		t.Fatal("status", rec.Body.String())
	}
}

func TestTheOrchestratorHasNoRawDataTools(t *testing.T) {
	llm := &fakeLLM{script: []Message{call("c1", "loss_report", `{}`), {Role: "assistant", Content: "ok"}}}
	s, _ := testService(t, llm)
	if err := s.Chat(context.Background(), "x", func(Event) {}); err != nil {
		t.Fatal(err)
	}
	if got := llm.seen[1][len(llm.seen[1])-1].Content; !strings.Contains(got, "consult_sensor") {
		t.Fatal("a raw tool was available to the orchestrator:", got)
	}
}

func TestASensorSubAgentSeesOnlyItsOwnTools(t *testing.T) {
	llm := &fakeLLM{script: []Message{call("c1", "client_log", `{}`), {Role: "assistant", Content: "FINDING: line 0 recovered in 480 ms.\nEVIDENCE: - x\nLEVEL: notable\nUNKNOWN: none"}}}
	s, eng := testService(t, llm)
	s.sensors = sensors.NewManager(eng)
	out, err := s.Consult(context.Background(), s.cfg(), "link", "how did line 0 recover?")
	if err != nil {
		t.Fatal(err)
	}
	// client_log belongs to host/path sensors, not link
	if got := llm.seen[1][len(llm.seen[1])-1].Content; !strings.Contains(got, "may not use") {
		t.Fatal("link sensor was allowed a tool outside its scope:", got)
	}
	if !strings.Contains(out, "FINDING") {
		t.Fatal(out)
	}
	ev := s.sensors.Board.Query(sensors.Filter{Sensor: "link"})
	if len(ev) != 1 || ev[0].Kind != "consult" || ev[0].Level != sensors.Notable || !strings.HasPrefix(ev[0].Claim, "line 0 recovered") {
		t.Fatal("finding not put on the board", ev)
	}
}

func investigation(t *testing.T, reply string, planMore bool) (*Service, []Post, []Chip) {
	llm := &fakeLLM{script: []Message{{Role: "assistant", Content: reply}}}
	s, _ := testService(t, llm)
	f, err := s.sched.AddSpec(Spec{After: time.Minute, Instruction: "check line 0", Title: "Ethernet recovery slow", Sensor: "link"})
	if err != nil {
		t.Fatal(err)
	}
	if planMore {
		if _, err := s.sched.AddSpec(Spec{After: time.Hour, Instruction: "next check", Title: "Ethernet recovery slow", Root: f.Root, Depth: 1}); err != nil {
			t.Fatal(err)
		}
	}
	chipsBefore := s.chips()
	s.sched.now = func() time.Time { return time.Now().Add(2 * time.Minute) } // the scheduler hands it over as due, which is what marks it taken
	due := s.sched.Due("", -1)
	if len(due) != 1 {
		t.Fatal("not due", due)
	}
	s.runFollowup(context.Background(), Config{Enabled: true, BaseURL: "https://x", APIKey: "k", Model: "m"}, due[0])
	return s, s.hub.Since(0), chipsBefore
}

func TestAResolvedInvestigationIsOneCardAndTheChipGoes(t *testing.T) {
	s, posts, chips := investigation(t, "Ethernet has been stable for 12 minutes; every failure was absorbed.\nSTATUS: resolved", true)
	if len(chips) != 1 || chips[0].Title != "Ethernet recovery slow" {
		t.Fatal("chip while investigating", chips)
	}
	if len(posts) != 1 || posts[0].Kind != "resolved" || strings.Contains(posts[0].Text, "STATUS") || !strings.Contains(posts[0].Title, "Ethernet recovery slow") {
		t.Fatal("want exactly one resolution card", posts)
	}
	if len(s.chips()) != 0 {
		t.Fatal("the chip stayed after resolution", s.chips())
	}
}

func TestAnOngoingCheckWithMoreToComeIsSilent(t *testing.T) {
	s, posts, _ := investigation(t, "Still failing about every 40 s, all absorbed.\nSTATUS: ongoing", true)
	if len(posts) != 0 {
		t.Fatal("an intermediate check must not reach the user", posts)
	}
	if len(s.chips()) != 1 {
		t.Fatal("chip should remain while checks are pending", s.chips())
	}
}

func TestOutOfChecksAndStillOngoingSaysSo(t *testing.T) {
	_, posts, _ := investigation(t, "Still recurring.\nSTATUS: ongoing", false)
	if len(posts) != 1 || posts[0].Kind != "unresolved" {
		t.Fatal(posts)
	}
}

func TestWorseIsEscalatedAtOnce(t *testing.T) {
	_, posts, _ := investigation(t, "Packets are now being lost for good.\nSTATUS: worse", true)
	if len(posts) != 1 || posts[0].Kind != "escalation" {
		t.Fatal(posts)
	}
}

func TestAnInsightWithAFollowupBecomesAChipNotACard(t *testing.T) {
	s, eng := testService(t, &fakeLLM{})
	s.sensors = sensors.NewManager(eng)
	s.sensors.Board.Add(sensors.Evidence{At: s.now(), Sensor: "loss", Subject: "download", Kind: "lost_for_good", Level: sensors.Concerning, Claim: "6 download packets never arrived in 10 s"})
	s.postInsights()
	if posts := s.hub.Since(0); len(posts) != 0 {
		t.Fatal("the user must see a chip, not a card:", posts)
	}
	if c := s.chips(); len(c) != 1 || c[0].Sensor != "loss" || c[0].Title != "A failure was not absorbed" {
		t.Fatal("chip", c)
	}
}

func TestStatusLineParsing(t *testing.T) {
	for in, want := range map[string]string{"x\nSTATUS: resolved": "resolved", "x\n**STATUS: worse**": "worse", "x\nstatus: Ongoing - watch": "ongoing", "nothing here": "ongoing"} {
		if got, body := parseStatus(in); got != want || strings.Contains(strings.ToLower(body), "status") {
			t.Fatal(in, got, body)
		}
	}
}

func TestAChipAlwaysSaysWhatIsBeingChecked(t *testing.T) {
	s := NewScheduler("")
	f, err := s.AddSpec(Spec{After: time.Minute, Instruction: "Re-check Ethernet recovery times. Compare with before."})
	if err != nil || f.Title != "Re-check Ethernet recovery times" {
		t.Fatal(f, err)
	}
	g, _ := s.AddSpec(Spec{After: time.Minute, Instruction: "another check", Title: "Investigating"})
	if g.Title == "Investigating" {
		t.Fatal("a bare label slipped through")
	}
}

func TestToolBudgetIsEnforced(t *testing.T) {
	var script []Message
	for i := 0; i < 7; i++ {
		script = append(script, call("c"+string(rune('a'+i)), "current_time", `{}`))
	}
	script = append(script, Message{Role: "assistant", Content: "done"})
	llm := &fakeLLM{script: script}
	s, _ := testService(t, llm)
	if err := s.Chat(context.Background(), "x", func(Event) {}); err != nil {
		t.Fatal(err)
	}
	ran, refused := 0, 0
	for _, m := range s.history {
		if m.Role == "tool" {
			if strings.Contains(m.Content, "budget") {
				refused++
			} else {
				ran++
			}
		}
	}
	if ran != maxToolCalls || refused != 2 {
		t.Fatal("budget", ran, refused)
	}
}

func TestReportParsing(t *testing.T) {
	r := parseReport("HEADLINE: Stable: every failure was absorbed.\nFACTS: Lost for good: 0 [ok] | Recovery: 480 ms | Failures: 6 in 1 h (warn) | a | b: 1 | c: 2\nDETAIL: Line 0 recovered fast.\n- second point\nCHART: rtt_ms.0 60\nCHART: down_mbps.0 9999\nCHART: x 5\nNEXT:\nSTATUS: resolved")
	if r.Headline != "Stable: every failure was absorbed." || len(r.Facts) != 4 || r.Facts[0].Level != "ok" || r.Facts[1].Level != "" || r.Facts[2].Level != "warn" || r.Facts[2].Label != "Failures" {
		t.Fatal("headline or facts", r)
	}
	if len(r.Charts) != 2 || r.Charts[0].Minutes != 60 || r.Charts[1].Minutes != 360 {
		t.Fatal("charts clamp and cap at two", r.Charts)
	}
	if !strings.Contains(r.Detail, "Line 0") || !strings.Contains(r.Detail, "second point") || r.Next != "" || r.Status != "resolved" {
		t.Fatal("detail/next/status", r)
	}
	loose := parseReport("Ethernet is fine.\nIt dropped twice and recovered.")
	if loose.Headline != "Ethernet is fine." || !strings.Contains(loose.Detail, "recovered") {
		t.Fatal("a reply that ignores the form must still read", loose)
	}
	legacy := parseReport("Stable.\n{{chart rtt_ms.1 30}}")
	if len(legacy.Charts) != 1 || legacy.Charts[0].Metric != "rtt_ms.1" {
		t.Fatal("old chart directive", legacy)
	}
}

func TestAnAbsorbedIncidentIsOneCompactLineWithFigures(t *testing.T) {
	in := &netstate.Incident{ID: 4, Stats: map[string]any{"longest_line_down_ms": 480.0,
		"absorption": map[string]any{"verdict": "absorbed", "line_failures": 3, "time_without_redundancy_ms": int64(1500)}}}
	p, ok := handledPost(in)
	if !ok || p.Kind != "handled" || len(p.Facts) != 4 || p.Facts[1].Value != "1.5 s" || p.Facts[2].Value != "480 ms" || p.Level != "ok" {
		t.Fatal(p, ok)
	}
}

func TestVerifyFactsMarksFiguresNotInTheData(t *testing.T) {
	r := Report{Facts: []Fact{{Label: "Lost", Value: "56"}, {Label: "Recovery", Value: "337 ms"}, {Label: "Made up", Value: "912 ms"}, {Label: "Zero", Value: "0"}}}
	n := verifyFacts(&r, "longest recovery 0.337 s; 56 packets of other protocols")
	if n != 1 || !r.Facts[2].Unverified || r.Facts[0].Unverified || r.Facts[1].Unverified || r.Facts[3].Unverified {
		t.Fatal("only the invented figure is unchecked", n, r.Facts)
	}
	if got := validCites([]uint64{3, 3, 99}, func(id uint64) bool { return id == 3 }); len(got) != 1 || got[0] != 3 {
		t.Fatal(got)
	}
	if c := parseCites("#12 #15, 7"); len(c) != 3 {
		t.Fatal(c)
	}
}

func TestCaseFileKeepsHypothesesAndEvidence(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	c := newCaseFiles(dir, func() time.Time { return now })
	if err := c.Update("incident 4", "Ethernet drops come from the adapter", "open", []uint64{3}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Update("incident 4", "ethernet drops come from the adapter", "refuted", nil, []uint64{8}); err != nil {
		t.Fatal(err)
	}
	if err := c.Update("incident 4", "x", "maybe", nil, nil); err == nil {
		t.Fatal("a bad status is refused")
	}
	if c.Update("", "x", "open", nil, nil) == nil {
		t.Fatal("a case needs a key")
	}
	again := newCaseFiles(dir, func() time.Time { return now })
	txt := again.Text("incident 4")
	if !strings.Contains(txt, "[refuted]") || !strings.Contains(txt, "#3") || !strings.Contains(txt, "against: #8") || strings.Count(txt, "adapter") != 1 {
		t.Fatal("one hypothesis, updated in place, persisted:", txt)
	}
}

func TestConfidenceIsComputedFromEvidence(t *testing.T) {
	a := sensors.Evidence{ID: 1, Sensor: "link"}
	b := sensors.Evidence{ID: 2, Sensor: "loss"}
	if l, _ := confidence([]sensors.Evidence{a, b}, 0, nil); l != "high" {
		t.Fatal(l)
	}
	if l, _ := confidence([]sensors.Evidence{a, b}, 0, []string{"loss: one burst before the window"}); l != "medium" {
		t.Fatal("dissent lowers it", l)
	}
	if l, basis := confidence([]sensors.Evidence{a, b}, 1, nil); l != "low" || !strings.Contains(basis, "not found") {
		t.Fatal(l, basis)
	}
	if l, _ := confidence(nil, 0, nil); l != "low" {
		t.Fatal("no citations is low", l)
	}
}

// The tray builds the service without a test clock; the case file must work with the real one (it crashed the tray once).
func TestServiceCaseFilesWorkWithTheDefaultClock(t *testing.T) {
	s := New(Options{StateDir: t.TempDir()})
	if err := s.cases.Update("incident 1", "a hypothesis", "open", nil, nil); err != nil {
		t.Fatal(err)
	}
	if s.cases.Text("incident 1") == "" {
		t.Fatal("kept")
	}
	if c := newCaseFiles("", nil); c.Update("k", "x", "open", nil, nil) != nil {
		t.Fatal("a nil clock falls back to the real one")
	}
}
