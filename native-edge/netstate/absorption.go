package netstate

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// absorption judges an incident by what the bond is for: line failures are expected and are not themselves faults. The
// question is whether the connection hid them. "absorbed" means the user saw nothing (no packet lost for good, no loss of
// internet, no moment without a line); "partial" means some traffic was lost for good; "failed" means every line was out
// or the internet stopped answering.
func absorption(in *Incident, stats map[string]any) map[string]any {
	type span struct{ from, to time.Time }
	var spans []span
	failures := 0
	for _, ev := range in.Events {
		switch ev.Kind {
		case LinkDown:
			failures++
		case LinkUp:
			if ms := f64(ev.Detail["down_ms"]); ms > 0 {
				spans = append(spans, span{ev.At.Add(-time.Duration(ms) * time.Millisecond), ev.At})
			}
		}
	}
	// time with at least one line out: the union of the intervals, because that is the time redundancy was gone
	sort.Slice(spans, func(i, j int) bool { return spans[i].from.Before(spans[j].from) })
	var exposed time.Duration
	var cur *span
	for i := range spans {
		s := spans[i]
		if cur == nil || s.from.After(cur.to) {
			if cur != nil {
				exposed += cur.to.Sub(cur.from)
			}
			c := s
			cur = &c
		} else if s.to.After(cur.to) {
			cur.to = s.to
		}
	}
	if cur != nil {
		exposed += cur.to.Sub(cur.from)
	}
	full := f64(stats["longest_full_outage_ms"])
	lost := f64(stats["download_never_arrived_tcp_udp"])
	other := math.Max(0, f64(stats["download_never_arrived"])-lost)
	internetLost := false
	for _, ev := range in.Events {
		if ev.Kind == InternetLost || ev.Kind == FullOutage {
			internetLost = true
		}
	}
	verdict, reasons := "absorbed", []string{}
	switch {
	case full > 0 || internetLost:
		verdict = "failed"
		if full > 0 {
			reasons = append(reasons, fmt.Sprintf("every line was out for %.1f s", full/1000))
		}
		if internetLost {
			reasons = append(reasons, "internet pings failed")
		}
	case lost > 0:
		verdict = "partial"
		reasons = append(reasons, fmt.Sprintf("%.0f TCP/UDP download packets were lost for good", lost))
	}
	if verdict == "absorbed" && failures > 0 {
		reasons = append(reasons, fmt.Sprintf("%d line failure(s) were covered by the other line; nothing was lost for good", failures))
	}
	if other > 0 {
		reasons = append(reasons, fmt.Sprintf("%.0f packets of other protocols (not TCP/UDP) never arrived; no TCP or UDP was affected", other))
	}
	return map[string]any{
		"other_protocol_packets_lost": other,
		"verdict":                     verdict, "reasons": reasons, "line_failures": failures,
		"time_without_redundancy_ms": exposed.Milliseconds(), "time_with_no_line_ms": full,
		"packets_lost_for_good": lost, "upload_copies_lost_covered_by_other_line": stats["upload_copies_lost"],
	}
}
