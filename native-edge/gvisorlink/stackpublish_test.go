package gvisorlink

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readDoc(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("published file is not valid JSON: %v", err)
	}
	return doc
}

func seqOf(doc map[string]json.RawMessage) int {
	var n int
	_ = json.Unmarshal(doc["seq"], &n)
	return n
}

func TestPublishWritesAtomicDocumentAndKeepsUpdating(t *testing.T) {
	l := viewLink(t, nil)
	v := l.View()
	path := filepath.Join(t.TempDir(), "sub", "stack-view.json")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { v.Publish(ctx, path, 40*time.Millisecond, nil); close(done) }()

	deadline := time.Now().Add(5 * time.Second)
	var first map[string]json.RawMessage
	for first == nil && time.Now().Before(deadline) {
		first = readDoc(t, path)
		time.Sleep(10 * time.Millisecond)
	}
	if first == nil {
		t.Fatal("no file published")
	}
	for _, k := range []string{"generated", "seq", "nics", "stats", "routes", "nat", "flows", "devices", "dhcp", "arp", "segment", "device_details"} {
		if _, ok := first[k]; !ok {
			t.Errorf("section %q missing", k)
		}
	}
	var details map[string]map[string]any
	if err := json.Unmarshal(first["device_details"], &details); err != nil {
		t.Fatal(err)
	}
	ps5, ok := details["02:11:22:33:44:55"]
	if !ok {
		t.Fatalf("reserved device has no detail: %v", details)
	}
	if _, isNum := ps5["flows"].(float64); !isNum {
		t.Errorf("detail flows must be the count: %v", ps5["flows"])
	}
	if _, isList := ps5["flow_list"].([]any); !isList {
		t.Errorf("detail flow_list must be a list: %v", ps5["flow_list"])
	}
	s0 := seqOf(first)
	for time.Now().Before(deadline) {
		if cur := readDoc(t, path); cur != nil && seqOf(cur) > s0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cur := readDoc(t, path); cur == nil || seqOf(cur) <= s0 {
		t.Fatal("the document was not updated")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Publish did not stop with the context")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestPublishWaitsForAnActiveLink(t *testing.T) {
	l := viewLink(t, nil)
	path := filepath.Join(t.TempDir(), "stack-view.json")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.View().Publish(ctx, path, 30*time.Millisecond, func() bool { return false })
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("published while the link was inactive")
	}
}

func TestDocumentDetailCapAndKeys(t *testing.T) {
	l := viewLink(t, nil)
	doc := l.View().Document(0)
	if len(doc.DeviceDetails) != 0 {
		t.Fatalf("cap 0 must publish no details: %d", len(doc.DeviceDetails))
	}
	doc = l.View().Document(MaxPublishedDevices)
	if len(doc.DeviceDetails) == 0 {
		t.Fatal("no details published")
	}
	for mac, d := range doc.DeviceDetails {
		if mac != strings.ToLower(mac) || d.MAC != mac {
			t.Errorf("detail key %q vs device %q", mac, d.MAC)
		}
		one, ok := l.View().Device(mac)
		if !ok || one.IP != d.IP || one.Kind != d.Kind {
			t.Errorf("detail %s differs from Device(): %+v vs %+v", mac, d, one)
		}
	}
}
