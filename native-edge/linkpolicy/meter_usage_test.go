package linkpolicy

import (
	"path/filepath"
	"testing"
	"time"
)

func TestMeterUsageByKeyCountsWithoutPolicies(t *testing.T) {
	ledger, err := OpenLedger(filepath.Join(t.TempDir(), "u.json"))
	if err != nil {
		t.Fatal(err)
	}
	ledger.Clock = func() time.Time { return time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC) }
	m := NewMeter(ledger, []string{"12", "2"}, []Policy{Default(), Default()})
	if _, _, err := m.Update([][2]uint64{{100, 900}, {5, 5}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Update([][2]uint64{{150, 1000}, {5, 5}}); err != nil {
		t.Fatal(err)
	}
	u := m.UsageByKey()
	if u["12"].DailyBytes != 1150 || u["12"].MonthlyBytes != 1150 || u["2"].DailyBytes != 10 {
		t.Fatalf("usage: %+v", u)
	}
}
