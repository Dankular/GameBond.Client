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

// Limits on what the agent may schedule for itself. A follow-up costs a model run, so each one is bounded: how far ahead,
// how many are waiting, how long a chain of follow-ups may run, and how many automatic runs happen per hour.
const (
	MinFollowupDelay   = 30 * time.Second
	MaxFollowupDelay   = 24 * time.Hour
	MaxPending         = 8
	MaxChainDepth      = 3
	MaxAutoRunsPerHour = 20
)

// Followup is a check the agent asked to run later.
type Followup struct {
	ID          uint64    `json:"id"`
	Created     time.Time `json:"created"`
	Due         time.Time `json:"due"`
	Instruction string    `json:"instruction"` // what to check, written by the agent for its future self
	IncidentID  uint64    `json:"incident_id,omitempty"`
	Depth       int       `json:"depth"`               // 1 for the first follow-up of a chain
	WakeOn      []string  `json:"wake_on,omitempty"`   // event kinds that make it run early
	WakeLine    *int      `json:"wake_line,omitempty"` // restrict WakeOn to this line
	Reason      string    `json:"reason,omitempty"`    // why it ran: "due" or the event kind
	Title       string    `json:"title,omitempty"`     // the chip the user sees while it is being looked into
	Sensor      string    `json:"sensor,omitempty"`    // the sensor the check is mostly about
	Root        uint64    `json:"root,omitempty"`      // id of the first follow-up of this investigation
	Ran         time.Time `json:"ran,omitempty"`
	Cancelled   bool      `json:"cancelled,omitempty"`
}

// Scheduler keeps the pending follow-ups and decides which are due. It is saved so a restart does not forget them.
type Scheduler struct {
	mu      sync.Mutex
	now     func() time.Time
	items   []*Followup
	next    uint64
	runs    []time.Time // automatic runs in the last hour
	path    string
	changed func()
}

// NewScheduler returns a scheduler that saves to path ("" keeps it in memory).
func NewScheduler(path string) *Scheduler {
	s := &Scheduler{now: time.Now, path: path}
	s.load()
	return s
}

// Spec describes a follow-up to schedule.
type Spec struct {
	After       time.Duration
	Instruction string
	Title       string
	Sensor      string
	Incident    uint64
	Depth       int // chain depth of the run that asks for it (0 for a question, an incident or an insight)
	WakeOn      []string
	WakeLine    *int
	Root        uint64 // the investigation this continues; 0 starts a new one
}

// Add schedules a follow-up with no title or sensor.
func (s *Scheduler) Add(after time.Duration, instruction string, incident uint64, depth int, wake []string, line *int) (*Followup, error) {
	return s.AddSpec(Spec{After: after, Instruction: instruction, Incident: incident, Depth: depth, WakeOn: wake, WakeLine: line})
}

// AddSpec schedules a follow-up.
func (s *Scheduler) AddSpec(sp Spec) (*Followup, error) {
	after, instruction, incident, depth, wake, line := sp.After, sp.Instruction, sp.Incident, sp.Depth, sp.WakeOn, sp.WakeLine
	if instruction == "" {
		return nil, fmt.Errorf("say what to check")
	}
	if len(instruction) > 1200 {
		return nil, fmt.Errorf("keep the instruction under 1200 characters")
	}
	if after < MinFollowupDelay || after > MaxFollowupDelay {
		return nil, fmt.Errorf("a follow-up must be between %s and %s ahead", MinFollowupDelay, MaxFollowupDelay)
	}
	if depth >= MaxChainDepth {
		return nil, fmt.Errorf("this chain of follow-ups already has %d links; report what is known and stop, the user can ask for more", MaxChainDepth)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := 0
	for _, f := range s.items {
		if f.open() {
			pending++
			if f.Instruction == instruction {
				return nil, fmt.Errorf("an identical follow-up (#%d) is already waiting", f.ID)
			}
		}
	}
	if pending >= MaxPending {
		return nil, fmt.Errorf("%d follow-ups are already waiting; cancel one or wait", pending)
	}
	s.next++
	title := strings.TrimSpace(sp.Title)
	if title == "" || strings.EqualFold(title, "investigating") { // never a bare label: say what is being checked
		title = strings.TrimSpace(instruction)
		if i := strings.IndexAny(title, ".;:\n"); i > 0 {
			title = title[:i]
		}
		if len(title) > 56 {
			title = title[:56] + "\u2026"
		}
	}
	if len(title) > 80 {
		title = title[:80]
	}
	f := &Followup{ID: s.next, Created: s.now(), Due: s.now().Add(after), Instruction: instruction, IncidentID: incident, Depth: depth + 1, WakeOn: wake, WakeLine: line, Title: title, Sensor: sp.Sensor, Root: sp.Root}
	if f.Root == 0 {
		f.Root = f.ID
	}
	s.items = append(s.items, f)
	s.saveLocked()
	return f, nil
}

func (f *Followup) open() bool { return f.Ran.IsZero() && !f.Cancelled }

// Pending lists the waiting follow-ups, soonest first.
func (s *Scheduler) Pending() []Followup {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Followup
	for _, f := range s.items {
		if f.open() {
			out = append(out, *f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Due.Before(out[j].Due) })
	return out
}

// OpenInRoot reports whether any follow-up of the investigation is still waiting.
func (s *Scheduler) OpenInRoot(root uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.items {
		if f.Root == root && f.open() {
			return true
		}
	}
	return false
}

// CancelRoot drops every waiting follow-up of an investigation and returns how many.
func (s *Scheduler) CancelRoot(root uint64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, f := range s.items {
		if f.Root == root && f.open() {
			f.Cancelled = true
			n++
		}
	}
	if n > 0 {
		s.saveLocked()
	}
	return n
}

// Cancel drops a waiting follow-up.
func (s *Scheduler) Cancel(id uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.items {
		if f.ID == id && f.open() {
			f.Cancelled = true
			s.saveLocked()
			return true
		}
	}
	return false
}

// budgetLocked reports whether another automatic run fits in this hour.
func (s *Scheduler) budgetLocked() bool {
	cut := s.now().Add(-time.Hour)
	k := s.runs[:0]
	for _, t := range s.runs {
		if t.After(cut) {
			k = append(k, t)
		}
	}
	s.runs = k
	return len(s.runs) < MaxAutoRunsPerHour
}

// Spend records one automatic run (an incident analysis or a follow-up) against the hourly budget. It reports false, and
// records nothing, when the budget is used up.
func (s *Scheduler) Spend() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.budgetLocked() {
		return false
	}
	s.runs = append(s.runs, s.now())
	return true
}

// Due returns the follow-ups that should run now and marks them taken: those whose time has come, and those waiting for an
// event of the kind that just happened on the line. Nothing is returned while the hourly budget is used up; they stay
// pending and run when it frees.
func (s *Scheduler) Due(event string, line int) []Followup {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Followup
	for _, f := range s.items {
		if !f.open() {
			continue
		}
		reason := ""
		switch {
		case !s.now().Before(f.Due):
			reason = "due"
		case event != "" && contains(f.WakeOn, event) && (f.WakeLine == nil || *f.WakeLine == line):
			reason = event
		}
		if reason == "" || !s.budgetLocked() {
			continue
		}
		s.runs = append(s.runs, s.now())
		f.Ran, f.Reason = s.now(), reason
		out = append(out, *f)
	}
	if len(out) > 0 {
		s.saveLocked()
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func (s *Scheduler) saveLocked() {
	if s.path == "" {
		return
	}
	keep := s.items
	if len(keep) > 100 {
		keep = keep[len(keep)-100:]
	}
	raw, err := json.Marshal(struct {
		Next  uint64      `json:"next"`
		Items []*Followup `json:"items"`
	}{s.next, keep})
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.path), 0o755)
	tmp := s.path + ".tmp"
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, s.path)
	}
}

func (s *Scheduler) load() {
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var doc struct {
		Next  uint64      `json:"next"`
		Items []*Followup `json:"items"`
	}
	if json.Unmarshal(raw, &doc) == nil {
		s.next, s.items = doc.Next, doc.Items
	}
}
