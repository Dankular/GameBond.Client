package client

import (
	"sync/atomic"
	"time"
)

// Receive-gap diagnostics. They separate "the datagrams never reached this
// socket" (a long gap between socket reads) from "the engine was slow to take
// them" (a long block handing a frame to the engine loop). Both are measured
// at the reader goroutine, before any bond processing, so they say nothing
// about the bond protocol itself. They never change behaviour.

const (
	rxGapSlots = 16
	rxGapRing  = 8
	// rxGapEvent is the read gap recorded as an event. Peers send keepalives
	// well inside this, so a longer silence on a live socket is notable.
	rxGapEvent = 100 * time.Millisecond
)

type rxGapEventRec struct {
	atMS  atomic.Int64 // wall clock, unix ms, when the read resumed
	gapMS atomic.Int64
}

type rxGapSlot struct {
	last     atomic.Int64 // ns since rxGapBase of the previous read; 0 before the first
	reads    atomic.Uint64
	over100  atomic.Uint64
	over250  atomic.Uint64
	maxGap   atomic.Int64 // ns
	maxBlock atomic.Int64 // ns the channel send to the engine blocked
	block1ms atomic.Uint64
	ringN    atomic.Uint64
	ring     [rxGapRing]rxGapEventRec
}

var (
	rxGapBase = time.Now()
	rxGaps    [rxGapSlots]rxGapSlot
)

func rxNow() int64 { return int64(time.Since(rxGapBase)) + 1 }

func maxStore(a *atomic.Int64, v int64) {
	for {
		cur := a.Load()
		if v <= cur || a.CompareAndSwap(cur, v) {
			return
		}
	}
}

// noteRxRead records that slot's socket just returned a datagram.
func noteRxRead(slot int) {
	if slot < 0 || slot >= rxGapSlots {
		return
	}
	s := &rxGaps[slot]
	now := rxNow()
	prev := s.last.Swap(now)
	s.reads.Add(1)
	if prev == 0 {
		return
	}
	gap := now - prev
	maxStore(&s.maxGap, gap)
	if gap < int64(rxGapEvent) {
		return
	}
	// One reader goroutine owns each slot, so the ring has a single writer.
	// Store the entry fully before publishing it (ringN) and before counting
	// it, so a concurrent status read never pairs a new count with a stale entry.
	n := s.ringN.Load()
	e := &s.ring[n%rxGapRing]
	e.gapMS.Store(gap / int64(time.Millisecond))
	e.atMS.Store(time.Now().UnixMilli())
	s.ringN.Store(n + 1)
	if gap >= int64(250*time.Millisecond) {
		s.over250.Add(1)
	}
	s.over100.Add(1)
}

// noteRxBlock records how long handing one frame to the engine loop blocked.
func noteRxBlock(slot int, d time.Duration) {
	if slot < 0 || slot >= rxGapSlots {
		return
	}
	s := &rxGaps[slot]
	if d >= time.Millisecond {
		s.block1ms.Add(1)
	}
	maxStore(&s.maxBlock, int64(d))
}

// RxGapStats reports the per-slot receive-gap diagnostics for the status
// document, one entry per configured slot index that has seen a datagram.
func RxGapStats() []map[string]any {
	out := make([]map[string]any, 0, rxGapSlots)
	for i := range rxGaps {
		s := &rxGaps[i]
		reads := s.reads.Load()
		if reads == 0 {
			continue
		}
		n := s.ringN.Load()
		start := uint64(0)
		if n > rxGapRing {
			start = n - rxGapRing
		}
		recent := make([]map[string]any, 0, rxGapRing)
		for k := start; k < n; k++ {
			e := &s.ring[k%rxGapRing]
			recent = append(recent, map[string]any{"at_ms": e.atMS.Load(), "gap_ms": e.gapMS.Load()})
		}
		out = append(out, map[string]any{
			"slot": i, "reads": reads,
			"gaps_over_100ms": s.over100.Load(), "gaps_over_250ms": s.over250.Load(),
			"max_gap_ms":      float64(s.maxGap.Load()) / float64(time.Millisecond),
			"max_block_ms":    float64(s.maxBlock.Load()) / float64(time.Millisecond),
			"blocks_over_1ms": s.block1ms.Load(),
			"recent_gaps":     recent,
		})
	}
	return out
}
