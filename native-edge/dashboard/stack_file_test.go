package dashboard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func sampleStackDoc(generated int64) map[string]any {
	flow := func(proto, src, dst, mac string, up, down float64) map[string]any {
		return map[string]any{"proto": proto, "src": src, "dst": dst, "mac": mac, "state": "established", "bytes_up": up, "bytes_down": down, "nat_to": ""}
	}
	return map[string]any{
		"generated": generated, "seq": 7,
		"nics":    map[string]any{"nics": []any{map[string]any{"name": "bond"}}},
		"stats":   map[string]any{"ip": map[string]any{}},
		"routes":  map[string]any{"routes": []any{}},
		"nat":     map[string]any{"rules": []any{}},
		"dhcp":    map[string]any{"leases": []any{}},
		"arp":     map[string]any{"entries": []any{}},
		"segment": map[string]any{"segment_id": "home-lan"},
		"devices": map[string]any{"devices": []any{
			map[string]any{"mac": "02:11:22:33:44:55", "ip": "10.77.0.50", "bytes_up": 100, "bytes_down": 50},
			map[string]any{"mac": "9e:b8:14:e2:7d:98", "ip": "10.77.0.20", "bytes_up": 0, "bytes_down": 0},
		}},
		"flows": map[string]any{"truncated": false, "unavailable": []any{"scope"}, "top_talkers": []any{}, "flows": []any{
			flow("tcp", "10.77.0.50:50000", "1.1.1.1:443", "02:11:22:33:44:55", 10, 20),
			flow("udp", "10.77.0.20:5353", "8.8.8.8:53", "9e:b8:14:e2:7d:98", 1, 2),
			flow("icmp", "10.77.0.20", "8.8.8.8", "9e:b8:14:e2:7d:98", 5, 5),
			flow("tcp", "10.77.0.2:40000", "10.77.0.50:8080", "02:11:22:33:44:55", 3, 4),
		}},
		"device_details": map[string]any{
			"02:11:22:33:44:55": map[string]any{"mac": "02:11:22:33:44:55", "flows": 2, "flow_list": []any{}, "events": []any{}},
		},
	}
}

func writeDoc(t *testing.T, path string, doc any) {
	t.Helper()
	b, _ := json.Marshal(doc)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// fileStackAt returns a FileStack whose clock the test controls, so the 500 ms re-read window is never
// the reason a change is not seen.
func fileStackAt(path string, now *time.Time) *FileStack {
	f := NewFileStack(path)
	f.now = func() time.Time { return *now }
	return f
}

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestFileStackMissingCorruptPartial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stack-view.json")
	now := time.Now()
	f := fileStackAt(path, &now)
	m := asMap(t, f.NICs())
	if m["error"] != "stack view not published yet" || m["unavailable"] == nil {
		t.Fatalf("missing file: %v", m)
	}
	if _, ok := f.Device("aa:bb:cc:dd:ee:ff"); !ok {
		t.Fatal("unavailable device lookup must surface the unavailable document, not unknown")
	}
	now = now.Add(time.Second)
	os.WriteFile(path, []byte(`{"generated": 17000`), 0o644) // truncated write
	if m := asMap(t, f.Stats()); m["error"] != "stack view file is corrupt or incomplete" {
		t.Fatalf("corrupt: %v", m)
	}
	now = now.Add(time.Second)
	writeDoc(t, path, map[string]any{"seq": 1}) // valid JSON, no timestamp
	if m := asMap(t, f.Stats()); m["error"] != "stack view file is corrupt or incomplete" {
		t.Fatalf("no timestamp: %v", m)
	}
	now = now.Add(time.Second)
	writeDoc(t, path, map[string]any{"generated": now.Unix(), "nics": map[string]any{"nics": []any{}}})
	if m := asMap(t, f.NICs()); m["error"] != nil {
		t.Fatalf("partial doc must serve what it has: %v", m)
	}
	if m := asMap(t, f.DHCP()); m["error"] == nil {
		t.Fatalf("missing section must be unavailable: %v", m)
	}
}

func TestFileStackValidStaleAndCaching(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stack-view.json")
	now := time.Now()
	writeDoc(t, path, sampleStackDoc(now.Unix()))
	f := fileStackAt(path, &now)
	m := asMap(t, f.Segment())
	if m["segment_id"] != "home-lan" || m["stale"] != nil {
		t.Fatalf("fresh: %v", m)
	}
	// Within the re-read window a rewrite is not seen; after it, it is.
	doc := sampleStackDoc(now.Unix())
	doc["segment"] = map[string]any{"segment_id": "other"}
	writeDoc(t, path, doc)
	now = now.Add(100 * time.Millisecond)
	if asMap(t, f.Segment())["segment_id"] != "home-lan" {
		t.Fatal("re-read inside the 500 ms window")
	}
	now = now.Add(time.Second)
	if asMap(t, f.Segment())["segment_id"] != "other" {
		t.Fatal("changed file not re-read")
	}
	now = now.Add(30 * time.Second)
	m = asMap(t, f.Segment())
	if m["stale"] != true || m["age_seconds"].(float64) < 15 || m["segment_id"] != "other" {
		t.Fatalf("stale: %v", m)
	}
}

func TestFileStackFlowFilterParity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stack-view.json")
	now := time.Now()
	writeDoc(t, path, sampleStackDoc(now.Unix()))
	f := fileStackAt(path, &now)
	count := func(mac, proto string, port int) (int, map[string]any) {
		m := asMap(t, f.Flows(mac, proto, port))
		return len(m["flows"].([]any)), m
	}
	if n, _ := count("", "", 0); n != 4 {
		t.Fatalf("unfiltered %d", n)
	}
	if n, _ := count("", "tcp", 0); n != 2 {
		t.Fatalf("tcp %d", n)
	}
	if n, _ := count("", "ICMP", 0); n != 1 {
		t.Fatalf("icmp %d", n)
	}
	if n, _ := count("02:11:22:33:44:55", "", 0); n != 2 {
		t.Fatalf("mac %d", n)
	}
	if n, _ := count("", "", 8080); n != 1 { // either end
		t.Fatalf("port as destination %d", n)
	}
	if n, _ := count("", "", 40000); n != 1 { // source end
		t.Fatalf("port as source %d", n)
	}
	if n, _ := count("", "icmp", 53); n != 0 { // icmp has no ports
		t.Fatalf("icmp with port %d", n)
	}
	n, m := count("9e:b8:14:e2:7d:98", "udp", 53)
	if n != 1 || m["truncated"] != false || m["unavailable"] == nil {
		t.Fatalf("combined %d %v", n, m)
	}
	// Top talkers: bridged byte counts are added only when there is no proto/port filter.
	_, m = count("02:11:22:33:44:55", "", 0)
	tt := m["top_talkers"].([]any)
	if len(tt) == 0 {
		t.Fatalf("talkers %v", m)
	}
	first := tt[0].(map[string]any)
	if first["mac"] != "02:11:22:33:44:55" || first["bytes"].(float64) != 150 {
		t.Fatalf("top talker %v", first)
	}
	_, m = count("", "tcp", 0)
	for _, e := range m["top_talkers"].([]any) {
		row := e.(map[string]any)
		if row["ip"] == "10.77.0.50" && row["mac"] != "02:11:22:33:44:55" {
			t.Fatalf("talker mac not resolved from devices: %v", e)
		}
	}
}

func TestFileStackDevice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stack-view.json")
	now := time.Now()
	writeDoc(t, path, sampleStackDoc(now.Unix()))
	f := fileStackAt(path, &now)
	d, ok := f.Device("02:11:22:33:44:55")
	if !ok || asMap(t, d)["flows"].(float64) != 2 {
		t.Fatalf("known device: %v %v", d, ok)
	}
	if _, ok := f.Device("02:99:99:99:99:99"); ok {
		t.Fatal("unknown device must not be found")
	}
	if _, ok := f.Device("02:11:22:33:44:55"); !ok {
		t.Fatal("lookup must be repeatable")
	}
}

func TestFileStackHandlers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stack-view.json")
	f := NewFileStack(path)
	base, token := startStack(t, f)
	for _, p := range []string{"/api/stack/nics", "/api/stack/flows", "/api/l2/devices", "/api/l2/devices/02:11:22:33:44:55"} {
		if code, _ := stackDo(t, "GET", base, p, ""); code != 403 {
			t.Errorf("%s without token: %d", p, code)
		}
		code, body := stackDo(t, "GET", base, p, token)
		if code != 503 || body["error"] != "stack view not published yet" {
			t.Errorf("%s before publish: %d %v", p, code, body)
		}
	}
	writeDoc(t, path, sampleStackDoc(time.Now().Unix()))
	time.Sleep(stackFileRecheck + 100*time.Millisecond)
	for _, p := range []string{"/api/stack/nics", "/api/stack/stats", "/api/stack/routes", "/api/stack/nat", "/api/stack/flows", "/api/l2/devices", "/api/l2/dhcp", "/api/l2/arp", "/api/l2/segment", "/api/l2/devices/02:11:22:33:44:55"} {
		if code, body := stackDo(t, "GET", base, p, token); code != 200 || body["error"] != nil {
			t.Errorf("%s: %d %v", p, code, body)
		}
	}
	if code, body := stackDo(t, "GET", base, "/api/stack/flows?proto=tcp&port=443", token); code != 200 || len(body["flows"].([]any)) != 1 {
		t.Errorf("filtered flows: %d %v", code, body)
	}
	if code, _ := stackDo(t, "GET", base, "/api/l2/devices/02:99:99:99:99:99", token); code != 404 {
		t.Errorf("unknown device: %d", code)
	}
	if code, _ := stackDo(t, "GET", base, "/api/l2/devices/02:11:22:33:44:55", "wrong"); code != 403 {
		t.Errorf("wrong token: %d", code)
	}
}
