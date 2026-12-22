// Package nethistory keeps a time series of the numbers that describe the connection: per-line round-trip time, jitter and
// throughput, internet ping, loss and queue counters. The client's counters only grow and the status document is a single
// moment, so the assistant could not otherwise answer "what happened at 16:05" or "was it slower this morning". A sample is
// taken from the status document every few seconds; the last hours are kept at full resolution and the last week per
// minute, and the lot is saved so a restart does not erase it.
package nethistory

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// SampleEvery is how often Observe turns a status document into a sample.
	SampleEvery = 5 * time.Second
	fineKeep    = 6 * time.Hour
	coarseKeep  = 7 * 24 * time.Hour
	coarseStep  = time.Minute
	maxMetrics  = 128
)

// point is one metric over one coarse bucket (or one fine sample when n is 1).
type point struct {
	T        int64   `json:"t"` // unix seconds, start of the bucket
	Avg, Max float64 `json:"-"`
	Min      float64 `json:"-"`
	N        int     `json:"-"`
	sum      float64
}

type persisted struct {
	Fine   map[string][][4]float64 `json:"fine"`   // [t, value, 0, 0]
	Coarse map[string][][5]float64 `json:"coarse"` // [t, avg, min, max, n]
	Exits  []ExitChange            `json:"exits"`
}

// ExitChange records which exit carried the traffic from a moment on.
type ExitChange struct {
	At   int64  `json:"at"`
	Exit string `json:"exit"`
}

// Store is safe for concurrent use.
type Store struct {
	mu     sync.Mutex
	now    func() time.Time
	fine   map[string][]point
	coarse map[string][]point
	exits  []ExitChange
	last   map[string]float64 // previous counter values, for rates
	lastAt time.Time
	dirty  bool
}

// New returns an empty store.
func New() *Store {
	return &Store{now: time.Now, fine: map[string][]point{}, coarse: map[string][]point{}, last: map[string]float64{}}
}

func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	}
	return 0, false
}

func obj(v any) map[string]any { m, _ := v.(map[string]any); return m }

func list(v any) []any { l, _ := v.([]any); return l }

// Metrics derives the named values from one status document. rate maps a monotonically growing counter to its per-second
// growth since the previous call (a counter that went backwards was reset and gives no rate for that step).
func (s *Store) metrics(doc map[string]any, dt float64) map[string]float64 {
	out := map[string]float64{}
	rate := func(name string, v float64, scale float64) {
		prev, had := s.last[name]
		s.last[name] = v
		if had && dt > 0 && v >= prev {
			out[name] = (v - prev) / dt * scale
		}
	}
	tr := obj(doc["transport"])
	up := 0
	for _, p := range list(tr["paths"]) {
		m := obj(p)
		slot, ok := num(m["slot"])
		if !ok {
			continue
		}
		key := fmt.Sprintf("%d", int(slot))
		if v, ok := num(m["rtt_ms"]); ok {
			out["rtt_ms."+key] = v
		}
		if v, ok := num(m["rtt_jitter_ms"]); ok {
			out["jitter_ms."+key] = v
		}
		if v, ok := num(m["wire_rx_bytes"]); ok {
			rate("down_mbps."+key, v, 8/1e6)
		}
		if v, ok := num(m["wire_tx_bytes"]); ok {
			rate("up_mbps."+key, v, 8/1e6)
		}
		if b := obj(m["bfd"]); b != nil && b["state"] == "up" {
			up++
		}
	}
	if len(list(tr["paths"])) > 0 {
		out["lines_up"] = float64(up)
	}
	if q := obj(tr["queue"]); q != nil {
		if v, ok := num(q["Expired"]); ok {
			rate("queue_expired_per_s", v, 1)
		}
		if v, ok := num(q["PeakPackets"]); ok {
			out["queue_peak_packets"] = v
		}
	}
	if lc := obj(doc["loss_causes"]); lc != nil {
		if v, ok := num(obj(lc["upload"])["frames_lost_on_wire"]); ok {
			rate("upload_copies_lost_per_s", v, 1)
		}
		if v, ok := num(obj(lc["download"])["never_arrived"]); ok {
			rate("download_never_arrived_per_s", v, 1)
		}
		// the part a user can notice: TCP and UDP packets that never arrived (the rest are other protocols)
		tcp, ok1 := num(obj(lc["download"])["never_arrived_tcp"])
		udp, ok2 := num(obj(lc["download"])["never_arrived_udp"])
		if ok1 || ok2 {
			rate("download_lost_tcpudp_per_s", tcp+udp, 1)
		}
		if v, ok := num(obj(lc["local"])["loop_stalls"]); ok {
			rate("loop_stalls_per_s", v, 1)
		}
	}
	ping, okPings, n := 0.0, 0, 0
	for _, r := range list(obj(doc["internet_ping"])["results"]) {
		m := obj(r)
		n++
		if m["ok"] == true {
			okPings++
			if v, ok := num(m["ms"]); ok {
				ping += v
			}
		}
	}
	if n > 0 {
		out["ping_ok"] = float64(okPings)
		if okPings > 0 {
			out["ping_ms"] = ping / float64(okPings)
		}
	}
	return out
}

// Observe takes a sample from one status document. Calls closer together than SampleEvery are ignored.
func (s *Store) Observe(doc map[string]any) {
	if doc == nil || doc["state"] != "running" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.lastAt.IsZero() && now.Sub(s.lastAt) < SampleEvery-time.Second {
		return
	}
	dt := now.Sub(s.lastAt).Seconds()
	if s.lastAt.IsZero() {
		dt = 0
	}
	s.lastAt = now
	for name, v := range s.metrics(doc, dt) {
		if _, known := s.fine[name]; !known && len(s.fine) >= maxMetrics {
			continue
		}
		t := now.Unix()
		s.fine[name] = append(s.fine[name], point{T: t, Avg: v, Min: v, Max: v, N: 1, sum: v})
		s.addCoarse(name, t, v)
	}
	if ex, _ := obj(doc["exit"])["active"].(string); ex != "" && (len(s.exits) == 0 || s.exits[len(s.exits)-1].Exit != ex) {
		s.exits = append(s.exits, ExitChange{At: now.Unix(), Exit: ex})
		if len(s.exits) > 500 {
			s.exits = s.exits[len(s.exits)-500:]
		}
	}
	s.trim(now)
	s.dirty = true
}

func (s *Store) addCoarse(name string, t int64, v float64) {
	bucket := t / int64(coarseStep/time.Second) * int64(coarseStep/time.Second)
	c := s.coarse[name]
	if n := len(c); n > 0 && c[n-1].T == bucket {
		p := &c[n-1]
		p.sum += v
		p.N++
		p.Avg = p.sum / float64(p.N)
		p.Min, p.Max = math.Min(p.Min, v), math.Max(p.Max, v)
		return
	}
	s.coarse[name] = append(c, point{T: bucket, Avg: v, Min: v, Max: v, N: 1, sum: v})
}

func (s *Store) trim(now time.Time) {
	cut := now.Add(-fineKeep).Unix()
	for k, pts := range s.fine {
		i := sort.Search(len(pts), func(i int) bool { return pts[i].T >= cut })
		if i > 0 {
			s.fine[k] = append([]point(nil), pts[i:]...)
		}
	}
	cut = now.Add(-coarseKeep).Unix()
	for k, pts := range s.coarse {
		i := sort.Search(len(pts), func(i int) bool { return pts[i].T >= cut })
		if i > 0 {
			s.coarse[k] = append([]point(nil), pts[i:]...)
		}
	}
}

// Series is the answer to a query: one row per step, [unix seconds, average, min, max].
type Series struct {
	Metric string       `json:"metric"`
	StepS  int          `json:"step_seconds"`
	Rows   [][4]float64 `json:"rows"`
}

// Metrics lists the metric names that have data.
func (s *Store) Metrics() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.coarse))
	for k := range s.coarse {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Query returns a metric between from and to, at about maxRows rows (it uses the full-resolution samples while they cover
// the range and the per-minute ones otherwise, and merges neighbouring rows to stay under maxRows).
func (s *Store) Query(metric string, from, to time.Time, maxRows int) (Series, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxRows < 10 {
		maxRows = 10
	}
	src, step := s.coarse[metric], int(coarseStep/time.Second)
	if fine := s.fine[metric]; len(fine) > 0 && from.Unix() >= fine[0].T {
		src, step = fine, int(SampleEvery/time.Second)
	}
	if len(src) == 0 {
		return Series{}, fmt.Errorf("no data for metric %q (known: %s)", metric, strings.Join(s.namesLocked(), ", "))
	}
	var rows []point
	for _, p := range src {
		if p.T >= from.Unix() && p.T <= to.Unix() {
			rows = append(rows, p)
		}
	}
	merge := (len(rows) + maxRows - 1) / maxRows
	if merge < 1 {
		merge = 1
	}
	out := Series{Metric: metric, StepS: step * merge}
	for i := 0; i < len(rows); i += merge {
		end := min(i+merge, len(rows))
		sum, n, lo, hi := 0.0, 0, math.Inf(1), math.Inf(-1)
		for _, p := range rows[i:end] {
			sum += p.Avg * float64(p.N)
			n += p.N
			lo, hi = math.Min(lo, p.Min), math.Max(hi, p.Max)
		}
		out.Rows = append(out.Rows, [4]float64{float64(rows[i].T), round(sum / float64(n)), round(lo), round(hi)})
	}
	return out, nil
}

func (s *Store) namesLocked() []string {
	out := make([]string, 0, len(s.coarse))
	for k := range s.coarse {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func round(v float64) float64 { return math.Round(v*100) / 100 }

// Exits returns the exit changes newest last.
func (s *Store) Exits() []ExitChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ExitChange(nil), s.exits...)
}

// Save writes the store atomically.
func (s *Store) Save(path string) error {
	s.mu.Lock()
	doc := persisted{Fine: map[string][][4]float64{}, Coarse: map[string][][5]float64{}, Exits: append([]ExitChange(nil), s.exits...)}
	for k, pts := range s.fine {
		for _, p := range pts {
			doc.Fine[k] = append(doc.Fine[k], [4]float64{float64(p.T), p.Avg, 0, 0})
		}
	}
	for k, pts := range s.coarse {
		for _, p := range pts {
			doc.Coarse[k] = append(doc.Coarse[k], [5]float64{float64(p.T), p.Avg, p.Min, p.Max, float64(p.N)})
		}
	}
	s.dirty = false
	s.mu.Unlock()
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Dirty reports whether samples arrived since the last Save.
func (s *Store) Dirty() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.dirty }

// Load restores a saved store; a missing or unreadable file leaves the store empty.
func (s *Store) Load(path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var doc persisted
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, rows := range doc.Fine {
		for _, r := range rows {
			s.fine[k] = append(s.fine[k], point{T: int64(r[0]), Avg: r[1], Min: r[1], Max: r[1], N: 1, sum: r[1]})
		}
	}
	for k, rows := range doc.Coarse {
		for _, r := range rows {
			n := int(r[4])
			s.coarse[k] = append(s.coarse[k], point{T: int64(r[0]), Avg: r[1], Min: r[2], Max: r[3], N: n, sum: r[1] * float64(n)})
		}
	}
	s.exits = doc.Exits
	s.trim(s.now())
}
