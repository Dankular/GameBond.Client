package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"gamebond.local/nativeedge/lan"
	"gamebond.local/nativeedge/uplink"
)

// Hot config reload. The client watches its config file and applies the settings that can change while it runs:
//
//	stripe_above_mbps   the striping threshold (the sender picks it up in its own loop)
//	local_exit          devices, domains, resolver, exit line (open flows are kept)
//
// Everything else still needs a restart. A change to such a field is not applied and is reported by name in
// the config_reloaded line and in the status document, so a half-applied file is never a surprise. A file that
// does not parse or validate is rejected whole and the running settings stay as they were.

// hotFields are the fileConfig fields applied live. They are excluded from the restart-required comparison.
var hotFields = map[string]bool{"stripe_above_mbps": true, "local_exit": true}

// restartRequired names the fields (by JSON key) that differ between two configs and are not hot-applicable.
func restartRequired(old, cur fileConfig) []string {
	ov, cv := reflect.ValueOf(old), reflect.ValueOf(cur)
	t := ov.Type()
	var out []string
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name == "" || name == "-" || hotFields[name] {
			continue
		}
		if !reflect.DeepEqual(ov.Field(i).Interface(), cv.Field(i).Interface()) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// localExitHolder is the live local-exit feature: absent until the config enables it, and removable again.
type localExitHolder struct {
	cur atomic.Pointer[localExit]
}

// handle is the bridge's local handler: it diverts when the feature is on and matches, else defers to next.
func (h *localExitHolder) handle(frame []byte, next lan.LocalHandler) ([]byte, bool) {
	if x := h.cur.Load(); x != nil {
		if ip, src, ok := x.match(frame); ok {
			x.divert(frame, ip, src)
			return nil, true
		}
	}
	if next == nil {
		return nil, false
	}
	return next(frame)
}

// apply makes the running feature match raw (the config's local_exit section). It reports what it did.
func (h *localExitHolder) apply(raw json.RawMessage, specs []uplink.Spec) (string, error) {
	c, err := parseLocalExit(raw)
	if err != nil {
		return "", err
	}
	old := h.cur.Load()
	if c == nil {
		if old == nil {
			return "", nil
		}
		h.cur.Store(nil)
		old.engine.Close()
		return "local_exit disabled", nil
	}
	if c.UplinkIndex < 0 || c.UplinkIndex >= len(specs) {
		return "", fmt.Errorf("local_exit: uplink_index %d has no line", c.UplinkIndex)
	}
	if old != nil {
		old.reconfigure(c, specs[c.UplinkIndex])
		return "local_exit updated", nil
	}
	x, err := newLocalExit(c, specs[c.UplinkIndex])
	if err != nil {
		return "", err
	}
	h.cur.Store(x)
	localExitStatus.Store(x)
	return "local_exit enabled", nil
}

// close stops the engine, at shutdown.
func (h *localExitHolder) close() {
	if x := h.cur.Swap(nil); x != nil {
		x.engine.Close()
	}
}

// hotReloader applies config changes.
type hotReloader struct {
	path     string
	specs    []uplink.Spec
	applied  fileConfig // what is running (hot fields kept current)
	lx       *localExitHolder
	setStrip func(mbps float64) error
	out      func(map[string]any)
	pending  atomic.Value // []string: restart-required fields from the last reload
}

// reloadOnce reads the file and applies it. It returns what changed and any restart-required fields.
func (r *hotReloader) reloadOnce() (applied, restart []string, err error) {
	cur, _, _, err := load(r.path)
	if err != nil {
		return nil, nil, err
	}
	restart = restartRequired(r.applied, cur)
	// Validate the hot sections before applying anything, so a bad one rejects the whole file.
	if _, err := parseLocalExit(cur.LocalExit); err != nil {
		return nil, restart, err
	}
	if cur.StripeAbove < 0 {
		return nil, restart, fmt.Errorf("stripe_above_mbps must not be negative")
	}
	if cur.StripeAbove != r.applied.StripeAbove {
		if err := r.setStrip(cur.StripeAbove); err != nil {
			return nil, restart, err
		}
		applied = append(applied, fmt.Sprintf("stripe_above_mbps=%g", cur.StripeAbove))
		r.applied.StripeAbove = cur.StripeAbove
	}
	if string(cur.LocalExit) != string(r.applied.LocalExit) {
		what, err := r.lx.apply(cur.LocalExit, r.specs)
		if err != nil {
			return applied, restart, err
		}
		if what != "" {
			applied = append(applied, what)
		}
		r.applied.LocalExit = cur.LocalExit
	}
	return applied, restart, nil
}

// run polls the file once a second and reloads when its content changes.
func (r *hotReloader) run(ctx context.Context) {
	var lastSum [32]byte
	if raw, err := os.ReadFile(r.path); err == nil {
		lastSum = sha256.Sum256(raw)
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		raw, err := os.ReadFile(r.path)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(raw)
		if sum == lastSum {
			continue
		}
		lastSum = sum
		applied, restart, err := r.reloadOnce()
		r.pending.Store(restart)
		if err != nil {
			r.out(map[string]any{"status": "config_reload_rejected", "error": err.Error(), "applied_before_error": applied})
			continue
		}
		r.out(map[string]any{"status": "config_reloaded", "applied": applied, "restart_required": restart})
	}
}

// status is the hot_reload block of the status document.
func (r *hotReloader) status() map[string]any {
	p, _ := r.pending.Load().([]string)
	return map[string]any{"enabled": true, "restart_required": p}
}

var hotReload atomic.Pointer[hotReloader]

func hotReloadStatusDoc() any {
	if r := hotReload.Load(); r != nil {
		return r.status()
	}
	return nil
}
