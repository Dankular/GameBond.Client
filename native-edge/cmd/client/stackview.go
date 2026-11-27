package main

import (
	"context"

	"gamebond.local/nativeedge/gvisorlink"
	"gamebond.local/nativeedge/lan"
)

// startStackView hooks the L2 bridge and the segment pusher into the link's StackView and, when path
// is set, publishes its snapshots for the tray dashboard until ctx ends (only while the link is active).
func startStackView(ctx context.Context, link *gvisorlink.Link, path string) {
	view := link.View()
	view.SetBridge(func() *lan.L2Bridge { return activeL2.Load() })
	view.SetPushStats(func() map[string]any {
		if p := l2SegPusher.Load(); p != nil {
			return p.Stats()
		}
		return nil
	})
	if path != "" {
		go view.Publish(ctx, path, 0, link.Active)
	}
}
