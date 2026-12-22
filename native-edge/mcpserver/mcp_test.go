package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gamebond.local/nativeedge/nethistory"
	"gamebond.local/nativeedge/netstate"
)

func testDoc() map[string]any {
	return map[string]any{
		"state": "running", "updated_at": float64(time.Now().Unix()),
		"exit": map[string]any{"active": "62.0.0.1", "primary": "62.0.0.1", "last_reason": "ok", "servers": []any{map[string]any{"address": "62.0.0.1", "state": "active", "rtt_ms": 22.0}}},
		"transport": map[string]any{
			"paths": []any{
				map[string]any{"slot": 0.0, "name": "Ethernet", "rtt_ms": 55.0, "rtt_jitter_ms": 5.0, "bfd": map[string]any{"state": "up", "downs": 3.0}},
				map[string]any{"slot": 1.0, "name": "WiFi 2", "rtt_ms": 22.0, "rtt_jitter_ms": 0.3, "bfd": map[string]any{"state": "up", "downs": 9.0}},
			},
			"queue": map[string]any{"Admitted": 100.0, "Expired": 2.0},
		},
		"lan_devices": []any{map[string]any{"name": "PS5", "mac": "c0:15:1b:b2:80:ac"}},
		"loss_causes": map[string]any{"upload": map[string]any{"unrecoverable": 0.0}, "download": map[string]any{"never_arrived": 0.0}, "local": map[string]any{"loop_stalls": 0.0}},
		"error_history": map[string]any{
			"kinds":          []any{map[string]any{"label": "Queue expired"}, map[string]any{"label": "Link went down"}},
			"minutes":        []any{[]any{float64(time.Now().Add(-5 * time.Minute).Unix()), 40.0, 0.0}, []any{float64(time.Now().Add(-4 * time.Minute).Unix()), 3.0, 1.0}},
			"recovery_kinds": []any{map[string]any{"label": "Repair packets sent"}},
			"recovery":       []any{[]any{float64(time.Now().Add(-5 * time.Minute).Unix()), 7.0}},
			"stability":      []any{[]any{float64(time.Now().Add(-5 * time.Minute).Unix()), 55.0, 5.0, 0.0}},
		},
	}
}

func testServer() *Server {
	h := nethistory.New()
	h.Observe(testDoc())
	return New("test", "1", Tools(Sources{Snapshot: testDoc, Log: func() []string { return []string{"a start", "b error here", "c end"} }, History: h, State: netstate.New()}), nil)
}

func rpc(t *testing.T, s *Server, body string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)))
	if rec.Code == http.StatusAccepted {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal("not json", rec.Body.String())
	}
	return out
}

func text(t *testing.T, resp map[string]any) string {
	t.Helper()
	res, _ := resp["result"].(map[string]any)
	c, _ := res["content"].([]any)
	if len(c) == 0 {
		t.Fatal("no content", resp)
	}
	return c[0].(map[string]any)["text"].(string)
}

func TestProtocolHandshakeListAndCall(t *testing.T) {
	s := testServer()
	init := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`)
	if init["result"].(map[string]any)["protocolVersion"] != ProtocolVersion {
		t.Fatal("version", init)
	}
	if rpc(t, s, `{"jsonrpc":"2.0","method":"notifications/initialized"}`) != nil {
		t.Fatal("a notification was answered")
	}
	list := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	names := ""
	for _, tl := range list["result"].(map[string]any)["tools"].([]any) {
		names += tl.(map[string]any)["name"].(string) + " "
	}
	for _, want := range []string{"network_overview", "loss_report", "outage_events", "metrics_history", "incidents", "network_state", "client_log", "current_time"} {
		if !strings.Contains(names, want) {
			t.Fatal("tool missing:", want, names)
		}
	}
	got := text(t, rpc(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"network_overview","arguments":{}}}`))
	if !strings.Contains(got, "Ethernet") || !strings.Contains(got, "62.0.0.1") {
		t.Fatal("overview", got)
	}
	if e := rpc(t, s, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nope"}}`); e["error"] == nil {
		t.Fatal("unknown tool must be a protocol error")
	}
	if e := rpc(t, s, `{"jsonrpc":"2.0","id":5,"method":"nope"}`); e["error"] == nil {
		t.Fatal("unknown method must be an error")
	}
}

func TestBadArgumentsAreAResultTheModelCanRead(t *testing.T) {
	s := testServer()
	resp := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"client_log","arguments":{"tial":5}}}`)
	res := resp["result"].(map[string]any)
	if res["isError"] != true || !strings.Contains(text(t, resp), "unknown field") {
		t.Fatal("a typo in an argument was not reported", resp)
	}
}

func TestStatusSectionWalksAndShrinks(t *testing.T) {
	s := testServer()
	if got := text(t, rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"status_section","arguments":{"name":"transport","path":"paths.1"}}}`)); !strings.Contains(got, "WiFi 2") {
		t.Fatal("path walk", got)
	}
	resp := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"status_section","arguments":{"name":"transport","path":"nope"}}}`)
	if resp["result"].(map[string]any)["isError"] != true || !strings.Contains(text(t, resp), "keys:") {
		t.Fatal("a wrong path must list the keys", resp)
	}
	big := make([]any, 100)
	for i := range big {
		big[i] = float64(i)
	}
	if out := shrink(big, 0).([]any); len(out) != 26 {
		t.Fatal("long lists must be cut", len(out))
	}
}

func TestErrorHistoryTotalsAndWorstMoments(t *testing.T) {
	s := testServer()
	got := text(t, rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"error_history","arguments":{"minutes":30}}}`))
	var out map[string]any
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatal(err, got)
	}
	by := out["errors_by_type"].(map[string]any)
	if by["Queue expired"].(float64) != 43 || by["Link went down"].(float64) != 1 {
		t.Fatal("totals", by)
	}
	if out["seconds_degraded"].(float64) != 5 {
		t.Fatal("stability", out)
	}
	if len(out["worst_moments"].([]any)) == 0 {
		t.Fatal("no worst moment")
	}
}

func TestClientLogFiltersAndTails(t *testing.T) {
	s := testServer()
	if got := text(t, rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"client_log","arguments":{"contains":"ERROR"}}}`)); got != "b error here" {
		t.Fatal("filter", got)
	}
}

func TestResultsAreCutAndMasked(t *testing.T) {
	s := New("t", "1", []Tool{{Name: "big", Schema: schema(nil), Run: func(context.Context, json.RawMessage) (any, error) {
		return strings.Repeat("x", MaxOutput+500) + " c0:15:1b:b2:80:ac", nil
	}}}, MaskMACs)
	got, err := s.Call(context.Background(), "big", nil)
	if err != nil || !strings.Contains(got, "truncated") || len(got) > MaxOutput+200 {
		t.Fatal("not cut", len(got), err)
	}
	if MaskMACs("PS5 c0:15:1b:b2:80:ac up") != "PS5 c0:15:1b:xx:xx:xx up" {
		t.Fatal("MAC not masked", MaskMACs("PS5 c0:15:1b:b2:80:ac up"))
	}
}

func TestOnlyPostIsAccepted(t *testing.T) {
	rec := httptest.NewRecorder()
	testServer().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mcp", bytes.NewReader(nil)))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatal("GET answered", rec.Code)
	}
}

func TestBriefSummarisesWithoutAModel(t *testing.T) {
	eng := netstate.New()
	h := nethistory.New()
	now := time.Now()
	for i := 0; i < 30; i++ {
		eng.Observe(testDoc(), now.Add(time.Duration(i)*time.Second))
	}
	b := Brief(Sources{Snapshot: testDoc, History: h, State: eng})
	if b["headline"].(map[string]any)["level"] != "ok" {
		t.Fatal("a calm connection must read ok", b["headline"])
	}
	if lines := b["lines"].([]map[string]any); len(lines) != 2 || lines[0]["name"] != "Ethernet" {
		t.Fatal("lines", b["lines"])
	}
	if f := b["findings"].([]map[string]any); len(f) != 1 || f[0]["level"] != "ok" {
		t.Fatal("findings", f)
	}
	txt := BriefText(Sources{Snapshot: testDoc, History: h, State: eng})
	if strings.Contains(txt, "_series") || strings.Contains(txt, "traffic") || len(txt) > 3000 {
		t.Fatal("model brief must be compact and series-free", len(txt))
	}
}
