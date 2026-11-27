package dashboard

import (
	"os"
	"strings"
	"testing"
)

func TestValidatePoliciesThreeLinesWithNoteGroupsAndCaps(t *testing.T) {
	ok := `{"11":{"role":"primary","groups":[0]},"12":{"role":"primary","groups":[0],"note":"hotspot"},"2":{"role":"backup","upload_mbps":20,"download_mbps":80,"note":"slow","groups":[1],"always_copy":true}}`
	if err := ValidatePolicies([]byte(ok)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"2":{"groups":[40]}}`, `{"2":{"note":"a\nb"}}`, `{"2":{"always_copy":"yes"}}`} {
		if ValidatePolicies([]byte(bad)) == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
}

func TestValidateClassGroupsRefusesUnknownBinding(t *testing.T) {
	policies := map[string]any{"11": map[string]any{"groups": []any{0}}, "2": map[string]any{"groups": []any{1}, "always_copy": true}}
	got, err := ValidateClassGroups([]byte(`{"gameplay_groups":[0,1],"bulk_groups":[0]}`), policies)
	if err != nil || len(got["gameplay_groups"]) != 2 {
		t.Fatal(got, err)
	}
	for _, bad := range []string{`{"bulk_groups":[2]}`, `{"bulk_groups":[0,0]}`, `{"bulk_groups":[32]}`, `{"colour":[0]}`, `[]`} {
		if _, err := ValidateClassGroups([]byte(bad), policies); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	if _, err := ValidateClassGroups([]byte(`{"bulk_groups":[0]}`), nil); err == nil {
		t.Fatal("class bound with no line groups accepted")
	}
}

func TestLineGroupsEndpointSavesPoliciesAndClassesTogether(t *testing.T) {
	s, base, config := transportFixture(t)
	body := `{"link_policies":{"22":{"role":"primary","groups":[0]},"23":{"role":"backup","groups":[1],"always_copy":true,"note":"slow"}},"gameplay_groups":[0,1],"bulk_groups":[0],"parity_groups":[]}`
	if c, b := do(t, "PUT", base+"/api/line-groups", s.token, body); c != 200 {
		t.Fatal(c, b)
	}
	saved, _ := os.ReadFile(config)
	if !strings.Contains(string(saved), "gameplay_groups") || !strings.Contains(string(saved), `"always_copy": true`) || strings.Contains(string(saved), "parity_groups") {
		t.Fatalf("%s", saved)
	}
	before := string(saved)
	for _, bad := range []string{`{"bulk_groups":[5]}`, `{"link_policies":{"22":{"groups":[0]}},"bulk_groups":[1]}`, `{"bulk_groups":"0"}`} {
		if c, b := do(t, "PUT", base+"/api/line-groups", s.token, bad); c != 422 {
			t.Fatalf("%s: %d %s", bad, c, b)
		}
	}
	// Removing the group a class uses is refused, naming the class.
	if c, b := do(t, "PUT", base+"/api/links", s.token, `{"22":{"role":"primary","groups":[0]},"23":{"role":"backup"}}`); c != 422 {
		t.Fatal(c, b)
	}
	if after, _ := os.ReadFile(config); string(after) != before {
		t.Fatal("rejected edits changed the config")
	}
	if c, b := do(t, "GET", base+"/api/line-groups", s.token, ""); c != 200 || !strings.Contains(b, "gameplay_groups") {
		t.Fatal(c, b)
	}
}
