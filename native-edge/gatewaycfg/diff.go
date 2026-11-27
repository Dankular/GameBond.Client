package gatewaycfg

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Diff returns the structural differences from old to new. Lists are keyed by identity (rules,
// port forwards, NAT and DNS records by id, zones by name, forwardings by "src>dest", leases by
// mac), so paths read like "firewall.rules[r1].dest_port". Metadata (revision, updated_at, note)
// is ignored. Rule order matters to a firewall: when the common rules were reordered a single
// "firewall.rules" change carries the id order before and after. The output order is
// deterministic: sections in document order, then per list the old order (removals and changes)
// followed by additions in the new order.
func Diff(old, nw *Config) []Change {
	var out []Change
	if old == nil {
		old = &Config{}
	}
	if nw == nil {
		nw = &Config{}
	}
	diffSection(&out, "firewall", old.Firewall != nil, nw.Firewall != nil, old.Firewall, nw.Firewall, func() {
		o, n := old.Firewall, nw.Firewall
		diffObject(&out, "firewall.defaults", o.Defaults, n.Defaults)
		diffList(&out, "firewall.zones", o.Zones, n.Zones, func(z Zone) string { return z.Name }, false)
		diffList(&out, "firewall.forwardings", o.Forwardings, n.Forwardings, func(f Forwarding) string { return f.Src + ">" + f.Dest }, false)
		diffList(&out, "firewall.rules", o.Rules, n.Rules, func(r Rule) string { return r.ID }, true)
		diffList(&out, "firewall.port_forwards", o.PortForwards, n.PortForwards, func(p PortForward) string { return p.ID }, true)
		diffList(&out, "firewall.nat", o.NAT, n.NAT, func(r NATRule) string { return r.ID }, true)
	})
	diffSection(&out, "dns", old.DNS != nil, nw.DNS != nil, old.DNS, nw.DNS, func() {
		o, n := old.DNS, nw.DNS
		if o.LocalDomain != n.LocalDomain {
			out = append(out, Change{Path: "dns.local_domain", Op: "change", Before: o.LocalDomain, After: n.LocalDomain})
		}
		if !reflect.DeepEqual(nz(o.Upstreams), nz(n.Upstreams)) {
			out = append(out, Change{Path: "dns.upstreams", Op: "change", Before: nz(o.Upstreams), After: nz(n.Upstreams)})
		}
		diffList(&out, "dns.records", o.Records, n.Records, func(r DNSRecord) string { return r.ID }, false)
	})
	diffSection(&out, "dhcp", old.DHCP != nil, nw.DHCP != nil, old.DHCP, nw.DHCP, func() {
		o, n := old.DHCP, nw.DHCP
		if o.RangeStart != n.RangeStart {
			out = append(out, Change{Path: "dhcp.range_start", Op: "change", Before: o.RangeStart, After: n.RangeStart})
		}
		if o.RangeEnd != n.RangeEnd {
			out = append(out, Change{Path: "dhcp.range_end", Op: "change", Before: o.RangeEnd, After: n.RangeEnd})
		}
		if o.LeaseSeconds != n.LeaseSeconds {
			out = append(out, Change{Path: "dhcp.lease_seconds", Op: "change", Before: o.LeaseSeconds, After: n.LeaseSeconds})
		}
		diffList(&out, "dhcp.leases", o.Leases, n.Leases, func(l StaticLease) string { return strings.ToLower(l.MAC) }, false)
	})
	return out
}

func nz(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func diffSection(out *[]Change, path string, hadOld, hasNew bool, old, nw any, both func()) {
	switch {
	case !hadOld && !hasNew:
	case !hadOld:
		*out = append(*out, Change{Path: path, Op: "add", After: nw})
	case !hasNew:
		*out = append(*out, Change{Path: path, Op: "remove", Before: old})
	default:
		both()
	}
}

// toMap converts a struct (or any JSON-able value) to its JSON object form.
func toMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

// diffObject emits one change per differing field of two objects, sorted by field name.
func diffObject(out *[]Change, path string, a, b any) {
	ma, mb := toMap(a), toMap(b)
	keys := map[string]bool{}
	for k := range ma {
		keys[k] = true
	}
	for k := range mb {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		va, oka := ma[k]
		vb, okb := mb[k]
		if oka && okb && reflect.DeepEqual(va, vb) {
			continue
		}
		if !oka && isZero(vb) || !okb && isZero(va) {
			continue
		}
		*out = append(*out, Change{Path: path + "." + k, Op: "change", Before: va, After: vb})
	}
}

func isZero(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case bool:
		return !x
	case float64:
		return x == 0
	case []any:
		return len(x) == 0
	}
	return false
}

// diffList compares keyed lists. ordered reports whether a change of relative order is itself a change.
func diffList[T any](out *[]Change, path string, old, nw []T, key func(T) string, ordered bool) {
	oldIdx := make(map[string]int, len(old))
	newIdx := make(map[string]int, len(nw))
	for i, x := range old {
		oldIdx[key(x)] = i
	}
	for i, x := range nw {
		newIdx[key(x)] = i
	}
	for _, x := range old {
		k := key(x)
		j, ok := newIdx[k]
		p := fmt.Sprintf("%s[%s]", path, k)
		if !ok {
			*out = append(*out, Change{Path: p, Op: "remove", Before: x})
			continue
		}
		diffObject(out, p, x, nw[j])
	}
	for _, x := range nw {
		k := key(x)
		if _, ok := oldIdx[k]; !ok {
			*out = append(*out, Change{Path: fmt.Sprintf("%s[%s]", path, k), Op: "add", After: x})
		}
	}
	if ordered {
		var a, b []string
		for _, x := range old {
			if _, ok := newIdx[key(x)]; ok {
				a = append(a, key(x))
			}
		}
		for _, x := range nw {
			if _, ok := oldIdx[key(x)]; ok {
				b = append(b, key(x))
			}
		}
		if !reflect.DeepEqual(a, b) {
			*out = append(*out, Change{Path: path, Op: "change", Before: a, After: b})
		}
	}
}

// summarizeChanges is a short human line for the audit log, e.g. "+1 -0 ~2: firewall.rules[r1], ...".
func summarizeChanges(ch []Change) string {
	var add, rem, chg int
	paths := make([]string, 0, 5)
	for _, c := range ch {
		switch c.Op {
		case "add":
			add++
		case "remove":
			rem++
		default:
			chg++
		}
		if len(paths) < 5 {
			paths = append(paths, c.Path)
		}
	}
	if len(ch) == 0 {
		return "no changes"
	}
	s := fmt.Sprintf("+%d -%d ~%d: %s", add, rem, chg, strings.Join(paths, ", "))
	if len(ch) > len(paths) {
		s += ", ..."
	}
	return s
}
