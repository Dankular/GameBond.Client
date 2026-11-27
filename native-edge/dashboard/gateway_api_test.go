package dashboard

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type gwEnv struct {
	t     *testing.T
	base  string
	token string
	dir   string // the gw directory
	mu    sync.Mutex
	cmds  []gwCommand
	stop  chan struct{}
	// handler decides the ack for a command; nil answers ok.
	handler func(c gwCommand) map[string]any
	silent  bool
}

func newGW(t *testing.T) *gwEnv {
	t.Helper()
	status := filepath.Join(t.TempDir(), "s.json")
	s, u, err := Start(Options{StatusPath: status, ConfigPath: filepath.Join(t.TempDir(), "c.json")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	p, _ := url.Parse(u)
	e := &gwEnv{t: t, base: "http://" + p.Host, token: p.Query().Get("t"), dir: filepath.Join(filepath.Dir(status), "gw"), stop: make(chan struct{})}
	os.MkdirAll(filepath.Join(e.dir, "ack"), 0o700)
	t.Cleanup(func() { close(e.stop) })
	return e
}

func (e *gwEnv) writeState(pending any, age time.Duration) {
	e.t.Helper()
	doc := map[string]any{"generated": time.Now().Add(-age).Unix(), "active_revision": 5, "confirmed_revision": 4, "pending": pending,
		"history": []any{map[string]any{"revision": 4, "at": 1, "actor": "dashboard", "note": "n", "state": "confirmed"}}}
	e.write("state.json", doc)
	old := time.Now().Add(-age)
	os.Chtimes(filepath.Join(e.dir, "state.json"), old, old)
}

func (e *gwEnv) write(name string, v any) {
	e.t.Helper()
	raw, _ := json.Marshal(v)
	p := filepath.Join(e.dir, name)
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// daemon is a tiny fake: it picks up gw/cmd/*.json, deletes them and writes the ack.
func (e *gwEnv) daemon() {
	go func() {
		for {
			select {
			case <-e.stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			if e.silent {
				continue
			}
			files, _ := filepath.Glob(filepath.Join(e.dir, "cmd", "*.json"))
			for _, f := range files {
				raw, err := os.ReadFile(f)
				if err != nil {
					continue
				}
				var c gwCommand
				if json.Unmarshal(raw, &c) != nil {
					continue
				}
				os.Remove(f)
				e.mu.Lock()
				e.cmds = append(e.cmds, c)
				e.mu.Unlock()
				ack := map[string]any{"id": c.ID, "ok": true, "state_revision": 6}
				if e.handler != nil {
					for k, v := range e.handler(c) {
						ack[k] = v
					}
				}
				b, _ := json.Marshal(ack)
				os.WriteFile(filepath.Join(e.dir, "ack", c.ID+".json"), b, 0o600)
			}
		}
	}()
}

func (e *gwEnv) lastCmd() gwCommand {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.cmds) == 0 {
		e.t.Fatal("no command reached the daemon")
	}
	return e.cmds[len(e.cmds)-1]
}

func (e *gwEnv) do(method, path string, body any, hdr map[string]string) (int, http.Header, []byte) {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	case string:
		rd = strings.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.base+path, rd)
	if e.token != "" {
		req.Header.Set("X-Token", e.token)
	}
	for k, v := range hdr {
		if v == "-" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, raw
}

func (e *gwEnv) doJSON(method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	code, _, raw := e.do(method, path, body, nil)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		e.t.Fatalf("%s %s: not JSON: %q", method, path, raw)
	}
	return code, out
}

var gwCfg = map[string]any{"version": 1, "dns": map[string]any{"local_domain": "lan"}}

func TestGatewayApplySuccessAndMailboxShape(t *testing.T) {
	e := newGW(t)
	e.writeState(nil, 0)
	e.daemon()
	code, out := e.doJSON("POST", "/api/gw/apply", map[string]any{"config": gwCfg, "note": "hello"})
	if code != 200 || out["ok"] != true {
		t.Fatalf("apply: %d %v", code, out)
	}
	c := e.lastCmd()
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(c.ID) || c.Action != "apply" || c.Actor != "dashboard" || c.Note != "hello" || c.ConfirmSeconds != 90 {
		t.Fatalf("command %+v", c)
	}
	if !bytes.Contains(c.Config, []byte("local_domain")) {
		t.Fatalf("config not forwarded: %s", c.Config)
	}
	if left, _ := filepath.Glob(filepath.Join(e.dir, "cmd", "*")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
	if code, _ := e.doJSON("POST", "/api/gw/import", map[string]any{"config": gwCfg, "confirm_seconds": 30}); code != 200 || e.lastCmd().ConfirmSeconds != 30 {
		t.Fatalf("import: %d %+v", code, e.lastCmd())
	}
}

func TestGatewayConfirmSecondsBounds(t *testing.T) {
	e := newGW(t)
	e.writeState(nil, 0)
	e.daemon()
	for _, n := range []int{0, 14, 601, -5} {
		code, _ := e.doJSON("POST", "/api/gw/apply", map[string]any{"config": gwCfg, "confirm_seconds": n})
		if code != 400 {
			t.Errorf("confirm_seconds=%d: %d", n, code)
		}
	}
	for _, n := range []int{15, 600} {
		if code, _ := e.doJSON("POST", "/api/gw/apply", map[string]any{"config": gwCfg, "confirm_seconds": n}); code != 200 {
			t.Errorf("confirm_seconds=%d: %d", n, code)
		}
	}
}

func TestGatewayValidationErrors(t *testing.T) {
	e := newGW(t)
	e.writeState(nil, 0)
	e.handler = func(c gwCommand) map[string]any {
		return map[string]any{"ok": false, "error": "validation failed", "errors": []any{map[string]any{"path": "firewall.rules[0].dest_port", "message": "port out of range"}}}
	}
	e.daemon()
	code, out := e.doJSON("POST", "/api/gw/apply", map[string]any{"config": gwCfg})
	errs, _ := out["errors"].([]any)
	if code != 400 || len(errs) != 1 || errs[0].(map[string]any)["path"] != "firewall.rules[0].dest_port" {
		t.Fatalf("apply: %d %v", code, out)
	}
	code, out = e.doJSON("POST", "/api/gw/validate", map[string]any{"config": gwCfg})
	if code != 200 || out["ok"] != false || len(out["errors"].([]any)) != 1 {
		t.Fatalf("validate: %d %v", code, out)
	}
	// strict decoding and shape checks
	for name, body := range map[string]any{"unknown field": `{"config":{},"bogus":1}`, "no config": `{"note":"x"}`, "array config": `{"config":[]}`, "garbage": `{`, "trailing": `{"config":{}} {}`} {
		if code, _ := e.doJSON("POST", "/api/gw/apply", body); code != 400 {
			t.Errorf("%s: %d", name, code)
		}
	}
}

func TestGatewayStaleConfirm(t *testing.T) {
	e := newGW(t)
	e.daemon()
	e.writeState(map[string]any{"revision": 7, "confirm_deadline": time.Now().Unix() + 60}, 0)
	if code, out := e.doJSON("POST", "/api/gw/confirm", map[string]any{"revision": 6}); code != 409 {
		t.Fatalf("stale: %d %v", code, out)
	}
	if code, _ := e.doJSON("POST", "/api/gw/confirm", map[string]any{"revision": 7}); code != 200 || e.lastCmd().Action != "confirm" || e.lastCmd().Revision != 7 {
		t.Fatalf("confirm: %+v", e.lastCmd())
	}
	// the daemon itself can also report staleness (a race after our pre-check)
	e.handler = func(c gwCommand) map[string]any { return map[string]any{"ok": false, "error": "stale revision"} }
	if code, _ := e.doJSON("POST", "/api/gw/confirm", map[string]any{"revision": 7}); code != 409 {
		t.Fatalf("daemon stale: %d", code)
	}
	if code, _ := e.doJSON("POST", "/api/gw/confirm", map[string]any{}); code != 400 {
		t.Fatalf("missing revision: %d", code)
	}
	if code, _ := e.doJSON("POST", "/api/gw/revert", map[string]any{}); code == 405 || code == 400 {
		t.Fatalf("revert: %d", code)
	}
}

func TestGatewayTimeoutRemovesCommand(t *testing.T) {
	old := gwAckTimeout
	gwAckTimeout = 300 * time.Millisecond
	defer func() { gwAckTimeout = old }()
	e := newGW(t)
	e.writeState(nil, 0)
	e.silent = true
	e.daemon()
	code, out := e.doJSON("POST", "/api/gw/apply", map[string]any{"config": gwCfg})
	if code != 504 || out["error"] != "daemon did not answer" {
		t.Fatalf("%d %v", code, out)
	}
	if left, _ := filepath.Glob(filepath.Join(e.dir, "cmd", "*")); len(left) != 0 {
		t.Fatalf("late command left in mailbox: %v", left)
	}
}

func TestGatewayState503(t *testing.T) {
	e := newGW(t)
	for _, p := range []string{"/api/gw/state", "/api/gw/config", "/api/gw/counters", "/api/gw/history"} {
		if code, out := e.doJSON("GET", p, nil); code != 503 || !strings.Contains(out["error"].(string), "not running") {
			t.Errorf("missing state %s: %d %v", p, code, out)
		}
	}
	e.writeState(nil, 20*time.Second)
	if code, _ := e.doJSON("GET", "/api/gw/state", nil); code != 503 {
		t.Errorf("old state: %d", code)
	}
	if code, _ := e.doJSON("POST", "/api/gw/apply", map[string]any{"config": gwCfg}); code != 503 {
		t.Errorf("apply with old state: %d", code)
	}
	e.writeState(nil, 0)
	if code, out := e.doJSON("GET", "/api/gw/state", nil); code != 200 || out["active_revision"].(float64) != 5 {
		t.Errorf("fresh: %d %v", code, out)
	}
}

func TestGatewayConfigAndDefaults(t *testing.T) {
	e := newGW(t)
	e.writeState(nil, 0)
	code, out := e.doJSON("GET", "/api/gw/config", nil)
	if code != 200 || out["config"] != nil || out["defaults_available"] != false || out["state"] == nil {
		t.Fatalf("none: %d %v", code, out)
	}
	e.write("defaults.json", map[string]any{"version": 1, "note": "defaults"})
	code, out = e.doJSON("GET", "/api/gw/config", nil)
	if out["defaults_available"] != true || out["config"].(map[string]any)["note"] != "defaults" {
		t.Fatalf("defaults: %d %v", code, out)
	}
	e.write("config.json", map[string]any{"version": 1, "revision": 4, "note": "confirmed"})
	_, out = e.doJSON("GET", "/api/gw/config", nil)
	if out["config"].(map[string]any)["note"] != "confirmed" || out["defaults_available"] != false {
		t.Fatalf("confirmed: %v", out)
	}
}

func TestGatewayAuthMethodAndOrigin(t *testing.T) {
	e := newGW(t)
	e.writeState(nil, 0)
	e.daemon()
	token := e.token
	e.token = ""
	for _, p := range []string{"/api/gw/state", "/api/gw/export", "/api/gw/audit", "/api/gw/history/4"} {
		if code, _, _ := e.do("GET", p, nil, nil); code != 403 {
			t.Errorf("no token %s: %d", p, code)
		}
	}
	if code, _, _ := e.do("POST", "/api/gw/apply", map[string]any{"config": gwCfg}, nil); code != 403 {
		t.Errorf("no token POST: %d", code)
	}
	e.token = token
	if code, _, _ := e.do("GET", "/api/gw/apply", nil, nil); code != 405 {
		t.Errorf("GET apply: %d", code)
	}
	if code, _, _ := e.do("POST", "/api/gw/state", "{}", nil); code != 405 {
		t.Errorf("POST state: %d", code)
	}
	host := strings.TrimPrefix(e.base, "http://")
	body := map[string]any{"config": gwCfg}
	for _, h := range []map[string]string{{"Origin": "http://evil.example"}, {"Origin": "null"}, {"Referer": "http://127.0.0.1:1/x"}, {"Origin": "http://localhost:" + strings.Split(host, ":")[1]}} {
		if code, _, _ := e.do("POST", "/api/gw/apply", body, h); code != 403 {
			t.Errorf("origin %v: %d", h, code)
		}
	}
	for _, h := range []map[string]string{{"Origin": e.base}, {"Referer": e.base + "/widget"}, nil} {
		if code, _, _ := e.do("POST", "/api/gw/apply", body, h); code != 200 {
			t.Errorf("same origin %v: %d", h, code)
		}
	}
	if code, _, _ := e.do("GET", "/api/gw/state", nil, map[string]string{"Origin": "http://evil.example"}); code != 403 {
		t.Errorf("GET cross-origin: %d", code)
	}
}

func TestGatewayOversizeBody(t *testing.T) {
	e := newGW(t)
	e.writeState(nil, 0)
	e.daemon()
	big := `{"config":{"note":"` + strings.Repeat("a", 1<<20) + `"}}`
	if code, _, _ := e.do("POST", "/api/gw/apply", big, nil); code != 413 {
		t.Fatalf("oversize: %d", code)
	}
	e.mu.Lock()
	n := len(e.cmds)
	e.mu.Unlock()
	if n != 0 {
		t.Fatal("oversize body reached the daemon")
	}
}

func TestGatewayHistoryRevisionIsDigitsOnly(t *testing.T) {
	e := newGW(t)
	e.writeState(nil, 0)
	e.write("history/1795600000000.json", map[string]any{"revision": 1795600000000, "config": gwCfg})
	secret := filepath.Join(filepath.Dir(e.dir), "secret.json")
	os.WriteFile(secret, []byte(`{"secret":true}`), 0o600)
	if code, out := e.doJSON("GET", "/api/gw/history/1795600000000", nil); code != 200 || out["revision"].(float64) != 1795600000000 {
		t.Fatalf("ok: %d %v", code, out)
	}
	if code, _ := e.doJSON("GET", "/api/gw/history/42", nil); code != 404 {
		t.Fatalf("unknown: %d", code)
	}
	for _, bad := range []string{"..%2fsecret", "..%5c..%5csecret", "%2e%2e/secret", "12a", "1.json", "-1", "..", "%00", "123456789012345678901234"} {
		code, _, raw := e.do("GET", "/api/gw/history/"+bad, nil, nil)
		if code == 200 || bytes.Contains(raw, []byte("secret")) {
			t.Errorf("%q: %d %s", bad, code, raw)
		}
	}
	code, out := e.doJSON("GET", "/api/gw/history", nil)
	if code != 200 || len(out["history"].([]any)) != 1 {
		t.Fatalf("history: %d %v", code, out)
	}
}

func TestGatewayAuditTail(t *testing.T) {
	e := newGW(t)
	var sb strings.Builder
	for i := 1; i <= 250; i++ {
		sb.WriteString(`{"at":` + strconv.Itoa(i) + `,"action":"apply","ok":true}` + "\n")
		if i == 100 {
			sb.WriteString("not json\n\n")
		}
	}
	os.MkdirAll(e.dir, 0o700)
	os.WriteFile(filepath.Join(e.dir, "audit.jsonl"), []byte(sb.String()), 0o600)
	_, out := e.doJSON("GET", "/api/gw/audit", nil)
	ents := out["entries"].([]any)
	if len(ents) != 100 || ents[0].(map[string]any)["at"].(float64) != 250 || ents[99].(map[string]any)["at"].(float64) != 151 {
		t.Fatalf("default tail: %d first=%v", len(ents), ents[0])
	}
	_, out = e.doJSON("GET", "/api/gw/audit?limit=3", nil)
	if ents = out["entries"].([]any); len(ents) != 3 || ents[2].(map[string]any)["at"].(float64) != 248 {
		t.Fatalf("limit 3: %v", ents)
	}
	for _, l := range []string{"0", "x", "100000"} {
		if code, _ := e.doJSON("GET", "/api/gw/audit?limit="+l, nil); code != 400 {
			t.Errorf("limit=%s: %d", l, code)
		}
	}
	os.Remove(filepath.Join(e.dir, "audit.jsonl"))
	if code, out := e.doJSON("GET", "/api/gw/audit", nil); code != 200 || len(out["entries"].([]any)) != 0 {
		t.Fatalf("no file: %d %v", code, out)
	}
}

func TestGatewayExportHeaders(t *testing.T) {
	e := newGW(t)
	if code, _, _ := e.do("GET", "/api/gw/export", nil, nil); code != 404 {
		t.Fatalf("none: %d", code)
	}
	e.write("config.json", map[string]any{"version": 1, "revision": 1795600000000})
	code, h, raw := e.do("GET", "/api/gw/export", nil, nil)
	if code != 200 || h.Get("Content-Disposition") != `attachment; filename="gateway-config-1795600000000.json"` || h.Get("Content-Type") != "application/json" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", code, h)
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc["version"].(float64) != 1 {
		t.Fatalf("body %s", raw)
	}
}

func TestGatewayCountersAndDiff(t *testing.T) {
	e := newGW(t)
	e.writeState(nil, 0)
	e.daemon()
	if code, out := e.doJSON("GET", "/api/gw/counters", nil); code != 200 || out["rules"] == nil {
		t.Fatalf("empty counters: %d %v", code, out)
	}
	e.write("counters.json", map[string]any{"generated": 1, "rules": map[string]any{"r1": map[string]any{"packets": 3, "bytes": 9}}})
	if _, out := e.doJSON("GET", "/api/gw/counters", nil); out["rules"].(map[string]any)["r1"] == nil {
		t.Fatalf("counters: %v", out)
	}
	e.handler = func(c gwCommand) map[string]any {
		return map[string]any{"changes": []any{map[string]any{"path": "dns.local_domain", "op": "change", "before": "a", "after": "b"}}}
	}
	code, out := e.doJSON("POST", "/api/gw/diff", map[string]any{"config": gwCfg})
	if ch, _ := out["changes"].([]any); code != 200 || len(ch) != 1 {
		t.Fatalf("diff: %d %v", code, out)
	}
}
