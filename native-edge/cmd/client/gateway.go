package main

import (
	"context"
	"flag"
	"log"

	"gamebond.local/nativeedge/gatewaycfg"
	"gamebond.local/nativeedge/gvisorlink"
)

// gatewayDirFlag is where the gateway-config store and mailbox live (docs/gateway-config.md); empty disables.
var gatewayDirFlag = flag.String("gateway-dir", ".runtime/gw", "gateway-config directory: config, pending, history, audit and the tray mailbox (empty disables)")

// startGateway wires the gateway-config transaction manager to the gVisor stack. gwDir is the gw
// directory itself (the value of -gateway-dir). Startup recovery runs synchronously, before the
// mailbox starts and before this function returns: an unconfirmed pending document found on disk
// is reverted to the last confirmed one first. With no confirmed document the appliers are not
// called, so today's behaviour is untouched until the first apply.
func startGateway(ctx context.Context, link *gvisorlink.Link, gwDir string) *gatewaycfg.Manager {
	if gwDir == "" || link == nil {
		return nil
	}
	m := gatewaycfg.NewManager(gwDir,
		gvisorlink.NewDNSApplier(link),
		gvisorlink.NewDHCPApplier(link),
		gvisorlink.NewFirewallApplier(link),
	)
	m.SetLogger(log.Printf)
	if def := gatewaycfg.EffectiveDefault(link.GatewayDefaults()); def != nil {
		m.SetDefaults(def)
	} else {
		log.Printf("gateway-config: no effective-defaults source; revert to defaults is unavailable until a configuration is confirmed")
	}
	if err := m.Recover(); err != nil {
		log.Printf("gateway-config: recovery: %v", err)
	}
	go m.Run(ctx)
	return m
}
