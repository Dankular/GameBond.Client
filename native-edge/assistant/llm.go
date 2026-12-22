// Package assistant is the agent behind the sidebar chat. It talks to an OpenAI-compatible gateway, runs the read-only
// tools of package mcpserver in-process, reacts to incidents from package netstate without being asked, and schedules its
// own follow-up checks. The API key stays in this process: the widget page only ever sees the answers.
package assistant

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Message is one chat message in the OpenAI wire format.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// ToolCall is the model asking for a tool.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ToolDef describes a tool to the model.
type ToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

func toolDef(name, desc string, params map[string]any) ToolDef {
	d := ToolDef{Type: "function"}
	d.Function.Name, d.Function.Description, d.Function.Parameters = name, desc, params
	return d
}

type chatRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Tools       []ToolDef `json:"tools,omitempty"`
	Stream      bool      `json:"stream"`
	Temperature float64   `json:"temperature"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
}

// LLM streams one completion.
type LLM struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
}

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Complete sends the conversation and streams the visible text to onText as it arrives. It returns the assistant message,
// whose ToolCalls are filled when the model asked for tools.
func (l *LLM) Complete(ctx context.Context, messages []Message, tools []ToolDef, onText func(string)) (Message, error) {
	body, err := json.Marshal(chatRequest{Model: l.Model, Messages: messages, Tools: tools, Stream: true, Temperature: 0.2, MaxTokens: 4096})
	if err != nil {
		return Message{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(l.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Message{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+l.APIKey)
	client := l.HTTP
	if client == nil {
		client = &http.Client{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return Message{}, scrub(err, l.APIKey)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return Message{}, fmt.Errorf("the model gateway answered %d: %s", resp.StatusCode, strings.TrimSpace(strings.ReplaceAll(string(b), l.APIKey, "***")))
	}
	var (
		text    strings.Builder
		filter  thinkFilter
		calls   = map[int]*ToolCall{}
		order   []int
		scanner = bufio.NewScanner(resp.Body)
	)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var ch streamChunk
		if json.Unmarshal([]byte(data), &ch) != nil {
			continue
		}
		if ch.Error != nil {
			return Message{}, fmt.Errorf("the model gateway reported: %s", ch.Error.Message)
		}
		for _, c := range ch.Choices {
			if vis := filter.Write(c.Delta.Content); vis != "" {
				text.WriteString(vis)
				if onText != nil {
					onText(vis)
				}
			}
			for _, tc := range c.Delta.ToolCalls {
				cur := calls[tc.Index]
				if cur == nil {
					cur = &ToolCall{Type: "function"}
					calls[tc.Index] = cur
					order = append(order, tc.Index)
				}
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				cur.Function.Name += tc.Function.Name
				cur.Function.Arguments += tc.Function.Arguments
			}
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return Message{}, scrub(err, l.APIKey)
	}
	if tail := filter.Flush(); tail != "" {
		text.WriteString(tail)
		if onText != nil {
			onText(tail)
		}
	}
	msg := Message{Role: "assistant", Content: text.String()}
	for i, idx := range order {
		tc := calls[idx]
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d_%d", time.Now().UnixNano(), i)
		}
		if strings.TrimSpace(tc.Function.Arguments) == "" {
			tc.Function.Arguments = "{}"
		}
		msg.ToolCalls = append(msg.ToolCalls, *tc)
	}
	return msg, nil
}

func scrub(err error, key string) error {
	if key == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), key, "***"))
}

// thinkFilter removes <think>...</think> blocks from a stream. Tags can be split across chunks, so a possible tag prefix is
// held back until the next chunk settles it.
type thinkFilter struct {
	inside  bool
	pending string
}

const (
	thinkOpen  = "<think>"
	thinkClose = "</think>"
)

func (f *thinkFilter) Write(s string) string {
	s = f.pending + s
	f.pending = ""
	var out strings.Builder
	for len(s) > 0 {
		tag := thinkOpen
		if f.inside {
			tag = thinkClose
		}
		if i := strings.Index(s, tag); i >= 0 {
			if !f.inside {
				out.WriteString(s[:i])
			}
			s, f.inside = s[i+len(tag):], !f.inside
			continue
		}
		keep := 0 // the longest suffix of s that could start the tag
		for n := min(len(tag)-1, len(s)); n > 0; n-- {
			if strings.HasPrefix(tag, s[len(s)-n:]) {
				keep = n
				break
			}
		}
		if !f.inside {
			out.WriteString(s[:len(s)-keep])
		}
		f.pending = s[len(s)-keep:]
		break
	}
	return out.String()
}

func (f *thinkFilter) Flush() string {
	p := f.pending
	f.pending = ""
	if f.inside {
		return ""
	}
	return p
}
