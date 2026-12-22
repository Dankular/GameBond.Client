// Package homenet is the GameBond side of the HomeNet integration. HomeNet is a separate local service that manages the
// home network's routers, gateways, the devolo and Starlink units and knows every end device; it exposes a read-only MCP
// endpoint on loopback. This package calls that endpoint, keeps a cached picture for the sensors and the GUI, and never
// changes anything by itself: over MCP it can read and it can *propose* a change (which only records the proposal). A
// change runs only when a person approves it in the GUI, through Approver and HomeNet's separate approval token.
//
// The bearer token is read from HomeNet's own token file at call time and is never stored, logged or returned.
package homenet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Config says where HomeNet is. The zero value is not usable; see DefaultConfig.
type Config struct {
	URL       string // http://127.0.0.1:8081/mcp
	TokenFile string // HomeNet's .runtime/mcp.token
	Timeout   time.Duration
}

// DefaultConfig finds HomeNet next to the client's root (D:\Dev Proj\Speedify -> D:\Dev Proj\HomeNet).
func DefaultConfig(root string) Config {
	parent := root
	if i := strings.LastIndexAny(strings.TrimRight(root, `\/`), `\/`); i > 0 {
		parent = root[:i]
	}
	return Config{URL: "http://127.0.0.1:8081/mcp", TokenFile: parent + `\HomeNet\.runtime\mcp.token`, Timeout: 15 * time.Second} // HomeNet can take 10+ s to answer right after it starts
}

// ErrDown is returned when HomeNet cannot be reached or refuses the call; the text says what to do.
var ErrDown = errors.New("HomeNet is not reachable on 127.0.0.1:8081 (it starts and stops with the GameBond client)")

type Client struct {
	cfg  Config
	http *http.Client
	mu   sync.Mutex
	id   int
}

func New(cfg Config) *Client {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	return &Client{cfg: cfg, http: &http.Client{Timeout: cfg.Timeout}}
}

type rpcReply struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if !strings.HasPrefix(c.cfg.URL, "http://127.0.0.1:") && !strings.HasPrefix(c.cfg.URL, "http://localhost:") {
		return nil, fmt.Errorf("homenet: refusing a non-loopback URL")
	}
	tok, err := os.ReadFile(c.cfg.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("%w (no token file: HomeNet creates it on first start)", ErrDown)
	}
	c.mu.Lock()
	c.id++
	id := c.id
	c.mu.Unlock()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, ErrDown
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("HomeNet refused the token (HTTP %d); the token file may be from an older install", resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("HomeNet answered HTTP %d", resp.StatusCode)
	}
	var r rpcReply
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("HomeNet sent something that is not JSON-RPC")
	}
	if r.Error != nil {
		return nil, errors.New("HomeNet: " + r.Error.Message)
	}
	return r.Result, nil
}

// Call runs one HomeNet tool and returns its text (JSON). Tool-level failures come back as errors with HomeNet's message.
func (c *Client) Call(ctx context.Context, tool string, args map[string]any) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	res, err := c.rpc(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if err != nil {
		return "", err
	}
	var out struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(res, &out); err != nil || len(out.Content) == 0 {
		return "", fmt.Errorf("HomeNet returned an empty result for %s", tool)
	}
	if out.IsError {
		return "", errors.New(out.Content[0].Text)
	}
	return out.Content[0].Text, nil
}

// Ping reports whether HomeNet answers and accepts the token.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.rpc(ctx, "ping", map[string]any{})
	return err
}
