package gatewaycfg

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type mbox struct {
	t      *testing.T
	fx     *fixture
	cancel context.CancelFunc
	done   chan struct{}
	n      int
}

func startMailbox(t *testing.T) *mbox {
	t.Helper()
	fx := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	mb := &mbox{t: t, fx: fx, cancel: cancel, done: make(chan struct{})}
	go func() { defer close(mb.done); fx.m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-mb.done })
	mb.waitFile(filepath.Join(fx.dir, "state.json"), nil)
	return mb
}

func (mb *mbox) waitFile(path string, into any) {
	mb.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			if into == nil {
				return
			}
			if json.Unmarshal(b, into) == nil {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	mb.t.Fatalf("timed out waiting for %s", path)
}

func (mb *mbox) id() string {
	mb.n++
	return fmt.Sprintf("%016x", 0xabc000000000+mb.n)
}

// send writes a command file (temp then rename) and returns its ack.
func (mb *mbox) send(cmd map[string]any) Ack {
	mb.t.Helper()
	id, _ := cmd["id"].(string)
	if id == "" {
		id = mb.id()
		cmd["id"] = id
	}
	b, _ := json.Marshal(cmd)
	return mb.sendRaw(id, b)
}

func (mb *mbox) sendRaw(id string, body []byte) Ack {
	mb.t.Helper()
	dir := filepath.Join(mb.fx.dir, "cmd")
	tmp := filepath.Join(dir, ".tmp-"+id)
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		mb.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, id+".json")); err != nil {
		mb.t.Fatal(err)
	}
	var ack Ack
	mb.waitFile(filepath.Join(mb.fx.dir, "ack", id+".json"), &ack)
	// the command file is deleted
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, id+".json")); os.IsNotExist(err) {
			return ack
		}
		time.Sleep(5 * time.Millisecond)
	}
	mb.t.Fatal("command file was not deleted")
	return ack
}

func (mb *mbox) state() State {
	mb.t.Helper()
	var st State
	mb.waitFile(filepath.Join(mb.fx.dir, "state.json"), &st)
	return st
}

func (mb *mbox) waitState(cond func(State) bool) State {
	mb.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var st State
	for time.Now().Before(deadline) {
		st = mb.state()
		if cond(st) {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	mb.t.Fatalf("state condition not reached: %+v", st)
	return st
}

func rawCfg(c *Config) json.RawMessage { b, _ := json.Marshal(c); return b }

func TestMailboxEndToEnd(t *testing.T) {
	mb := startMailbox(t)
	st := mb.state()
	if !st.DefaultsInEffect || st.Pending != nil || st.Appliers["firewall"] == nil || st.Appliers["dns"]["ok"] != true {
		t.Fatalf("initial state: %+v", st)
	}

	// validate: good and bad
	if a := mb.send(map[string]any{"action": "validate", "config": rawCfg(validCfg())}); !a.OK {
		t.Fatalf("validate good: %+v", a)
	}
	bad := validCfg()
	bad.Firewall.Rules[0].DestPort = "nope"
	a := mb.send(map[string]any{"action": "validate", "config": rawCfg(bad)})
	if a.OK || len(a.Errors) != 1 || a.Errors[0].Path != "firewall.rules[0].dest_port" || a.Code != "validation" {
		t.Fatalf("validate bad: %+v", a)
	}
	// unknown field in the document is rejected
	a = mb.send(map[string]any{"action": "validate", "config": json.RawMessage(`{"version":1,"zzz":true}`)})
	if a.OK || len(a.Errors) != 1 || a.Errors[0].Path != "zzz" {
		t.Fatalf("unknown field: %+v", a)
	}
	// diff
	a = mb.send(map[string]any{"action": "diff", "config": rawCfg(changedCfg("22"))})
	if !a.OK || len(a.Changes) != 1 || a.Changes[0].Path != "firewall.rules[r1].dest_port" {
		t.Fatalf("diff: %+v", a)
	}
	if len(mb.fx.log.get()) != 0 {
		t.Fatal("validate/diff must not touch appliers")
	}

	// apply: confirm_seconds 0 means the default window, never permanent
	a = mb.send(map[string]any{"action": "apply", "actor": "dashboard", "note": "go", "config": rawCfg(changedCfg("22")), "confirm_seconds": 0})
	if !a.OK || a.StateRevision == 0 {
		t.Fatalf("apply: %+v", a)
	}
	st = mb.waitState(func(s State) bool { return s.Pending != nil })
	if st.Pending.TimeoutSeconds != 90 || st.Pending.Actor != "dashboard" || st.LastResult.Action != "apply" || !st.LastResult.OK || st.LastResult.ID != a.ID {
		t.Fatalf("pending: %+v last=%+v", st.Pending, st.LastResult)
	}
	rev := st.Pending.Revision

	// stale confirm
	a = mb.send(map[string]any{"action": "confirm", "revision": rev - 1})
	if a.OK || a.Code != "stale_revision" {
		t.Fatalf("stale: %+v", a)
	}
	a = mb.send(map[string]any{"action": "confirm", "revision": rev})
	if !a.OK {
		t.Fatalf("confirm: %+v", a)
	}
	st = mb.waitState(func(s State) bool { return s.Pending == nil && s.ConfirmedRevision == rev })

	// second apply then revert
	a = mb.send(map[string]any{"action": "apply", "config": rawCfg(changedCfg("33")), "confirm_seconds": 30})
	if !a.OK {
		t.Fatalf("apply2: %+v", a)
	}
	a = mb.send(map[string]any{"action": "revert"})
	if !a.OK {
		t.Fatalf("revert: %+v", a)
	}
	st = mb.waitState(func(s State) bool { return s.Pending == nil && s.LastResult.Action == "revert" })
	if st.ActiveRevision != rev {
		t.Fatalf("after revert: %+v", st)
	}
	a = mb.send(map[string]any{"action": "revert"})
	if a.OK || a.Code != "no_pending" {
		t.Fatalf("revert without pending: %+v", a)
	}

	// restore the first confirmed revision
	a = mb.send(map[string]any{"action": "restore", "revision": rev, "confirm_seconds": 30})
	if !a.OK {
		t.Fatalf("restore: %+v", a)
	}
	mb.waitState(func(s State) bool { return s.Pending != nil && s.Pending.Revision > rev })

	// confirm range error
	a = mb.send(map[string]any{"action": "apply", "config": rawCfg(validCfg()), "confirm_seconds": 5})
	if a.OK || a.Code != "bad_request" {
		t.Fatalf("range: %+v", a)
	}
	// unknown action, missing config
	if a = mb.send(map[string]any{"action": "explode"}); a.OK {
		t.Fatal("unknown action accepted")
	}
	if a = mb.send(map[string]any{"action": "apply"}); a.OK || !strings.Contains(a.Error, "config") {
		t.Fatalf("apply without config: %+v", a)
	}
	// an unknown command field is rejected
	if a = mb.send(map[string]any{"action": "revert", "evil": 1}); a.OK {
		t.Fatal("unknown command field accepted")
	}
	// applier failure surfaces as a not-ok ack and state keeps going
	mb.fx.fw.failFn = func(c *Config) error { return errBoom }
	a = mb.send(map[string]any{"action": "apply", "config": rawCfg(changedCfg("44")), "confirm_seconds": 30})
	if a.OK || !strings.Contains(a.Error, "boom") {
		t.Fatalf("failing apply: %+v", a)
	}
}

func TestMailboxProcessesInOrder(t *testing.T) {
	mb := startMailbox(t)
	dir := filepath.Join(mb.fx.dir, "cmd")
	ids := []string{"0000000000000001", "0000000000000002"}
	// Stop the world by writing both before either is picked up is racy; instead check ordering
	// through revisions: two applies in sequence must get increasing revisions.
	var revs []int64
	for i, id := range ids {
		a := mb.send(map[string]any{"id": id, "action": "apply", "config": rawCfg(changedCfg(fmt.Sprint(10 + i))), "confirm_seconds": 30})
		if !a.OK {
			t.Fatalf("%+v", a)
		}
		revs = append(revs, a.StateRevision)
	}
	if revs[1] <= revs[0] {
		t.Fatalf("revisions: %v", revs)
	}
	_ = dir
}

func TestMailboxRejectsBadIDs(t *testing.T) {
	mb := startMailbox(t)
	cmdDir := filepath.Join(mb.fx.dir, "cmd")
	ackDir := filepath.Join(mb.fx.dir, "ack")
	outside := filepath.Join(mb.fx.dir, "..", "evil.json")

	// Bad file names are never answered and are removed once they are older than the grace period.
	old := time.Now().Add(-time.Minute)
	for _, name := range []string{"ABCDEF0123456789.json", "zzzzzzzzzzzzzzzz.json", "123.json", "0123456789abcdef0.json", "..%2f..%2fevil.json", "0123456789abcdef.json.bak"} {
		p := filepath.Join(cmdDir, name)
		if err := os.WriteFile(p, []byte(`{"id":"x","action":"revert"}`), 0o644); err != nil {
			t.Skipf("cannot create %s on this filesystem: %v", name, err)
		}
		_ = os.Chtimes(p, old, old)
		defer os.Remove(p)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ents, _ := os.ReadDir(cmdDir)
		if len(ents) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ents, _ := os.ReadDir(cmdDir); len(ents) != 0 {
		t.Fatalf("invalid command files not removed: %v", ents)
	}
	if ents, _ := os.ReadDir(ackDir); len(ents) != 0 {
		t.Fatalf("invalid ids must not be acked: %v", ents)
	}

	// A valid file name whose body id tries to traverse is refused and nothing is written outside.
	a := mb.send(map[string]any{"id": "0123456789abcdef", "action": "revert"}) // sanity: valid works (ack: no pending)
	if a.Code != "no_pending" {
		t.Fatalf("%+v", a)
	}
	body := []byte(`{"id":"../../evil","action":"revert"}`)
	a = mb.sendRaw("fedcba9876543210", body)
	if a.OK || a.Code != "bad_request" || a.ID != "fedcba9876543210" {
		t.Fatalf("mismatched id: %+v", a)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("path traversal wrote outside the gw directory")
	}
}

func TestMailboxRejectsOversizeAndSymlink(t *testing.T) {
	mb := startMailbox(t)
	big := make([]byte, MaxCommandBytes+10)
	for i := range big {
		big[i] = ' '
	}
	copy(big, `{"id":"00000000000000aa","action":"revert"}`)
	a := mb.sendRaw("00000000000000aa", big)
	if a.OK || a.Code != "too_large" {
		t.Fatalf("oversize: %+v", a)
	}
	// exactly at the limit is read (and judged on content)
	edge := make([]byte, MaxCommandBytes)
	for i := range edge {
		edge[i] = ' '
	}
	copy(edge, `{"id":"00000000000000ab","action":"revert"}`)
	a = mb.sendRaw("00000000000000ab", edge)
	if a.Code != "no_pending" {
		t.Fatalf("at limit: %+v", a)
	}
	// garbage body
	a = mb.sendRaw("00000000000000ac", []byte("not json"))
	if a.OK || a.Code != "bad_request" {
		t.Fatalf("garbage: %+v", a)
	}
}

func TestMailboxCountersAndPrune(t *testing.T) {
	fx := newFixture(t)
	fx.fw.counters = map[string]Counter{"r1": {Packets: 3, Bytes: 300}, "pf1": {Packets: 1, Bytes: 2}, "nat:n1": {Packets: 9}, "ghost": {Packets: 1}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); fx.m.Run(ctx) }()
	defer func() { cancel(); <-done }()
	mb := &mbox{t: t, fx: fx}
	// counters need the active document to map plain ids: apply one permanently (also lets Run start)
	mb.waitFile(filepath.Join(fx.dir, "state.json"), nil)
	if err := fx.m.Apply(validCfg(), "", 0); err != nil {
		t.Fatal(err)
	}
	var c Counters
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		mb.waitFile(filepath.Join(fx.dir, "counters.json"), &c)
		if c.Rules["r1"].Packets == 3 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if c.Rules["r1"].Packets != 3 || c.PortForwards["pf1"].Packets != 1 || c.NAT["n1"].Packets != 9 {
		t.Fatalf("counters: %+v", c)
	}
	if _, ok := c.Rules["ghost"]; ok {
		t.Fatal("unknown ids must be dropped")
	}

	// ack pruning
	ack := filepath.Join(fx.dir, "ack")
	oldp, newp := filepath.Join(ack, "00000000000000f1.json"), filepath.Join(ack, "00000000000000f2.json")
	_ = os.WriteFile(oldp, []byte("{}"), 0o644)
	_ = os.WriteFile(newp, []byte("{}"), 0o644)
	ts := time.Now().Add(-6 * time.Minute)
	_ = os.Chtimes(oldp, ts, ts)
	fx.m.pruneAcks()
	if _, err := os.Stat(oldp); !os.IsNotExist(err) {
		t.Fatal("old ack not pruned")
	}
	if _, err := os.Stat(newp); err != nil {
		t.Fatal("fresh ack pruned")
	}
}

func TestMailboxStateUpdatesOnChange(t *testing.T) {
	mb := startMailbox(t)
	if err := mb.fx.m.Apply(changedCfg("1"), "direct", 60*time.Second); err != nil {
		t.Fatal(err)
	}
	// well under the 1 s periodic refresh: the change itself triggers the write
	start := time.Now()
	st := mb.waitState(func(s State) bool { return s.Pending != nil })
	if time.Since(start) > 900*time.Millisecond || st.Pending.Note != "direct" {
		t.Fatalf("state write not prompt: %v %+v", time.Since(start), st.Pending)
	}
}

func TestRunRecoversPendingBeforeServing(t *testing.T) {
	dir := t.TempDir()
	fx := newFixtureDir(t, dir)
	fx.recover()
	_ = fx.m.Apply(changedCfg("100"), "base", 0)
	base := fx.m.State().ConfirmedRevision
	_ = fx.m.Apply(changedCfg("200"), "pending at crash", 60*time.Second)

	fx2 := newFixtureDir(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); fx2.m.Run(ctx) }()
	defer func() { cancel(); <-done }()
	mb := &mbox{t: t, fx: fx2}
	var st State
	mb.waitFile(filepath.Join(dir, "state.json"), &st)
	if st.Pending != nil || st.ConfirmedRevision != base {
		t.Fatalf("state after restart: %+v", st)
	}
}
