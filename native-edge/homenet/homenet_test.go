package homenet

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeHomeNet speaks the slice of MCP the client uses and checks the bearer token.
func fakeHomeNet(t *testing.T, devices *[]map[string]any) (Config, func()) {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "mcp.token")
	if err := os.WriteFile(tokenFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		text := func(v any, isErr bool) {
			b, _ := json.Marshal(v)
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"isError": isErr, "content": []map[string]any{{"type": "text", "text": string(b)}}}})
		}
		switch req.Method {
		case "ping":
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		case "tools/call":
			var p struct{ Name string }
			_ = json.Unmarshal(req.Params, &p)
			switch p.Name {
			case "list_devices":
				text(*devices, false)
			case "homenet_overview":
				text(map[string]any{"active_alerts": []map[string]any{{"device": "starlink", "severity": "warning", "message": "obstructed"}}}, false)
			case "device_health":
				text(map[string]any{"devices": map[string]any{"tplink:ax73": map[string]any{"state": "open"}}}, false)
			default:
				text("no such tool "+p.Name, true)
			}
		}
	}))
	return Config{URL: srv.URL + "/mcp", TokenFile: tokenFile, Timeout: 3 * time.Second}, srv.Close
}

func TestCallPingAndErrors(t *testing.T) {
	devs := []map[string]any{{"id": "starlink", "name": "Dish", "kind": "dish", "state": "online"}}
	cfg, stop := fakeHomeNet(t, &devs)
	defer stop()
	c := New(cfg)
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	txt, err := c.Call(context.Background(), "list_devices", nil)
	if err != nil || !strings.Contains(txt, "Dish") {
		t.Fatal(txt, err)
	}
	if _, err := c.Call(context.Background(), "reboot_router", nil); err == nil || !strings.Contains(err.Error(), "no such tool") {
		t.Fatal("a tool error is returned as an error", err)
	}
	if err := os.WriteFile(cfg.TokenFile, []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "refused the token") {
		t.Fatal(err)
	}
	if _, err := New(Config{URL: "http://example.com/mcp", TokenFile: cfg.TokenFile}).Call(context.Background(), "x", nil); err == nil || !strings.Contains(err.Error(), "non-loopback") {
		t.Fatal("never calls a non-loopback address", err)
	}
	if err := New(Config{URL: cfg.URL, TokenFile: filepath.Join(t.TempDir(), "none")}).Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "not reachable") {
		t.Fatal("a missing token file reads as HomeNet down", err)
	}
}

func TestWatcherSnapshot(t *testing.T) {
	devs := []map[string]any{{"id": "tplink:ax73", "name": "Archer", "kind": "router", "state": "online"}}
	cfg, stop := fakeHomeNet(t, &devs)
	w := NewWatcher(New(cfg), time.Hour)
	w.poll(context.Background())
	s := w.Snapshot()
	if !s.Up || len(s.Devices) != 1 || len(s.Alerts) != 1 || len(s.Unhealthy) != 1 || s.Unhealthy[0] != "tplink:ax73" {
		t.Fatal(s)
	}
	stop()
	w.poll(context.Background())
	if s := w.Snapshot(); s.Up || s.Problem == "" {
		t.Fatal("when HomeNet stops, the snapshot says so and why", s)
	}
}

func TestDefaultConfigFindsHomeNetNextToTheClient(t *testing.T) {
	c := DefaultConfig(`D:\Dev Proj\Speedify`)
	if c.TokenFile != `D:\Dev Proj\HomeNet\.runtime\mcp.token` || !strings.HasPrefix(c.URL, "http://127.0.0.1:") {
		t.Fatal(c)
	}
}
