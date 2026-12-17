package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"gamebond.local/nativeedge/client"
	"gamebond.local/nativeedge/dishwatch"
)

// dishConfig points the client at a Starlink dish serving one uplink.
type dishConfig struct {
	URL         string `json:"url"`
	UplinkIndex int    `json:"uplink_index"`
	IntervalMS  int    `json:"interval_ms"`
	// GridSeconds, when set, treats a repeating window on the wall clock as degraded for this uplink: Starlink
	// reconfigures on a fixed 15 s grid and the Ethernet link drops with it. GridOffsetMS is where in each period
	// the drop lands (about 8970 in the recorded journal, measured on the logged link_down time); the hint runs from GridLeadMS before it until
	// GridHoldMS after it. Off at 0.
	GridSeconds  int `json:"grid_seconds"`
	GridOffsetMS int `json:"grid_offset_ms"`
	GridLeadMS   int `json:"grid_lead_ms"`
	GridHoldMS   int `json:"grid_hold_ms"`
}

// gridWindow reports whether now falls inside the degraded window of a repeating grid, and how long until it
// ends (the hint's ttl). Pure so it can be tested against recorded outage times.
func gridWindow(now time.Time, periodMS, offsetMS, leadMS, holdMS int) (bool, time.Duration) {
	if periodMS <= 0 || leadMS < 0 || holdMS < 0 || leadMS+holdMS >= periodMS {
		return false, 0
	}
	phase := int(now.UnixMilli() % int64(periodMS))
	start := (offsetMS - leadMS + periodMS) % periodMS
	into := (phase - start + periodMS) % periodMS
	span := leadMS + holdMS
	if into <= span {
		return true, time.Duration(span-into) * time.Millisecond
	}
	return false, 0
}

// startDishGrid hints the sender around each grid drop so bulk steers off the dish line and redundancy is up
// before the drop rather than after the loss is noticed.
func startDishGrid(ctx context.Context, cfg *dishConfig, c *client.Client) {
	if cfg == nil || cfg.GridSeconds <= 0 {
		return
	}
	period := cfg.GridSeconds * 1000
	lead, hold := cfg.GridLeadMS, cfg.GridHoldMS
	if lead == 0 && hold == 0 {
		lead, hold = 700, 1800
	}
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		in := false
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				on, left := gridWindow(now, period, cfg.GridOffsetMS, lead, hold)
				if on {
					c.SetPathHint(cfg.UplinkIndex, true, left+200*time.Millisecond, "starlink_grid")
				} else if in {
					c.SetPathHint(cfg.UplinkIndex, false, 0, "starlink_grid_end")
				}
				in = on
			}
		}
	}()
}

type dishState struct {
	sync.Mutex
	on                         bool
	uplink                     int
	last                       dishwatch.Sample
	polls, failures, hintCount uint64
	hinted                     bool
	// Outages the dish reported since this client started. seenStart is the newest outage already counted;
	// the first sample only sets it, so history from before the start is not announced as new.
	seenStart  uint64
	seeded     bool
	newOutages map[string]uint64
	lastOutage *dishwatch.Outage
}

var dishStatus dishState

// noteOutages returns the outages newer than any seen before, oldest first. The caller holds the lock.
func (d *dishState) noteOutages(list []dishwatch.Outage) []dishwatch.Outage {
	var fresh []dishwatch.Outage
	for _, o := range list {
		if o.StartNS > d.seenStart {
			if d.seeded {
				fresh = append(fresh, o)
			}
			d.seenStart = o.StartNS
		}
	}
	d.seeded = true
	for _, o := range fresh {
		if d.newOutages == nil {
			d.newOutages = map[string]uint64{}
		}
		d.newOutages[dishwatch.CauseName(o.Cause)]++
		last := o
		d.lastOutage = &last
	}
	return fresh
}

const dishHintTTL = 4 * time.Second

// startDishWatch feeds the dish's own per-second loss and latency to the
// sender, which then steers bulk off that uplink and raises redundancy while
// the dish reports trouble. An unreachable dish is simply not a signal.
func startDishWatch(ctx context.Context, cfg *dishConfig, c *client.Client) {
	if cfg == nil || cfg.URL == "" {
		return
	}
	dishStatus.Lock()
	dishStatus.on, dishStatus.uplink = true, cfg.UplinkIndex
	dishStatus.Unlock()
	go dishwatch.Run(ctx, dishwatch.Config{URL: cfg.URL, Interval: time.Duration(cfg.IntervalMS) * time.Millisecond}, func(s dishwatch.Sample) {
		dishStatus.Lock()
		dishStatus.polls++
		if !s.OK {
			dishStatus.failures++
		} else {
			dishStatus.last = s
		}
		if s.OK && s.Degraded && !dishStatus.hinted {
			dishStatus.hintCount++
		}
		dishStatus.hinted = s.OK && s.Degraded
		var announce []dishwatch.Outage
		if s.OK {
			announce = dishStatus.noteOutages(s.Outages)
		}
		dishStatus.Unlock()
		for _, o := range announce {
			b, _ := json.Marshal(map[string]any{"status": "dish_outage", "uplink": cfg.UplinkIndex, "cause": dishwatch.CauseName(o.Cause),
				"cause_id": o.Cause, "ms": o.Duration.Milliseconds(), "switched": o.Switched})
			fmt.Println(string(b))
		}
		if s.OK {
			c.SetPathHint(cfg.UplinkIndex, s.Degraded, dishHintTTL, s.Reason)
		}
	})
}

func dishStatusDoc() any {
	dishStatus.Lock()
	defer dishStatus.Unlock()
	if !dishStatus.on {
		return nil
	}
	s := dishStatus.last
	listed := map[string]int{}
	for _, o := range s.Outages {
		listed[dishwatch.CauseName(o.Cause)]++
	}
	doc := map[string]any{"uplink": dishStatus.uplink, "polls": dishStatus.polls, "failures": dishStatus.failures,
		"hint_events": dishStatus.hintCount, "degraded": dishStatus.hinted, "reason": s.Reason,
		"drop_max_3s": s.DropMax3s, "latency_ms": s.LatencyMS, "baseline_ms": s.BaseMS,
		"down_mbps": s.DownMbps, "up_mbps": s.UpMbps,
		"outages_listed": listed, "outages_new_by_cause": dishStatus.newOutages}
	if o := dishStatus.lastOutage; o != nil {
		doc["last_new_outage"] = map[string]any{"cause": dishwatch.CauseName(o.Cause), "ms": o.Duration.Milliseconds(), "switched": o.Switched}
	}
	return doc
}
