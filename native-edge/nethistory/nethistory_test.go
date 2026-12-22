package nethistory

import (
	"path/filepath"
	"testing"
	"time"
)

func doc(rx, tx, expired float64, rtt float64, exit string) map[string]any {
	return map[string]any{
		"state": "running",
		"exit":  map[string]any{"active": exit},
		"transport": map[string]any{
			"paths": []any{map[string]any{"slot": 0.0, "rtt_ms": rtt, "rtt_jitter_ms": 2.0, "wire_rx_bytes": rx, "wire_tx_bytes": tx, "bfd": map[string]any{"state": "up"}}},
			"queue": map[string]any{"Expired": expired},
		},
		"internet_ping": map[string]any{"results": []any{map[string]any{"ok": true, "ms": 20.0}, map[string]any{"ok": true, "ms": 40.0}, map[string]any{"ok": false}}},
	}
}

func TestRatesAndSeries(t *testing.T) {
	s := New()
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	s.Observe(doc(0, 0, 0, 50, "a"))
	now = now.Add(5 * time.Second)
	s.Observe(doc(5_000_000, 625_000, 10, 60, "a")) // 8 Mbit/s down, 1 Mbit/s up over 5 s
	got, err := s.Query("down_mbps.0", now.Add(-time.Minute), now, 100)
	if err != nil || len(got.Rows) != 1 || got.Rows[0][1] != 8 {
		t.Fatal("down rate wrong", got, err)
	}
	if up, _ := s.Query("up_mbps.0", now.Add(-time.Minute), now, 100); len(up.Rows) != 1 || up.Rows[0][1] != 1 {
		t.Fatal("up rate wrong", up)
	}
	if q, _ := s.Query("queue_expired_per_s", now.Add(-time.Minute), now, 100); len(q.Rows) != 1 || q.Rows[0][1] != 2 {
		t.Fatal("expiry rate wrong", q)
	}
	if p, _ := s.Query("ping_ms", now.Add(-time.Minute), now, 100); len(p.Rows) != 1 || p.Rows[0][1] != 30 {
		t.Fatal("ping average of the working targets wrong", p)
	}
	if _, err := s.Query("nope", now.Add(-time.Minute), now, 10); err == nil {
		t.Fatal("unknown metric must say which exist")
	}
}

func TestCounterResetGivesNoRateAndExitsAreRecorded(t *testing.T) {
	s := New()
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	s.Observe(doc(9_000_000, 0, 100, 50, "a"))
	now = now.Add(5 * time.Second)
	s.Observe(doc(100, 0, 0, 50, "b")) // the client restarted: counters are back near zero
	if got, _ := s.Query("down_mbps.0", now.Add(-time.Minute), now, 100); len(got.Rows) != 0 {
		t.Fatal("a reset counter produced a rate", got)
	}
	if ex := s.Exits(); len(ex) != 2 || ex[1].Exit != "b" {
		t.Fatal("exit change not recorded", ex)
	}
}

func TestSaveAndLoadKeepTheSeries(t *testing.T) {
	s := New()
	now := time.Now()
	s.now = func() time.Time { return now }
	s.Observe(doc(0, 0, 0, 50, "a"))
	now = now.Add(5 * time.Second)
	s.Observe(doc(100, 0, 0, 70, "a"))
	path := filepath.Join(t.TempDir(), "h.json")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	r := New()
	r.now = func() time.Time { return now }
	r.Load(path)
	got, err := r.Query("rtt_ms.0", now.Add(-time.Hour), now, 100)
	if err != nil || len(got.Rows) == 0 {
		t.Fatal("series lost over save and load", got, err)
	}
}

func TestRowsAreMergedToTheRequestedCount(t *testing.T) {
	s := New()
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	for i := 0; i < 600; i++ {
		s.Observe(doc(0, 0, 0, float64(i%10), "a"))
		now = now.Add(5 * time.Second)
	}
	got, _ := s.Query("rtt_ms.0", now.Add(-time.Hour), now, 50)
	if len(got.Rows) > 50 || len(got.Rows) < 25 {
		t.Fatal("not merged to the requested size", len(got.Rows))
	}
}
