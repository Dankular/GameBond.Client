package assistant

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"gamebond.local/nativeedge/sensors"
)

// The model reads numbers and can misread or invent them. Every figure it puts in a fact tile is therefore checked against
// the text it was actually shown (the brief, the evidence board, the tool results, the incident record): a figure that
// appears nowhere in it is marked unverified and the panel says so, instead of presenting it as fact. This follows the
// pattern in the network-forensics agent literature: deterministic tools produce the records, the model reasons over them,
// and what it claims must be traceable back to a record.

var numberRe = regexp.MustCompile(`\d+(?:\.\d+)?`)

func numbersIn(s string) []float64 {
	var out []float64
	for _, m := range numberRe.FindAllString(s, -1) {
		if v, err := strconv.ParseFloat(m, 64); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// grounded is a set of numbers seen in the data, including each one scaled by 1000 and 1/1000 so "480 ms" matches "0.48 s".
type grounded []float64

func newGrounded(corpus string) grounded {
	nums := numbersIn(corpus)
	g := make(grounded, 0, len(nums)*3)
	for _, v := range nums {
		g = append(g, v, v*1000, v/1000)
	}
	return g
}

func (g grounded) has(v float64) bool {
	tol := math.Max(0.06, 0.02*math.Abs(v)) // the model rounds: 479.6 ms becomes 480 ms
	for _, c := range g {
		if math.Abs(c-v) <= tol {
			return true
		}
	}
	return false
}

// verifyFacts marks every fact whose figures are not in the corpus and returns how many it marked. Whole numbers up to 1
// are always allowed (zero lost is the common, uninteresting case).
func verifyFacts(r *Report, corpus string) int {
	g := newGrounded(corpus)
	n := 0
	for i := range r.Facts {
		for _, v := range numbersIn(r.Facts[i].Value) {
			if v <= 1 && v == math.Trunc(v) {
				continue
			}
			if !g.has(v) {
				r.Facts[i].Unverified = true
				n++
				break
			}
		}
	}
	return n
}

// validCites keeps only the evidence ids that exist on the board, so a citation cannot point at nothing.
func validCites(ids []uint64, exists func(uint64) bool) []uint64 {
	var out []uint64
	seen := map[uint64]bool{}
	for _, id := range ids {
		if exists(id) && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func parseCites(v string) []uint64 {
	var out []uint64
	for _, m := range numberRe.FindAllString(strings.ReplaceAll(v, "#", " "), -1) {
		if n, err := strconv.ParseUint(m, 10, 64); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func str1(v any) string { s, _ := v.(string); return s }

// confidence is computed from the evidence behind a report, never from what the model says about itself: it needs
// citations from more than one sensor, every figure found in the data and no recorded dissent. A short basis line says
// why, so the reader can weigh it, and any dissent is stated rather than averaged away.
func confidence(cited []sensors.Evidence, unchecked int, dissent []string) (level, basis string) {
	sens := map[string]bool{}
	for _, e := range cited {
		sens[e.Sensor] = true
	}
	var parts []string
	switch len(cited) {
	case 0:
		parts = append(parts, "no evidence cited")
	default:
		parts = append(parts, fmt.Sprintf("%d item(s) from %d sensor(s)", len(cited), len(sens)))
	}
	if unchecked > 0 {
		parts = append(parts, fmt.Sprintf("%d figure(s) not found in the data", unchecked))
	}
	if len(dissent) > 0 {
		d := dissent[0]
		if len(dissent) > 1 {
			d += fmt.Sprintf(" (+%d more)", len(dissent)-1)
		}
		parts = append(parts, "a sensor disagreed: "+d)
	}
	switch {
	case len(cited) == 0 || unchecked > 0:
		level = "low"
	case len(sens) >= 2 && len(dissent) == 0:
		level = "high"
	default:
		level = "medium"
	}
	return level, strings.Join(parts, "; ")
}
