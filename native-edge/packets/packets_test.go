package packets

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestScanSweepUploadAndRiskyPort(t *testing.T) {
	a := New()
	now := time.Unix(1_800_000_000, 0)
	cam := "aa:bb:cc:00:00:01"
	var fl []Flow
	for i := 0; i < 30; i++ { // many destinations, nearly all refused
		st := "reset"
		if i < 3 {
			st = "established"
		}
		fl = append(fl, Flow{Proto: "tcp", Src: "10.78.0.50:4000", Dst: fmt.Sprintf("203.0.113.%d:%d", i, 80), State: st, Up: 60, Down: 0, MAC: cam})
	}
	for p := 1000; p < 1020; p++ { // one host, many ports
		fl = append(fl, Flow{Proto: "tcp", Src: "10.78.0.50:4001", Dst: fmt.Sprintf("198.51.100.7:%d", p), State: "syn_sent", Up: 60, MAC: cam})
	}
	fl = append(fl, Flow{Proto: "tcp", Src: "10.78.0.60:1", Dst: "198.51.100.9:443", State: "established", Up: 200 << 20, Down: 1000, MAC: "aa:bb:cc:00:00:02"})
	fl = append(fl, Flow{Proto: "tcp", Src: "10.78.0.60:2", Dst: "198.51.100.9:3389", State: "established", Up: 5000, Down: 5000, MAC: "aa:bb:cc:00:00:02"})
	fl = append(fl, Flow{Proto: "tcp", Src: "10.77.0.2:5", Dst: "198.51.100.9:3389", State: "established", Up: 5000, Down: 5000})
	a.Update(fl, []Device{{MAC: cam, IP: "10.78.0.50", Name: "Camera"}, {MAC: "aa:bb:cc:00:00:02", IP: "10.78.0.60", Name: "NAS"}}, now)
	kinds := map[string]Finding{}
	for _, f := range a.Findings(now) {
		kinds[f.Kind] = f
	}
	for _, k := range []string{"scan_like", "port_sweep", "one_sided_upload", "risky_port"} {
		f, ok := kinds[k]
		if !ok || f.Why == "" || f.Claim == "" {
			t.Fatal("missing or unexplained finding", k, kinds)
		}
	}
	if !strings.Contains(kinds["scan_like"].Claim, "Camera") || kinds["scan_like"].Level != 2 {
		t.Fatal(kinds["scan_like"])
	}
	if strings.Contains(kinds["risky_port"].Claim, "this PC") {
		t.Fatal("the PC's own remote-desktop flow is not a LAN device finding")
	}
}

func TestQuietNetworkRaisesNothingAndQueryGroups(t *testing.T) {
	a := New()
	now := time.Unix(1_800_000_000, 0)
	fl := []Flow{
		{Proto: "tcp", Dst: "104.18.32.47:443", State: "established", Up: 10_000, Down: 90_000},
		{Proto: "udp", Dst: "1.1.1.1:53", State: "replied", Up: 80, Down: 120, MAC: "aa:bb:cc:00:00:03"},
		{Proto: "tcp", Dst: "104.18.32.47:443", State: "established", Up: 1000, Down: 9000, MAC: "aa:bb:cc:00:00:03"},
	}
	a.Update(fl, []Device{{MAC: "aa:bb:cc:00:00:03", Name: "Phone"}}, now)
	if f := a.Findings(now); len(f) != 0 {
		t.Fatal("ordinary traffic must not raise findings", f)
	}
	r := a.Query(Query{GroupBy: "device"})
	if r.Matched != 3 || len(r.Rows) != 2 || r.Rows[0].Device != "this PC" {
		t.Fatal(r)
	}
	if r := a.Query(Query{Device: "phone", Port: 443}); r.Matched != 1 {
		t.Fatal(r)
	}
	if r := a.Query(Query{Device: "pc"}); r.Matched != 1 {
		t.Fatal(r)
	}
}

func TestRegularCheckin(t *testing.T) {
	a := New()
	base := time.Unix(1_800_000_000, 0)
	mac := "aa:bb:cc:00:00:04"
	for i := 0; i < 8; i++ { // a new flow to the same server every 60 s
		now := base.Add(time.Duration(i) * 60 * time.Second)
		a.Update([]Flow{{Proto: "tcp", Dst: "198.51.100.20:443", State: "established", Age: 1, MAC: mac}}, nil, now)
	}
	var got bool
	for _, f := range a.Findings(base.Add(8 * time.Minute)) {
		got = got || f.Kind == "regular_checkin"
	}
	if !got {
		t.Fatal("a 60 s metronome must be reported")
	}
}
