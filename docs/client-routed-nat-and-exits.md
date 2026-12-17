# Client-owned NAT, interchangeable exits, full duplication

Status: design and audit only. Nothing here is implemented or deployed. Written 2026-12-09.

## Goal

1. The client owns the whole LAN: L2, DHCP, DNS, ARP and NAT. No exit hosts a segment or a gateway role.
2. Every exit is an equal L3 exit. Netcup is the default; IONOS and Apps are standbys. Switching exits changes only the public IP.
3. Every upload packet is duplicated across both lines (first packet wins), and the 15 s Starlink handover window is handled explicitly.

## Verified facts (read-only, 2026-12-09)

- The client already runs a gVisor stack (`native-edge/gvisorlink`) with NICs `app`, `bond` (10.78.0.2/24, MTU 1400) and `lan` (10.78.0.2/24), forwarding on, iptables `filter` and `nat` tables, conntrack and client-side full-cone UDP (`fullcone.go`).
- `gatewaycfg.EffectiveDefault` declares zones `lan` and `wan` (bond), a masquerade lan to wan, and a lan to wan forwarding.
- Live counters (`.runtime/stack-view.json`): every `nat` POSTROUTING rule has 0 hits. The client's NAT is not used by LAN traffic today.
- LAN frames take the raw L2 path: `cmd/client/l2leg.go` `startL2Bridge` builds a `lan.L2Bridge` that classifies frames and submits them to the bond. A local handler answers DHCP, DNS and ARP. All other frames go to the exit as Ethernet.
- The exit hosts the userspace gateway (`GameBond.Server/edge/l2_linux.go`, `l2gw`): no TAP or kernel NAT, the gateway does NAT, flows and port forwards. A `passthrough` exit forwards frames to the primary over a segment fabric, so the primary stays in the path even when the client's active exit is another one. This is inferred from `docs/gateway-provisioning.md` and the code comment, not measured.
- `redundant_mode` is `false` in `local-client.json` (default `true` in `appconfig.go`). `bonding_mode` requires `redundant_mode=false`. Live counters: `qos.single` 173,749, `qos.replicated` 1,729.
- Ethernet "silence" link-down events fall on a 15 s grid (:10.5, :25.5, :40.5, :55.5 with sub-ms phase). Matches Starlink's 15 s reallocation. Inference.

## Design

### A. Routed LAN in the client (default off)
`l2_bridge.route_mode: "routed"`. IPv4 frames from LAN devices to a non-local destination are delivered into the stack's `lan` NIC, forwarded, masqueraded into the tunnel address (10.77.0.2) and sent as L3 packets over the bond. Replies take the reverse path. Local DHCP, DNS and ARP are unchanged. Port forwards become client DNATs behind an exit-side forward.
Keep: dedup, FEC and recovery untouched. Classifier and priority hosts keep working because packets are classified after NAT with the original device recorded in `FlowProfiles`.

### B. Independent exits (GameBond.Server and Core)
Correction from `nat_test.go`: the client's `bond` NIC (10.78.0.2) already sends Ethernet frames to the exit's gateway address 10.78.0.1, and the client masquerades application traffic to 10.78.0.2 before that. So the exit never needs a new L3 transport. It needs to see exactly one client address.
With A in place, the exit's `l2gw` gateway serves one host (10.78.0.2) and holds no LAN state. Every exit then runs the same `primary` gateway config independently: no segment fabric, no passthrough, no `client_hosts`, no DHCP for bridged MACs (the client answers; see `client_authoritative_test.go`).
Work: a topology mode where each exit is its own primary (`controlplane/topology.go` currently marks every non-primary exit `passthrough`), plus validation that allows it. Mostly config and control-plane change; the gateway code is reused.
Open point: every exit must answer ARP for 10.78.0.1 with the same MAC, or the client must pin that neighbour, so a switch does not leave a stale entry.

### C. Full duplication and the Starlink window
`redundant_mode: true` with a duplicate budget and a per-line bandwidth guard (the hotspot is the small line). Exit-side downstream duplication must be confirmed or added. Use `dishwatch` to widen the duplication and hold windows around the :12/:27/:42/:57 grid.

## Unknowns to close before any deploy

1. Whether `bond` NIC and `lan` NIC sharing 10.78.0.2/24 can forward between them without hairpin loops. Needs a stack harness test.
2. Throughput and latency of gVisor forwarding for all LAN traffic (PS5 must not regress).
3. Exit-side port forwards without the bridge.
4. IPv6: the stack rejects it. Only the Apps exit keeps IPv6.
5. Whether the exit duplicates downstream traffic.

## Order of work

1. Harness tests for A (extend `nat_test.go`, `gateway_integration_test.go`).
2. A behind `route_mode` (off), plus bond and lan test suites.
3. B in Core and Server with config validation and tests.
4. C: duplication coverage and the Starlink-window logic, tested against the recorded outage journal.
5. Build `gamebond-native-client.new.exe`, validate the config in a temp file, then wait for the user's go before the install and restart.

## Rollback

Every new setting defaults off. Rollback is the old `local-client.json` and the old exe, restored together.
