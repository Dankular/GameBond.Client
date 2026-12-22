package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"gamebond.local/nativeedge/sensors"
)

// The orchestrator sees only a few tools of its own; the raw data tools belong to the sensors, which it consults.
var orchestratorTools = map[string]bool{"current_time": true, "incidents": true, "network_state": true, "recent_events": true}

const (
	maxConsults       = 3 // sensor consultations in one orchestrator run
	maxSensorRounds   = 4
	maxSensorToolText = 6000
)

// Consult runs the sub-agent of one sensor: a model call scoped to that sensor's tools and brief, bounded to a few tool
// rounds, that answers one question with evidence. The finding is also put on the evidence board.
func (s *Service) Consult(ctx context.Context, cfg Config, sensor, question string) (string, error) {
	if s.sensors == nil {
		return "", fmt.Errorf("no sensors are attached")
	}
	sn := s.sensors.Get(sensor)
	if sn == nil {
		var names []string
		for _, x := range s.sensors.Sensors() {
			names = append(names, x.Name())
		}
		return "", fmt.Errorf("no sensor %q (have %s)", sensor, strings.Join(names, ", "))
	}
	allow := map[string]bool{}
	for _, n := range sn.Tools() {
		allow[n] = true
	}
	var defs []ToolDef
	for _, t := range s.mcp.Tools() {
		if allow[t.Name] {
			defs = append(defs, toolDef(t.Name, t.Description, t.Schema))
		}
	}
	msgs := []Message{{Role: "system", Content: sn.Prompt()}, {Role: "user", Content: question}}
	var sources []string
	llm := s.newLLM(cfg)
	s.health.consults.Add(1)
	for round := 0; round < maxSensorRounds; round++ {
		reply, err := llm.Complete(ctx, msgs, defs, nil)
		if err != nil {
			s.health.errors.Add(1)
			return "", err
		}
		msgs = append(msgs, reply)
		if len(reply.ToolCalls) == 0 {
			text := strings.TrimSpace(reply.Content)
			id := s.recordConsult(sn, question, text, sources)
			// the orchestrator gets the finding with what the sub-agent read and the id to cite, not only a summary
			if len(sources) > 0 {
				text += "\nSOURCES: " + strings.Join(sources, "; ")
			}
			if id > 0 {
				text += fmt.Sprintf("\nRECORDED: #%d", id)
			}
			return text, nil
		}
		for _, tc := range reply.ToolCalls {
			var out string
			if !allow[tc.Function.Name] {
				out = "error: this sensor may not use " + tc.Function.Name
			} else if res, err := s.mcp.Call(ctx, tc.Function.Name, json.RawMessage(tc.Function.Arguments)); err != nil {
				out = "error: " + err.Error()
			} else {
				out = res
			}
			if len(out) > maxSensorToolText {
				out = out[:maxSensorToolText] + "\n... cut; ask for something narrower"
			}
			sources = append(sources, tc.Function.Name+"("+shortArgs(tc.Function.Arguments)+")")
			msgs = append(msgs, Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name, Content: out})
		}
	}
	return "", fmt.Errorf("the %s sensor used its %d rounds without an answer", sensor, maxSensorRounds)
}

// recordConsult puts a sub-agent's finding on the board so it counts as evidence like any other.
func (s *Service) recordConsult(sn sensors.Sensor, question, text string, sources []string) uint64 {
	level, finding, confidence, against := sensors.Info, "", "", ""
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(strings.ToUpper(line), "FINDING:"):
			finding = strings.TrimSpace(line[len("FINDING:"):])
		case strings.HasPrefix(strings.ToUpper(line), "CONFIDENCE:"):
			confidence = strings.ToLower(strings.TrimSpace(line[len("CONFIDENCE:"):]))
		case strings.HasPrefix(strings.ToUpper(line), "AGAINST:"):
			against = strings.TrimSpace(line[len("AGAINST:"):])
		case strings.HasPrefix(strings.ToUpper(line), "LEVEL:"):
			switch strings.ToLower(strings.TrimSpace(line[len("LEVEL:"):])) {
			case "concerning":
				level = sensors.Concerning
			case "notable":
				level = sensors.Notable
			}
		}
	}
	if finding == "" {
		return 0
	}
	if len(finding) > 300 {
		finding = finding[:300]
	}
	if strings.EqualFold(against, "none") || strings.EqualFold(against, "none.") {
		against = ""
	}
	if len(against) > 300 {
		against = against[:300]
	}
	ev := s.sensors.Board.Add(sensors.Evidence{At: s.now(), Sensor: sn.Name(), Subject: "consult", Kind: "consult", Level: level, Claim: finding,
		Data: map[string]any{"question": question, "confidence": confidence, "against": against, "sources": sources}})
	return ev.ID
}

// evidenceTool reads the board; it is the orchestrator's main source.
func (s *Service) evidenceTool(args json.RawMessage) (string, error) {
	var p struct {
		Sensor   string `json:"sensor"`
		Minutes  int    `json:"minutes"`
		MinLevel string `json:"min_level"`
		Limit    int    `json:"limit"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &p); err != nil {
			return "", err
		}
	}
	if s.sensors == nil {
		return "", fmt.Errorf("no sensors are attached")
	}
	if p.Minutes <= 0 {
		p.Minutes = 30
	}
	if p.Limit <= 0 || p.Limit > 80 {
		p.Limit = 40
	}
	min := sensors.Info
	switch p.MinLevel {
	case "notable":
		min = sensors.Notable
	case "concerning":
		min = sensors.Concerning
	}
	ev := s.sensors.Board.Query(sensors.Filter{Sensor: p.Sensor, Since: s.now().Add(-time.Duration(p.Minutes) * time.Minute), Min: min, Limit: p.Limit})
	type row struct {
		At     string `json:"at"`
		Sensor string `json:"sensor"`
		Level  string `json:"level"`
		Claim  string `json:"claim"`
		Times  int    `json:"times,omitempty"`
		ID     uint64 `json:"id"`
	}
	rows := make([]row, 0, len(ev))
	for _, e := range ev {
		rows = append(rows, row{e.At.Local().Format("15:04:05"), e.Sensor, e.Level.String(), e.Claim, e.Count, e.ID})
	}
	raw, _ := json.Marshal(rows)
	return string(raw), nil
}

// sensorList is the orchestrator's view of who can be consulted.
func (s *Service) sensorList() string {
	if s.sensors == nil {
		return ""
	}
	var b strings.Builder
	for _, sn := range s.sensors.Sensors() {
		fmt.Fprintf(&b, "- %s: %s\n", sn.Name(), sn.Role())
	}
	return b.String()
}

// evidenceDigest is the board in a few lines for the model's context: counts per sensor and the most important items.
func (s *Service) evidenceDigest() string {
	if s.sensors == nil {
		return ""
	}
	since := s.now().Add(-sensors.Window)
	tally := s.sensors.Board.Tally(since)
	names := make([]string, 0, len(tally))
	for n := range tally {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("Evidence board, last 30 minutes (counts per sensor):")
	if len(names) == 0 {
		b.WriteString(" nothing recorded.")
	}
	for _, n := range names {
		t := tally[n]
		fmt.Fprintf(&b, "\n- %s: %d info, %d notable, %d concerning", n, t["info"], t["notable"], t["concerning"])
	}
	if top := s.sensors.Board.Top(since, 10); len(top) > 0 {
		b.WriteString("\nMost important items:")
		for _, e := range top {
			fmt.Fprintf(&b, "\n- %s [%s/%s] %s", e.At.Local().Format("15:04:05"), e.Sensor, e.Level, e.Claim)
		}
	}
	return b.String()
}
