package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gamebond.local/nativeedge/assistant"
	"gamebond.local/nativeedge/atomicio"
	"gamebond.local/nativeedge/homenet"
	"gamebond.local/nativeedge/mcpserver"
	"gamebond.local/nativeedge/nethistory"
	"gamebond.local/nativeedge/netstate"
	"gamebond.local/nativeedge/packets"
	"gamebond.local/nativeedge/sensors"
)

// assistantHost holds what the sidebar assistant needs from the tray process: the history of the status document, the
// stateful overlay, and (once started) the MCP server and the agent. It lives here, not in the packet-forwarding client,
// so nothing it does can touch traffic.
type assistantHost struct {
	abs        func(string) string
	configPath string
	history    *nethistory.Store
	state      *netstate.Engine
	sensors    *sensors.Manager
	histPath   string
	stackPath  string // the client's published device list
	devMu      sync.Mutex
	devAt      time.Time
	devView    []any
	alertQ     chan assistant.Post
	packets    *packets.Analyzer
	homenet    *homenet.Watcher
	homenetSup *homenet.Supervisor
	approver   *homenet.Approver
}

func newAssistantHost(abs func(string) string, configPath string) *assistantHost {
	h := &assistantHost{abs: abs, configPath: configPath, history: nethistory.New(), state: netstate.New(),
		histPath: abs(filepath.Join(".runtime", "net-history.json"))}
	h.stackPath = abs(filepath.Join(".runtime", "stack-view.json"))
	h.alertQ = make(chan assistant.Post, 16)
	h.sensors = sensors.NewManager(h.state)
	h.packets = packets.New()
	h.sensors.Register(sensors.NewPacketSensor(h.packets))
	// HomeNet is found next to the client root and called on loopback only; the watcher polls in its own goroutine.
	h.homenet = homenet.NewWatcher(homenet.New(homenet.DefaultConfig(abs("."))), 30*time.Second)
	h.approver = homenet.NewApprover(homenet.DefaultConfig(abs(".")))
	h.sensors.Register(sensors.NewHomeNetSensor(h.homenet, abs(filepath.Join(".runtime", "service-map.json"))))
	h.history.Load(h.histPath)
	return h
}

// Observe feeds the 1 Hz status document to the history and the state engine.
func (h *assistantHost) Observe(doc map[string]any) {
	doc["lan_view"] = h.lanView()
	doc["homenet_names"] = homenet.GivenNames(h.homenet.Snapshot().Clients)
	h.history.Observe(doc)
	now := time.Now()
	h.state.Observe(doc, now)
	h.sensors.Observe(doc, now) // after the state engine: it reads the events the engine just raised
}

// lanView is the client's published device list, read at most every 3 s, for the security sensor.
func (h *assistantHost) lanView() []any {
	h.devMu.Lock()
	defer h.devMu.Unlock()
	if time.Since(h.devAt) < 3*time.Second {
		return h.devView
	}
	h.devAt = time.Now()
	var doc struct {
		Generated int64 `json:"generated"`
		Devices   struct {
			Devices []map[string]any `json:"devices"`
		} `json:"devices"`
		Flows struct {
			Flows []packets.Flow `json:"flows"`
		} `json:"flows"`
	}
	if err := atomicio.ReadJSONShared(h.stackPath, 8<<20, &doc); err != nil || doc.Generated == 0 || time.Since(time.Unix(doc.Generated, 0)) > 30*time.Second {
		h.devView = nil // missing or stale: report nothing rather than guess
		h.packets.Update(nil, nil, time.Now())
		return nil
	}
	devs := make([]packets.Device, 0, len(doc.Devices.Devices))
	for _, d := range doc.Devices.Devices {
		s := func(k string) string { v, _ := d[k].(string); return v }
		devs = append(devs, packets.Device{MAC: s("mac"), IP: s("ip"), Name: s("name"), Vendor: s("vendor")})
	}
	h.packets.Update(doc.Flows.Flows, devs, time.Now())
	v := make([]any, 0, len(doc.Devices.Devices))
	for _, d := range doc.Devices.Devices {
		v = append(v, d)
	}
	h.devView = v
	return v
}

// DrainAlerts returns the security cards waiting to be shown as balloons. Call it on the UI thread.
func (h *assistantHost) DrainAlerts() []assistant.Post {
	var out []assistant.Post
	for {
		select {
		case p := <-h.alertQ:
			out = append(out, p)
		default:
			return out
		}
	}
}

// Start runs the agent and the history saver and returns the handlers the dashboard mounts: /mcp for MCP clients (the
// agent calls the same tools in-process) and /api/assistant/ for the sidebar.
func (h *assistantHost) Start(ctx context.Context, sample func() map[string]any, logLines func() []string) map[string]http.Handler {
	src := mcpserver.Sources{Snapshot: sample, Log: logLines, OutageDir: h.abs(filepath.Join(".runtime", "outages")), History: h.history, State: h.state, Sensors: h.sensors, Packets: h.packets, HomeNet: h.homenet.Client(), ServiceMapPath: h.abs(filepath.Join(".runtime", "service-map.json")), StackPath: h.stackPath}
	// The redaction setting is read per call, so changing it in the config applies at once.
	redact := func(s string) string {
		if h.config().Redact {
			return mcpserver.MaskMACs(s)
		}
		return s
	}
	srv := mcpserver.New("gamebond-client", "1", mcpserver.Tools(src), redact)
	svc := assistant.New(assistant.Options{MCP: srv, Engine: h.state, Sensors: h.sensors, Config: h.config,
		Brief:     func() map[string]any { return mcpserver.Brief(src) },
		BriefText: func() string { return mcpserver.BriefText(src) },
		Series: func(metric string, minutes int) ([][3]float64, error) {
			now := time.Now()
			s, err := h.history.Query(metric, now.Add(-time.Duration(minutes)*time.Minute), now, 90)
			if err != nil {
				return nil, err
			}
			pts := make([][3]float64, 0, len(s.Rows))
			for _, r := range s.Rows {
				pts = append(pts, [3]float64{r[0], r[1], r[3]})
			}
			return pts, nil
		},
		StateDir: h.abs(filepath.Join(".runtime", "assistant"))})
	go svc.Run(ctx)
	go h.homenet.Run(ctx)
	go h.superviseHomeNet(ctx, sample, h.supervisorLog)
	go func() { // security cards also become balloons: the person may not have the panel open
		ch, cancel := svc.Hub().Subscribe()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case p := <-ch:
				if p.Kind == "security" && p.Level != "ok" {
					select {
					case h.alertQ <- p:
					default:
					}
				}
			}
		}
	}()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = h.history.Save(h.histPath)
				return
			case <-t.C:
				if h.history.Dirty() {
					_ = h.history.Save(h.histPath)
				}
			}
		}
	}()
	return map[string]http.Handler{"/mcp": srv, "/api/assistant/": svc.Handler(), "/api/homenet/": h.homenetHandler()}
}

// config reads the client config and the opencode provider each time, so a changed key or model applies to the next question.
func (h *assistantHost) config() assistant.Config {
	var doc map[string]any
	if h.configPath != "" {
		if raw, err := os.ReadFile(h.configPath); err == nil {
			_ = json.Unmarshal(raw, &doc)
		}
	}
	home, _ := os.UserHomeDir()
	return assistant.LoadConfig(doc, home)
}

// supervisorLog appends a timestamped line to .runtime/homenet-supervisor.log, starting over when it passes 1 MB.
func (h *assistantHost) supervisorLog(format string, args ...any) {
	path := h.abs(filepath.Join(".runtime", "homenet-supervisor.log"))
	if st, err := os.Stat(path); err == nil && st.Size() > 1<<20 {
		_ = os.Remove(path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}
