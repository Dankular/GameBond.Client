package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Handler serves the sidebar's endpoints under /api/assistant/. The caller wraps it with the dashboard's token check.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/assistant/status", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, s.Status()) })
	mux.HandleFunc("/api/assistant/brief", func(w http.ResponseWriter, r *http.Request) {
		if s.brief == nil {
			writeJSON(w, map[string]any{})
			return
		}
		writeJSON(w, s.brief())
	})
	mux.HandleFunc("/api/assistant/series", func(w http.ResponseWriter, r *http.Request) {
		minutes, _ := strconv.Atoi(r.URL.Query().Get("minutes"))
		if s.series == nil || minutes < 1 || minutes > 360 {
			http.Error(w, "no such series", http.StatusNotFound)
			return
		}
		pts, err := s.series(r.URL.Query().Get("metric"), minutes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, pts)
	})
	mux.HandleFunc("/api/assistant/chat", s.chat)
	mux.HandleFunc("/api/assistant/stream", s.stream)
	mux.HandleFunc("/api/assistant/posts", func(w http.ResponseWriter, r *http.Request) {
		since, _ := strconv.ParseUint(r.URL.Query().Get("since"), 10, 64)
		writeJSON(w, s.hub.Since(since))
	})
	mux.HandleFunc("/api/assistant/reset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		s.Reset()
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/assistant/proactive", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var p struct {
			On bool `json:"on"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&p) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s.SetProactive(p.On)
		writeJSON(w, s.Status())
	})
	mux.HandleFunc("/api/assistant/followup/cancel", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseUint(r.URL.Query().Get("id"), 10, 64)
		if r.Method != http.MethodPost || !s.sched.Cancel(id) {
			http.Error(w, "no such follow-up", http.StatusNotFound)
			return
		}
		writeJSON(w, s.Status())
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// sse prepares a server-sent-event response. The server's write timeout is lifted for it: an answer can take minutes.
func sse(w http.ResponseWriter) (func(event string, v any), bool) {
	fl, ok := w.(http.Flusher)
	if !ok {
		return nil, false
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fl.Flush()
	return func(event string, v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		fl.Flush()
	}, true
}

func (s *Service) chat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Question string `json:"question"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	send, ok := sse(w)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	err := s.Chat(ctx, req.Question, func(e Event) { send("step", e) })
	if err != nil {
		send("step", Event{Type: "error", Error: err.Error()})
	}
	send("step", Event{Type: "done"})
}

// stream pushes posts as they appear. A reconnecting page passes the last id it saw and gets what it missed.
func (s *Service) stream(w http.ResponseWriter, r *http.Request) {
	send, ok := sse(w)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	last, _ := strconv.ParseUint(r.URL.Query().Get("since"), 10, 64)
	ch, cancel := s.hub.Subscribe()
	defer cancel()
	for _, p := range s.hub.Since(last) {
		send("post", p)
		last = p.ID
	}
	beat := time.NewTicker(20 * time.Second)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case p := <-ch:
			if p.ID > last {
				send("post", p)
				last = p.ID
			}
		case <-beat.C:
			send("ping", map[string]int64{"t": time.Now().Unix()})
		}
	}
}
