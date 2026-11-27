package dashboard

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"gamebond.local/nativeedge/linkpolicy"
)

var classGroupKeys = []string{"gameplay_groups", "bulk_groups", "parity_groups"}

// lineGroups reads or replaces the three class group lists (gameplay_groups, bulk_groups,
// parity_groups). A class may only name groups some configured line belongs to.
func (s *Server) lineGroups(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, err := readConfig(s.o.ConfigPath)
	if err != nil {
		reply(w, 500, map[string]any{"error": err.Error()})
		return
	}
	switch r.Method {
	case http.MethodGet:
		out := map[string]any{}
		for _, k := range classGroupKeys {
			out[k] = cfg[k]
		}
		reply(w, 200, out)
	case http.MethodPut:
		var raw json.RawMessage
		if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&raw); err != nil {
			reply(w, 400, map[string]any{"error": "invalid request body"})
			return
		}
		// The body may carry link_policies too, so a new group and the class that uses it
		// are validated and saved together.
		policies := cfg["link_policies"]
		var parts map[string]json.RawMessage
		if json.Unmarshal(raw, &parts) == nil {
			if lp, ok := parts["link_policies"]; ok {
				if err := ValidatePolicies(lp); err != nil {
					reply(w, 422, map[string]any{"ok": false, "error": err.Error()})
					return
				}
				var parsed any
				_ = json.Unmarshal(lp, &parsed)
				policies = parsed
				cfg["link_policies"] = parsed
			}
		}
		lists, err := ValidateClassGroups(raw, policies)
		if err != nil {
			reply(w, 422, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		for _, k := range classGroupKeys {
			if len(lists[k]) == 0 {
				delete(cfg, k)
			} else {
				cfg[k] = lists[k]
			}
		}
		if err := writeConfig(s.o.ConfigPath, cfg); err != nil {
			reply(w, 500, map[string]any{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"ok": true, "restart_required": true})
	default:
		reply(w, 405, map[string]any{"error": "GET or PUT only"})
	}
}

// ValidateClassGroups checks the class lists against the line policies they will run with
// and returns them keyed by config name. Unknown keys, duplicate or out-of-range numbers,
// and a group no line belongs to are refused, as the daemon would refuse them at start.
func ValidateClassGroups(raw []byte, policies any) (map[string][]int, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil || members == nil {
		return nil, errors.New("class groups must be an object of lists of group numbers")
	}
	in := map[string][]int{}
	for k, v := range members {
		if k == "link_policies" {
			continue
		}
		var list []int
		if err := json.Unmarshal(v, &list); err != nil {
			return nil, errors.New(k + " must be a list of group numbers")
		}
		in[k] = list
	}
	var union linkpolicy.GroupSet
	if policies != nil {
		pb, _ := json.Marshal(policies)
		var parsed map[string]linkpolicy.Policy
		if err := json.Unmarshal(pb, &parsed); err != nil {
			return nil, errors.New("link_policies are invalid: " + err.Error())
		}
		for _, p := range parsed {
			union |= p.Groups
		}
	}
	known := map[string]bool{}
	for _, k := range classGroupKeys {
		known[k] = true
	}
	out := map[string][]int{}
	for k, list := range in {
		if !known[k] {
			return nil, errors.New("unknown class " + k)
		}
		set, err := linkpolicy.GroupsOf(list...)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		if len(set.List()) != len(list) {
			return nil, fmt.Errorf("%s lists a group more than once", k)
		}
		for _, n := range list {
			if !union.Has(n) {
				return nil, fmt.Errorf("%s is bound to group %d but no line belongs to it", k, n)
			}
		}
		out[k] = list
	}
	return out, nil
}
