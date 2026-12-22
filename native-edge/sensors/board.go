// Package sensors is the evidence layer under the assistant. Each sensor watches one part of the system (the lines, loss
// and recovery, the exits, this host, the send path, the internet) and turns what it sees into evidence: a short claim with
// the numbers behind it and a level. Sensors are plain heuristics that run all the time at no cost; each also has a scope
// (the tools it may use and a brief) so a model sub-agent can be asked to dig deeper into just that part and report back.
// The orchestrating agent reads the evidence board, not the raw data, and the insight rules correlate evidence across
// sensors into summaries and follow-ups.
package sensors

import (
	"sort"
	"sync"
	"time"
)

// Level says how much an item matters.
type Level int

const (
	Info       Level = iota // routine: something happened and was handled
	Notable                 // worth mentioning in a summary
	Concerning              // the connection was or is hurt
)

func (l Level) String() string { return [...]string{"info", "notable", "concerning"}[l] }

// MarshalText makes levels readable in JSON.
func (l Level) MarshalText() ([]byte, error) { return []byte(l.String()), nil }

// Evidence is one claim from one sensor.
type Evidence struct {
	ID      uint64         `json:"id"`
	At      time.Time      `json:"at"`
	Sensor  string         `json:"sensor"`
	Subject string         `json:"subject"` // "line 0", "exit 62.x", "host", "path", "internet"
	Kind    string         `json:"kind"`
	Level   Level          `json:"level"`
	Claim   string         `json:"claim"`
	Data    map[string]any `json:"data,omitempty"`
	Count   int            `json:"count,omitempty"` // how many times this was seen inside the cooldown
}

// Board keeps recent evidence. Identical claims (same sensor, subject and kind) inside the cooldown are folded into one
// item with a count, unless the level rises.
type Board struct {
	mu       sync.Mutex
	items    []Evidence
	next     uint64
	Cooldown time.Duration
	subs     []chan Evidence
}

// NewBoard returns a board that keeps the newest 3000 items.
func NewBoard() *Board { return &Board{Cooldown: 20 * time.Second} }

// Add records evidence and returns the stored item.
func (b *Board) Add(ev Evidence) Evidence {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := len(b.items) - 1; i >= 0 && ev.At.Sub(b.items[i].At) < b.Cooldown; i-- {
		o := &b.items[i]
		if o.Sensor == ev.Sensor && o.Subject == ev.Subject && o.Kind == ev.Kind && ev.Level <= o.Level {
			if o.Count == 0 {
				o.Count = 1
			}
			o.Count++
			return *o
		}
	}
	b.next++
	ev.ID = b.next
	b.items = append(b.items, ev)
	if len(b.items) > 3000 {
		b.items = b.items[len(b.items)-3000:]
	}
	for _, ch := range b.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	return ev
}

// Subscribe returns new evidence as it arrives.
func (b *Board) Subscribe() <-chan Evidence {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch := make(chan Evidence, 64)
	b.subs = append(b.subs, ch)
	return ch
}

// Filter selects evidence.
type Filter struct {
	Sensor, Subject string
	Since           time.Time
	Min             Level
	Limit           int
}

// Query returns matching evidence, oldest first, the newest Limit of them.
func (b *Board) Query(f Filter) []Evidence {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Evidence
	for _, e := range b.items {
		if (f.Sensor == "" || e.Sensor == f.Sensor) && (f.Subject == "" || e.Subject == f.Subject) && !e.At.Before(f.Since) && e.Level >= f.Min {
			out = append(out, e)
		}
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[len(out)-f.Limit:]
	}
	return out
}

// Tally counts evidence per sensor and level since a time.
func (b *Board) Tally(since time.Time) map[string]map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]map[string]int{}
	for _, e := range b.items {
		if e.At.Before(since) {
			continue
		}
		m := out[e.Sensor]
		if m == nil {
			m = map[string]int{}
			out[e.Sensor] = m
		}
		n := e.Count
		if n == 0 {
			n = 1
		}
		m[e.Level.String()] += n
	}
	return out
}

// Top returns the most important evidence since a time: concerning first, then notable, newest first within a level.
func (b *Board) Top(since time.Time, limit int) []Evidence {
	ev := b.Query(Filter{Since: since, Min: Notable})
	sort.SliceStable(ev, func(i, j int) bool {
		if ev[i].Level != ev[j].Level {
			return ev[i].Level > ev[j].Level
		}
		return ev[i].At.After(ev[j].At)
	})
	if limit > 0 && len(ev) > limit {
		ev = ev[:limit]
	}
	return ev
}
