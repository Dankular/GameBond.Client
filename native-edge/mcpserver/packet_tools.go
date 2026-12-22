package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"gamebond.local/nativeedge/packets"
)

// packetTools are the packet expert's tools. They are absent when no analyzer is attached.
func packetTools(src Sources) []Tool {
	if src.Packets == nil {
		return nil
	}
	return []Tool{
		{Name: "flows", Description: "Query the flow table like a packet analyst's filter: who is talking to whom right now (protocol, destination, state, age, bytes each way) for LAN devices and for this PC's own applications. Filter by device (MAC, IP, name fragment, or 'pc'), dst, port, proto, state, min_bytes; group_by device, destination or port to see totals; sort by bytes, up, down or age. It shows connections and volumes, not payload.",
			Schema: schema(map[string]any{
				"device": map[string]any{"type": "string"}, "dst": map[string]any{"type": "string"}, "port": map[string]any{"type": "integer"},
				"proto": map[string]any{"type": "string", "enum": []string{"tcp", "udp"}}, "state": map[string]any{"type": "string"},
				"min_bytes": map[string]any{"type": "integer"}, "group_by": map[string]any{"type": "string", "enum": []string{"device", "destination", "port"}},
				"sort": map[string]any{"type": "string", "enum": []string{"bytes", "up", "down", "age"}}, "limit": map[string]any{"type": "integer", "description": "default 20, max 50"}}),
			Run: func(_ context.Context, a json.RawMessage) (any, error) {
				var q packets.Query
				if err := decode(a, &q); err != nil {
					return nil, err
				}
				return map[string]any{"scope": "Flows cover only what the netstack terminates itself: applications on this PC and sessions it routes. A device on the bridged LAN (a console, a phone, a TV) is switched at layer 2, so having no flow means it is idle or bridged, NOT that its traffic bypasses GameBond. Its measured traffic is bytes_up and bytes_down in lan_devices. Never conclude that a device avoids GameBond, or that its activity is unmeasured, from missing flows alone.", "result": src.Packets.Query(q)}, nil
			}},
		{Name: "packet_findings", Description: "What the packet expert's rules flag in the flow table right now, each with the device, the target and the reason: scan-like fan-out (many destinations, mostly refused), port sweeps, one-sided uploads, remote-access ports and timer-regular check-ins. An empty list means none of the rules fired; it does not prove the traffic is benign.",
			Schema: schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				fs := src.Packets.Findings(time.Now())
				type row struct {
					Kind   string `json:"kind"`
					Level  string `json:"level"`
					Device string `json:"device"`
					Target string `json:"target,omitempty"`
					Claim  string `json:"claim"`
					Why    string `json:"why"`
				}
				rows := make([]row, 0, len(fs))
				for _, f := range fs {
					lv := "notable"
					if f.Level >= 2 {
						lv = "concerning"
					}
					rows = append(rows, row{f.Kind, lv, f.Device.Label(), f.Target, f.Claim, f.Why})
				}
				return map[string]any{"count": len(rows), "findings": rows, "note": fmt.Sprintf("%d rule(s) checked: scan_like, port_sweep, one_sided_upload, risky_port, regular_checkin", 5)}, nil
			}},
	}
}
