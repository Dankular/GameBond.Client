package omr

import (
	"encoding/json"
	"testing"
)

func TestNATFilteringSetting(t *testing.T) {
	load := func(v any) (*Settings, error) {
		o := map[string]any{"server": []any{"192.0.2.1", json.Number("9000")}, "key_file": "k"}
		if v != nil {
			o["nat_filtering"] = v
		}
		_, s, err := LoadServerMode(map[string]any{"server_type": "both", "role": "client", "omr": o})
		return s, err
	}
	for _, ok := range []string{"address_port", "address", "endpoint_independent"} {
		s, err := load(ok)
		if err != nil || s.NATFilter != ok {
			t.Errorf("%s: got %v, %v", ok, s, err)
		}
	}
	if s, err := load(nil); err != nil || s.NATFilter != "" {
		t.Errorf("default: %v %v", s, err)
	}
	for _, bad := range []any{"full_cone", 1.0, true} {
		if _, err := load(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}
