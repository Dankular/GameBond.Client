package dashboard

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gamebond.local/nativeedge/atomicio"
)

// HTTP API for gateway-config (docs/gateway-config.md sections 3 and 5). The tray never touches the
// stack: it reads the daemon's published files under <runtime dir>/gw and writes command files that
// the daemon answers with an ack file.
const (
	gwBodyLimit    = 1 << 20
	gwFileLimit    = 16 << 20
	gwStateMaxAge  = 15 * time.Second
	gwConfirmMin   = 15
	gwConfirmMax   = 600
	gwConfirmDef   = 90
	gwNoteMax      = 512
	gwAuditDefault = 100
	gwAuditMax     = 1000
	gwAuditTail    = 8 << 20
)

var (
	gwAckTimeout = 15 * time.Second // var so tests can shorten it
	gwDigits     = regexp.MustCompile(`^[0-9]{1,19}$`)
	gwStaleWords = regexp.MustCompile(`(?i)stale|no pending|not pending|nothing pending|mismatch`)
)

func (s *Server) registerGatewayAPI(mux *http.ServeMux) {
	get := func(f http.HandlerFunc) http.HandlerFunc { return s.gwGuard(http.MethodGet, f) }
	mux.HandleFunc("/api/gw/config", get(s.gwConfig))
	mux.HandleFunc("/api/gw/state", get(s.gwState))
	mux.HandleFunc("/api/gw/counters", get(s.gwCounters))
	mux.HandleFunc("/api/gw/history", get(s.gwHistory))
	mux.HandleFunc("/api/gw/history/", get(s.gwHistoryDoc))
	mux.HandleFunc("/api/gw/audit", get(s.gwAudit))
	mux.HandleFunc("/api/gw/export", get(s.gwExport))
	for _, a := range []string{"validate", "diff", "apply", "confirm", "revert", "restore", "import"} {
		action := a
		mux.HandleFunc("/api/gw/"+action, s.gwGuard(http.MethodPost, func(w http.ResponseWriter, r *http.Request) { s.gwWrite(w, r, action) }))
	}
}

// gwGuard adds method and same-origin checks on top of the token guard.
func (s *Server) gwGuard(method string, h http.HandlerFunc) http.HandlerFunc {
	return s.guard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			reply(w, 405, map[string]any{"error": method + " only"})
			return
		}
		if !sameOrigin(r) {
			reply(w, 403, map[string]any{"error": "cross-origin request refused"})
			return
		}
		h(w, r)
	})
}

// sameOrigin refuses a request whose Origin or Referer names another host than the one it was sent to.
// Requests without either header (curl, the tray itself) are left to the token check.
func sameOrigin(r *http.Request) bool {
	for _, name := range []string{"Origin", "Referer"} {
		v := r.Header.Get(name)
		if v == "" {
			continue
		}
		u, err := url.Parse(v)
		if err != nil || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

func (s *Server) gwDir() string {
	if s.o.StatusPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.o.StatusPath), "gw")
}

func gwReadJSON(path string) (json.RawMessage, error) {
	raw, err := atomicio.ReadBytesShared(path, gwFileLimit)
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimSpace(raw)
	if !json.Valid(raw) {
		return nil, errors.New("not valid JSON: " + filepath.Base(path))
	}
	return raw, nil
}

// gwStateDoc returns the daemon's state document, or writes the 503 itself and returns false.
func (s *Server) gwStateDoc(w http.ResponseWriter) (json.RawMessage, map[string]any, bool) {
	down := func() (json.RawMessage, map[string]any, bool) {
		reply(w, 503, map[string]any{"error": "client daemon not running or too old"})
		return nil, nil, false
	}
	dir := s.gwDir()
	if dir == "" {
		return down()
	}
	p := filepath.Join(dir, "state.json")
	fi, err := os.Stat(p)
	if err != nil {
		return down()
	}
	raw, err := gwReadJSON(p)
	if err != nil {
		return down()
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return down()
	}
	fresh := fi.ModTime()
	if g, ok := doc["generated"].(float64); ok && g > 0 {
		if t := time.Unix(int64(g), 0); t.After(fresh) {
			fresh = t
		}
	}
	if time.Since(fresh) > gwStateMaxAge {
		return down()
	}
	return raw, doc, true
}

func (s *Server) gwState(w http.ResponseWriter, r *http.Request) {
	if raw, _, ok := s.gwStateDoc(w); ok {
		gwRaw(w, 200, raw)
	}
}

func (s *Server) gwCounters(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.gwStateDoc(w); !ok {
		return
	}
	raw, err := gwReadJSON(filepath.Join(s.gwDir(), "counters.json"))
	if err != nil {
		reply(w, 200, map[string]any{"generated": 0, "rules": map[string]any{}, "port_forwards": map[string]any{}, "nat": map[string]any{}})
		return
	}
	gwRaw(w, 200, raw)
}

func (s *Server) gwConfig(w http.ResponseWriter, r *http.Request) {
	state, _, ok := s.gwStateDoc(w)
	if !ok {
		return
	}
	dir := s.gwDir()
	if cfg, err := gwReadJSON(filepath.Join(dir, "config.json")); err == nil {
		reply(w, 200, map[string]any{"config": cfg, "state": state, "defaults_available": false, "source": "confirmed"})
		return
	}
	if cfg, err := gwReadJSON(filepath.Join(dir, "defaults.json")); err == nil {
		reply(w, 200, map[string]any{"config": cfg, "state": state, "defaults_available": true, "source": "defaults"})
		return
	}
	reply(w, 200, map[string]any{"config": nil, "state": state, "defaults_available": false, "source": "none"})
}

func (s *Server) gwHistory(w http.ResponseWriter, r *http.Request) {
	_, doc, ok := s.gwStateDoc(w)
	if !ok {
		return
	}
	h := doc["history"]
	if h == nil {
		h = []any{}
	}
	reply(w, 200, map[string]any{"history": h})
}

func (s *Server) gwHistoryDoc(w http.ResponseWriter, r *http.Request) {
	rev := strings.TrimPrefix(r.URL.Path, "/api/gw/history/")
	if !gwDigits.MatchString(rev) {
		reply(w, 400, map[string]any{"error": "revision must be digits only"})
		return
	}
	dir := s.gwDir()
	if dir == "" {
		reply(w, 404, map[string]any{"error": "unknown revision"})
		return
	}
	raw, err := gwReadJSON(filepath.Join(dir, "history", rev+".json"))
	if err != nil {
		reply(w, 404, map[string]any{"error": "unknown revision"})
		return
	}
	gwRaw(w, 200, raw)
}

func (s *Server) gwAudit(w http.ResponseWriter, r *http.Request) {
	limit := gwAuditDefault
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > gwAuditMax {
			reply(w, 400, map[string]any{"error": "limit must be 1-" + strconv.Itoa(gwAuditMax)})
			return
		}
		limit = n
	}
	entries := []json.RawMessage{}
	dir := s.gwDir()
	if dir != "" {
		if f, err := os.Open(filepath.Join(dir, "audit.jsonl")); err == nil {
			defer f.Close()
			size, _ := f.Seek(0, io.SeekEnd)
			start := int64(0)
			if size > gwAuditTail {
				start = size - gwAuditTail
			}
			buf := make([]byte, size-start)
			if _, err := f.ReadAt(buf, start); err == nil || errors.Is(err, io.EOF) {
				lines := bytes.Split(buf, []byte("\n"))
				if start > 0 && len(lines) > 0 {
					lines = lines[1:] // first line is cut
				}
				for i := len(lines) - 1; i >= 0 && len(entries) < limit; i-- { // newest first
					ln := bytes.TrimSpace(lines[i])
					if len(ln) > 0 && json.Valid(ln) {
						entries = append(entries, json.RawMessage(append([]byte(nil), ln...)))
					}
				}
			}
		}
	}
	reply(w, 200, map[string]any{"entries": entries})
}

func (s *Server) gwExport(w http.ResponseWriter, r *http.Request) {
	dir := s.gwDir()
	var raw json.RawMessage
	var err error = os.ErrNotExist
	if dir != "" {
		raw, err = gwReadJSON(filepath.Join(dir, "config.json"))
	}
	if err != nil {
		reply(w, 404, map[string]any{"error": "no confirmed configuration to export"})
		return
	}
	var head struct {
		Revision int64 `json:"revision"`
	}
	json.Unmarshal(raw, &head)
	name := "gateway-config.json"
	if head.Revision > 0 {
		name = "gateway-config-" + strconv.FormatInt(head.Revision, 10) + ".json"
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	var pretty bytes.Buffer
	if json.Indent(&pretty, raw, "", "  ") == nil {
		raw = pretty.Bytes()
	}
	gwRaw(w, 200, raw)
}

func gwRaw(w http.ResponseWriter, code int, raw []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	w.Write(raw)
}

// ---- writes ----

type gwRequest struct {
	Config         json.RawMessage `json:"config"`
	Note           string          `json:"note"`
	ConfirmSeconds *int            `json:"confirm_seconds"`
	Revision       int64           `json:"revision"`
}

type gwError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

type gwAck struct {
	ID            string            `json:"id"`
	OK            bool              `json:"ok"`
	Error         string            `json:"error"`
	Errors        []gwError         `json:"errors"`
	Code          string            `json:"code"`
	Changes       []json.RawMessage `json:"changes"`
	StateRevision int64             `json:"state_revision"`
}

type gwCommand struct {
	ID             string          `json:"id"`
	Action         string          `json:"action"`
	Actor          string          `json:"actor"`
	Config         json.RawMessage `json:"config"`
	Revision       int64           `json:"revision"`
	Note           string          `json:"note"`
	ConfirmSeconds int             `json:"confirm_seconds"`
}

func (s *Server) gwWrite(w http.ResponseWriter, r *http.Request, action string) {
	r.Body = http.MaxBytesReader(w, r.Body, gwBodyLimit)
	var req gwRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			reply(w, 413, map[string]any{"error": "request body larger than 1 MiB"})
			return
		}
		if err == io.EOF && (action == "revert") { // empty body is fine for revert
			err = nil
		} else {
			reply(w, 400, map[string]any{"error": "invalid JSON: " + err.Error()})
			return
		}
	} else if dec.More() {
		reply(w, 400, map[string]any{"error": "invalid JSON: trailing data"})
		return
	}
	cmd := gwCommand{Action: action, Actor: "dashboard", Revision: req.Revision}
	if action == "import" {
		cmd.Action = "apply"
	}
	switch action {
	case "validate", "diff", "apply", "import":
		if c := bytes.TrimSpace(req.Config); len(c) == 0 || c[0] != '{' {
			reply(w, 400, map[string]any{"error": "config must be a JSON object"})
			return
		}
		cmd.Config = req.Config
	case "confirm", "restore":
		if req.Revision <= 0 {
			reply(w, 400, map[string]any{"error": "revision is required"})
			return
		}
	}
	if len(req.Note) > gwNoteMax {
		reply(w, 400, map[string]any{"error": "note is longer than " + strconv.Itoa(gwNoteMax) + " bytes"})
		return
	}
	cmd.Note = req.Note
	switch action {
	case "apply", "import", "restore":
		secs := gwConfirmDef
		if req.ConfirmSeconds != nil {
			secs = *req.ConfirmSeconds
		}
		if secs < gwConfirmMin || secs > gwConfirmMax {
			reply(w, 400, map[string]any{"error": fmt.Sprintf("confirm_seconds must be %d-%d", gwConfirmMin, gwConfirmMax)})
			return
		}
		cmd.ConfirmSeconds = secs
	}
	_, state, ok := s.gwStateDoc(w)
	if !ok {
		return
	}
	if action == "confirm" {
		p, _ := state["pending"].(map[string]any)
		if rev, _ := p["revision"].(float64); p == nil || int64(rev) != req.Revision {
			reply(w, 409, map[string]any{"error": "stale revision: that change is no longer pending"})
			return
		}
	}
	ack, code, err := s.gwSend(cmd)
	if err != nil {
		reply(w, code, map[string]any{"error": err.Error()})
		return
	}
	switch {
	case action == "validate":
		errs := ack.Errors
		if errs == nil {
			errs = []gwError{}
		}
		reply(w, 200, map[string]any{"ok": ack.OK && len(errs) == 0, "errors": errs, "error": ack.Error})
	case ack.OK && action == "diff":
		ch := ack.Changes
		if ch == nil {
			ch = []json.RawMessage{}
		}
		reply(w, 200, map[string]any{"changes": ch})
	case ack.OK:
		reply(w, 200, ack)
	case len(ack.Errors) > 0:
		msg := ack.Error
		if msg == "" {
			msg = "validation failed"
		}
		reply(w, 400, map[string]any{"error": msg, "errors": ack.Errors})
	case ack.Code == "stale_revision" || ack.Code == "no_pending" || (ack.Code == "" && gwStaleWords.MatchString(ack.Error)):
		reply(w, 409, map[string]any{"error": ack.Error})
	default:
		msg := ack.Error
		if msg == "" {
			msg = action + " failed"
		}
		reply(w, 500, map[string]any{"error": msg})
	}
}

// gwSend drops a command into the mailbox and waits for the daemon's ack. The int is the HTTP status
// to use when the error is non-nil.
func (s *Server) gwSend(cmd gwCommand) (*gwAck, int, error) {
	dir := s.gwDir()
	if dir == "" {
		return nil, 503, errors.New("client daemon not running or too old")
	}
	var idb [8]byte
	if _, err := rand.Read(idb[:]); err != nil {
		return nil, 500, err
	}
	cmd.ID = hex.EncodeToString(idb[:])
	body, err := json.Marshal(cmd)
	if err != nil {
		return nil, 500, err
	}
	cmdDir := filepath.Join(dir, "cmd")
	if err := os.MkdirAll(cmdDir, 0o700); err != nil {
		return nil, 500, errors.New("cannot create command directory")
	}
	tmp := filepath.Join(cmdDir, "."+cmd.ID+".tmp")
	final := filepath.Join(cmdDir, cmd.ID+".json")
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return nil, 500, errors.New("cannot write command")
	}
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return nil, 500, errors.New("cannot publish command")
	}
	ackPath := filepath.Join(dir, "ack", cmd.ID+".json")
	deadline := time.Now().Add(gwAckTimeout)
	wait := 25 * time.Millisecond
	for {
		raw, err := atomicio.ReadBytesShared(ackPath, gwFileLimit)
		if err == nil {
			var ack gwAck
			if json.Unmarshal(raw, &ack) == nil {
				os.Remove(ackPath)
				return &ack, 0, nil
			}
		}
		if !time.Now().Before(deadline) {
			os.Remove(final) // a late daemon must not apply a change the user was told failed
			return nil, 504, errors.New("daemon did not answer")
		}
		time.Sleep(wait)
		if wait *= 2; wait > 250*time.Millisecond {
			wait = 250 * time.Millisecond
		}
	}
}
