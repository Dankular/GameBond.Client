// Package mcpserver is a small Model Context Protocol server (JSON-RPC 2.0 over HTTP POST, the "streamable HTTP" transport
// without server-initiated streams) that exposes what the client knows about the connection to an agent: the live status,
// loss and error accounting, the outage journal, a time series of the key numbers, the exits and the client log. Every tool
// is read-only; nothing here can change the connection.
//
// The same tool set is called in-process by the sidebar assistant (see package assistant) and over HTTP by any MCP client.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// ProtocolVersion is the MCP revision this server speaks. Clients that ask for another are answered with this one.
const ProtocolVersion = "2025-03-26"

// MaxOutput bounds one tool result, in bytes of text. A model reads the whole result, so an unbounded one wastes context.
const MaxOutput = 28 << 10

// Tool is one callable function.
type Tool struct {
	Name        string
	Description string
	Schema      map[string]any // JSON Schema of the arguments
	Run         func(ctx context.Context, args json.RawMessage) (any, error)
}

// Server dispatches requests to tools.
type Server struct {
	name, version string
	tools         map[string]Tool
	order         []string
	redact        func(string) string
}

// New returns a server with the given tools. redact, when set, is applied to every result's text before it leaves.
func New(name, version string, tools []Tool, redact func(string) string) *Server {
	s := &Server{name: name, version: version, tools: map[string]Tool{}, redact: redact}
	for _, t := range tools {
		s.tools[t.Name] = t
		s.order = append(s.order, t.Name)
	}
	sort.Strings(s.order)
	return s
}

// Tools lists the tools (name order), for callers that talk to the model themselves.
func (s *Server) Tools() []Tool {
	out := make([]Tool, 0, len(s.order))
	for _, n := range s.order {
		out = append(out, s.tools[n])
	}
	return out
}

// Call runs one tool and returns its result as text: indented JSON for structured results, cut at MaxOutput.
func (s *Server) Call(ctx context.Context, name string, args json.RawMessage) (string, error) {
	t, ok := s.tools[name]
	if !ok {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	v, err := t.Run(ctx, args)
	if err != nil {
		return "", err
	}
	var text string
	if str, ok := v.(string); ok {
		text = str
	} else {
		raw, err := json.MarshalIndent(v, "", " ")
		if err != nil {
			return "", err
		}
		text = string(raw)
	}
	if len(text) > MaxOutput {
		text = text[:MaxOutput] + fmt.Sprintf("\n... truncated at %d bytes; ask for a narrower range or a specific section", MaxOutput)
	}
	if s.redact != nil {
		text = s.redact(text)
	}
	return text, nil
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Handle answers one JSON-RPC message. A notification (no id) returns nil.
func (s *Server) Handle(ctx context.Context, raw []byte) *response {
	var req request
	if err := json.Unmarshal(raw, &req); err != nil || req.JSONRPC != "2.0" {
		return &response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}}
	}
	if len(req.ID) == 0 {
		return nil // notifications/initialized and the like
	}
	fail := func(code int, msg string) *response {
		return &response{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{code, msg}}
	}
	ok := func(v any) *response { return &response{JSONRPC: "2.0", ID: req.ID, Result: v} }
	switch req.Method {
	case "initialize":
		return ok(map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": s.name, "version": s.version},
			"instructions":    "Read-only view of the GameBond connection. Start with network_overview; times are the client's local time.",
		})
	case "ping":
		return ok(map[string]any{})
	case "tools/list":
		list := make([]map[string]any, 0, len(s.order))
		for _, t := range s.Tools() {
			list = append(list, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.Schema})
		}
		return ok(map[string]any{"tools": list})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return fail(-32602, "tools/call needs a name")
		}
		if _, known := s.tools[p.Name]; !known {
			return fail(-32602, fmt.Sprintf("unknown tool %q", p.Name))
		}
		text, err := s.Call(ctx, p.Name, p.Arguments)
		if err != nil { // a tool failure is a result the model can read, not a protocol error
			return ok(map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": err.Error()}}})
		}
		return ok(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}})
	}
	return fail(-32601, "method not found: "+req.Method)
}

// ServeHTTP implements the transport: POST one message (or a batch) and get the JSON answer.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	trimmed := strings.TrimSpace(string(body))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if strings.HasPrefix(trimmed, "[") {
		var batch []json.RawMessage
		if err := json.Unmarshal(body, &batch); err != nil || len(batch) == 0 || len(batch) > 32 {
			http.Error(w, "bad batch", http.StatusBadRequest)
			return
		}
		var out []*response
		for _, m := range batch {
			if resp := s.Handle(r.Context(), m); resp != nil {
				out = append(out, resp)
			}
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		json.NewEncoder(w).Encode(out)
		return
	}
	resp := s.Handle(r.Context(), body)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	json.NewEncoder(w).Encode(resp)
}

var errBadArgs = errors.New("invalid arguments")

// decode unmarshals tool arguments into v, rejecting unknown fields so a typo is reported instead of ignored.
func decode(args json.RawMessage, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(args)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %v", errBadArgs, err)
	}
	return nil
}
