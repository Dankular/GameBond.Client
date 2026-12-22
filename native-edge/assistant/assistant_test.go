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
	llm := &fakeLLM{script: []Message{call("c1", "network_overview", `{}`), {Role: "assistant", Content: "You are on 62.0.0.1."}}}
	s, _ := testService(t, llm)
	var steps []string
	if err := s.Chat(context.Background(), "which exit?", func(e Event) { steps = append(steps, e.Type+":"+e.Name) }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(steps, " ") != "tool:network_overview tool_result:network_overview text:" {
		t.Fatal("steps", steps)
	}
	last := llm.seen[1]
	tool := last[len(last)-1]
	if tool.Role != "tool" || tool.ToolCallID != "c1" || !strings.Contains(tool.Content, "62.0.0.1") {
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
