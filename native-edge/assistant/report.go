package assistant

import (
	"regexp"
	"strconv"
	"strings"
)

// Fact is one measured figure shown as a tile: a label, a value with its unit, and how it reads (ok, warn, bad or empty).
type Fact struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Level string `json:"level,omitempty"`
	// Unverified is set when a figure of the value appears nowhere in the data the assistant was shown.
	Unverified bool `json:"unverified,omitempty"`
}

// ChartRef asks the sidebar to draw a metric.
type ChartRef struct {
	Metric  string `json:"metric"`
	Minutes int    `json:"minutes"`
}

// Report is what the agent says, in the shape the sidebar shows: a headline, up to four fact tiles, optional detail and
// charts, and a "next" line only when the user can act. The sidebar is a report surface, not a chat transcript.
type Report struct {
	Headline string     `json:"headline"`
	Facts    []Fact     `json:"facts,omitempty"`
	Detail   string     `json:"detail,omitempty"`
	Charts   []ChartRef `json:"charts,omitempty"`
	Next     string     `json:"next,omitempty"`
	Cites    []uint64   `json:"cites,omitempty"` // evidence-board ids the headline rests on
	// Confidence and Basis are computed from the evidence, never taken from the model: see (*Service).ground.
	Confidence string `json:"confidence,omitempty"`
	Basis      string `json:"basis,omitempty"`
	Status     string `json:"status,omitempty"` // resolved, ongoing or worse, for investigation checks
}

const reportFormat = `Write the reply in exactly this form, one item per line, nothing before or after:
HEADLINE: the verdict in one sentence of at most 14 words, starting with the state (for example "Stable: every failure today was absorbed.")
FACTS: up to four figures separated by " | ", each "Label: value unit [ok|warn|bad]" (for example "Lost for good: 0 [ok] | Recovery: 480 ms [ok] | Failures: 6 in 1 h | Single-line time: 3.1 s")
DETAIL: at most three short sentences with the evidence and the reasoning; optional
CHART: metric minutes; optional, at most two lines, metric one of rtt_ms.0 rtt_ms.1 jitter_ms.0 jitter_ms.1 down_mbps.0 down_mbps.1 up_mbps.0 up_mbps.1 queue_expired_per_s upload_copies_lost_per_s, minutes 5 to 360, only where a picture beats a sentence
CITE: the evidence-board ids (#N) your headline rests on, for example "CITE: #12 #15"; omit if you used none
NEXT: only if absorption failed or was partial and the user can do something about it; otherwise omit the line`

var keyLine = regexp.MustCompile(`(?i)^\s*(?:[-*#>]+\s*)?\**\s*(HEADLINE|FACTS|DETAIL|CHART|NEXT|CITE|STATUS)\s*\**\s*:\s*\**\s*(.*)$`)
var factLevel = regexp.MustCompile(`(?i)\s*[\[(](ok|warn|bad)[\])]\s*$`)
var chartDirective = regexp.MustCompile(`\{\{\s*chart\s+([\w.]+)\s+(\d+)\s*\}\}`)

// parseReport reads the agent's reply. A reply that ignores the form still works: its first line becomes the headline and
// the rest the detail.
func parseReport(text string) Report {
	var r Report
	text = strings.TrimSpace(text)
	var cur string
	var detail []string
	loose := []string{}
	for _, line := range strings.Split(text, "\n") {
		if m := keyLine.FindStringSubmatch(line); m != nil {
			cur = strings.ToUpper(m[1])
			v := strings.TrimSpace(m[2])
			switch cur {
			case "HEADLINE":
				r.Headline = v
			case "FACTS":
				r.Facts = append(r.Facts, parseFacts(v)...)
			case "DETAIL":
				if v != "" {
					detail = append(detail, v)
				}
			case "CHART":
				if c, ok := parseChart(v); ok && len(r.Charts) < 2 {
					r.Charts = append(r.Charts, c)
				}
			case "NEXT":
				r.Next = v
			case "CITE":
				r.Cites = append(r.Cites, parseCites(v)...)
			case "STATUS":
				v = strings.ToLower(v)
				switch {
				case strings.HasPrefix(v, "resolved"):
					r.Status = "resolved"
				case strings.HasPrefix(v, "worse"):
					r.Status = "worse"
				default:
					r.Status = "ongoing"
				}
			}
			continue
		}
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if m := chartDirective.FindStringSubmatch(t); m != nil {
			n, _ := strconv.Atoi(m[2])
			if len(r.Charts) < 2 {
				r.Charts = append(r.Charts, ChartRef{m[1], clamp(n)})
			}
			continue
		}
		switch cur {
		case "DETAIL":
			detail = append(detail, strings.TrimLeft(t, "-*• "))
		case "NEXT":
			r.Next += " " + t
		default:
			loose = append(loose, t)
		}
	}
	if r.Headline == "" && len(loose) > 0 { // the agent ignored the form
		r.Headline, loose = strings.Trim(loose[0], "*_ "), loose[1:]
	}
	detail = append(detail, loose...)
	r.Detail = strings.TrimSpace(strings.Join(detail, "\n"))
	r.Next = strings.TrimSpace(r.Next)
	if len(r.Facts) > 4 {
		r.Facts = r.Facts[:4]
	}
	r.Headline = strings.Trim(r.Headline, "*_ ")
	return r
}

func clamp(n int) int {
	if n < 5 {
		return 5
	}
	if n > 360 {
		return 360
	}
	return n
}

func parseFacts(v string) []Fact {
	var out []Fact
	for _, part := range strings.Split(v, "|") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		level := ""
		if m := factLevel.FindStringSubmatch(part); m != nil {
			level = strings.ToLower(m[1])
			part = strings.TrimSpace(part[:len(part)-len(m[0])])
		}
		i := strings.Index(part, ":")
		if i <= 0 {
			continue
		}
		out = append(out, Fact{Label: strings.Trim(part[:i], "*_ "), Value: strings.Trim(strings.TrimSpace(part[i+1:]), "*_ "), Level: level})
	}
	return out
}

func parseChart(v string) (ChartRef, bool) {
	f := strings.Fields(strings.NewReplacer("{{", " ", "}}", " ", "chart", " ").Replace(v))
	if len(f) < 2 {
		return ChartRef{}, false
	}
	n, err := strconv.Atoi(f[1])
	if err != nil {
		return ChartRef{}, false
	}
	return ChartRef{f[0], clamp(n)}, true
}
