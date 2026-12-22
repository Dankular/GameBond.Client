package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"gamebond.local/nativeedge/homenet"
)

func TestNetstackToolsReadThePublishedViewAndRefuseAStaleOne(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/stack-view.json"
	now := time.Unix(1_800_000_000, 0)
	write := func(gen int64) {
		doc := map[string]any{"generated": gen,
			"arp":     map[string]any{"entries": []any{map[string]any{"ip": "10.78.0.100", "mac": "88:fc:a6:30:4f:08", "nic": "lan"}, map[string]any{"ip": "10.78.0.10", "mac": "c0:15:1b:b2:80:ac", "nic": "lan"}}, "conflicts": []any{}, "bridged": []any{map[string]any{"ip": "10.78.0.105"}}},
			"routes":  map[string]any{"forwarding": true},
			"devices": map[string]any{"devices": []any{map[string]any{"name": "PS5", "state": "online"}, map[string]any{"name": "Yoga", "state": "offline"}}, "counts": map[string]any{"online": 1}}}
		b, _ := json.Marshal(doc)
		os.WriteFile(path, b, 0o600)
	}
	write(now.Unix() - 3)
	tools := netstackTools(Sources{StackPath: path, Now: func() time.Time { return now }})
	run := func(name, args string) (any, error) {
		for _, tl := range tools {
			if tl.Name == name {
				return tl.Run(context.Background(), json.RawMessage(args))
			}
		}
		t.Fatal("no tool", name)
		return nil, nil
	}
	v, err := run("lan_arp", `{"match":"ps5"}`)
	if err != nil {
		t.Fatal(err)
	}
	if n := obj(v)["matching"]; n != 0 {
		t.Fatal("match is on address, MAC and nic, not names:", n)
	}
	v, _ = run("lan_arp", `{"match":"c0:15"}`)
	if obj(v)["matching"] != 1 || len(list(obj(v)["bridged"])) != 1 {
		t.Fatal(v)
	}
	if v, _ = run("lan_devices", `{"state":"offline"}`); len(list(obj(v)["devices"])) != 1 {
		t.Fatal("state filter:", v)
	}
	write(now.Unix() - 120)
	if _, err := run("lan_routes", `{}`); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatal("a stale view is refused:", err)
	}
	if got := netstackTools(Sources{}); got != nil {
		t.Fatal("no path, no tools")
	}
}

func TestAgentsCanProposeChangesButNoToolApprovesOne(t *testing.T) {
	tools := homenetTools(Sources{HomeNet: homenet.New(homenet.Config{}), ServiceMapPath: "x"})
	names := map[string]bool{}
	for _, tl := range tools {
		names[tl.Name] = true
		if strings.Contains(tl.Name, "approve") || strings.Contains(tl.Name, "reject") {
			t.Fatal("agents must not be able to decide a proposal:", tl.Name)
		}
	}
	if !names["homenet_propose_change"] || !names["homenet_proposals"] {
		t.Fatal("agents can propose and read proposals:", names)
	}
}
