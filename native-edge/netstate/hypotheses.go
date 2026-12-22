package netstate

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// hypotheses ranks probable underlying faults for an incident from rules over its events. They are leads for the assistant
// to confirm with tools, not conclusions: every one names what would confirm or rule it out.
func (e *Engine) hypotheses(in *Incident, doc map[string]any) []Hypothesis {
	var downs, stalls, spikes, exp, loss, ports, switches []Event
	var outages, comps []Event
	for _, ev := range in.Events {
		switch ev.Kind {
		case LinkDown:
			downs = append(downs, ev)
		case ProcessStall:
			if f64(ev.Detail["stall_ms"]) >= 150 {
				stalls = append(stalls, ev)
			}
		case LatencySpike:
			spikes = append(spikes, ev)
		case QueueExpiry:
			exp = append(exp, ev)
		case LossBurst, NeverArrived:
			loss = append(loss, ev)
		case AdapterEvent:
			if strings.HasPrefix(str(ev.Detail["source"]), "evt:ports") || strings.Contains(strings.ToLower(str(ev.Detail["note"])), "ports") {
				ports = append(ports, ev)
			}
		case ExitSwitched:
			switches = append(switches, ev)
		case FullOutage, InternetLost:
			outages = append(outages, ev)
		case ComponentFailed:
			comps = append(comps, ev)
		}
	}
	var out []Hypothesis
	add := func(h Hypothesis) { out = append(out, h) }

	byLine := map[int][]Event{}
	for _, d := range downs {
		byLine[d.Line] = append(byLine[d.Line], d)
	}
	correlated := correlatedDowns(downs, 1500*time.Millisecond)
	nearStall := 0
	for _, d := range downs {
		for _, s := range stalls {
			if d.At.Sub(s.At) < 3*time.Second && s.At.Sub(d.At) < 3*time.Second {
				nearStall++
				break
			}
		}
	}
	if len(stalls) > 0 && len(downs) > 0 && nearStall*2 >= len(downs) {
		worst := 0.0
		for _, s := range stalls {
			worst = math.Max(worst, f64(s.Detail["stall_ms"]))
		}
		add(Hypothesis{Fault: "This PC or the client process stalled (starved of CPU, paused by the garbage collector, or the host hung), and the failure detector blamed the lines",
			Confidence: pick(correlated >= 1, "high", "medium"),
			Evidence: []string{fmt.Sprintf("%d of %d line failures came within 3 s of a client process stall; longest stall %.0f ms", nearStall, len(downs), worst),
				fmt.Sprintf("%d failures hit two lines at the same moment", correlated)},
			Check: "metrics_history loop_stalls_per_s and the Windows event log at that time; CPU, disk and memory pressure; a stall is not seen by either ISP"})
	}

	if correlated >= 2 && correlated*2 >= len(downs) && !(len(stalls) > 0 && nearStall*2 >= len(downs)) {
		h := Hypothesis{Fault: "Something common to both lines failed, not either ISP: the exit, or the route to it", Confidence: "medium",
			Evidence: []string{fmt.Sprintf("%d of %d failures hit both lines within 1.5 s of each other, with no client stall at the time", correlated, len(downs))},
			Check:    "exit_history for failures on the exit and whether another exit answered; the exit's own log lines (`line link_down ...`) for the same moments"}
		for _, s := range e.servers {
			if s.Failed > 0 {
				h.Evidence = append(h.Evidence, fmt.Sprintf("exit %s has %.0f recorded health failures (state %s)", s.Address, s.Failed, s.State))
				h.Confidence = "high"
			}
		}
		add(h)
	}

	for line, ds := range byLine {
		if len(ds) < 2 || len(ds)*5 < len(downs)*4 && len(byLine) > 1 {
			continue
		}
		silence, oneWay := 0, 0
		for _, d := range ds {
			switch str(d.Detail["cause"]) {
			case "silence":
				silence++
			case "peer_not_hearing_us":
				oneWay++
			}
		}
		ev := []string{fmt.Sprintf("line %d failed %d times in this incident (%d silence, %d exit-not-hearing-us)", line, len(ds), silence, oneWay)}
		if len(byLine) == 1 || correlated*2 < len(downs) {
			if period, ok := periodic(times(ds)); ok {
				ev = append(ev, fmt.Sprintf("the failures repeat about every %s: something periodic (a scheduled task or burst on this PC, Wi-Fi scanning, ISP maintenance, a neighbour on the same radio)", period.Round(time.Second)))
			}
			for _, sp := range spikes {
				if sp.Line == line {
					ev = append(ev, fmt.Sprintf("its latency also spiked: %s", sp.Summary))
					break
				}
			}
			fault := fmt.Sprintf("Line %d's own access path is unstable (its ISP, radio or cable), while the other line is fine", line)
			if oneWay > silence {
				fault = fmt.Sprintf("On line %d our frames stop reaching the exit while its frames still reach us: upload-path loss on that line", line)
			}
			add(Hypothesis{Fault: fault, Confidence: pick(len(ds) >= 3, "medium", "low"), Evidence: ev,
				Check: fmt.Sprintf("metrics_history rtt_ms.%d and jitter_ms.%d around the failures; outage_events slot=%d for a longer pattern; compare with the other line", line, line, line)})
		}
	}

	if len(downs) == 0 && (len(loss) > 0 || len(spikes) > 0) {
		ev := []string{}
		for _, l := range loss {
			ev = append(ev, l.Summary)
		}
		for _, s := range spikes {
			ev = append(ev, s.Summary)
		}
		add(Hypothesis{Fault: "Congestion or bufferbloat on a line (it is saturated, or a queue upstream filled) rather than a link failure", Confidence: pick(len(loss) > 0 && len(spikes) > 0, "medium", "low"),
			Evidence: ev, Check: "metrics_history down_mbps.N and up_mbps.N at that moment: was a line at its capacity? and queue_expired_per_s"})
	}

	if len(exp) > 0 {
		ev := []string{}
		for _, x := range exp {
			ev = append(ev, x.Summary)
			if flows := list(x.Detail["top_flows"]); len(flows) > 0 {
				f := obj(flows[0])
				ev = append(ev, fmt.Sprintf("the flow losing the most packets: %s (%.0f expired, waited %.1f to %.1f ms)", str(f["flow"]), f64(f["expired"]), f64(f["wait_min_ms"]), f64(f["wait_max_ms"])))
			}
		}
		if p, ok := periodic(times(exp)); ok {
			ev = append(ev, fmt.Sprintf("the bursts repeat about every %s", p.Round(time.Second)))
		}
		add(Hypothesis{Fault: "A local application sends short-lived bursts that the send queue drops as too old (not a line fault)", Confidence: "medium", Evidence: ev,
			Check: "loss_report: queue_expired_by_tag and queue_expired_top_flows name the flow and class"})
	}

	if len(ports) > 0 {
		ev := []string{}
		for _, p := range ports {
			ev = append(ev, p.Summary)
		}
		add(Hypothesis{Fault: "Windows ran out of ephemeral ports (a process opened thousands of sockets), which breaks new connections and sends", Confidence: "medium", Evidence: ev,
			Check: "the evt:ports note names the process that held them; outage_events kinds=[adapter_event]"})
	}

	for _, sw := range switches {
		reason := str(sw.Detail["reason"])
		if strings.Contains(reason, "no reply") {
			add(Hypothesis{Fault: fmt.Sprintf("Exit %s stopped answering and the client moved to %s", str(sw.Detail["from"]), str(sw.Detail["to"])), Confidence: "medium",
				Evidence: []string{sw.Summary}, Check: "exit_history; the old exit's own log and whether it was being deployed or drained at the time"})
		}
	}

	for _, c := range comps {
		add(Hypothesis{Fault: "A driver, adapter or capture component failed on this PC", Confidence: "medium", Evidence: []string{c.Summary}, Check: "outage_events kinds=[component_down, adapter_event]"})
	}

	if len(outages) > 0 && len(downs) == 0 {
		add(Hypothesis{Fault: "Lines report up but traffic does not get through: the exit or the internet beyond it is not answering", Confidence: "low",
			Evidence: []string{outages[0].Summary}, Check: "exit_history; whether pings work through another exit"})
	}

	if len(out) == 0 {
		add(Hypothesis{Fault: "A brief disturbance with no clear single cause", Confidence: "low", Evidence: []string{fmt.Sprintf("%d events, none matching a known pattern", len(in.Events))}, Check: "metrics_history and outage_events around the time"})
	}
	rank := map[string]int{"high": 0, "medium": 1, "low": 2}
	sort.SliceStable(out, func(i, j int) bool { return rank[out[i].Confidence] < rank[out[j].Confidence] })
	return out
}

func pick(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}

func times(evs []Event) []time.Time {
	out := make([]time.Time, len(evs))
	for i, e := range evs {
		out[i] = e.At
	}
	return out
}

// correlatedDowns counts failures that hit a second line within window of one on another line.
func correlatedDowns(downs []Event, window time.Duration) int {
	n := 0
	for i, a := range downs {
		for j, b := range downs {
			if i != j && a.Line != b.Line && math.Abs(float64(a.At.Sub(b.At))) <= float64(window) {
				n++
				break
			}
		}
	}
	return n
}

// periodic reports whether at least four moments repeat at a steady interval, and that interval. Intervals that are whole
// multiples of the shortest still count (a missed beat is not irregular).
func periodic(ts []time.Time) (time.Duration, bool) {
	if len(ts) < 4 {
		return 0, false
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].Before(ts[j]) })
	var gaps []float64
	for i := 1; i < len(ts); i++ {
		if g := ts[i].Sub(ts[i-1]).Seconds(); g >= 2 { // events inside one disturbance are not a period
			gaps = append(gaps, g)
		}
	}
	if len(gaps) < 3 {
		return 0, false
	}
	sorted := append([]float64(nil), gaps...)
	sort.Float64s(sorted)
	base := sorted[0]
	if base < 5 {
		base = sorted[len(sorted)/4]
	}
	fit := 0
	for _, g := range gaps {
		k := math.Round(g / base)
		if k >= 1 && math.Abs(g-k*base) <= 0.2*base {
			fit++
		}
	}
	if float64(fit) >= 0.75*float64(len(gaps)) {
		return time.Duration(base * float64(time.Second)), true
	}
	return 0, false
}
