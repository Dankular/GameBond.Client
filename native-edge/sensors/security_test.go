package sensors

import (
	"os"
	"strings"
	"testing"
	"time"

	"gamebond.local/nativeedge/homenet"
	"gamebond.local/nativeedge/packets"
)

func secDoc(src, guard float64, devs ...map[string]any) map[string]any {
	l := make([]any, 0, len(devs))
	for _, d := range devs {
		l = append(l, d)
	}
	return map[string]any{"l2_bridge": map[string]any{"drop_source_guard": src, "drop_ra_guard": guard, "frames": map[string]any{}}, "lan_view": l}
}

func TestSecurityNewDeviceAndSpoofing(t *testing.T) {
	s := &security{}
	t0 := time.Unix(1_800_000_000, 0)
	known := map[string]any{"mac": "7c:e8:b1:28:da:54", "ip": "192.168.1.20", "name": "PS5", "vendor": "Sony"}
	if ev := s.Observe(Obs{Doc: secDoc(0, 0, known), Now: t0}); len(ev) != 0 {
		t.Fatal("the first look only learns who is there", ev)
	}
	odd := map[string]any{"mac": "de:ad:be:ef:00:01", "ip": "192.168.1.77"}
	ev := s.Observe(Obs{Doc: secDoc(0, 0, known, odd), Now: t0.Add(5 * time.Second)})
	if len(ev) != 0 {
		t.Fatal("a device that appears while still learning is part of the baseline", ev)
	}
	odd2 := map[string]any{"mac": "da:ad:be:ef:00:02", "ip": "192.168.1.78"}
	ev = s.Observe(Obs{Doc: secDoc(0, 0, known, odd, odd2), Now: t0.Add(2 * time.Minute)})
	if len(ev) != 1 || ev[0].Kind != "new_device" || ev[0].Level != Notable || !strings.Contains(ev[0].Claim, "192.168.1.78") || str(ev[0].Data["why"]) == "" {
		t.Fatal("an unnamed, vendor-less, private-address device must be flagged with a reason", ev)
	}
	named := map[string]any{"mac": "00:11:22:33:44:55", "ip": "192.168.1.9", "name": "Printer", "vendor": "HP"}
	if ev = s.Observe(Obs{Doc: secDoc(0, 0, known, odd, odd2, named), Now: t0.Add(2*time.Minute + 3*time.Second)}); len(ev) != 1 || ev[0].Level != Info {
		t.Fatal("a named device from a known vendor is only information", ev)
	}
	ev = s.Observe(Obs{Doc: secDoc(0, 0), Now: t0.Add(3 * time.Minute)})
	ev = s.Observe(Obs{Doc: secDoc(4, 0), Now: t0.Add(3*time.Minute + time.Second)})
	if len(ev) != 1 || ev[0].Kind != "spoofed_source" || ev[0].Level != Concerning {
		t.Fatal("spoofed frames must be concerning", ev)
	}
	ins := ruleSecurity([]Evidence{{ID: 9, Sensor: "security", Subject: "lan", Kind: ev[0].Kind, Level: ev[0].Level, Claim: ev[0].Claim, Data: ev[0].Data}})
	if len(ins) != 1 || ins[0].Kind != "security" || ins[0].Followup == nil || ins[0].Text == "" {
		t.Fatal("a concerning item becomes a security card with a reason and a follow-up", ins)
	}
}

func TestPrivateMAC(t *testing.T) {
	if !privateMAC("da:ad:be:ef:00:02") || privateMAC("7c:e8:b1:28:da:54") {
		t.Fatal("locally administered bit")
	}
}

func TestPacketSensorReportsOnceAndRuleBuildsCard(t *testing.T) {
	an := packets.New()
	now := time.Unix(1_800_000_000, 0)
	var fl []packets.Flow
	for i := 0; i < 30; i++ {
		fl = append(fl, packets.Flow{Proto: "tcp", Dst: "203.0.113." + string(rune('0'+i%10)) + string(rune('a'+i/10)) + ":80", State: "reset", Up: 60, MAC: "aa:bb:cc:00:00:01"})
	}
	an.Update(fl, []packets.Device{{MAC: "aa:bb:cc:00:00:01", IP: "10.78.0.50", Name: "Camera"}}, now)
	s := NewPacketSensor(an)
	ev := s.Observe(Obs{Now: now})
	if len(ev) == 0 || ev[0].Level != Concerning {
		t.Fatal(ev)
	}
	if again := s.Observe(Obs{Now: now.Add(time.Minute)}); len(again) != 0 {
		t.Fatal("a standing finding is reported once", again)
	}
	ev[0].Sensor, ev[0].ID = "packet", 5
	in := ruleSecurity(ev)
	if len(in) == 0 || in[0].Device == nil || in[0].Device.Name != "Camera" || in[0].Text == "" || in[0].Followup == nil {
		t.Fatal(in)
	}
}

func TestHomeNetSensorReportsStateChangesAndMoves(t *testing.T) {
	// the watcher is exercised against a fake HomeNet in package homenet; here the sensor reads what it publishes
	w := homenet.NewWatcher(homenet.New(homenet.Config{URL: "http://127.0.0.1:1/mcp", TokenFile: "none"}), time.Hour)
	_ = w
	mapFile := t.TempDir() + "/service-map.json"
	now := time.Unix(1_800_000_000, 0)
	doc := `{"services":[{"role":"archer","title":"TP-Link Archer AX73","addr":"10.0.5.1","via":"lan","previous":"192.168.7.1","moved_at":"` + now.Add(-time.Minute).Format(time.RFC3339) + `"}]}`
	if err := os.WriteFile(mapFile, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &homenetSensor{mapPath: mapFile, moved: map[string]time.Time{}}
	ev := s.serviceMoves(Obs{Now: now})
	if len(ev) != 1 || ev[0].Kind != "service_moved" || !strings.Contains(ev[0].Claim, "192.168.7.1") || !strings.Contains(ev[0].Claim, "10.0.5.1") || str(ev[0].Data["why"]) == "" {
		t.Fatal(ev)
	}
	if again := s.serviceMoves(Obs{Now: now}); len(again) != 0 {
		t.Fatal("a move is reported once", again)
	}
	ev[0].Sensor, ev[0].ID = "homenet", 3
	if in := ruleHomeNet(ev); len(in) != 1 || in[0].Headline == "" || in[0].Text == "" {
		t.Fatal(in)
	}
	if !isInfra("Mesh router") || isInfra("light") {
		t.Fatal("infrastructure kinds")
	}
}

func TestHomeNetSensorInfrastructureOffline(t *testing.T) {
	w := homenet.NewWatcher(homenet.New(homenet.Config{}), time.Hour)
	s := NewHomeNetSensor(w, "").(*homenetSensor)
	now := time.Unix(1_800_000_000, 0)
	snap := homenet.Snapshot{At: now, Up: true, Devices: []homenet.Device{{ID: "tplink:ax73", Name: "Archer", Kind: "router", State: "online"}, {ID: "govee:1", Name: "Lamp", Kind: "light", State: "online"}}}
	w.Inject(snap)
	if ev := s.Observe(Obs{Now: now}); len(ev) != 0 {
		t.Fatal("the first look only records state", ev)
	}
	snap.Devices = []homenet.Device{{ID: "tplink:ax73", Name: "Archer", Kind: "router", State: "offline"}, {ID: "govee:1", Name: "Lamp", Kind: "light", State: "offline"}}
	snap.Alerts = []map[string]any{{"device": "starlink", "severity": "warning", "message": "obstructed"}}
	snap.Unhealthy = []string{"tplink:ax73"}
	w.Inject(snap)
	ev := s.Observe(Obs{Now: now.Add(time.Minute)})
	lv := map[string]Level{}
	for _, e := range ev {
		lv[e.Kind+":"+e.Subject] = e.Level
	}
	if lv["infra_offline:device tplink:ax73"] != Concerning || lv["infra_offline:device govee:1"] != Notable || lv["homenet_alert:homenet alert"] != Notable || lv["unmanageable:device tplink:ax73"] != Notable {
		t.Fatal("a router going offline is concerning, a lamp notable:", lv)
	}
	if again := s.Observe(Obs{Now: now.Add(2 * time.Minute)}); len(again) != 0 {
		t.Fatal("each change is reported once", again)
	}
	down := homenet.Snapshot{At: now, Up: false, Problem: "HomeNet is not reachable"}
	w.Inject(down)
	if ev := s.Observe(Obs{Now: now.Add(3 * time.Minute)}); len(ev) != 1 || ev[0].Kind != "homenet_down" || ev[0].Level != Info {
		t.Fatal("HomeNet being down is information, said once", ev)
	}
}

func TestHomeNetSensorRaisesAProposalOnceAndAsksForApproval(t *testing.T) {
	w := homenet.NewWatcher(homenet.New(homenet.Config{}), time.Hour)
	s := NewHomeNetSensor(w, "").(*homenetSensor)
	now := time.Unix(1_800_000_000, 0)
	snap := homenet.Snapshot{At: now, Up: true, Proposals: []map[string]any{{"id": "0123456789ab", "operation": "router.reboot", "device_id": "ax73", "summary": "Restart ax73. Its Wi-Fi drops for about a minute.", "reason": "no answer for 3 polls"}}}
	w.Inject(snap)
	s.Observe(Obs{Now: now})
	ev := s.Observe(Obs{Now: now.Add(time.Minute)})
	if len(ev) != 0 {
		t.Fatal("it was already said on the first look; not again:", ev)
	}
	s2 := NewHomeNetSensor(w, "").(*homenetSensor)
	ev = s2.Observe(Obs{Now: now})
	if len(ev) != 1 || ev[0].Kind != "change_proposed" || ev[0].Level != Notable || !strings.Contains(ev[0].Claim, "waiting for your decision") {
		t.Fatal(ev)
	}
}
