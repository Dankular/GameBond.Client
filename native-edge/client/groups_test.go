package client

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"sync"
	"testing"
	"time"

	"gamebond.local/nativeedge/uplink"
	"github.com/Dankular/GameBond.Core/bond"
)

func threeLineGroups() GroupConfig {
	return GroupConfig{
		Paths:        []PathGroup{{Mask: 1}, {Mask: 1}, {Mask: 2, AlwaysCopy: true}},
		GameplayMask: 3, BulkMask: 1,
	}
}

func TestGroupsReachSenderAndSurvivePolicyUpdateAndRebind(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	key, session := bytes.Repeat([]byte{9}, 32), bytes.Repeat([]byte{8}, 16)
	server := loopbackServer(t, ctx, key, session, func([]byte) {})
	var mu sync.Mutex
	var applied []GroupConfig
	a, b, c3, c3b := netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2"), netip.MustParseAddr("127.0.0.3"), netip.MustParseAddr("127.0.0.4")
	policies := []bond.PathPolicy{{Role: bond.Primary}, {Role: bond.Primary}, {Role: bond.Backup, UploadMbps: 20, DownloadMbps: 80}}
	c, err := New(Config{Key: key, Session: session, Server: server, Uplinks: []uplink.Spec{{Addr: a}, {Addr: b}, {Addr: c3}},
		Policies: policies, Groups: threeLineGroups(), Failover: true, Deliver: func([]byte) {},
		GroupApplier: func(_ any, g GroupConfig, n int) error {
			mu.Lock()
			defer mu.Unlock()
			if n != 3 {
				t.Errorf("uplinks=%d", n)
			}
			applied = append(applied, g)
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	waitReady(t, c, 3, 8*time.Second)
	policies[2].Role = bond.Primary
	if err := c.SetPolicies(policies); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UpdateUplinks([]uplink.Spec{{Addr: a}, {Addr: b}, {Addr: c3b}}, nil); err != nil {
		t.Fatal(err)
	}
	waitReady(t, c, 3, 8*time.Second)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(applied) == 0 {
		t.Fatal("groups never applied")
	}
	want := threeLineGroups()
	for _, g := range applied {
		if len(g.Paths) != 3 || g.Paths[2] != want.Paths[2] || g.GameplayMask != 3 || g.BulkMask != 1 {
			t.Fatalf("groups changed: %+v", g)
		}
	}
	if c.cfg.Groups.Paths[2] != want.Paths[2] {
		t.Fatalf("config groups changed after rebind: %+v", c.cfg.Groups)
	}
}

func TestGroupsWrongSlotCountRefused(t *testing.T) {
	g := GroupConfig{Paths: []PathGroup{{Mask: 1}}}
	if err := applyGroups(struct{}{}, g, 3); !errors.Is(err, ErrConfig) {
		t.Fatalf("got %v", err)
	}
}

func TestGroupsRefusedWhenSenderCannotApplyThem(t *testing.T) {
	if err := applyGroups(struct{}{}, threeLineGroups(), 3); !errors.Is(err, ErrGroupsUnsupported) {
		t.Fatalf("got %v", err)
	}
	if err := applyGroups(struct{}{}, GroupConfig{}, 3); err != nil {
		t.Fatalf("empty groups must be a no-op: %v", err)
	}
}

// The real Sender satisfies both interfaces, so a build with groups never hits the refusal.
var (
	_ pathGroupSetter  = (*bond.Sender)(nil)
	_ classGroupSetter = (*bond.Sender)(nil)
)

type fakeSender struct {
	paths   map[int]PathGroup
	classes [3]uint32
}

func (f *fakeSender) SetPathGroups(i int, m uint32, c bool)     { f.paths[i] = PathGroup{m, c} }
func (f *fakeSender) SetClassGroups(c bond.PathClass, m uint32) { f.classes[c] = m }

func TestApplyGroupsCallsSenderPerSlot(t *testing.T) {
	f := &fakeSender{paths: map[int]PathGroup{}}
	if err := applyGroups(f, threeLineGroups(), 3); err != nil {
		t.Fatal(err)
	}
	if len(f.paths) != 3 || f.paths[2] != (PathGroup{2, true}) || f.classes != [3]uint32{3, 1, 0} {
		t.Fatalf("%+v", f)
	}
}
