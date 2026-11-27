package gatewaycfg

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Confirm window limits (docs/gateway-config.md section 2).
const (
	DefaultConfirm = 90 * time.Second
	MinConfirm     = 15 * time.Second
	MaxConfirm     = 600 * time.Second
)

var (
	// ErrStaleRevision is returned by Confirm when the revision is not the pending one.
	ErrStaleRevision = errors.New("stale revision: not the pending configuration")
	// ErrNoPending is returned by Revert when nothing is waiting for confirmation.
	ErrNoPending = errors.New("no pending configuration")
	// ErrConfirmRange is returned for a confirm window outside 15..600 s (0 means permanent).
	ErrConfirmRange = errors.New("confirm window must be 0 (permanent) or between 15 and 600 seconds")
)

// ValidationFailed carries the validation errors of a rejected document.
type ValidationFailed struct{ Errors []ValidationError }

func (e *ValidationFailed) Error() string {
	if len(e.Errors) == 0 {
		return "validation failed"
	}
	s := fmt.Sprintf("validation failed: %s: %s", e.Errors[0].Path, e.Errors[0].Message)
	if len(e.Errors) > 1 {
		s += fmt.Sprintf(" (and %d more)", len(e.Errors)-1)
	}
	return s
}

// Clock abstracts time for the confirm timer so tests can drive it.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is the stoppable half of time.Timer.
type Timer interface{ Stop() bool }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) AfterFunc(d time.Duration, f func()) Timer {
	return time.AfterFunc(d, f)
}

// Result is the outcome of the last command (state.json "last_result").
type Result struct {
	ID     string            `json:"id"`
	Action string            `json:"action"`
	OK     bool              `json:"ok"`
	Error  string            `json:"error"`
	Errors []ValidationError `json:"errors"`
	At     int64             `json:"at"`
}

// PendingInfo describes the unconfirmed configuration in state.json.
type PendingInfo struct {
	Revision        int64  `json:"revision"`
	AppliedAt       int64  `json:"applied_at"`
	ConfirmDeadline int64  `json:"confirm_deadline"`
	TimeoutSeconds  int    `json:"timeout_seconds"`
	Note            string `json:"note"`
	Actor           string `json:"actor,omitempty"`
}

// State is gw/state.json.
type State struct {
	Generated         int64                     `json:"generated"`
	ActiveRevision    int64                     `json:"active_revision"`
	ConfirmedRevision int64                     `json:"confirmed_revision"`
	Pending           *PendingInfo              `json:"pending"`
	LastResult        Result                    `json:"last_result"`
	Appliers          map[string]map[string]any `json:"appliers"`
	History           []HistoryMeta             `json:"history"`
	DefaultsInEffect  bool                      `json:"defaults_in_effect"`
	// RollbackError is non-empty when a rollback or revert could not restore the previous
	// configuration; the stack may not match any stored revision. Loud on purpose.
	RollbackError string `json:"rollback_error,omitempty"`
	// Recovery describes what startup recovery did (for example reverting an unconfirmed revision).
	Recovery string `json:"recovery,omitempty"`
}

type pendingState struct {
	cfg      *Config
	actor    string
	note     string
	applied  time.Time
	deadline time.Time // zero when permanent
	timeout  time.Duration
}

// Manager is the transaction manager. See docs/gateway-config.md section 2.
//
// Locking: mu serialises transactions (it is held while appliers run); sm guards the fields that
// State() reads so state.json can still be written during a slow apply. A field is written only
// with both mu and sm held and may be read with either.
type Manager struct {
	store    *Store
	initErr  error
	appliers []Applier

	mu           sync.Mutex
	sm           sync.RWMutex
	clock        Clock
	logf         func(format string, args ...any)
	applyTimeout time.Duration

	defaults     *Config
	defaultsMu   sync.Mutex // serialises writeDefaults (called from both the state and the command loop)
	lastDefaults []byte     // last bytes written to defaults.json (guarded by defaultsMu)
	confirmed    *Config
	active       *Config
	pending      *pendingState
	timer        Timer
	lastRev      int64
	history      []HistoryMeta
	last         Result
	rollbackErr  string
	recovery     string
	recovered    bool

	dirty atomic.Bool
}

var applierRank = map[string]int{"dns": 0, "dhcp": 1, "firewall": 2}

// NewManager builds a manager over dir (the gw directory). Appliers run in the order dns, dhcp,
// firewall regardless of the argument order; unknown names run last in the given order.
func NewManager(dir string, appliers ...Applier) *Manager {
	ap := append([]Applier(nil), appliers...)
	sort.SliceStable(ap, func(i, j int) bool {
		ri, oki := applierRank[ap[i].Name()]
		rj, okj := applierRank[ap[j].Name()]
		if !oki {
			ri = 99
		}
		if !okj {
			rj = 99
		}
		return ri < rj
	})
	m := &Manager{
		appliers:     ap,
		clock:        realClock{},
		logf:         log.Printf,
		applyTimeout: 30 * time.Second,
		last:         Result{OK: true},
	}
	m.store, m.initErr = NewStore(dir)
	return m
}

// SetClock replaces the clock (tests).
func (m *Manager) SetClock(c Clock) { m.mu.Lock(); m.clock = c; m.mu.Unlock() }

// SetLogger replaces the logger.
func (m *Manager) SetLogger(f func(format string, args ...any)) {
	m.mu.Lock()
	m.logf = f
	m.mu.Unlock()
}

// SetDefaults sets the document describing today's behaviour. It is what a revert or a failed
// first apply restores when nothing was ever confirmed, and the base for the first diff.
func (m *Manager) SetDefaults(c *Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sm.Lock()
	m.defaults = Clone(c)
	m.sm.Unlock()
}

// Store exposes the persistence layer (history and audit readers for the HTTP side).
func (m *Manager) Store() *Store { return m.store }

func (m *Manager) markDirty() { m.dirty.Store(true) }

func (m *Manager) validateAll(c *Config) []ValidationError {
	errs := Validate(c)
	if len(errs) > 0 {
		return errs // appliers assume a structurally valid document
	}
	for _, a := range m.appliers {
		errs = append(errs, safeValidate(a, c)...)
	}
	return errs
}

func safeValidate(a Applier, c *Config) (errs []ValidationError) {
	defer func() {
		if r := recover(); r != nil {
			errs = append(errs, ValidationError{Message: fmt.Sprintf("%s validator panicked: %v", a.Name(), r)})
		}
	}()
	return a.Validate(c)
}

func safeApply(ctx context.Context, a Applier, c *Config) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return a.Apply(ctx, c)
}

// Validate normalises a copy of c and runs the generic and every applier check.
func (m *Manager) Validate(c *Config) []ValidationError {
	if c == nil {
		return Validate(nil)
	}
	cp := Clone(c)
	Normalize(cp)
	return m.validateAll(cp)
}

// Current returns a copy of the document in effect: the active (possibly pending) config, else
// today's defaults, else nil.
func (m *Manager) Current() *Config {
	m.sm.RLock()
	defer m.sm.RUnlock()
	return Clone(m.currentLocked())
}

func (m *Manager) currentLocked() *Config {
	if m.active != nil {
		return m.active
	}
	return m.defaults
}

// Diff compares the normalised c with the document in effect.
func (m *Manager) Diff(c *Config) []Change {
	cp := Clone(c)
	Normalize(cp)
	m.sm.RLock()
	cur := m.currentLocked()
	m.sm.RUnlock()
	ch := Diff(cur, cp)
	if ch == nil {
		ch = []Change{}
	}
	return ch
}

func checkConfirm(d time.Duration) error {
	if d == 0 {
		return nil
	}
	if d < MinConfirm || d > MaxConfirm {
		return ErrConfirmRange
	}
	return nil
}

func (m *Manager) audit(actor, action string, rev int64, err error, summary string) {
	e := AuditEntry{At: m.clock.Now().Unix(), Actor: actor, Action: action, Revision: rev, OK: err == nil, DiffSummary: summary}
	if err != nil {
		e.Error = err.Error()
	}
	if aerr := m.store.AppendAudit(e); aerr != nil {
		m.logf("gateway-config: audit write failed: %v", aerr)
	}
}

func (m *Manager) setHistory(meta HistoryMeta, cfg *Config) {
	if err := m.store.SaveHistory(&HistoryDoc{HistoryMeta: meta, Config: cfg}); err != nil {
		m.logf("gateway-config: history write failed: %v", err)
	}
	m.sm.Lock()
	replaced := false
	for i := range m.history {
		if m.history[i].Revision == meta.Revision {
			m.history[i] = meta
			replaced = true
		}
	}
	if !replaced {
		m.history = append([]HistoryMeta{meta}, m.history...)
		sort.SliceStable(m.history, func(i, j int) bool { return m.history[i].Revision > m.history[j].Revision })
		if len(m.history) > HistoryLimit {
			m.history = m.history[:HistoryLimit]
		}
	}
	m.sm.Unlock()
}

func (m *Manager) setHistoryState(rev int64, state string) {
	d, err := m.store.LoadHistory(rev)
	if err != nil {
		return
	}
	d.State = state
	m.setHistory(d.HistoryMeta, d.Config)
}

func (m *Manager) stopTimer() {
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
}

// rollbackBase is what the stack must return to: the last confirmed config, else today's defaults.
func (m *Manager) rollbackBase() *Config {
	if m.confirmed != nil {
		return m.confirmed
	}
	return m.defaults
}

// reapply pushes base to every applier in order and returns the failures.
func (m *Manager) reapply(base *Config) []string {
	if base == nil {
		return []string{"no previous configuration or defaults to restore"}
	}
	var fails []string
	for _, a := range m.appliers {
		ctx, cancel := context.WithTimeout(context.Background(), m.applyTimeout)
		err := safeApply(ctx, a, base)
		cancel()
		if err != nil {
			fails = append(fails, fmt.Sprintf("%s: %v", a.Name(), err))
		}
	}
	return fails
}

func (m *Manager) setRollbackErr(s string) {
	m.sm.Lock()
	m.rollbackErr = s
	m.sm.Unlock()
	m.markDirty()
}

// Apply stages c as pending, applies it and starts the confirm timer. confirm == 0 applies permanently.
func (m *Manager) Apply(c *Config, note string, confirm time.Duration) error {
	return m.ApplyAs("api", c, note, confirm)
}

// ApplyAs is Apply with an actor name for the audit log and history.
func (m *Manager) ApplyAs(actor string, c *Config, note string, confirm time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.transact(actor, "apply", c, note, confirm)
}

// Restore re-applies a stored revision as a new revision.
func (m *Manager) Restore(rev int64, confirm time.Duration) error {
	return m.RestoreAs("api", rev, confirm)
}

func (m *Manager) RestoreAs(actor string, rev int64, confirm time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, err := m.store.LoadHistory(rev)
	if err != nil || d.Config == nil {
		if err == nil {
			err = errors.New("stored document is empty")
		}
		err = fmt.Errorf("restore revision %d: %w", rev, err)
		m.audit(actor, "restore", rev, err, "")
		return err
	}
	return m.transact(actor, "restore", d.Config, fmt.Sprintf("restore of revision %d", rev), confirm)
}

func (m *Manager) transact(actor, action string, c *Config, note string, confirm time.Duration) error {
	if err := checkConfirm(confirm); err != nil {
		m.audit(actor, action, 0, err, "")
		return err
	}
	if m.initErr != nil {
		return fmt.Errorf("gateway store unavailable: %w", m.initErr)
	}
	if c == nil {
		err := &ValidationFailed{Errors: Validate(nil)}
		m.audit(actor, action, 0, err, "")
		return err
	}
	cfg := Clone(c)
	Normalize(cfg)
	if errs := m.validateAll(cfg); len(errs) > 0 {
		err := &ValidationFailed{Errors: errs}
		m.audit(actor, action, 0, err, "")
		return err
	}
	summary := summarizeChanges(Diff(m.currentLocked(), cfg))

	now := m.clock.Now()
	rev := now.UnixMilli()
	if rev <= m.lastRev {
		rev = m.lastRev + 1
	}
	m.lastRev = rev
	cfg.Revision = rev
	cfg.UpdatedAt = now.UTC().Format(time.RFC3339)
	cfg.Note = note

	prev := m.rollbackBase()
	pf := &PendingFile{Config: cfg, Actor: actor, Note: note, AppliedAt: now.Unix(), TimeoutSeconds: int(confirm / time.Second)}
	if confirm > 0 {
		pf.ConfirmDeadline = now.Add(confirm).Unix()
	}
	if prev != nil {
		pf.PreviousRevision = prev.Revision
	}
	// Persist before touching the stack: a crash from here on is recovered by reverting.
	if err := m.store.SavePending(pf); err != nil {
		err = fmt.Errorf("persist pending: %w", err)
		m.audit(actor, action, rev, err, summary)
		return err
	}
	m.stopTimer()
	superseded := m.pending
	meta := HistoryMeta{Revision: rev, At: now.Unix(), Actor: actor, Note: note, State: "pending"}
	m.setHistory(meta, cfg)
	if superseded != nil {
		m.setHistoryState(superseded.cfg.Revision, "reverted")
	}

	var failErr error
	for _, a := range m.appliers {
		ctx, cancel := context.WithTimeout(context.Background(), m.applyTimeout)
		err := safeApply(ctx, a, cfg)
		cancel()
		if err != nil {
			failErr = fmt.Errorf("apply %s: %w", a.Name(), err)
			break
		}
	}
	if failErr == nil && confirm == 0 {
		if err := m.store.SaveConfig(cfg); err != nil {
			failErr = fmt.Errorf("persist config: %w", err)
		}
	}
	if failErr != nil {
		fails := m.reapply(prev)
		if err := m.store.ClearPending(); err != nil {
			m.logf("gateway-config: clear pending: %v", err)
		}
		meta.State = "failed"
		m.setHistory(meta, cfg)
		m.sm.Lock()
		m.pending = nil
		m.active = prev
		m.sm.Unlock()
		if len(fails) > 0 {
			msg := "ROLLBACK FAILED, stack may not match any stored revision: " + strings.Join(fails, "; ")
			m.logf("gateway-config: %s", msg)
			m.setRollbackErr(msg)
			failErr = fmt.Errorf("%w; %s", failErr, msg)
		} else {
			m.setRollbackErr("")
		}
		m.audit(actor, action, rev, failErr, summary)
		m.markDirty()
		return failErr
	}

	m.setRollbackErr("")
	if confirm == 0 {
		if err := m.store.ClearPending(); err != nil {
			m.logf("gateway-config: clear pending: %v", err)
		}
		meta.State = "confirmed"
		m.setHistory(meta, cfg)
		m.sm.Lock()
		m.pending = nil
		m.confirmed = cfg
		m.active = cfg
		m.sm.Unlock()
	} else {
		m.sm.Lock()
		m.pending = &pendingState{cfg: cfg, actor: actor, note: note, applied: now, deadline: now.Add(confirm), timeout: confirm}
		m.active = cfg
		m.sm.Unlock()
		m.timer = m.clock.AfterFunc(confirm, func() { m.onTimeout(rev) })
	}
	m.audit(actor, action, rev, nil, summary)
	m.markDirty()
	return nil
}

func (m *Manager) onTimeout(rev int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil || m.pending.cfg.Revision != rev {
		return
	}
	m.logf("gateway-config: revision %d was not confirmed in time, reverting", rev)
	err := m.revertLocked("timer", "auto_revert")
	r := Result{Action: "auto_revert", OK: err == nil, At: m.clock.Now().Unix()}
	if err != nil {
		r.Error = err.Error()
	}
	m.SetLastResult(r)
}

// Confirm makes the pending revision permanent.
func (m *Manager) Confirm(rev int64) error { return m.ConfirmAs("api", rev) }

func (m *Manager) ConfirmAs(actor string, rev int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil || m.pending.cfg.Revision != rev {
		err := fmt.Errorf("%w (revision %d)", ErrStaleRevision, rev)
		m.audit(actor, "confirm", rev, err, "")
		return err
	}
	p := m.pending
	if err := m.store.SaveConfig(p.cfg); err != nil {
		err = fmt.Errorf("persist config: %w", err)
		m.audit(actor, "confirm", rev, err, "")
		return err // still pending: the timer reverts it
	}
	m.stopTimer()
	if err := m.store.ClearPending(); err != nil {
		m.logf("gateway-config: clear pending: %v", err)
	}
	m.setHistory(HistoryMeta{Revision: rev, At: m.clock.Now().Unix(), Actor: p.actor, Note: p.note, State: "confirmed"}, p.cfg)
	m.sm.Lock()
	m.confirmed = p.cfg
	m.active = p.cfg
	m.pending = nil
	m.sm.Unlock()
	m.audit(actor, "confirm", rev, nil, "")
	m.markDirty()
	return nil
}

// Revert rolls the pending configuration back now.
func (m *Manager) Revert() error { return m.RevertAs("api") }

func (m *Manager) RevertAs(actor string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil {
		m.audit(actor, "revert", 0, ErrNoPending, "")
		return ErrNoPending
	}
	return m.revertLocked(actor, "revert")
}

func (m *Manager) revertLocked(actor, action string) error {
	p := m.pending
	base := m.rollbackBase()
	fails := m.reapply(base)
	m.stopTimer()
	if err := m.store.ClearPending(); err != nil {
		m.logf("gateway-config: clear pending: %v", err)
	}
	m.setHistory(HistoryMeta{Revision: p.cfg.Revision, At: m.clock.Now().Unix(), Actor: p.actor, Note: p.note, State: "reverted"}, p.cfg)
	m.sm.Lock()
	m.pending = nil
	m.active = base
	m.sm.Unlock()
	var err error
	if len(fails) > 0 {
		msg := "ROLLBACK FAILED, stack may not match any stored revision: " + strings.Join(fails, "; ")
		m.logf("gateway-config: %s", msg)
		m.setRollbackErr(msg)
		err = errors.New(msg)
	} else {
		m.setRollbackErr("")
	}
	m.audit(actor, action, p.cfg.Revision, err, "")
	m.markDirty()
	return err
}

// Recover is startup recovery: it must run before anything else touches the stack. An unconfirmed
// (pending) document found on disk is discarded and the last confirmed one is applied. With no
// confirmed document the appliers are NOT called (today's behaviour stays in force). Safe to call
// more than once; only the first call acts.
func (m *Manager) Recover() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recovered {
		return nil
	}
	m.recovered = true
	if m.initErr != nil {
		return m.initErr
	}
	var problems []string
	confirmed, err := m.store.LoadConfig()
	if err != nil {
		problems = append(problems, "config.json unreadable: "+err.Error())
		confirmed = nil
	}
	pend, perr := m.store.LoadPending()
	if perr != nil {
		problems = append(problems, "pending.json unreadable: "+perr.Error())
		pend = nil
	}
	hist := m.store.ListHistory()
	m.sm.Lock()
	m.lastRev = m.store.MaxRevision()
	m.history = hist
	m.confirmed = confirmed
	m.active = confirmed
	m.sm.Unlock()

	var recovery []string
	if pend != nil && pend.Config != nil {
		msg := fmt.Sprintf("found unconfirmed revision %d on disk (crash or restart before confirm): reverting to ", pend.Config.Revision)
		if confirmed != nil {
			msg += fmt.Sprintf("confirmed revision %d", confirmed.Revision)
		} else {
			msg += "today's defaults (no confirmed configuration)"
		}
		m.logf("gateway-config: %s", msg)
		recovery = append(recovery, msg)
	}
	if confirmed != nil {
		if fails := m.reapply(confirmed); len(fails) > 0 {
			msg := "ROLLBACK FAILED at startup, stack may not match the confirmed revision: " + strings.Join(fails, "; ")
			m.logf("gateway-config: %s", msg)
			problems = append(problems, msg)
		} else {
			recovery = append(recovery, fmt.Sprintf("applied confirmed revision %d", confirmed.Revision))
		}
	}
	if pend != nil {
		if pend.Config != nil {
			m.setHistory(HistoryMeta{Revision: pend.Config.Revision, At: m.clock.Now().Unix(), Actor: pend.Actor, Note: pend.Note, State: "reverted"}, pend.Config)
			m.audit("daemon", "recover", pend.Config.Revision, nil, "reverted unconfirmed revision at startup")
		}
	} else if confirmed != nil {
		m.audit("daemon", "recover", confirmed.Revision, nil, "applied confirmed revision at startup")
	}
	if pend != nil || perr != nil {
		if err := m.store.ClearPending(); err != nil {
			m.logf("gateway-config: clear pending: %v", err)
		}
	}
	m.sm.Lock()
	m.recovery = strings.Join(recovery, "; ")
	m.rollbackErr = strings.Join(problems, "; ")
	m.sm.Unlock()
	m.markDirty()
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// SetLastResult records the outcome of the last command for state.json.
func (m *Manager) SetLastResult(r Result) {
	if r.Errors == nil {
		r.Errors = []ValidationError{}
	}
	m.sm.Lock()
	m.last = r
	m.sm.Unlock()
	m.markDirty()
}

// State builds the document written to gw/state.json.
func (m *Manager) State() State {
	m.sm.RLock()
	st := State{
		Generated:        m.clock.Now().Unix(),
		LastResult:       m.last,
		History:          append([]HistoryMeta{}, m.history...),
		DefaultsInEffect: m.confirmed == nil && m.pending == nil,
		RollbackError:    m.rollbackErr,
		Recovery:         m.recovery,
	}
	if m.active != nil {
		st.ActiveRevision = m.active.Revision
	}
	if m.confirmed != nil {
		st.ConfirmedRevision = m.confirmed.Revision
	}
	if p := m.pending; p != nil {
		pi := &PendingInfo{Revision: p.cfg.Revision, AppliedAt: p.applied.Unix(), TimeoutSeconds: int(p.timeout / time.Second), Note: p.note, Actor: p.actor}
		if !p.deadline.IsZero() {
			pi.ConfirmDeadline = p.deadline.Unix()
		}
		st.Pending = pi
	}
	m.sm.RUnlock()
	if st.LastResult.Errors == nil {
		st.LastResult.Errors = []ValidationError{}
	}
	st.Appliers = map[string]map[string]any{}
	for _, a := range m.appliers {
		st.Appliers[a.Name()] = applierStatus(a)
	}
	return st
}

func applierStatus(a Applier) (out map[string]any) {
	defer func() {
		if r := recover(); r != nil {
			out = map[string]any{"ok": false, "error": fmt.Sprintf("status panicked: %v", r)}
		}
	}()
	out = map[string]any{}
	for k, v := range a.Status() {
		out[k] = v
	}
	if _, ok := out["ok"]; !ok {
		e, _ := out["error"].(string)
		out["ok"] = e == ""
	}
	if _, ok := out["error"]; !ok {
		out["error"] = ""
	}
	return out
}
