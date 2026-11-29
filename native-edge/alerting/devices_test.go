package alerting

import (
	"strings"
	"testing"
	"time"
)

var t0 = time.Unix(1_800_000_000, 0)

func row(mac, name string, lastSeenAgo time.Duration, now time.Time) DeviceRow {
	return DeviceRow{MAC: mac, Name: name, IP: "10.78.0.10", Kind: "reserved", Port: "LAN bridge",
		FirstSeen: now.Add(-24 * time.Hour).Unix(), LastSeen: now.Add(-lastSeenAgo).Unix()}
}

func TestFirstObservationAnnouncesNothing(t *testing.T) {
	w := NewDeviceWatcher()
	if n := w.Observe(t0, []DeviceRow{row("a", "PS5", 0, t0), row("b", "Archer", 0, t0)}); len(n) != 0 {
		t.Fatalf("starting up must not announce the devices already there: %v", n)
	}
}

func TestJoinAndLeave(t *testing.T) {
	w := NewDeviceWatcher()
	w.Observe(t0, []DeviceRow{row("a", "PS5", 0, t0)})

	// a second device appears
	now := t0.Add(10 * time.Second)
	n := w.Observe(now, []DeviceRow{row("a", "PS5", 0, now), row("b", "Laptop", 0, now)})
	if len(n) != 1 || n[0].Title != "Device joined: Laptop" || !strings.Contains(n[0].Body, "10.78.0.10") {
		t.Fatalf("want a join notice for the laptop, got %+v", n)
	}

	// the PS5 goes silent: nothing until it has been away LeaveAfter
	now = t0.Add(3 * time.Minute)
	if n := w.Observe(now, []DeviceRow{row("a", "PS5", 3*time.Minute, now), row("b", "Laptop", 0, now)}); len(n) != 0 {
		t.Fatalf("a short silence is not leaving: %+v", n)
	}
	now = t0.Add(6 * time.Minute)
	n = w.Observe(now, []DeviceRow{row("a", "PS5", 6*time.Minute, now), row("b", "Laptop", 0, now)})
	if len(n) != 1 || n[0].Title != "Device left: PS5" || !strings.Contains(n[0].Body, "5 min") {
		t.Fatalf("want a leave notice for the PS5, got %+v", n)
	}

	// it must not be announced twice
	now = t0.Add(7 * time.Minute)
	if n := w.Observe(now, []DeviceRow{row("a", "PS5", 7*time.Minute, now), row("b", "Laptop", 0, now)}); len(n) != 0 {
		t.Fatalf("a device that already left must not be announced again: %+v", n)
	}
}

func TestANappingDeviceDoesNotFlap(t *testing.T) {
	w := NewDeviceWatcher()
	w.Observe(t0, []DeviceRow{row("a", "Phone", 0, t0)})
	// silent for 2 minutes (between the windows), then back: no leave, no join
	now := t0.Add(2 * time.Minute)
	if n := w.Observe(now, []DeviceRow{row("a", "Phone", 2*time.Minute, now)}); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
	now = t0.Add(2*time.Minute + 5*time.Second)
	if n := w.Observe(now, []DeviceRow{row("a", "Phone", 0, now)}); len(n) != 0 {
		t.Fatalf("a device that never left must not rejoin: %+v", n)
	}
}

func TestCooldownStopsRepeatNoticesForOneDevice(t *testing.T) {
	w := NewDeviceWatcher()
	w.Observe(t0, []DeviceRow{row("a", "Phone", 0, t0)})
	now := t0.Add(6 * time.Minute)
	if n := w.Observe(now, []DeviceRow{row("a", "Phone", 6*time.Minute, now)}); len(n) != 1 {
		t.Fatalf("want the leave notice, got %+v", n)
	}
	now = now.Add(20 * time.Second) // reconnects straight away
	if n := w.Observe(now, []DeviceRow{row("a", "Phone", 0, now)}); len(n) != 0 {
		t.Fatalf("a notice about the same device inside the cooldown must be held back: %+v", n)
	}
}

func TestBurstIsMergedIntoOneSummary(t *testing.T) {
	w := NewDeviceWatcher()
	w.Observe(t0, nil)
	now := t0.Add(time.Second)
	var rows []DeviceRow
	for _, m := range []string{"a", "b", "c", "d", "e"} {
		rows = append(rows, row(m, "Dev-"+m, 0, now))
	}
	n := w.Observe(now, rows)
	if len(n) != 1 || n[0].Title != "5 devices joined" || !strings.Contains(n[0].Body, "+1 more") {
		t.Fatalf("want one merged notice, got %+v", n)
	}
}

func TestUnknownNewDeviceSaysSo(t *testing.T) {
	w := NewDeviceWatcher()
	w.Observe(t0, nil)
	now := t0.Add(time.Second)
	r := DeviceRow{MAC: "9e:b8:14:e2:7d:98", IP: "10.78.0.20", Kind: "unknown", Port: "LAN bridge",
		FirstSeen: now.Unix(), LastSeen: now.Unix()}
	n := w.Observe(now, []DeviceRow{r})
	if len(n) != 1 || n[0].Title != "New device on your network" || !strings.Contains(n[0].Body, "9e:b8:14:e2:7d:98") {
		t.Fatalf("%+v", n)
	}
}

func TestResetReseedsSilently(t *testing.T) {
	w := NewDeviceWatcher()
	w.Observe(t0, []DeviceRow{row("a", "PS5", 0, t0)})
	w.Reset() // the client restarted: everything is about to look new or gone
	now := t0.Add(time.Second)
	if n := w.Observe(now, []DeviceRow{row("a", "PS5", 0, now), row("b", "Laptop", 0, now)}); len(n) != 0 {
		t.Fatalf("after Reset the next picture is only recorded: %+v", n)
	}
}

func TestConfigurationOnlyRowsAreIgnored(t *testing.T) {
	w := NewDeviceWatcher()
	w.Observe(t0, nil)
	now := t0.Add(time.Second)
	cfgOnly := DeviceRow{MAC: "x", Name: "Reserved but never seen", Kind: "reserved"}
	if n := w.Observe(now, []DeviceRow{cfgOnly}); len(n) != 0 {
		t.Fatalf("%+v", n)
	}
}
