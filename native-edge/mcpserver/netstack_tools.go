package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gamebond.local/nativeedge/atomicio"
)

// netstackTools expose the client's own netstack to the agents: the ARP/neighbor table and its conflicts, DHCP leases
// and reservations, routes, NAT, interfaces and counters, and the LAN device list. They read the document the client
// publishes every 2 s (.runtime/stack-view.json); nothing here changes anything, and a document older than 30 s is
// refused rather than reported as current.
func netstackTools(src Sources) []Tool {
	if src.StackPath == "" {
		return nil
	}
	load := func() (map[string]any, error) {
		var doc map[string]any
		if err := atomicio.ReadJSONShared(src.StackPath, 8<<20, &doc); err != nil {
			return nil, fmt.Errorf("the netstack view is not available: %v", err)
		}
		if g := f64(doc["generated"]); g == 0 || src.now().Sub(time.Unix(int64(g), 0)) > 30*time.Second {
			return nil, fmt.Errorf("the netstack view is stale (the client is not publishing); do not report it as current")
		}
		return doc, nil
	}
	args := func(a json.RawMessage) map[string]any {
		m := map[string]any{}
		if len(a) > 0 {
			_ = json.Unmarshal(a, &m)
		}
		return m
	}
	// rows keeps the entries whose listed fields contain match (case-insensitive), at most limit of them.
	rows := func(v any, match string, limit int, fields ...string) ([]any, int) {
		match = strings.ToLower(strings.TrimSpace(match))
		var out []any
		total := 0
		for _, r := range list(v) {
			o := obj(r)
			if match != "" {
				hit := false
				for _, f := range fields {
					if strings.Contains(strings.ToLower(fmt.Sprint(o[f])), match) {
						hit = true
						break
					}
				}
				if !hit {
					continue
				}
			}
			total++
			if len(out) < limit {
				out = append(out, r)
			}
		}
		return out, total
	}
	limitOf := func(m map[string]any) int {
		if n := int(f64(m["limit"])); n > 0 && n <= 300 {
			return n
		}
		return 100
	}
	matchProp := map[string]any{"match": map[string]any{"type": "string", "description": "a fragment of an address, MAC or name"}, "limit": map[string]any{"type": "integer", "description": "default 100, max 300"}}

	return []Tool{
		{Name: "lan_arp", Description: "The client netstack's ARP/neighbor table for the home LAN: each IP to MAC with its state (reachable, stale, static) and age, whether the MAC holds a lease, plus the conflicts it found, the addresses answered by a Wi-Fi bridge on behalf of the device behind it (not conflicts), and recent frames it could not answer. Filter by an address or MAC fragment.",
			Schema: schema(matchProp),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				doc, err := load()
				if err != nil {
					return nil, err
				}
				m, arp := args(a), obj(doc["arp"])
				ents, total := rows(arp["entries"], str(m["match"]), limitOf(m), "ip", "mac", "nic")
				return map[string]any{"entries": ents, "matching": total, "conflicts": arp["conflicts"], "bridged": arp["bridged"], "unanswered": arp["unanswered"], "note": "bridged entries are a Wi-Fi client bridge (repeater, powerline unit) answering ARP for a device behind it; they are expected and are not conflicts"}, nil
			}},
		{Name: "lan_conflicts", Description: "Only what is wrong in the LAN address picture: ARP conflicts (a leased or reserved address answered by an unrelated MAC, an unknown MAC answering ARP with no lease), what is merely a Wi-Fi bridge answering for a device behind it, and frames the netstack handled locally but could not answer, with reasons.",
			Schema: schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				doc, err := load()
				if err != nil {
					return nil, err
				}
				arp := obj(doc["arp"])
				return map[string]any{"conflicts": arp["conflicts"], "bridged_not_conflicts": arp["bridged"], "unanswered": arp["unanswered"]}, nil
			}},
		{Name: "lan_dhcp", Description: "The client's DHCP service: the address range, lease time, every active lease (address, MAC, host name, issued, expires), the reservations, other DHCP servers seen on the LAN, and message counters.",
			Schema: schema(matchProp),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				doc, err := load()
				if err != nil {
					return nil, err
				}
				m, d := args(a), obj(doc["dhcp"])
				leases, total := rows(d["leases"], str(m["match"]), limitOf(m), "ip", "mac", "name", "hostname")
				return map[string]any{"range_start": d["range_start"], "range_end": d["range_end"], "lease_seconds": d["lease_seconds"], "pool": d["pool"], "leases": leases, "leases_matching": total, "reservations": d["reservations"], "servers_seen": d["servers_seen"], "counters": d["counters"]}, nil
			}},
		{Name: "lan_routes", Description: "The netstack's routing table and interface addresses: destinations, gateways, the interface each uses, and whether forwarding is on.",
			Schema: schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				doc, err := load()
				if err != nil {
					return nil, err
				}
				return doc["routes"], nil
			}},
		{Name: "lan_nat", Description: "The netstack's NAT rules and tracked translated flows (and what it cannot report).",
			Schema: schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				doc, err := load()
				if err != nil {
					return nil, err
				}
				return doc["nat"], nil
			}},
		{Name: "lan_interfaces", Description: "The netstack's network interfaces (LAN, app, bond): addresses, MTU, packet and drop counters, plus protocol statistics (IP, ICMP, UDP, TCP, ARP, bridge) and the ethertypes seen.",
			Schema: schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				doc, err := load()
				if err != nil {
					return nil, err
				}
				return map[string]any{"nics": obj(doc["nics"])["nics"], "stats": doc["stats"]}, nil
			}},
		{Name: "lan_devices", Description: "Every device on the home LAN as the client knows it, merged from the bridge table, leases, reservations and the neighbor cache: address, name, vendor, state (online, idle, offline), last seen, lease expiry, traffic, attention flags and, when it sits behind a Wi-Fi bridge, which one. Old offline entries with no lease or reservation are dropped after 24 h.",
			Schema: schema(map[string]any{"state": map[string]any{"type": "string", "enum": []string{"online", "idle", "offline"}}, "match": matchProp["match"], "limit": matchProp["limit"]}),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				doc, err := load()
				if err != nil {
					return nil, err
				}
				m, devs := args(a), obj(doc["devices"])
				all, _ := rows(devs["devices"], str(m["match"]), 1000, "ip", "mac", "name", "vendor")
				var out []any
				for _, d := range all {
					if st := str(m["state"]); st != "" && str(obj(d)["state"]) != st {
						continue
					}
					if len(out) < limitOf(m) {
						out = append(out, d)
					}
				}
				return map[string]any{"devices": out, "counts": devs["counts"]}, nil
			}},
		{Name: "lan_device", Description: "One LAN device in full by MAC: addresses, lease, DHCP message counts, flows, neighbor entries and events.",
			Schema: schema(map[string]any{"mac": map[string]any{"type": "string"}}, "mac"),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				doc, err := load()
				if err != nil {
					return nil, err
				}
				mac := strings.ToLower(strings.TrimSpace(str(args(a)["mac"])))
				d, ok := obj(doc["device_details"])[mac]
				if !ok {
					return nil, fmt.Errorf("no device %q (it may have been forgotten after a day offline with no lease)", mac)
				}
				return d, nil
			}},
	}
}
