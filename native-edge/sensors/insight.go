package sensors

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Followup is a re-check an insight asks for. It is carried out by the assistant (a model run) and is bounded by the same
// limits as any follow-up the agent schedules itself.
type Followup struct {
	After       time.Duration
	Instruction string
	WakeOn      []string
	Sensor      string // the sensor the re-check is mostly about
}

// Fact is one figure of an insight, shown as a tile.
type Fact struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Level string `json:"level,omitempty"`
}

// Insight is a conclusion drawn from evidence across sensors by plain rules, with no model involved.
type Insight struct {
	Key      string    `json:"key"`
	At       time.Time `json:"at"`
	Level    Level     `json:"level"`
	Title    string    `json:"title"`
	Headline string    `json:"headline,omitempty"` // the one-line verdict; defaults to Title
	Facts    []Fact    `json:"facts,omitempty"`
	Text     string    `json:"text"`
	Evidence []uint64  `json:"evidence,omitempty"` // board ids the conclusion rests on
	Followup *Followup `json:"-"`
	Kind     string    `json:"kind,omitempty"`   // "security" for cards about devices
	Device   *Device   `json:"device,omitempty"` // the device a card is about, when known
}

// Device is who a security card is about.
type Device struct {
	MAC    string `json:"mac,omitempty"`
	IP     string `json:"ip,omitempty"`
	Name   string `json:"name,omitempty"`
	Vendor string `json:"vendor,omitempty"`
}

// Window is how far back the insight rules look.
const Window = 30 * time.Minute

// Insights evaluates the rules over the board and returns the ones that are new: each key is reported at most once per its
// cooldown, so a steady situation is not repeated. Call it every few seconds.
func (m *Manager) Insights(now time.Time) []Insight {
	if m.seen == nil {
		m.seen = map[string]time.Time{}
	}
	ev := m.Board.Query(Filter{Since: now.Add(-Window)})
	var all []Insight
	all = append(all, ruleNotAbsorbed(ev)...)
	all = append(all, ruleCommonCause(ev)...)
	all = append(all, ruleSlowRecovery(ev)...)
	all = append(all, rulePeriodicSender(ev)...)
	all = append(all, ruleWeakLine(ev)...)
	all = append(all, ruleSecurity(ev)...)
	all = append(all, ruleHomeNet(ev)...)
	all = append(all, ruleDigest(ev, now)...)
	var out []Insight
	for _, in := range all {
		cool := 15 * time.Minute
		switch {
		case strings.HasPrefix(in.Key, "digest"):
			cool = Window
		case strings.HasPrefix(in.Key, "homenet:"):
			cool = time.Hour
		case strings.HasPrefix(in.Key, "security:"):
			cool = time.Hour
		case strings.HasPrefix(in.Key, "weak"):
			cool = 2 * time.Hour
		}
		if last, ok := m.seen[in.Key]; ok && now.Sub(last) < cool {
			continue
		}
		m.seen[in.Key] = now
		in.At = now
		if in.Headline == "" {
			in.Headline = in.Title
		}
		out = append(out, in)
	}
	return out
}

func ids(ev []Evidence) []uint64 {
	out := make([]uint64, 0, len(ev))
	for _, e := range ev {
		out = append(out, e.ID)
	}
	return out
}

func count(e Evidence) int {
	if e.Count > 1 {
		return e.Count
	}
	return 1
}

func ruleNotAbsorbed(ev []Evidence) []Insight {
	var bad []Evidence
	for _, e := range ev {
		if e.Level == Concerning && (e.Kind == "lost_for_good" || (e.Kind == "failure" && strings.Contains(e.Claim, "no other line")) || e.Kind == "unreachable") {
			bad = append(bad, e)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	last := bad[len(bad)-1]
	return []Insight{{Key: "not_absorbed", Level: Concerning, Title: "A failure was not absorbed",
		Text:     fmt.Sprintf("%s. Everything the bond is meant to hide was visible here: %d concerning item(s) in the last 30 minutes.", last.Claim, len(bad)),
		Evidence: ids(bad),
		Followup: &Followup{Sensor: "loss", After: 5 * time.Minute, WakeOn: []string{"full_outage", "internet_unreachable", "packets_never_arrived"},
			Instruction: "A failure was not absorbed (" + last.Claim + "). Check whether it recurred since: any all-lines-out, internet loss or packets lost for good. Say whether the bond is now absorbing failures cleanly and, if not, why not."}}}
}

func ruleCommonCause(ev []Evidence) []Insight {
	var fails, stalls []Evidence
	for _, e := range ev {
		switch {
		case e.Sensor == "link" && e.Kind == "failure":
			fails = append(fails, e)
		case e.Sensor == "host" && e.Kind == "stall":
			stalls = append(stalls, e)
		}
	}
	var together []Evidence
	for i, a := range fails {
		for _, b := range fails[i+1:] {
			if a.Subject != b.Subject && b.At.Sub(a.At) <= 2*time.Second {
				together = append(together, a, b)
			}
		}
	}
	if len(together) == 0 {
		return nil
	}
	for _, f := range together {
		for _, s := range stalls {
			if d := f.At.Sub(s.At); d < 3*time.Second && d > -3*time.Second {
				return []Insight{{Key: "common_cause_host", Level: Notable, Title: "Both lines failed together with a client stall",
					Text:     fmt.Sprintf("Both lines failed within 2 s of each other and %s. The cause is this PC or the client process, not the lines.", s.Claim),
					Evidence: append(ids(together), s.ID)}}
			}
		}
	}
	return []Insight{{Key: "common_cause_shared", Level: Notable, Title: "Both lines failed together",
		Text:     "Both lines failed within 2 s of each other with no client stall: something common to both (the exit, the route to it, or this PC's network stack).",
		Evidence: ids(together),
		Followup: &Followup{Sensor: "exit", After: 10 * time.Minute, WakeOn: []string{"link_down"}, Instruction: "Both lines failed together earlier with no client stall. Check whether it recurred and whether the exit recorded health failures; say whether the cause looks like the exit or this PC."}}}
}

func ruleSlowRecovery(ev []Evidence) []Insight {
	var out []Insight
	byLine := map[string][]float64{}
	for _, e := range ev {
		if e.Sensor == "link" && e.Kind == "recovery" {
			byLine[e.Subject] = append(byLine[e.Subject], f64(e.Data["down_ms"]))
		}
	}
	for sub, ms := range byLine {
		for _, e := range ev {
			if e.Sensor == "link" && e.Kind == "recovery" && e.Subject == sub && e.Level >= Notable {
				out = append(out, Insight{Key: "slow_recovery " + sub, Level: e.Level, Title: "A line was slow to recover",
					Text:     fmt.Sprintf("%s (median recovery this window: %.0f ms over %d recoveries). Traffic stayed on the other line meanwhile unless noted otherwise.", e.Claim, percentile(ms, .5), len(ms)),
					Evidence: []uint64{e.ID},
					Followup: &Followup{Sensor: "link", After: 10 * time.Minute, WakeOn: []string{"link_down"}, Instruction: fmt.Sprintf("%s was slow to recover earlier (%s). Compare its recovery times since with before; say whether recovery is back to normal.", sub, e.Claim)}})
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func rulePeriodicSender(ev []Evidence) []Insight {
	for i := len(ev) - 1; i >= 0; i-- {
		if e := ev[i]; e.Sensor == "path" && e.Data["period_s"] != nil {
			return []Insight{{Key: "periodic_sender", Level: Notable, Title: "Something on this PC sends in bursts on a schedule",
				Text: e.Claim + ". The bursts are dropped by the local send queue, not by a line.", Evidence: []uint64{e.ID}}}
		}
	}
	return nil
}

func ruleWeakLine(ev []Evidence) []Insight {
	fails := map[string]float64{}
	for _, e := range ev {
		if e.Sensor == "link" && e.Kind == "reliability" {
			fails[e.Subject] = f64(e.Data["failures_1h"])
		}
	}
	if len(fails) == 0 {
		return nil
	}
	worst, total := "", 0.0
	for s, n := range fails {
		total += n
		if worst == "" || n > fails[worst] {
			worst = s
		}
	}
	if fails[worst] < 20 || fails[worst] < total*0.8 {
		return nil
	}
	return []Insight{{Key: "weak " + worst, Level: Info, Title: worst + " is the weak line",
		Text: fmt.Sprintf("%s accounts for %.0f of %.0f failures in the last hour. Each is absorbed by the other line, but those are moments without redundancy. Worth fixing for headroom; not an outage.", worst, fails[worst], total)}}
}

func ruleDigest(ev []Evidence, now time.Time) []Insight {
	failures, concerning, notable := 0, 0, 0
	var rec []float64
	for _, e := range ev {
		n := count(e)
		switch {
		case e.Sensor == "link" && e.Kind == "failure":
			failures += n
		case e.Sensor == "link" && e.Kind == "recovery":
			rec = append(rec, f64(e.Data["down_ms"]))
		}
		switch e.Level {
		case Concerning:
			concerning += n
		case Notable:
			notable += n
		}
	}
	if failures == 0 || concerning > 0 {
		return nil // nothing to report, or the specific insights already say it
	}
	lost := Fact{Label: "Lost for good", Value: "0", Level: "ok"}
	facts := []Fact{{Label: "Line failures", Value: fmt.Sprint(failures)}, {Label: "Recovery median", Value: dur(percentile(rec, .5)), Level: "ok"}, {Label: "95% within", Value: dur(percentile(rec, .95)), Level: "ok"}, lost}
	return []Insight{{Key: "digest", Level: Info, Title: "Last 30 minutes", Headline: fmt.Sprintf("%d line failure(s), all absorbed.", failures), Facts: facts,
		Text: fmt.Sprintf("%d line failure(s), all absorbed: nothing lost for good and no moment without a line. Recovery median %.0f ms, 95%% within %.0f ms.%s",
			failures, percentile(rec, .5), percentile(rec, .95), map[bool]string{true: fmt.Sprintf(" %d other item(s) worth a look.", notable), false: ""}[notable > 0])}}
}

func dur(ms float64) string {
	if ms >= 1000 {
		return fmt.Sprintf("%.1f s", ms/1000)
	}
	return fmt.Sprintf("%.0f ms", ms)
}
