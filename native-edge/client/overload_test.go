package client

import "testing"

func TestExitLoadPressure(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want func(float64) bool
	}{
		{"idle", `{"cores":2,"cpu":20,"load1":0.3,"psi":5}`, func(p float64) bool { return p < 0.6 }},
		{"stalled", `{"cores":1,"cpu":50,"load1":0.5,"psi":40}`, func(p float64) bool { return p >= 1 }},
		{"busy", `{"cores":1,"cpu":97,"load1":0.5,"psi":5}`, func(p float64) bool { return p >= 1 }},
		{"queued", `{"cores":2,"cpu":50,"load1":3,"psi":5}`, func(p float64) bool { return p >= 1 }},
	}
	for _, c := range cases {
		l, ok := parseExitLoad([]byte(c.raw))
		if !ok || !c.want(l.pressure()) {
			t.Errorf("%s: ok=%v pressure=%.2f", c.name, ok, l.pressure())
		}
	}
	for _, bad := range []string{"", "{", `{"cores":0,"cpu":99}`} {
		if _, ok := parseExitLoad([]byte(bad)); ok {
			t.Errorf("%q should not parse", bad)
		}
	}
}
