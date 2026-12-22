package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"gamebond.local/nativeedge/mcpserver"
)

// homenetHandler serves the panel's read-only view of HomeNet under /api/homenet/ (behind the dashboard's token and
// Host checks). GET only, three fixed reads, each forwarded to HomeNet's own read-only MCP tools; nothing here can
// change anything on HomeNet or the network.
func (h *assistantHost) homenetHandler() http.Handler {
	mux := http.NewServeMux()
	tool := func(name, remote string, args map[string]any, redact bool) {
		mux.HandleFunc("/api/homenet/"+name, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				http.Error(w, "read-only", http.StatusMethodNotAllowed)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
			defer cancel()
			txt, err := h.homenet.Client().Call(ctx, remote, args)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			if redact && h.config().Redact {
				txt = mcpserver.MaskMACs(txt)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(txt))
		})
	}
	tool("overview", "homenet_overview", nil, true)
	tool("devices", "list_devices", nil, true)
	tool("clients", "list_clients", map[string]any{"limit": 100}, true)
	mux.HandleFunc("/api/homenet/service-map", func(w http.ResponseWriter, r *http.Request) {
		raw, err := os.ReadFile(h.abs(filepath.Join(".runtime", "service-map.json")))
		if err != nil {
			http.Error(w, "no service map yet", http.StatusNotFound)
			return
		}
		if !json.Valid(raw) {
			http.Error(w, "service map is being written", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(raw)
	})
	return mux
}
