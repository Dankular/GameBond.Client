package main

import (
	"encoding/json"
	"io"
	"net/netip"
	"strings"
	"testing"
	"time"

	"gamebond.local/nativeedge/client"
	"gamebond.local/nativeedge/linkpolicy"
	"gamebond.local/nativeedge/stackio"
	"github.com/Dankular/GameBond.Core/bond"
)

const threeLineConfig = `{
 "interface_indices":[11,12,0],
 "interface_names":["Ethernet","Phone hotspot","Starlink"],
 "link_policies":{
  "11":{"role":"primary","groups":[0]},
  "12":{"role":"primary","groups":[0],"upload_mbps":30,"download_mbps":60,"note":"metered"},
  "2":{"role":"backup","upload_mbps":20,"download_mbps":80,"note":"slow, unmetered","groups":[1],"always_copy":true}
 },
 "gameplay_groups":[0,1],"bulk_groups":[0]}`

func parseLines(t *testing.T, raw string) fileConfig {
	t.Helper()
	var cfg fileConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestThreeLinePolicyAndGroupsReachClientConfig(t *testing.T) {
	cfg := parseLines(t, threeLineConfig)
	// The third slot has no pinned index, so its policy key is the slot number.
	if policyKey(cfg, 0) != "11" || policyKey(cfg, 1) != "12" || policyKey(cfg, 2) != "2" {
		t.Fatal(policyKey(cfg, 0), policyKey(cfg, 1), policyKey(cfg, 2))
	}
	g, err := buildUplinkGroups(cfg, 3)
	if err != nil {
		t.Fatal(err)
	}
	if g.Paths[0].Mask != 1 || g.Paths[1].Mask != 1 || g.Paths[2] != (client.PathGroup{Mask: 2, AlwaysCopy: true}) || g.GameplayMask != 3 || g.BulkMask != 1 || g.ParityMask != 0 {
		t.Fatalf("%+v", g)
	}
	// The third line's role and caps reach the policy payload; client-side fields do not.
	ledger, err := linkpolicy.OpenLedger(t.TempDir() + "/u.json")
	if err != nil {
		t.Fatal(err)
	}
	keys, pol := make([]string, 3), make([]linkpolicy.Policy, 3)
	for i := range keys {
		keys[i], pol[i] = policyKey(cfg, i), linePolicy(cfg, i)
		if err := pol[i].Validate(); err != nil {
			t.Fatal(err)
		}
	}
	out, _, err := linkpolicy.NewMeter(ledger, keys, pol).Update(make([][2]uint64, 3))
	if err != nil {
		t.Fatal(err)
	}
	if out[2] != (bond.PathPolicy{Role: bond.Backup, UploadMbps: 20, DownloadMbps: 80}) || out[1].UploadMbps != 30 || out[0].Role != bond.Primary {
		t.Fatalf("%+v", out)
	}
}

func TestEmptyGroupsKeepTodaysBehaviour(t *testing.T) {
	g, err := buildUplinkGroups(parseLines(t, `{"link_policies":{"0":{"role":"primary"}}}`), 2)
	if err != nil || !g.Empty() || len(g.Paths) != 0 {
		t.Fatalf("%+v %v", g, err)
	}
}

func TestClassBoundToUnknownGroupIsRefused(t *testing.T) {
	for name, raw := range map[string]string{
		"gameplay": `{"link_policies":{"0":{"groups":[0]}},"gameplay_groups":[0,5]}`,
		"bulk":     `{"link_policies":{"0":{"groups":[0]}},"bulk_groups":[7]}`,
		"parity":   `{"link_policies":{"0":{"groups":[0]}},"parity_groups":[3]}`,
		"nogroups": `{"bulk_groups":[0]}`,
		"range":    `{"link_policies":{"0":{"groups":[0]}},"bulk_groups":[32]}`,
		"dup":      `{"link_policies":{"0":{"groups":[0]}},"bulk_groups":[0,0]}`,
	} {
		if _, err := buildUplinkGroups(parseLines(t, raw), 1); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, err := buildUplinkGroups(parseLines(t, `{"link_policies":{"0":{"groups":[0]}},"parity_groups":[0]}`), 1); err != nil {
		t.Fatal(err)
	}
	_, err := buildUplinkGroups(parseLines(t, `{"bulk_groups":[4]}`), 1)
	if err == nil || !strings.Contains(err.Error(), "bulk_groups") {
		t.Fatal(err)
	}
}

func TestStatusPathsCarryLineIdentityForThreeLines(t *testing.T) {
	cfg := parseLines(t, threeLineConfig)
	snap := client.Snapshot{Ready: 3}
	for i := 0; i < 3; i++ {
		snap.Paths = append(snap.Paths, bond.PathSnapshot{Local: i, Ready: true, Healthy: true, RTTMilliseconds: 10})
	}
	br := stackio.Bridge{Out: stackio.NewWriter(io.Discard)}
	doc := statusDocument(cfg, netip.MustParseAddrPort("203.0.113.1:51820"), time.Now(), snap, &br, &omrState{}, nil, nil, nil, nil, nil)
	paths := doc["transport"].(map[string]any)["paths"].([]map[string]any)
	if len(paths) != 3 {
		t.Fatal(len(paths))
	}
	third := paths[2]
	if third["name"] != "Starlink" || third["role"] != "backup" || third["cap_up_mbps"] != 20.0 || third["cap_down_mbps"] != 80.0 ||
		third["note"] != "slow, unmetered" || third["always_copy"] != true || third["slot"] != 2 {
		t.Fatalf("%+v", third)
	}
	if g := third["groups"].([]int); len(g) != 1 || g[0] != 1 {
		t.Fatal(g)
	}
	if paths[0]["name"] != "Ethernet" || paths[1]["note"] != "metered" {
		t.Fatalf("%+v %+v", paths[0], paths[1])
	}
}

// Core lists path quality only for healthy paths: with the middle line down, the third line
// must still get its own quality, not the second line's slot.
func TestPathQualitiesAlignWhenALineIsDown(t *testing.T) {
	paths := []bond.PathSnapshot{{Local: 0, Healthy: true}, {Local: 1, Healthy: false}, {Local: 2, Healthy: true}}
	quality := []bond.PathQuality{{Loss: .01}, {Loss: .09}}
	got := pathQualities(paths, quality)
	if got[0] == nil || got[0].Loss != .01 || got[1] != nil || got[2] == nil || got[2].Loss != .09 {
		t.Fatalf("%+v", got)
	}
	if got := pathQualities(paths, quality[:1]); got[0] != nil || got[2] != nil {
		t.Fatal("ambiguous quality must not be guessed")
	}
}
