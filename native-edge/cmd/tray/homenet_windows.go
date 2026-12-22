package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gamebond.local/nativeedge/atomicio"
	"gamebond.local/nativeedge/homenet"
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
	// The joined view: GameBond's own LAN picture and HomeNet's, lined up by hardware address.
	mux.HandleFunc("/api/homenet/lan", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "read-only", http.StatusMethodNotAllowed)
			return
		}
		snap := h.homenet.Snapshot()
		var gb []map[string]any
		for _, d := range h.lanView() {
			if m, ok := d.(map[string]any); ok {
				gb = append(gb, m)
			}
		}
		var sm struct {
			Services []homenet.ServiceAt `json:"services"`
		}
		_ = atomicio.ReadJSONShared(h.abs(filepath.Join(".runtime", "service-map.json")), 1<<20, &sm)
		rows := homenet.Join(gb, snap.Clients, snap.Devices, sm.Services)
		out, _ := json.Marshal(map[string]any{"homenet_up": snap.Up, "rows": rows})
		txt := string(out)
		if h.config().Redact {
			txt = mcpserver.MaskMACs(txt)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(txt))
	})
	// Proposed changes: the panel lists them and the user approves or rejects. Only POSTs from the GUI reach the approver.
	mux.HandleFunc("/api/homenet/proposals", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "read-only", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		txt, err := h.homenet.Client().Call(ctx, "list_proposals", nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(txt))
	})
	mux.HandleFunc("/api/homenet/proposals/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/api/homenet/proposals/")
		id, verb, ok := strings.Cut(rest, "/")
		if !ok || (verb != "approve" && verb != "reject") {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 70*time.Second)
		defer cancel()
		txt, err := h.approver.Decide(ctx, id, verb == "approve")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		h.supervisorLog("proposal %s %sd by the user", id, verb)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(txt))
	})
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
