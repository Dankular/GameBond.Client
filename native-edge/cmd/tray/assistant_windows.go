package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"gamebond.local/nativeedge/assistant"
	"gamebond.local/nativeedge/mcpserver"
	"gamebond.local/nativeedge/nethistory"
	"gamebond.local/nativeedge/netstate"
)

// assistantHost holds what the sidebar assistant needs from the tray process: the history of the status document, the
// stateful overlay, and (once started) the MCP server and the agent. It lives here, not in the packet-forwarding client,
// so nothing it does can touch traffic.
type assistantHost struct {
	abs        func(string) string
	configPath string
	history    *nethistory.Store
	state      *netstate.Engine
	histPath   string
}

func newAssistantHost(abs func(string) string, configPath string) *assistantHost {
	h := &assistantHost{abs: abs, configPath: configPath, history: nethistory.New(), state: netstate.New(),
		histPath: abs(filepath.Join(".runtime", "net-history.json"))}
	h.history.Load(h.histPath)
	return h
}

// Observe feeds the 1 Hz status document to the history and the state engine.
func (h *assistantHost) Observe(doc map[string]any) {
	h.history.Observe(doc)
	h.state.Observe(doc, time.Now())
}

// Start runs the agent and the history saver and returns the handlers the dashboard mounts: /mcp for MCP clients (the
// agent calls the same tools in-process) and /api/assistant/ for the sidebar.
func (h *assistantHost) Start(ctx context.Context, sample func() map[string]any, logLines func() []string) map[string]http.Handler {
	src := mcpserver.Sources{Snapshot: sample, Log: logLines, OutageDir: h.abs(filepath.Join(".runtime", "outages")), History: h.history, State: h.state}
	// The redaction setting is read per call, so changing it in the config applies at once.
	redact := func(s string) string {
		if h.config().Redact {
			return mcpserver.MaskMACs(s)
		}
		return s
	}
	srv := mcpserver.New("gamebond-client", "1", mcpserver.Tools(src), redact)
	svc := assistant.New(assistant.Options{MCP: srv, Engine: h.state, Config: h.config, StateDir: h.abs(filepath.Join(".runtime", "assistant"))})
	go svc.Run(ctx)
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = h.history.Save(h.histPath)
				return
			case <-t.C:
				if h.history.Dirty() {
					_ = h.history.Save(h.histPath)
				}
			}
		}
	}()
	return map[string]http.Handler{"/mcp": srv, "/api/assistant/": svc.Handler()}
}

// config reads the client config and the opencode provider each time, so a changed key or model applies to the next question.
func (h *assistantHost) config() assistant.Config {
	var doc map[string]any
	if h.configPath != "" {
		if raw, err := os.ReadFile(h.configPath); err == nil {
			_ = json.Unmarshal(raw, &doc)
		}
	}
	home, _ := os.UserHomeDir()
	return assistant.LoadConfig(doc, home)
}
