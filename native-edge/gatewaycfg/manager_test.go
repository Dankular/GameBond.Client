package gatewaycfg

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func changedCfg(port string) *Config {
	c := validCfg()
	c.Firewall.Rules[0].DestPort = port
	return c
}

func TestApplyOrderAndConfirm(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	if got := fx.log.get(); len(got) != 0 {
		t.Fatalf("appliers called at startup without a confirmed config: %v", got)
	}
	if !fx.m.State().DefaultsInEffect {
		t.Fatal("defaults_in_effect must be true before the first apply")
	}
	if err := fx.m.Apply(changedCfg("443"), "first", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	got := fx.log.get()
	if len(got) != 3 || !strings.HasPrefix(got[0], "dns:") || !strings.HasPrefix(got[1], "dhcp:") || !strings.HasPrefix(got[2], "firewall:") {
		t.Fatalf("apply order = %v", got)
	}
	st := fx.m.State()
	if st.Pending == nil || st.DefaultsInEffect || st.Pending.TimeoutSeconds != 30 || st.Pending.ConfirmDeadline != fx.clk.Now().Unix()+30 {
		t.Fatalf("state after apply: %+v", st)
	}
	if st.ConfirmedRevision != 0 || st.ActiveRevision != st.Pending.Revision {
		t.Fatalf("revisions: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(fx.dir, "pending.json")); err != nil {
		t.Fatal("pending.json missing:", err)
	}
	rev := st.Pending.Revision
	if err := fx.m.Confirm(rev); err != nil {
		t.Fatal(err)
	}
	st = fx.m.State()
	if st.Pending != nil || st.ConfirmedRevision != rev || st.ActiveRevision != rev {
		t.Fatalf("state after confirm: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(fx.dir, "pending.json")); !os.IsNotExist(err) {
		t.Fatal("pending.json must be gone")
	}
	st2, _ := fx.m.Store().LoadConfig()
	if st2 == nil || st2.Revision != rev || st2.Firewall.Rules[0].DestPort != "443" || st2.Note != "first" {
		t.Fatalf("config.json: %+v", st2)
	}
	// timer must not revert after confirm
	fx.clk.Advance(time.Hour)
	if fx.fw.lastApplied() != rev {
		t.Fatal("confirmed config was reverted by the old timer")
	}
	if h := fx.m.State().History; len(h) != 1 || h[0].State != "confirmed" || h[0].Revision != rev {
		t.Fatalf("history: %+v", h)
	}
}

func TestApplyValidationFailureDoesNotTouchAppliers(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	bad := validCfg()
	bad.Firewall.Rules[0].DestPort = "99999"
	err := fx.m.Apply(bad, "", 30*time.Second)
	var vf *ValidationFailed
	if !errors.As(err, &vf) || vf.Errors[0].Path != "firewall.rules[0].dest_port" {
		t.Fatalf("err = %v", err)
	}
	if len(fx.log.get()) != 0 || fx.m.State().Pending != nil {
		t.Fatal("rejected document must not reach appliers or become pending")
	}
}

func TestApplierValidationErrors(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	fx.fw.vErrs = []ValidationError{{Path: "firewall.rules[0]", Message: "stack cannot express this"}}
	err := fx.m.Apply(validCfg(), "", 30*time.Second)
	var vf *ValidationFailed
	if !errors.As(err, &vf) || vf.Errors[0].Message != "stack cannot express this" {
		t.Fatalf("err = %v", err)
	}
	if got := fx.m.Validate(validCfg()); len(got) != 1 {
		t.Fatalf("Manager.Validate = %v", got)
	}
}

func TestConfirmRange(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	for _, d := range []time.Duration{time.Second, 14 * time.Second, 601 * time.Second} {
		if err := fx.m.Apply(validCfg(), "", d); !errors.Is(err, ErrConfirmRange) {
			t.Fatalf("%v: err = %v", d, err)
		}
	}
	if len(fx.log.get()) != 0 {
		t.Fatal("applied despite bad confirm window")
	}
}

func TestPermanentApply(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	if err := fx.m.Apply(changedCfg("22"), "perm", 0); err != nil {
		t.Fatal(err)
	}
	st := fx.m.State()
	if st.Pending != nil || st.ConfirmedRevision == 0 || st.DefaultsInEffect {
		t.Fatalf("%+v", st)
	}
	if _, err := os.Stat(filepath.Join(fx.dir, "pending.json")); !os.IsNotExist(err) {
		t.Fatal("pending.json must not remain")
	}
}

func TestApplierFailureRollsBack(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	// confirmed baseline
	if err := fx.m.Apply(changedCfg("100"), "base", 0); err != nil {
		t.Fatal(err)
	}
	base := fx.m.State().ConfirmedRevision
	fx.log.calls = nil
	fx.fw.failFn = func(c *Config) error {
		if c.Revision != base {
			return errBoom
		}
		return nil
	}
	err := fx.m.Apply(changedCfg("200"), "bad", 30*time.Second)
	if err == nil || !errors.Is(err, errBoom) || !strings.Contains(err.Error(), "firewall") {
		t.Fatalf("err = %v", err)
	}
	// dns, dhcp applied the new rev, firewall failed, then dns, dhcp, firewall re-applied with base.
	for _, a := range []*fakeApplier{fx.dns, fx.dhcp, fx.fw} {
		if a.lastApplied() != base {
			t.Fatalf("%s left at revision %d, want %d", a.name, a.lastApplied(), base)
		}
	}
	st := fx.m.State()
	if st.Pending != nil || st.ActiveRevision != base || st.RollbackError != "" {
		t.Fatalf("state: %+v", st)
	}
	if st.History[0].State != "failed" {
		t.Fatalf("history: %+v", st.History)
	}
	if _, err := os.Stat(filepath.Join(fx.dir, "pending.json")); !os.IsNotExist(err) {
		t.Fatal("pending.json must be removed after failure")
	}
}

func TestFirstApplyFailureRestoresDefaults(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	fx.dhcp.failFn = func(c *Config) error {
		if c.Note == "bad" {
			return errBoom
		}
		return nil
	}
	if err := fx.m.Apply(validCfg(), "bad", 30*time.Second); err == nil {
		t.Fatal("want error")
	}
	if fx.dns.lastApplied() != 0 || fx.fw.lastApplied() != 0 || fx.dhcp.lastApplied() != 0 {
		t.Fatal("defaults (revision 0) must be re-applied everywhere")
	}
	if !fx.m.State().DefaultsInEffect {
		t.Fatal("defaults_in_effect must be true again")
	}
}

func TestRollbackFailureIsLoud(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	fx.fw.failFn = func(c *Config) error { return errBoom } // every apply fails, rollback included
	err := fx.m.Apply(changedCfg("1"), "x", 30*time.Second)
	if err == nil || !strings.Contains(err.Error(), "ROLLBACK FAILED") {
		t.Fatalf("err = %v", err)
	}
	if st := fx.m.State(); !strings.Contains(st.RollbackError, "ROLLBACK FAILED") {
		t.Fatalf("state must carry the rollback failure: %+v", st)
	}
	if !fx.logged("rollback failed") {
		t.Fatal("rollback failure must be logged")
	}
	// A later good apply clears it.
	fx.fw.failFn = nil
	if err := fx.m.Apply(changedCfg("2"), "ok", 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if fx.m.State().RollbackError != "" {
		t.Fatal("rollback error must clear after a good apply")
	}
}

func TestNoBaseAtAllRollbackFails(t *testing.T) {
	fx := newFixture(t)
	fx.m.SetDefaults(nil)
	fx.recover()
	fx.dns.failFn = func(c *Config) error { return errBoom }
	err := fx.m.Apply(validCfg(), "", 30*time.Second)
	if err == nil || !strings.Contains(err.Error(), "ROLLBACK FAILED") {
		t.Fatalf("err = %v", err)
	}
}

func TestAutoRevertOnTimeout(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	if err := fx.m.Apply(changedCfg("100"), "base", 0); err != nil {
		t.Fatal(err)
	}
	base := fx.m.State().ConfirmedRevision
	if err := fx.m.Apply(changedCfg("200"), "try", 20*time.Second); err != nil {
		t.Fatal(err)
	}
	rev := fx.m.State().Pending.Revision
	fx.clk.Advance(19 * time.Second)
	if fx.m.State().Pending == nil {
		t.Fatal("reverted too early")
	}
	fx.clk.Advance(2 * time.Second)
	st := fx.m.State()
	if st.Pending != nil || st.ActiveRevision != base || fx.fw.lastApplied() != base {
		t.Fatalf("not reverted: %+v", st)
	}
	if st.LastResult.Action != "auto_revert" || !st.LastResult.OK {
		t.Fatalf("last result: %+v", st.LastResult)
	}
	if err := fx.m.Confirm(rev); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("confirm after timeout: %v", err)
	}
	var found bool
	for _, h := range st.History {
		if h.Revision == rev && h.State == "reverted" {
			found = true
		}
	}
	if !found {
		t.Fatalf("history: %+v", st.History)
	}
}

func TestRevert(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	if err := fx.m.Revert(); !errors.Is(err, ErrNoPending) {
		t.Fatalf("revert without pending: %v", err)
	}
	if err := fx.m.Apply(changedCfg("5"), "", 60*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := fx.m.Revert(); err != nil {
		t.Fatal(err)
	}
	st := fx.m.State()
	if st.Pending != nil || !st.DefaultsInEffect || fx.fw.lastApplied() != 0 {
		t.Fatalf("%+v", st)
	}
	fx.clk.Advance(time.Hour) // stopped timer must not fire a second revert
	if n := len(fx.fw.applied); n != 2 {
		t.Fatalf("firewall applied %d times, want 2 (apply + revert)", n)
	}
}

func TestStaleConfirm(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	if err := fx.m.Confirm(123); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("no pending: %v", err)
	}
	if err := fx.m.Apply(changedCfg("5"), "", 60*time.Second); err != nil {
		t.Fatal(err)
	}
	rev := fx.m.State().Pending.Revision
	if err := fx.m.Confirm(rev - 1); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("wrong rev: %v", err)
	}
	if fx.m.State().Pending == nil {
		t.Fatal("stale confirm must not clear pending")
	}
	if err := fx.m.Confirm(rev); err != nil {
		t.Fatal(err)
	}
}

func TestSupersedePending(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	_ = fx.m.Apply(changedCfg("1"), "a", 60*time.Second)
	first := fx.m.State().Pending.Revision
	_ = fx.m.Apply(changedCfg("2"), "b", 60*time.Second)
	second := fx.m.State().Pending.Revision
	if second <= first {
		t.Fatal("revisions must increase")
	}
	if err := fx.m.Confirm(first); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("superseded revision must be stale: %v", err)
	}
	fx.clk.Advance(61 * time.Second) // only the live timer may fire
	if fx.m.State().Pending != nil {
		t.Fatal("second pending should have reverted")
	}
}

func TestMonotonicRevisions(t *testing.T) {
	fx := newFixture(t) // fake clock never moves
	fx.recover()
	var last int64
	for i := 0; i < 5; i++ {
		if err := fx.m.Apply(changedCfg("1"), "", 0); err != nil {
			t.Fatal(err)
		}
		r := fx.m.State().ConfirmedRevision
		if r <= last {
			t.Fatalf("revision %d not > %d", r, last)
		}
		last = r
	}
	if want := fx.clk.Now().UnixMilli(); fx.m.State().ConfirmedRevision < want {
		t.Fatal("revision below clock ms")
	}
}

func TestRestore(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	_ = fx.m.Apply(changedCfg("100"), "v1", 0)
	v1 := fx.m.State().ConfirmedRevision
	_ = fx.m.Apply(changedCfg("200"), "v2", 0)
	if err := fx.m.Restore(v1, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	st := fx.m.State()
	if st.Pending == nil || st.Pending.Revision <= v1 || !strings.Contains(st.Pending.Note, "restore") {
		t.Fatalf("%+v", st.Pending)
	}
	if cur := fx.m.Current(); cur.Firewall.Rules[0].DestPort != "100" {
		t.Fatalf("restored port = %s", cur.Firewall.Rules[0].DestPort)
	}
	if err := fx.m.Restore(42, 30*time.Second); err == nil {
		t.Fatal("restoring an unknown revision must fail")
	}
}

func TestCrashRecoveryWithPendingOnDisk(t *testing.T) {
	dir := t.TempDir()
	fx := newFixtureDir(t, dir)
	fx.recover()
	_ = fx.m.Apply(changedCfg("100"), "base", 0)
	base := fx.m.State().ConfirmedRevision
	_ = fx.m.Apply(changedCfg("200"), "crashy", 60*time.Second)
	pend := fx.m.State().Pending.Revision
	// "crash": new manager over the same directory.
	fx2 := newFixtureDir(t, dir)
	fx2.recover()
	if got := fx2.log.get(); len(got) != 3 || got[0] != "dns:"+itoa(base) {
		t.Fatalf("recovery must apply the confirmed revision to all appliers, got %v", got)
	}
	st := fx2.m.State()
	if st.Pending != nil || st.ConfirmedRevision != base || st.ActiveRevision != base {
		t.Fatalf("%+v", st)
	}
	if !strings.Contains(st.Recovery, "unconfirmed revision") || !fx2.logged("unconfirmed revision") {
		t.Fatalf("recovery not logged/reported: %q", st.Recovery)
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); !os.IsNotExist(err) {
		t.Fatal("pending.json must be cleared")
	}
	d, err := fx2.m.Store().LoadHistory(pend)
	if err != nil || d.State != "reverted" {
		t.Fatalf("history of pending: %+v %v", d, err)
	}
	// revisions continue above everything on disk
	_ = fx2.m.Apply(changedCfg("300"), "", 0)
	if fx2.m.State().ConfirmedRevision <= pend {
		t.Fatal("revision after recovery must exceed the old pending revision")
	}
}

func TestCrashRecoveryPendingWithoutConfirmedDoesNotCallAppliers(t *testing.T) {
	dir := t.TempDir()
	fx := newFixtureDir(t, dir)
	fx.recover()
	_ = fx.m.Apply(changedCfg("200"), "first ever", 60*time.Second)
	fx2 := newFixtureDir(t, dir)
	fx2.recover()
	if len(fx2.log.get()) != 0 {
		t.Fatalf("appliers must not run at startup without a confirmed config: %v", fx2.log.get())
	}
	st := fx2.m.State()
	if st.Pending != nil || !st.DefaultsInEffect {
		t.Fatalf("%+v", st)
	}
}

func TestStartupAppliesConfirmed(t *testing.T) {
	dir := t.TempDir()
	fx := newFixtureDir(t, dir)
	fx.recover()
	_ = fx.m.Apply(changedCfg("100"), "", 0)
	fx2 := newFixtureDir(t, dir)
	fx2.recover()
	if len(fx2.log.get()) != 3 {
		t.Fatalf("confirmed config must be applied at startup: %v", fx2.log.get())
	}
	if fx2.m.State().DefaultsInEffect {
		t.Fatal("defaults_in_effect must be false")
	}
}

func TestCorruptPendingIsDiscarded(t *testing.T) {
	dir := t.TempDir()
	fx := newFixtureDir(t, dir)
	fx.recover()
	_ = fx.m.Apply(changedCfg("100"), "", 0)
	if err := os.WriteFile(filepath.Join(dir, "pending.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	fx2 := newFixtureDir(t, dir)
	if err := fx2.m.Recover(); err == nil {
		t.Fatal("corrupt pending should be reported")
	}
	if _, err := os.Stat(filepath.Join(dir, "pending.json")); !os.IsNotExist(err) {
		t.Fatal("corrupt pending must be removed")
	}
	if fx2.fw.lastApplied() == -1 {
		t.Fatal("confirmed config must still be applied")
	}
}

func itoa(n int64) string { return strings.TrimSpace(strings.Join([]string{formatInt(n)}, "")) }

func formatInt(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func TestConcurrentApplyDuringTimer(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	_ = fx.m.Apply(changedCfg("1"), "base", 0)
	_ = fx.m.Apply(changedCfg("2"), "pend", 15*time.Second)

	fx.fw.block = make(chan struct{})
	fx.fw.entered = make(chan struct{}, 8)
	var wg sync.WaitGroup
	var applyErr error
	wg.Add(1)
	go func() { // Apply stuck inside the firewall applier while the timer fires
		defer wg.Done()
		applyErr = fx.m.Apply(changedCfg("3"), "slow", 60*time.Second)
	}()
	select {
	case <-fx.fw.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("apply never reached the firewall applier")
	}
	timerDone := make(chan struct{})
	go func() { fx.clk.Advance(20 * time.Second); close(timerDone) }() // fires the old pending's timer
	// State must stay readable while a transaction runs.
	stateDone := make(chan struct{})
	go func() { _ = fx.m.State(); close(stateDone) }()
	select {
	case <-stateDone:
	case <-time.After(2 * time.Second):
		t.Fatal("State() blocked behind a running transaction")
	}
	close(fx.fw.block)
	wg.Wait()
	<-timerDone
	if applyErr != nil {
		t.Fatal(applyErr)
	}
	// The timer of the superseded pending was stopped by the new Apply (or noticed the revision
	// mismatch), so the slow apply must be the pending one.
	st := fx.m.State()
	if st.Pending == nil || st.Pending.Note != "slow" {
		t.Fatalf("pending after race: %+v", st.Pending)
	}
}

func TestConcurrentStress(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_ = fx.m.Apply(changedCfg("10"), "", 30*time.Second)
				_ = fx.m.State()
				if st := fx.m.State(); st.Pending != nil {
					_ = fx.m.Confirm(st.Pending.Revision)
				}
				_ = fx.m.Revert()
			}
		}(i)
	}
	wg.Wait()
	seen := map[int64]bool{}
	for _, h := range fx.m.State().History {
		if seen[h.Revision] {
			t.Fatalf("duplicate revision %d", h.Revision)
		}
		seen[h.Revision] = true
	}
}

func TestAuditLines(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	_ = fx.m.ApplyAs("alice", changedCfg("1"), "n", 30*time.Second)
	rev := fx.m.State().Pending.Revision
	_ = fx.m.ConfirmAs("alice", rev)
	_ = fx.m.Confirm(rev) // stale -> failed line
	bad := validCfg()
	bad.DHCP.RangeStart = "x"
	_ = fx.m.ApplyAs("bob", bad, "", 30*time.Second)
	_ = fx.m.ApplyAs("bob", changedCfg("2"), "", 30*time.Second)
	_ = fx.m.RevertAs("bob")

	raw, err := os.ReadFile(filepath.Join(fx.dir, "audit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var actions []string
	for _, e := range fx.m.Store().ReadAudit(0) {
		actions = append(actions, e.Actor+":"+e.Action+":"+boolStr(e.OK))
	}
	want := []string{"alice:apply:ok", "alice:confirm:ok", "api:confirm:fail", "bob:apply:fail", "bob:apply:ok", "bob:revert:ok"}
	if !reflect.DeepEqual(actions, want) || len(lines) != len(want) {
		t.Fatalf("audit = %v (%d lines)\nwant %v", actions, len(lines), want)
	}
	first := fx.m.Store().ReadAudit(1)
	if len(first) != 1 || first[0].Action != "revert" {
		t.Fatalf("limit: %+v", first)
	}
	e := fx.m.Store().ReadAudit(0)[0]
	if e.Revision != rev || e.DiffSummary == "" || e.At != fx.clk.Now().Unix() {
		t.Fatalf("entry: %+v", e)
	}
}

func boolStr(b bool) string {
	if b {
		return "ok"
	}
	return "fail"
}

func TestAuditRotation(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 100<<10)
	n := AuditMaxBytes/(100<<10) + 5
	for i := 0; i < n; i++ {
		if err := s.AppendAudit(AuditEntry{Action: "a", DiffSummary: big}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Dir(), "audit.jsonl.1")); err != nil {
		t.Fatal("rotation file missing:", err)
	}
	fi, _ := os.Stat(filepath.Join(s.Dir(), "audit.jsonl"))
	if fi.Size() > AuditMaxBytes {
		t.Fatalf("audit.jsonl is %d bytes", fi.Size())
	}
	if got := len(s.ReadAudit(0)); got != n {
		t.Fatalf("entries across rotation = %d, want %d", got, n)
	}
}

func TestHistoryCap(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	for i := 0; i < HistoryLimit+15; i++ {
		if err := fx.m.Apply(changedCfg("1"), "", 0); err != nil {
			t.Fatal(err)
		}
	}
	ents, _ := os.ReadDir(filepath.Join(fx.dir, "history"))
	if len(ents) != HistoryLimit {
		t.Fatalf("history files = %d, want %d", len(ents), HistoryLimit)
	}
	h := fx.m.State().History
	if len(h) != HistoryLimit || h[0].Revision <= h[len(h)-1].Revision {
		t.Fatalf("state history len %d, newest first expected", len(h))
	}
	// the newest are kept
	if _, err := fx.m.Store().LoadHistory(h[0].Revision); err != nil {
		t.Fatal(err)
	}
	if got := len(fx.m.Store().ListHistory()); got != HistoryLimit {
		t.Fatalf("ListHistory = %d", got)
	}
}

func TestDiffAgainstActive(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	// Defaults document == validCfg, so an unmodified first apply is a no-op diff.
	if ch := fx.m.Diff(validCfg()); len(ch) != 0 {
		t.Fatalf("unmodified diff: %v", paths(ch))
	}
	ch := fx.m.Diff(changedCfg("22"))
	if len(ch) != 1 || ch[0].Path != "firewall.rules[r1].dest_port" {
		t.Fatalf("%v", paths(ch))
	}
}

func TestPanickingApplierBecomesError(t *testing.T) {
	fx := newFixture(t)
	fx.recover()
	fx.dhcp.failFn = func(c *Config) error {
		if c.Note == "p" {
			panic("kaboom")
		}
		return nil
	}
	err := fx.m.Apply(validCfg(), "p", 30*time.Second)
	if err == nil || !strings.Contains(err.Error(), "kaboom") {
		t.Fatalf("err = %v", err)
	}
}
