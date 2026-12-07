package main

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gamebond.local/nativeedge/uplink"
)

const baseCfg = `{"peer":["203.0.113.1",9000],"bind":[["192.168.1.10",0]],"stripe_above_mbps":0}`

func writeCfg(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRestartRequiredIgnoresHotFieldsAndNamesTheRest(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.json")
	writeCfg(t, p, baseCfg)
	old, _, _, err := load(p)
	if err != nil {
		t.Fatal(err)
	}
	writeCfg(t, p, `{"peer":["203.0.113.1",9000],"bind":[["192.168.1.10",0]],"stripe_above_mbps":25,"local_exit":{"devices":["10.78.0.105"]}}`)
	hot, _, _, _ := load(p)
	if got := restartRequired(old, hot); len(got) != 0 {
		t.Fatalf("hot-only change reported as needing a restart: %v", got)
	}
	writeCfg(t, p, `{"peer":["203.0.113.2",9000],"bind":[["192.168.1.10",0]],"stripe_above_mbps":25}`)
	cold, _, _, _ := load(p)
	if got := restartRequired(old, cold); !reflect.DeepEqual(got, []string{"peer"}) {
		t.Fatalf("got %v, want [peer]", got)
	}
}

func newTestReloader(t *testing.T, path string) (*hotReloader, *[]float64) {
	t.Helper()
	cfg, _, _, err := load(path)
	if err != nil {
		t.Fatal(err)
	}
	var strips []float64
	lx := &localExitHolder{}
	t.Cleanup(lx.close)
	return &hotReloader{path: path, specs: []uplink.Spec{{InterfaceIndex: 22}}, applied: cfg, lx: lx,
		setStrip: func(m float64) error { strips = append(strips, m); return nil }, out: func(map[string]any) {}}, &strips
}

func TestReloadAppliesStripeAndLocalExitLive(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	writeCfg(t, p, baseCfg)
	r, strips := newTestReloader(t, p)

	writeCfg(t, p, `{"peer":["203.0.113.1",9000],"bind":[["192.168.1.10",0]],"stripe_above_mbps":20,"local_exit":{"devices":["10.78.0.105"],"domains":["disneyplus.com"]}}`)
	applied, restart, err := r.reloadOnce()
	if err != nil || len(restart) != 0 || len(applied) != 2 {
		t.Fatalf("applied %v restart %v err %v", applied, restart, err)
	}
	if !reflect.DeepEqual(*strips, []float64{20}) {
		t.Fatalf("stripe threshold not applied: %v", *strips)
	}
	x := r.lx.cur.Load()
	if x == nil {
		t.Fatal("local exit not enabled")
	}
	learned := x.rules.Load().sites

	writeCfg(t, p, `{"peer":["203.0.113.1",9000],"bind":[["192.168.1.10",0]],"stripe_above_mbps":20,"local_exit":{"devices":["10.78.0.105","10.78.0.106"],"domains":["disneyplus.com"]}}`)
	if _, _, err := r.reloadOnce(); err != nil {
		t.Fatal(err)
	}
	if r.lx.cur.Load() != x {
		t.Fatal("an edit must keep the engine, so open flows survive")
	}
	if !x.rules.Load().devices[mustAddr("10.78.0.106")] || x.rules.Load().sites != learned {
		t.Fatal("rules not updated, or the learned addresses were dropped for an unchanged domain list")
	}

	writeCfg(t, p, baseCfg)
	if _, _, err := r.reloadOnce(); err != nil {
		t.Fatal(err)
	}
	if r.lx.cur.Load() != nil || (*strips)[len(*strips)-1] != 0 {
		t.Fatal("removing the sections must switch both off")
	}
}

func TestBadReloadIsRejectedWholeAndRestartFieldsAreReported(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	writeCfg(t, p, baseCfg)
	r, strips := newTestReloader(t, p)

	writeCfg(t, p, `{"peer":["203.0.113.1",9000],"bind":[["192.168.1.10",0]],"stripe_above_mbps":30,"local_exit":{"devices":["nope"]}}`)
	if _, _, err := r.reloadOnce(); err == nil {
		t.Fatal("an invalid local_exit must be rejected")
	}
	if len(*strips) != 0 || r.lx.cur.Load() != nil {
		t.Fatal("a rejected file must apply nothing, not even its valid fields")
	}
	writeCfg(t, p, `{"peer":["203.0.113.9",9000],"bind":[["192.168.1.10",0]],"stripe_above_mbps":30}`)
	applied, restart, err := r.reloadOnce()
	if err != nil || len(applied) != 1 || !reflect.DeepEqual(restart, []string{"peer"}) {
		t.Fatalf("applied %v restart %v err %v", applied, restart, err)
	}
	writeCfg(t, p, `{not json`)
	if _, _, err := r.reloadOnce(); err == nil {
		t.Fatal("unparseable file accepted")
	}
}

func mustAddr(s string) netip.Addr { return netip.MustParseAddr(s) }
