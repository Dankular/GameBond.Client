package client

import (
	"errors"
	"fmt"

	"github.com/Dankular/GameBond.Core/bond"
)

// PathGroup is the client-side scheduling placement of one uplink slot. It is never sent
// on the wire; the link policy frame is unchanged.
type PathGroup struct {
	Mask       uint32 // bit n set = member of group n; 0 = ungrouped
	AlwaysCopy bool   // the path receives one backbone copy of every class even when not in its groups
}

// GroupConfig carries path groups and the group masks of each traffic class. The zero
// value is today's behaviour (no grouping).
type GroupConfig struct {
	Paths []PathGroup // one per uplink slot, or empty
	// Class masks; zero means the class uses roles as before. ParityMask zero falls back to bulk.
	GameplayMask, BulkMask, ParityMask uint32
}

// Empty reports whether no grouping is configured.
func (g GroupConfig) Empty() bool {
	if g.GameplayMask|g.BulkMask|g.ParityMask != 0 {
		return false
	}
	for _, p := range g.Paths {
		if p != (PathGroup{}) {
			return false
		}
	}
	return true
}

// *bond.Sender implements both (SetPathGroups, SetClassGroups); the interfaces let tests
// observe the calls without a running sender.
type pathGroupSetter interface {
	SetPathGroups(local int, mask uint32, alwaysCopy bool)
}
type classGroupSetter interface {
	SetClassGroups(class bond.PathClass, mask uint32)
}

// ErrGroupsUnsupported means groups are configured but the linked Core cannot apply them.
var ErrGroupsUnsupported = errors.New("client: path groups are configured but this GameBond.Core build does not support them")

// applyGroups installs g on a sender. Empty config is a no-op.
func applyGroups(s any, g GroupConfig, uplinks int) error {
	if g.Empty() {
		return nil
	}
	if len(g.Paths) != 0 && len(g.Paths) != uplinks {
		return fmt.Errorf("%w: %d path groups for %d uplinks", ErrConfig, len(g.Paths), uplinks)
	}
	ps, ok := s.(pathGroupSetter)
	if !ok {
		return ErrGroupsUnsupported
	}
	for i, p := range g.Paths {
		ps.SetPathGroups(i, p.Mask, p.AlwaysCopy)
	}
	if g.GameplayMask|g.BulkMask|g.ParityMask != 0 {
		cs, ok := s.(classGroupSetter)
		if !ok {
			return ErrGroupsUnsupported
		}
		cs.SetClassGroups(bond.ClassGameplay, g.GameplayMask)
		cs.SetClassGroups(bond.ClassBulk, g.BulkMask)
		cs.SetClassGroups(bond.ClassParity, g.ParityMask)
	}
	return nil
}
