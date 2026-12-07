package main

import (
	"sync/atomic"

	"gamebond.local/nativeedge/linkpolicy"
)

// linkUsageSnap is the latest per-link usage the metering tick computed. The status writer reads it, so it never
// touches the ledger from another goroutine.
var linkUsageSnap atomic.Pointer[map[string]any]

// linkUsageDocument is link_usage for the status file: per ledger key (the adapter index, else the uplink slot),
// today's and the billing cycle's wire bytes. Usage includes copies and repairs, as the dashboard says.
func linkUsageDocument(m *linkpolicy.Meter) map[string]any {
	out := map[string]any{}
	if m == nil {
		return out
	}
	for key, u := range m.UsageByKey() {
		out[key] = map[string]any{"daily_bytes": u.DailyBytes, "monthly_bytes": u.MonthlyBytes, "cycle_start": u.CycleStart}
	}
	return out
}

func publishLinkUsage(m *linkpolicy.Meter) {
	doc := linkUsageDocument(m)
	linkUsageSnap.Store(&doc)
}

// linkUsageDoc is what the status document reports; empty until the first metering tick.
func linkUsageDoc() map[string]any {
	if p := linkUsageSnap.Load(); p != nil {
		return *p
	}
	return map[string]any{}
}
