package assistant

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// A case file is the investigation's memory. Each hypothesis is open, supported or refuted, with the evidence ids for and
// against it, so a follow-up continues the case instead of rediscovering it, and a refuted idea is not proposed again.

type Hypothesis struct {
	Text    string    `json:"text"`
	Status  string    `json:"status"` // open, supported, refuted
	For     []uint64  `json:"for,omitempty"`
	Against []uint64  `json:"against,omitempty"`
	Updated time.Time `json:"updated"`
}

type Case struct {
	Key        string       `json:"key"`
	Hypotheses []Hypothesis `json:"hypotheses"`
	Updated    time.Time    `json:"updated"`
}

type CaseFiles struct {
	mu    sync.Mutex
	path  string
	now   func() time.Time
	cases map[string]*Case
}

const (
	maxCases      = 40
	maxHypotheses = 8
)

func newCaseFiles(dir string, now func() time.Time) *CaseFiles {
	if now == nil {
		now = time.Now
	}
	c := &CaseFiles{now: now, cases: map[string]*Case{}}
	if dir != "" {
		c.path = filepath.Join(dir, "cases.json")
		if raw, err := os.ReadFile(c.path); err == nil {
			var list []*Case
			if json.Unmarshal(raw, &list) == nil {
				for _, x := range list {
					c.cases[x.Key] = x
				}
			}
		}
	}
	return c
}

func caseKey(incident, root uint64) string {
	if incident > 0 {
		return fmt.Sprintf("incident %d", incident)
	}
	if root > 0 {
		return fmt.Sprintf("investigation %d", root)
	}
	return ""
}

// Update sets one hypothesis (matched by its text, case-insensitively) and adds the evidence ids.
func (c *CaseFiles) Update(key, text, status string, forIDs, againstIDs []uint64) error {
	if key == "" {
		return fmt.Errorf("no incident or investigation to attach the hypothesis to")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("a hypothesis needs text")
	}
	if status != "open" && status != "supported" && status != "refuted" {
		return fmt.Errorf("status must be open, supported or refuted")
	}
	if len(text) > 240 {
		text = text[:240]
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cs := c.cases[key]
	if cs == nil {
		if len(c.cases) >= maxCases {
			c.dropOldest()
		}
		cs = &Case{Key: key}
		c.cases[key] = cs
	}
	var h *Hypothesis
	for i := range cs.Hypotheses {
		if strings.EqualFold(cs.Hypotheses[i].Text, text) {
			h = &cs.Hypotheses[i]
		}
	}
	if h == nil {
		if len(cs.Hypotheses) >= maxHypotheses {
			return fmt.Errorf("the case already holds %d hypotheses; refute or reuse one", maxHypotheses)
		}
		cs.Hypotheses = append(cs.Hypotheses, Hypothesis{Text: text})
		h = &cs.Hypotheses[len(cs.Hypotheses)-1]
	}
	h.Status = status
	h.For = union(h.For, forIDs)
	h.Against = union(h.Against, againstIDs)
	h.Updated = c.now()
	cs.Updated = h.Updated
	c.save()
	return nil
}

func union(a, b []uint64) []uint64 {
	seen := map[uint64]bool{}
	var out []uint64
	for _, x := range append(append([]uint64(nil), a...), b...) {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func (c *CaseFiles) dropOldest() {
	var oldest string
	var at time.Time
	for k, v := range c.cases {
		if oldest == "" || v.Updated.Before(at) {
			oldest, at = k, v.Updated
		}
	}
	delete(c.cases, oldest)
}

// Text is the case as the agent reads it.
func (c *CaseFiles) Text(key string) string {
	if key == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cs := c.cases[key]
	if cs == nil || len(cs.Hypotheses) == 0 {
		return ""
	}
	hs := append([]Hypothesis(nil), cs.Hypotheses...)
	sort.SliceStable(hs, func(i, j int) bool { return hs[i].Updated.Before(hs[j].Updated) })
	var b strings.Builder
	fmt.Fprintf(&b, "Case file for %s (your own earlier hypotheses; do not re-propose a refuted one):", key)
	for _, h := range hs {
		fmt.Fprintf(&b, "\n- [%s] %s", h.Status, h.Text)
		if len(h.For) > 0 {
			fmt.Fprintf(&b, " (for: %s)", idList(h.For))
		}
		if len(h.Against) > 0 {
			fmt.Fprintf(&b, " (against: %s)", idList(h.Against))
		}
	}
	return b.String()
}

func idList(ids []uint64) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = fmt.Sprintf("#%d", id)
	}
	return strings.Join(s, " ")
}

func (c *CaseFiles) save() {
	if c.path == "" {
		return
	}
	list := make([]*Case, 0, len(c.cases))
	for _, v := range c.cases {
		list = append(list, v)
	}
	raw, _ := json.Marshal(list)
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return
	}
	tmp := c.path + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, c.path)
	}
}
