package linkpolicy

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/Dankular/GameBond.Core/bond"
)

func TestPolicyNoteAndGroupsRoundTrip(t *testing.T) {
	var p Policy
	raw := `{"role":"backup","upload_mbps":20,"download_mbps":80,"note":"Starlink, unmetered","groups":[1,0,31],"always_copy":true}`
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.Note != "Starlink, unmetered" || !p.AlwaysCopy || !p.Groups.Has(0) || !p.Groups.Has(1) || !p.Groups.Has(31) || p.Groups.Has(2) {
		t.Fatalf("bad parse: %+v", p)
	}
	out, _ := json.Marshal(p)
	var again Policy
	if err := json.Unmarshal(out, &again); err != nil || again != p {
		t.Fatalf("round trip %s: %v %+v", out, err, again)
	}
	if got := p.Groups.List(); len(got) != 3 || got[0] != 0 || got[2] != 31 {
		t.Fatalf("list %v", got)
	}
}

func TestPolicyRejectsBadGroupsAndNotes(t *testing.T) {
	for _, raw := range []string{`{"groups":[32]}`, `{"groups":[-1]}`, `{"groups":[1.5]}`, `{"groups":"0"}`} {
		var p Policy
		if err := json.Unmarshal([]byte(raw), &p); err == nil {
			t.Fatalf("%s accepted", raw)
		}
	}
	long := make([]byte, MaxNote+1)
	for i := range long {
		long[i] = 'x'
	}
	for _, note := range []string{string(long), "bad\nnote"} {
		p := Default()
		p.Note = note
		if p.Validate() == nil {
			t.Fatalf("note %q accepted", note)
		}
	}
}

// Three lines, backup role with caps on the third: its policy reaches the wire payload
// unchanged, and client-side fields (note, groups, always_copy) never change it.
func TestMeterThreeLinesThirdBackupWithCaps(t *testing.T) {
	ledger, err := OpenLedger(filepath.Join(t.TempDir(), "usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	third := Default()
	third.Role, third.UploadMbps, third.DownloadMbps = "backup", 20, 80
	third.Note, third.Groups, third.AlwaysCopy = "slow line", 1<<1, true
	m := NewMeter(ledger, []string{"11", "12", "13"}, []Policy{Default(), Default(), third})
	out, changed, err := m.Update(make([][2]uint64, 3))
	if err != nil || !changed || len(out) != 3 {
		t.Fatalf("%v %v %v", out, changed, err)
	}
	want := bond.PathPolicy{Role: bond.Backup, UploadMbps: 20, DownloadMbps: 80}
	if out[2] != want || out[0].Role != bond.Primary || out[1].Role != bond.Primary {
		t.Fatalf("policies %+v", out)
	}
	if _, changed, _ = m.Update(make([][2]uint64, 3)); changed {
		t.Fatal("unchanged policies reported as changed")
	}
}
