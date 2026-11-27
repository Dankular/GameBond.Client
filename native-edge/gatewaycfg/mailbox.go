package gatewaycfg

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Mailbox limits and cadences (docs/gateway-config.md section 3).
const (
	MaxCommandBytes = 1 << 20
	AckTTL          = 5 * time.Minute
	pollInterval    = 100 * time.Millisecond
	stateInterval   = time.Second
	counterInterval = 2 * time.Second
	pruneInterval   = 10 * time.Second
)

var cmdIDRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// Command is gw/cmd/<id>.json.
type Command struct {
	ID             string          `json:"id"`
	Action         string          `json:"action"`
	Actor          string          `json:"actor"`
	Config         json.RawMessage `json:"config"`
	Revision       int64           `json:"revision"`
	Note           string          `json:"note"`
	ConfirmSeconds int             `json:"confirm_seconds"`
}

// Ack is gw/ack/<id>.json. Code is an extra machine-readable hint: "validation",
// "stale_revision", "no_pending", "bad_request", "too_large" or "error" when ok is false.
type Ack struct {
	ID            string            `json:"id"`
	OK            bool              `json:"ok"`
	Error         string            `json:"error"`
	Errors        []ValidationError `json:"errors"`
	Changes       []Change          `json:"changes"`
	StateRevision int64             `json:"state_revision"`
	Code          string            `json:"code,omitempty"`
}

// Counters is gw/counters.json.
type Counters struct {
	Generated    int64              `json:"generated"`
	Rules        map[string]Counter `json:"rules"`
	PortForwards map[string]Counter `json:"port_forwards"`
	NAT          map[string]Counter `json:"nat"`
}

func (m *Manager) cmdDir() string { return filepath.Join(m.store.Dir(), "cmd") }
func (m *Manager) ackDir() string { return filepath.Join(m.store.Dir(), "ack") }

// Run performs startup recovery (if not done yet) and then serves the mailbox until ctx ends:
// it polls gw/cmd, writes acks, state.json and counters.json. The confirm timer needs no loop of
// its own. Pending configurations stay on disk when Run returns; the next start reverts them.
func (m *Manager) Run(ctx context.Context) {
	if err := m.Recover(); err != nil {
		m.logf("gateway-config: recovery: %v", err)
	}
	if m.initErr != nil {
		m.logf("gateway-config: store unavailable: %v", m.initErr)
		return
	}
	for _, d := range []string{m.cmdDir(), m.ackDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			m.logf("gateway-config: %v", err)
			return
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.stateLoop(ctx)
	}()
	m.cmdLoop(ctx)
	<-done
}

func (m *Manager) cmdLoop(ctx context.Context) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	lastPrune := time.Time{}
	for {
		m.processCommands()
		if time.Since(lastPrune) >= pruneInterval {
			lastPrune = time.Now()
			m.pruneAcks()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *Manager) stateLoop(ctx context.Context) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	var lastState, lastCounters time.Time
	for {
		now := time.Now()
		if m.dirty.Swap(false) || now.Sub(lastState) >= stateInterval {
			lastState = now
			m.writeState()
		}
		if now.Sub(lastCounters) >= counterInterval {
			lastCounters = now
			m.writeCounters()
		}
		select {
		case <-ctx.Done():
			m.writeState()
			return
		case <-t.C:
		}
	}
}

func (m *Manager) writeState() {
	if err := writeJSONAtomic(filepath.Join(m.store.Dir(), "state.json"), m.State()); err != nil {
		m.logf("gateway-config: write state: %v", err)
	}
	m.writeDefaults()
}

// writeDefaults publishes today's effective behaviour as gw/defaults.json while no configuration has
// been confirmed, so the dashboard can show (and edit from) what is really in force. It rewrites the
// file only when the content changes, and removes it once a configuration is confirmed.
func (m *Manager) writeDefaults() {
	m.defaultsMu.Lock()
	defer m.defaultsMu.Unlock()
	m.sm.RLock()
	def, confirmed := Clone(m.defaults), m.confirmed != nil
	m.sm.RUnlock()
	path := filepath.Join(m.store.Dir(), "defaults.json")
	if confirmed || def == nil {
		if m.lastDefaults != nil {
			m.lastDefaults = nil
			_ = os.Remove(path)
		}
		return
	}
	def.Revision, def.UpdatedAt = 0, "" // stable content: no churn from timestamps
	b, err := json.MarshalIndent(def, "", "  ")
	if err != nil || bytes.Equal(b, m.lastDefaults) {
		return
	}
	if err := writeFileAtomic(path, b); err != nil {
		m.logf("gateway-config: write defaults: %v", err)
		return
	}
	m.lastDefaults = b
}

func (m *Manager) writeCounters() {
	c := m.collectCounters()
	if err := writeJSONAtomic(filepath.Join(m.store.Dir(), "counters.json"), c); err != nil {
		m.logf("gateway-config: write counters: %v", err)
	}
}

// collectCounters merges the per-id counters of every CounterSource applier. Keys may be plain ids
// (assigned to rules, port_forwards or nat by looking the id up in the active document) or
// prefixed "rules:<id>", "port_forwards:<id>", "nat:<id>".
func (m *Manager) collectCounters() Counters {
	out := Counters{Generated: m.clock.Now().Unix(), Rules: map[string]Counter{}, PortForwards: map[string]Counter{}, NAT: map[string]Counter{}}
	cur := m.Current()
	rules, pfs, nats := map[string]bool{}, map[string]bool{}, map[string]bool{}
	if cur != nil && cur.Firewall != nil {
		for _, r := range cur.Firewall.Rules {
			rules[r.ID] = true
		}
		for _, p := range cur.Firewall.PortForwards {
			pfs[p.ID] = true
		}
		for _, n := range cur.Firewall.NAT {
			nats[n.ID] = true
		}
	}
	for _, a := range m.appliers {
		cs, ok := a.(CounterSource)
		if !ok {
			continue
		}
		func() {
			defer func() { _ = recover() }()
			for k, v := range cs.Counters() {
				switch {
				case strings.HasPrefix(k, "rules:"):
					out.Rules[strings.TrimPrefix(k, "rules:")] = v
				case strings.HasPrefix(k, "port_forwards:"):
					out.PortForwards[strings.TrimPrefix(k, "port_forwards:")] = v
				case strings.HasPrefix(k, "nat:"):
					out.NAT[strings.TrimPrefix(k, "nat:")] = v
				default:
					if rules[k] {
						out.Rules[k] = v
					}
					if pfs[k] {
						out.PortForwards[k] = v
					}
					if nats[k] {
						out.NAT[k] = v
					}
				}
			}
		}()
	}
	return out
}

func (m *Manager) pruneAcks() {
	ents, err := os.ReadDir(m.ackDir())
	if err != nil {
		return
	}
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if time.Since(fi.ModTime()) > AckTTL {
			os.Remove(filepath.Join(m.ackDir(), e.Name()))
		}
	}
}

// processCommands handles every command file currently in gw/cmd, oldest first.
func (m *Manager) processCommands() {
	ents, err := os.ReadDir(m.cmdDir())
	if err != nil {
		return
	}
	type item struct {
		name string
		mod  time.Time
	}
	var items []item
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		name := e.Name()
		id, isJSON := strings.CutSuffix(name, ".json")
		if !isJSON || !cmdIDRe.MatchString(id) {
			// Not a command. Leave very recent files alone (a writer's temp file), delete the rest.
			if time.Since(fi.ModTime()) > 10*time.Second && fi.Mode().IsRegular() {
				m.logf("gateway-config: removing invalid command file %q", name)
				os.Remove(filepath.Join(m.cmdDir(), name))
			}
			continue
		}
		items = append(items, item{name, fi.ModTime()})
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].mod.Equal(items[j].mod) {
			return items[i].mod.Before(items[j].mod)
		}
		return items[i].name < items[j].name
	})
	for _, it := range items {
		m.processOne(strings.TrimSuffix(it.name, ".json"))
	}
}

func (m *Manager) processOne(id string) {
	path := filepath.Join(m.cmdDir(), id+".json")
	ack := Ack{ID: id, Errors: []ValidationError{}, Changes: []Change{}}
	action := ""
	func() {
		fi, err := os.Lstat(path)
		if err != nil {
			ack.Error, ack.Code = err.Error(), "bad_request"
			return
		}
		if !fi.Mode().IsRegular() {
			ack.Error, ack.Code = "command is not a regular file", "bad_request"
			return
		}
		if fi.Size() > MaxCommandBytes {
			ack.Error, ack.Code = fmt.Sprintf("command too large (limit %d bytes)", MaxCommandBytes), "too_large"
			return
		}
		f, err := os.Open(path)
		if err != nil {
			ack.Error, ack.Code = err.Error(), "bad_request"
			return
		}
		data, err := io.ReadAll(io.LimitReader(f, MaxCommandBytes+1))
		f.Close()
		if err != nil {
			ack.Error, ack.Code = err.Error(), "bad_request"
			return
		}
		if len(data) > MaxCommandBytes {
			ack.Error, ack.Code = fmt.Sprintf("command too large (limit %d bytes)", MaxCommandBytes), "too_large"
			return
		}
		var cmd Command
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cmd); err != nil {
			ack.Error, ack.Code = "invalid command: "+err.Error(), "bad_request"
			return
		}
		if cmd.ID != id {
			ack.Error, ack.Code = fmt.Sprintf("command id %q does not match its file name", cmd.ID), "bad_request"
			return
		}
		action = cmd.Action
		m.handle(&cmd, &ack)
	}()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.logf("gateway-config: remove command %s: %v", id, err)
	}
	m.sm.RLock()
	if m.active != nil {
		ack.StateRevision = m.active.Revision
	}
	m.sm.RUnlock()
	ack.OK = ack.Error == "" && len(ack.Errors) == 0
	if err := writeJSONAtomic(filepath.Join(m.ackDir(), id+".json"), ack); err != nil {
		m.logf("gateway-config: write ack %s: %v", id, err)
	}
	m.SetLastResult(Result{ID: id, Action: action, OK: ack.OK, Error: ack.Error, Errors: ack.Errors, At: m.clock.Now().Unix()})
	m.writeState()
}

func (m *Manager) handle(cmd *Command, ack *Ack) {
	actor := strings.TrimSpace(cmd.Actor)
	if actor == "" {
		actor = "tray"
	}
	if len(actor) > 64 {
		actor = actor[:64]
	}
	setErr := func(err error) {
		var vf *ValidationFailed
		switch {
		case errors.As(err, &vf):
			ack.Errors, ack.Error, ack.Code = vf.Errors, vf.Error(), "validation"
		case errors.Is(err, ErrStaleRevision):
			ack.Error, ack.Code = err.Error(), "stale_revision"
		case errors.Is(err, ErrNoPending):
			ack.Error, ack.Code = err.Error(), "no_pending"
		case errors.Is(err, ErrConfirmRange):
			ack.Error, ack.Code = err.Error(), "bad_request"
		default:
			ack.Error, ack.Code = err.Error(), "error"
		}
	}
	// A cmd file never selects "permanent": 0 or missing means the default window.
	confirm := DefaultConfirm
	if cmd.ConfirmSeconds != 0 {
		confirm = time.Duration(cmd.ConfirmSeconds) * time.Second
	}
	decodeCfg := func() *Config {
		if len(bytes.TrimSpace(cmd.Config)) == 0 || bytes.Equal(bytes.TrimSpace(cmd.Config), []byte("null")) {
			ack.Error, ack.Code = "this action needs a config", "bad_request"
			return nil
		}
		c, errs := DecodeStrict(cmd.Config)
		if errs != nil {
			ack.Errors, ack.Error, ack.Code = errs, "invalid configuration document", "validation"
			return nil
		}
		return c
	}
	switch cmd.Action {
	case "validate":
		if c := decodeCfg(); c != nil {
			if errs := m.Validate(c); len(errs) > 0 {
				ack.Errors, ack.Error, ack.Code = errs, "validation failed", "validation"
			}
		}
	case "diff":
		if c := decodeCfg(); c != nil {
			if errs := m.Validate(c); len(errs) > 0 {
				ack.Errors, ack.Error, ack.Code = errs, "validation failed", "validation"
			} else {
				ack.Changes = m.Diff(c)
			}
		}
	case "apply":
		if c := decodeCfg(); c != nil {
			if err := m.ApplyAs(actor, c, cmd.Note, confirm); err != nil {
				setErr(err)
			}
		}
	case "confirm":
		if err := m.ConfirmAs(actor, cmd.Revision); err != nil {
			setErr(err)
		}
	case "revert":
		if err := m.RevertAs(actor); err != nil {
			setErr(err)
		}
	case "restore":
		if err := m.RestoreAs(actor, cmd.Revision, confirm); err != nil {
			setErr(err)
		}
	default:
		ack.Error, ack.Code = fmt.Sprintf("unknown action %q", cmd.Action), "bad_request"
	}
}
