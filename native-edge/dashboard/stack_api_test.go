package dashboard

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type fakeStack struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeStack) note(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}
func (f *fakeStack) NICs() any    { f.note("nics"); return map[string]any{"nics": []any{}} }
func (f *fakeStack) Stats() any   { f.note("stats"); return map[string]any{"ip": map[string]any{}} }
func (f *fakeStack) Routes() any  { f.note("routes"); return map[string]any{"routes": []any{}} }
func (f *fakeStack) NAT() any     { f.note("nat"); return map[string]any{"rules": []any{}} }
func (f *fakeStack) Devices() any { f.note("devices"); return map[string]any{"devices": []any{}} }
func (f *fakeStack) DHCP() any    { f.note("dhcp"); return map[string]any{"leases": []any{}} }
func (f *fakeStack) ARP() any     { f.note("arp"); return map[string]any{"entries": []any{}} }
func (f *fakeStack) Segment() any { f.note("segment"); return map[string]any{"segment_id": "home-lan"} }
func (f *fakeStack) Flows(mac, proto string, port int) any {
	f.note("flows:" + mac + "|" + proto + "|" + itoaPort(port))
	return map[string]any{"flows": []any{}}
}
func (f *fakeStack) Device(mac string) (any, bool) {
	f.note("device:" + mac)
	if mac == "aa:bb:cc:dd:ee:ff" {
		return map[string]any{"mac": mac, "flows": []any{}, "events": []any{}}, true
	}
	return nil, false
}

func itoaPort(p int) string { return strconv.Itoa(p) }

func startStack(t *testing.T, src StackSource) (base, token string) {
	t.Helper()
	s, u, err := Start(Options{StatusPath: t.TempDir() + "/s.json", ConfigPath: t.TempDir() + "/c.json", Stack: src})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	parsed, _ := url.Parse(u)
	return "http://" + parsed.Host, parsed.Query().Get("t")
}

func stackDo(t *testing.T, method, base, path, token string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, base+path, nil)
	if token != "" {
		req.Header.Set("X-Token", token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s %s: not a JSON object: %q", method, path, raw)
	}
	return res.StatusCode, out
}

var stackPaths = []string{"/api/stack/nics", "/api/stack/stats", "/api/stack/routes", "/api/stack/nat", "/api/stack/flows",
	"/api/l2/devices", "/api/l2/devices/aa:bb:cc:dd:ee:ff", "/api/l2/dhcp", "/api/l2/arp", "/api/l2/segment", "/api/stack/capture"}

func TestStackEndpointsNeedTheToken(t *testing.T) {
	f := &fakeStack{}
	base, token := startStack(t, f)
	for _, p := range stackPaths {
		if code, _ := stackDo(t, "GET", base, p, ""); code != 403 {
			t.Errorf("%s without token: %d", p, code)
		}
		if code, _ := stackDo(t, "GET", base, p, "wrong"); code != 403 {
			t.Errorf("%s with wrong token: %d", p, code)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("an unauthorised request reached the stack: %v", f.calls)
	}
	for _, p := range stackPaths[:len(stackPaths)-1] {
		if code, body := stackDo(t, "GET", base, p, token); code != 200 || body == nil {
			t.Errorf("%s with token: %d %v", p, code, body)
		}
	}
}

func TestStackEndpointsAreGETOnly(t *testing.T) {
	f := &fakeStack{}
	base, token := startStack(t, f)
	for _, p := range stackPaths[:len(stackPaths)-1] {
		for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
			if code, body := stackDo(t, m, base, p, token); code != 405 || body["error"] == nil {
				t.Errorf("%s %s: %d %v", m, p, code, body)
			}
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a non-GET request reached the stack: %v", f.calls)
	}
}

func TestCaptureIsNotImplemented(t *testing.T) {
	base, token := startStack(t, &fakeStack{})
	for _, m := range []string{"GET", "POST", "DELETE"} {
		if code, body := stackDo(t, m, base, "/api/stack/capture", token); code != 501 || body["error"] != "not implemented" {
			t.Errorf("%s: %d %v", m, code, body)
		}
	}
}

func TestDeviceMACValidation(t *testing.T) {
	f := &fakeStack{}
	base, token := startStack(t, f)
	for _, bad := range []string{"", "nothex", "aa:bb:cc:dd:ee", "aa:bb:cc:dd:ee:ff:00:11", "aa:bb:cc:dd:ee:gg", "aa-bb-cc-dd-ee-ff-00-11-22-33-44-55-66-77-88-99-aa-bb-cc-dd"} {
		if code, body := stackDo(t, "GET", base, "/api/l2/devices/"+url.PathEscape(bad), token); code != 400 || body["error"] == nil {
			t.Errorf("%q: %d %v", bad, code, body)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a bad MAC reached the stack: %v", f.calls)
	}
	// Upper case and dashes are normalised before the lookup.
	if code, body := stackDo(t, "GET", base, "/api/l2/devices/AA-BB-CC-DD-EE-FF", token); code != 200 || body["mac"] != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("normalised: %d %v", code, body)
	}
	if code, _ := stackDo(t, "GET", base, "/api/l2/devices/02:00:00:00:00:01", token); code != 404 {
		t.Fatalf("unknown device: %d", code)
	}
}

func TestFlowQueryBoundsAndPassThrough(t *testing.T) {
	f := &fakeStack{}
	base, token := startStack(t, f)
	for _, bad := range []string{"?mac=zz", "?mac=aa:bb:cc:dd:ee", "?proto=gre", "?proto=tcp%20", "?port=0", "?port=65536", "?port=-1", "?port=http", "?port=99999999999999999999"} {
		if code, body := stackDo(t, "GET", base, "/api/stack/flows"+bad, token); code != 400 || body["error"] == nil {
			t.Errorf("%s: %d %v", bad, code, body)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a bad query reached the stack: %v", f.calls)
	}
	if code, _ := stackDo(t, "GET", base, "/api/stack/flows?mac=AA:BB:CC:DD:EE:FF&proto=TCP&port=443", token); code != 200 {
		t.Fatal(code)
	}
	if code, _ := stackDo(t, "GET", base, "/api/stack/flows?port=65535", token); code != 200 {
		t.Fatal(code)
	}
	if got := strings.Join(f.calls, ","); got != "flows:aa:bb:cc:dd:ee:ff|tcp|443,flows:||65535" {
		t.Fatalf("calls: %s", got)
	}
}

func TestStackEndpointsWithoutASourceAre503(t *testing.T) {
	base, token := startStack(t, nil)
	for _, p := range stackPaths[:len(stackPaths)-1] {
		if p == "/api/l2/devices/aa:bb:cc:dd:ee:ff" {
			continue
		}
		if code, body := stackDo(t, "GET", base, p, token); code != 503 || body["error"] == nil {
			t.Errorf("%s: %d %v", p, code, body)
		}
	}
	if code, _ := stackDo(t, "GET", base, "/api/l2/devices/aa:bb:cc:dd:ee:ff", token); code != 503 {
		t.Fatalf("device: %d", code)
	}
}
