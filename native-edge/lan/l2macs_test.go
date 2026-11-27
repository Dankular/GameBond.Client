package lan

import (
	"sync"
	"testing"
	"time"

	"github.com/Dankular/GameBond.Core/bond"
)

func TestMACTableReportsDeviceActivity(t *testing.T) {
	b, _, _ := newTestL2Bridge(t, L2BridgeConfig{Name: "l2-bridge"})
	base := time.Unix(1_700_000_000, 0)
	now := base
	b.now = func() time.Time { return now }

	b.FromAdapter(l2frame(0x30, 0x10, 0x88b5, 100)) // device 02:..:10 sends 114 bytes
	now = base.Add(10 * time.Second)
	b.FromAdapter(l2frame(0x30, 0x10, 0x88b5, 50)) // 64 bytes more
	// A unicast frame for the device arrives from the bond: bytes_down, last_seen unchanged.
	b.Deliver(bond.WrapFrame(l2frame(0x10, 0x30, 0x88b5, 20)))
	now = base.Add(40 * time.Second)

	rows, truncated := b.MACTable(100)
	if truncated {
		t.Fatal("two rows must not be truncated")
	}
	var dev *MACEntry
	for i := range rows {
		if rows[i].MAC == "02:00:00:00:00:10" {
			dev = &rows[i]
		}
	}
	if dev == nil {
		t.Fatalf("device missing from %+v", rows)
	}
	if !dev.Local || dev.Port != "l2-bridge" || dev.BytesUp != 114+64 || dev.BytesDown != 34 || dev.FramesUp != 2 || dev.FramesDown != 1 {
		t.Fatalf("activity wrong: %+v", dev)
	}
	if dev.FirstSeen != base.Unix() || dev.LastSeen != base.Add(10*time.Second).Unix() || dev.AgeSeconds != 30 {
		t.Fatalf("times wrong: first %d last %d age %d", dev.FirstSeen, dev.LastSeen, dev.AgeSeconds)
	}
	if rows[0].MAC > rows[len(rows)-1].MAC {
		t.Fatal("rows must be ordered by MAC")
	}
	if got, trunc := b.MACTable(1); len(got) != 1 || !trunc {
		t.Fatalf("limit 1 must truncate, got %d rows truncated=%v", len(got), trunc)
	}
	c := b.Counters()
	if c.Up != 2 || c.Down != 1 {
		t.Fatalf("counters %+v", c)
	}
}

func TestMACActivityIsBounded(t *testing.T) {
	b, _, _ := newTestL2Bridge(t, L2BridgeConfig{Name: "x"})
	for i := 0; i < maxMACStats+50; i++ {
		b.noteMAC([]byte{2, 0, byte(i >> 16), byte(i >> 8), byte(i), 1}, 60, true)
	}
	b.macMu.Lock()
	n := len(b.macs)
	b.macMu.Unlock()
	if n != maxMACStats {
		t.Fatalf("activity table must stop at %d, got %d", maxMACStats, n)
	}
	b.noteMAC([]byte{9, 9, 9, 9, 9, 9}, 60, false) // a downstream frame never creates a row
	b.macMu.Lock()
	_, created := b.macs[[6]byte{9, 9, 9, 9, 9, 9}]
	b.macMu.Unlock()
	if created {
		t.Fatal("a downstream frame created a row")
	}
}

func TestMACTableConcurrentWithFrames(t *testing.T) {
	b, _, _ := newTestL2Bridge(t, L2BridgeConfig{Name: "x"})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i byte) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					b.noteMAC([]byte{2, 0, 0, 0, 0, i}, 64, true)
				}
			}
		}(byte(i))
	}
	for i := 0; i < 200; i++ {
		b.MACTable(10)
	}
	close(stop)
	wg.Wait()
}

func TestLocalCountersPerDevice(t *testing.T) {
	c := NewLocalCounters(nil)
	mac := [6]byte{2, 0, 0, 0, 0, 7}
	c.DHCPFor("discover", mac)
	c.DHCPFor("offer", mac)
	v := c.View()
	if v.DHCP["discover"] != 1 || v.DHCPByMAC["02:00:00:00:00:07"]["offer"] != 1 || v.LastDHCP["offer"].IsZero() {
		t.Fatalf("view %+v", v)
	}
	if snap := c.Snapshot()["dhcp"].(map[string]uint64); snap["offer"] != 1 {
		t.Fatal("DHCPFor must also feed the totals used by the status panel")
	}
	var nilCounters *LocalCounters
	nilCounters.DHCPFor("ack", mac) // must not panic
	if got := nilCounters.View(); got.Unanswered != 0 {
		t.Fatal("nil counters view must be empty")
	}
}
