package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"gamebond.local/nativeedge/homenet"
)

// homenetTools expose HomeNet (the home network's routers, gateways, Starlink, devolo and every end device) to the
// agents. They are read-only proxies to HomeNet's own read-only MCP service; HomeNet offers no tool that changes
// anything, and these only forward tools/call for the names below. When HomeNet is not running the tools say so.
func homenetTools(src Sources) []Tool {
	if src.HomeNet == nil && src.ServiceMapPath == "" {
		return nil
	}
	var out []Tool
	if src.ServiceMapPath != "" {
		out = append(out, Tool{Name: "service_map",
			Description: "Where the home network's services are RIGHT NOW, found by probing through GameBond (not by a configured address): the TP-Link routers, the devolo unit and the Starlink dish, each with its address, the path that reaches it (bridged LAN or this PC's network), what it answered that identified it, when it was verified and, if it moved, where it was before. Roles not found say why. Use it before reasoning about any router or gateway address.",
			Schema:      schema(map[string]any{}),
			Run: func(context.Context, json.RawMessage) (any, error) {
				raw, err := os.ReadFile(src.ServiceMapPath)
				if err != nil {
					return nil, fmt.Errorf("no service map yet: the client writes it when a lan-forward svc: target is configured (svc:archer:80 and so on)")
				}
				var v any
				if err := json.Unmarshal(raw, &v); err != nil {
					return nil, fmt.Errorf("the service map file is being written; try again")
				}
				return v, nil
			}})
	}
	if src.HomeNet == nil {
		return out
	}
	type spec struct {
		tool, remote, desc string
		props              map[string]any
	}
	specs := []spec{
		{"homenet_overview", "homenet_overview", "HomeNet's one-screen summary: infrastructure and client counts, what is unreachable, active alerts, management-session health. Start here for anything about routers, gateways, the dish or end devices.", nil},
		{"homenet_devices", "list_devices", "Infrastructure HomeNet manages or watches: the routers, the devolo unit, the Starlink dish, workstation Wi-Fi, smart lights; state, last seen, addresses, the owner's names and notes.", map[string]any{"kind": map[string]any{"type": "string"}, "state": map[string]any{"type": "string", "enum": []string{"online", "offline", "unknown"}}}},
		{"homenet_device", "get_device", "One infrastructure device in full with latest metrics and capabilities.", map[string]any{"device_id": map[string]any{"type": "string"}}},
		{"homenet_clients", "list_clients", "Every end device HomeNet has seen: names (including the owner's), MACs, addresses, which router/AP, signal, online state, last seen. Filter by name/MAC/IP fragment or online.", map[string]any{"match": map[string]any{"type": "string"}, "online": map[string]any{"type": "boolean"}, "limit": map[string]any{"type": "integer"}}},
		{"homenet_topology", "topology", "How the network is connected: gateways, routers, mesh/powerline units and clients with evidence-marked edges.", nil},
		{"homenet_alerts", "alerts", "HomeNet's availability and signal alerts.", map[string]any{"include_resolved": map[string]any{"type": "boolean"}}},
		{"homenet_events", "events", "HomeNet's activity feed: alerts and audited control actions, newest first.", map[string]any{"limit": map[string]any{"type": "integer"}}},
		{"homenet_device_health", "device_health", "Whether HomeNet can currently manage each device (breaker ok/degraded/open, failures).", nil},
		{"homenet_gamebond_lan", "gamebond_lan", "Devices on the GameBond LAN with their HomeNet allocation and the name the router knows them by.", nil},
		{"homenet_metric_history", "metric_history", "A stored metric series for one HomeNet device (for example starlink/history).", map[string]any{"device_id": map[string]any{"type": "string"}, "metric": map[string]any{"type": "string"}, "hours": map[string]any{"type": "integer"}}},
	}
	for _, sp := range specs {
		sp := sp
		out = append(out, Tool{Name: sp.tool, Description: sp.desc + " (From HomeNet; read-only.)", Schema: schema(sp.props),
			Run: func(ctx context.Context, a json.RawMessage) (any, error) {
				args := map[string]any{}
				if len(a) > 0 {
					if err := json.Unmarshal(a, &args); err != nil {
						return nil, err
					}
				}
				txt, err := src.HomeNet.Call(ctx, sp.remote, args)
				if err != nil {
					return nil, err
				}
				return json.RawMessage(txt), nil
			}})
	}
	// Proposing a change only records a proposal in HomeNet; a person approves it in the GameBond panel. There is no approve tool.
	for _, sp := range []struct {
		tool, remote, desc string
		props              map[string]any
		required           []string
	}{
		{"homenet_propose_change", "propose_change", "Suggest a change to the home network, for example restarting a router that stopped answering. THIS CHANGES NOTHING: it records a proposal the user sees in the Network panel and must approve; you cannot approve it. Give device_id, one operation from homenet_proposals' allowed_operations, params where needed (client.block takes {\"mac\": ...}) and the evidence in reason, citing what you measured. Do not re-propose a change the user rejected unless something changed, and say what.",
			map[string]any{"device_id": map[string]any{"type": "string"}, "operation": map[string]any{"type": "string"}, "params": map[string]any{"type": "object"}, "reason": map[string]any{"type": "string"}}, []string{"device_id", "operation", "reason"}},
		{"homenet_proposals", "list_proposals", "Proposed changes and what became of them (pending, done, failed, rejected, expired), and the operations that may be proposed. Read-only.",
			map[string]any{"status": map[string]any{"type": "string"}}, nil},
	} {
		sp := sp
		out = append(out, Tool{Name: sp.tool, Description: sp.desc, Schema: schema(sp.props, sp.required...),
			Run: func(ctx context.Context, a json.RawMessage) (any, error) {
				args := map[string]any{}
				if len(a) > 0 {
					if err := json.Unmarshal(a, &args); err != nil {
						return nil, err
					}
				}
				txt, err := src.HomeNet.Call(ctx, sp.remote, args)
				if err != nil {
					return nil, err
				}
				return json.RawMessage(txt), nil
			}})
	}
	return out
}

var _ = homenet.ErrDown
