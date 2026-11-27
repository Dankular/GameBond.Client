package main

import (
	"fmt"
	"strconv"

	"gamebond.local/nativeedge/client"
	"gamebond.local/nativeedge/linkpolicy"
	"github.com/Dankular/GameBond.Core/bond"
)

// policyKey is the link_policies key of uplink slot i: the pinned adapter index as in the
// Python config, or the slot number when no index is configured.
func policyKey(cfg fileConfig, i int) string {
	if i >= 0 && i < len(cfg.InterfaceIndex) && cfg.InterfaceIndex[i] != 0 {
		return strconv.Itoa(cfg.InterfaceIndex[i])
	}
	return strconv.Itoa(i)
}

// linePolicy is the configured policy of slot i; a line without an entry is a plain primary.
func linePolicy(cfg fileConfig, i int) linkpolicy.Policy {
	if p, ok := cfg.LinkPolicies[policyKey(cfg, i)]; ok {
		return p
	}
	return linkpolicy.Default()
}

// lineStatus is the per-path identity the UI shows: name, role, rate caps, note and groups.
// It is derived from config by slot, so it is right for any number of lines.
func lineStatus(cfg fileConfig, i int) map[string]any {
	p := linePolicy(cfg, i)
	name := ""
	if i >= 0 && i < len(cfg.InterfaceNames) {
		name = cfg.InterfaceNames[i]
	}
	return map[string]any{"name": name, "role": p.Role, "cap_up_mbps": p.UploadMbps, "cap_down_mbps": p.DownloadMbps,
		"note": p.Note, "groups": p.Groups.List(), "always_copy": p.AlwaysCopy}
}

func classMask(name string, numbers []int, union linkpolicy.GroupSet) (uint32, error) {
	set, err := linkpolicy.GroupsOf(numbers...)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if len(numbers) != len(set.List()) {
		return 0, fmt.Errorf("%s lists a group more than once", name)
	}
	for _, n := range set.List() {
		if !union.Has(n) {
			return 0, fmt.Errorf("%s is bound to group %d but no uplink belongs to it", name, n)
		}
	}
	return uint32(set), nil
}

// buildUplinkGroups turns per-line groups/always_copy and the class group lists into the
// client's group configuration. It refuses a class bound to a group no uplink belongs to.
// Everything empty gives the zero value, which is today's behaviour.
func buildUplinkGroups(cfg fileConfig, uplinks int) (client.GroupConfig, error) {
	var g client.GroupConfig
	var union linkpolicy.GroupSet
	g.Paths = make([]client.PathGroup, uplinks)
	for i := range g.Paths {
		p := linePolicy(cfg, i)
		g.Paths[i] = client.PathGroup{Mask: uint32(p.Groups), AlwaysCopy: p.AlwaysCopy}
		union |= p.Groups
	}
	var err error
	if g.GameplayMask, err = classMask("gameplay_groups", cfg.GameplayGroups, union); err != nil {
		return client.GroupConfig{}, err
	}
	if g.BulkMask, err = classMask("bulk_groups", cfg.BulkGroups, union); err != nil {
		return client.GroupConfig{}, err
	}
	if g.ParityMask, err = classMask("parity_groups", cfg.ParityGroups, union); err != nil {
		return client.GroupConfig{}, err
	}
	if g.Empty() {
		return client.GroupConfig{}, nil
	}
	return g, nil
}

// pathQualities aligns the QoS path_quality list with the snapshot paths. Core lists quality
// only for available, healthy paths (in slot order), so indexing it by path position is wrong
// as soon as one line is down. The result has one entry per path, nil where there is none.
func pathQualities(paths []bond.PathSnapshot, quality []bond.PathQuality) []*bond.PathQuality {
	out := make([]*bond.PathQuality, len(paths))
	healthy := 0
	for _, p := range paths {
		if p.Healthy {
			healthy++
		}
	}
	switch {
	case len(quality) == len(paths):
		for i := range quality {
			out[i] = &quality[i]
		}
	case len(quality) == healthy:
		next := 0
		for i, p := range paths {
			if p.Healthy {
				out[i] = &quality[next]
				next++
			}
		}
	}
	return out
}

// qualityStatus is one path's loss and jitter view for the UI (nil when Core has none).
func qualityStatus(q *bond.PathQuality) any {
	if q == nil {
		return nil
	}
	return map[string]any{"Loss": q.Loss, "ProbeLoss": q.ProbeLoss, "CopyLoss": q.CopyLoss, "FeedbackTimeoutRatio": q.FeedbackTimeoutRatio, "JitterMS": q.JitterMS, "PredictedMS": q.PredictedMS}
}
