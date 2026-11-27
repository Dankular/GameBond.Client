# L2 admin UI: Network, DHCP and ARP control

Status: design. Builds on `client-authoritative-l2.md` (the client owns the segment and declares
`segment-state`). This doc covers how an admin sees and controls that state.

## What other control planes do

Sources are vendor docs and community guides found in one research pass. Where a source did not
confirm a detail, it is marked "unconfirmed".

| Pattern | Seen in | Take |
|---|---|---|
| **One client list is the hub.** Everything about a device (policy, IP, history) hangs off a row and a details page. | [Meraki Clients](https://documentation.meraki.com/Platform_Management/Dashboard_Administration/Operate_and_Maintain/Monitoring_and_Reporting/Clients_List_and_Details_Page_Overview), Mist, Aruba, ISE (MAC is the key) | Key every device by MAC. One Devices page, a details drawer per row. No separate DHCP and ARP silos as the entry point. |
| **Reserve from the lease.** A "Reserve" action on a live lease row pre-fills the MAC. | [pfSense DHCP Leases](https://docs.netgate.com/pfsense/en/latest/monitoring/status/dhcp-ipv4.html), Omada | Reservation is an action on a device, not a form you type a MAC into. |
| **Lease type is visible.** Static, active and expired shown with an icon; expired hidden by default. | pfSense | State chips: Reserved, Dynamic, Expired, Offline. Hide expired behind a toggle. |
| **Per-client policy lives on the client.** Normal, allow, block, group policy; bulk "Apply policy" on a selection. | Meraki | Block, Quarantine and Per-device bandwidth/route are row actions, with multi-select. |
| **Event timeline per client.** DHCP success, timeout, denied. | [Mist client events](https://juniper.net/documentation/us/en/software/mist/mist-aiops/topics/concept/insights-client-events.html) | Per-device timeline of Discover, Offer, Request, Ack, Nak, ARP, first and last seen. Makes the laptop failure answerable in one glance. |
| **Cross-check ARP against leases.** An IP seen in ARP with no lease is the conflict signal. | FortiGate (docs, v7.6 `ip-conflict-detect`) | A Conflicts panel: ARP-without-lease, duplicate IP, MAC on two ports, reservation held by another MAC. |
| **Rogue DHCP awareness.** The platform lists DHCP servers it has seen and lets you block others. | [Meraki "DHCP Servers & ARP"](https://documentation.meraki.com/MS/Monitoring_and_Reporting/MS_DHCP_Servers) | Show every DHCP server seen on the segment. Anything other than the client stack is flagged, one click to block. |
| **Tools next to the row.** Ping, ARPing, Wake-on-LAN. | Meraki, pfSense | Row tools: ARP probe, ping, wake. ARPing is the reliable liveness test because every host answers ARP. |
| **Check before you assign.** Probe an IP with ARP before offering it (RFC 5227; decline on conflict). | [RFC 5227](https://www.rfc-editor.org/rfc/rfc5227) | Pool checks an address with an ARP probe before Offer. Counts as a Conflict if it answers. |
| **Warn about reservation footguns.** Reservation inside the pool; device with a manual static IP ignores it. | UniFi and Omada guides; pfSense forbids in-pool static mappings | Validate on save and explain. |

Not found, so not copied: a dedicated lease-history export in Mist or Aruba, and per-client ARP
tables in Meraki's Clients page (unconfirmed).

## Principles for our UI

1. **Devices first.** The default view answers "who is on my network and is it healthy".
2. **Declarative edits.** An admin edits the segment (reservations, policy, range). It is saved as a
   new `segment-state` revision and propagated. The UI never writes to an exit.
3. **Nothing silent.** Every failure the data path counts (`local_unanswered`, NAK, conflicts)
   has a visible home.
4. **Safe by default.** Destructive actions (block, revoke lease, change range) show their effect
   first and can be undone from a change log.
5. **One look.** Reuse the existing dashboard shell (`native-edge/dashboard`) and its tokens
   (dark/light, `--accent`, chips). No new framework.

## Information architecture

New top-level tab **Network** (sub-views):

1. **Devices** (default)
2. **DHCP** (pools, reservations, leases, servers seen)
3. **ARP & conflicts** (neighbor cache with NUD state)
4. **Flows** (L3/L4 table, NAT mappings, top talkers)
5. **Stack** (NICs, protocol counters, routes, NAT rules, drop reasons)
6. **Capture** (per-NIC packet capture, pcap download)
7. **Events** (every stack transition, filterable by MAC)
8. **Segment** (range, lease time, DNS, gateway, sync state)

### Devices

```
Network   [Devices] DHCP  ARP & conflicts  Events  Segment          rev 1795597665156  in sync 2/2 exits
-------------------------------------------------------------------------------------------------------
 ● 7 online   ◌ 2 offline   ⚠ 1 needs attention          [ search MAC/IP/name ]  [ filter v ]  [ + Reserve ]
-------------------------------------------------------------------------------------------------------
 [ ] Name        MAC                IP           State       Port       Last seen   Traffic   
 [ ] PS5         c0:15:1b:b2:80:ac  10.78.0.10   ● Reserved  l2-bridge  now         ▁▃▆
 [ ] Archer AP   1c:61:b4:39:88:e8  10.78.0.11   ● Reserved  l2-bridge  now         ▁▁▂
 [ ] Laptop      9e:b8:14:e2:7d:98  10.78.0.12   ● Reserved  l2-bridge  12 s        ▂▂▁
 [ ] (unnamed)   a2:5f:...          10.78.0.101  ● Dynamic   l2-bridge  3 min       ▁
 [ ] (unnamed)   f4:..              —            ⚠ No lease  l2-bridge  8 s        sent 3 Discovers, 0 Offers
```

- Row click opens a **drawer**: identity (name, vendor from OUI), address history, current lease and
  expiry, reservation toggle, policy, mini timeline, tools (ARP probe, ping, wake, release lease).
- Bulk select enables Reserve, Block, Quarantine, Forget.
- "Needs attention" rows are the ones with an unanswered counter, a conflict or a NAK.

### DHCP

- **Pool bar**: used / reserved / free across 10.78.0.100-249, color-coded, with the range editor.
- **Leases table**: IP, MAC, name, type chip, issued, expires (live countdown), Reserve action.
  Expired hidden behind a toggle.
- **Reservations table**: inline-editable name and IP, validated live (in range? in pool? held by
  someone else?). Import and export CSV.
- **Servers seen**: each DHCP server heard on the segment with MAC, IP, last Offer. The client
  stack is "authoritative". Others are flagged Rogue with a Block action.

### ARP & conflicts

- **ARP table** (the client stack's view of the bridge): IP, MAC, age, source (learned, static,
  reservation), with an ARP-probe button and a "no lease for this" badge.
- **Conflicts panel** at top, empty state "No conflicts":
  - ARP entry without lease or reservation
  - Two MACs claiming one IP; one MAC on two IPs
  - Reservation IP currently answering from another MAC
  - Unanswered local frames, grouped by reason (`dhcp_pool_exhausted`, `dhcp_chaddr_mismatch`, ...)

### Events

Reverse-chronological stream (Discover, Offer, Request, Ack, Nak, Decline, ARP learn, ARP conflict,
device first/last seen, reservation edits, policy changes). Filter by MAC, type, severity. The same
timeline is embedded in the device drawer. This view answers incidents like "the laptop never got
an address" in one query.

### Segment

Range, lease seconds, gateway, MTU, DNS upstreams, local names; sync status per exit (revision,
published, last error) so drift is visible; change log with who/when/diff and Revert.

## Data source: the gVisor netstack, all layers

The client's userspace stack (`gvisorlink`) is the only source. It already terminates the bridge, so
every layer from frames to flows passes through objects we own. The UI is a view onto the live stack,
not onto a summary file. Status JSON stays as a thin compatibility export.

Stack today: NICs `app`, `bond`, `lan`; network protocols IPv4 and ARP; transport TCP, UDP, ICMPv4;
masquerade (NAT) installed; forwarding on; per-flow tracking in `pruneFlows`; DHCP and DNS handlers.
Not present: IPv6/NDP and ICMPv6 (add if the segment carries v6; the same views extend).

| Layer | What the admin sees | Netstack source | Work |
|---|---|---|---|
| **L1/L2 NIC** | Per NIC (app, bond, lan): link state, MTU, MAC, promiscuous, spoofing, tx/rx frames and bytes, drops by reason | `Stack.NICInfo()`, `NIC.Stats()`, `channel` endpoint counters | Dump NICInfo and per-NIC stats |
| **L2 bridge/switch** | MAC table (MAC, port, age, VLAN), flood/unicast/local counters, echo and loop drops | `lan.L2Bridge` / switch table (already counts `up`, `down`, `local`, `down-drop-echo`) | Expose the table, not only counters |
| **L2 ARP** | Neighbor cache with NUD state (reachable, stale, delay, probe, static, failed), age, ARP request/reply counts | `Stack.Neighbors(nic, proto)`, `AddStaticNeighbor`, `arp` protocol stats | Dump; static entries become reservations |
| **L3 IP** | Addresses per NIC, route table, forwarding state, TTL-exceeded, fragments, bad checksum, no-route drops | `Stack.GetRouteTable`, `AllAddresses`, `Stack.Stats().IP` | Dump; route editor later |
| **L3 NAT/filter** | Masquerade rules, translated flows (inside addr:port to outside addr:port), per-rule hits | iptables tables on the stack (`installMasquerade`), conntrack entries | Read rules and conntrack |
| **L4 ICMP** | Echo, unreachable, TTL-exceeded counts; ping from a NIC | `Stack.Stats().ICMP` | Counters + ping tool |
| **L4 UDP/TCP** | Live flow table: 5-tuple, state, age, bytes both ways, retransmits, RTT/cwnd where available; listeners | `Stack.Stats().TCP/UDP`, endpoint stats, our flow tracker | Promote the flow tracker to an observable table with owner device |
| **L7 services** | DHCP transactions, DNS queries with answer and latency, per device | `gvisorlink` DHCP/DNS handlers | Emit structured events |
| **Packet level** | Live capture per NIC with filter, download as pcap | sniffer link-endpoint wrapper on each NIC | Add capture ring buffer, on demand only |

Every row is keyed back to a device by MAC and IP, so a device's drawer shows its whole stack: link,
neighbor state, addresses, flows, DNS history, DHCP history and packets.

### Consequence for the views

- **Devices** rolls up all layers: link up, ARP state, lease, flows, DNS, health score.
- **ARP & conflicts** reads the real neighbor cache with NUD state, so "stale", "probe" and "failed"
  are first-class, not inferred.
- **Flows** (new sub-view): the live L3/L4 table with NAT mapping, filterable by device, protocol
  and port, with top talkers and per-device throughput.
- **Stack** (new sub-view): per-NIC and per-protocol counters, route table, NAT rules, drop reasons.
  This is where "handled but not answered" and the exact drop cause live.
- **Capture** (new sub-view): pick NIC, filter, start/stop, view decoded headers, download pcap.
- **Events** is fed by the stack's own transitions (neighbor state changes, lease events, flow
  open/close, drops), not by polling.

### Rules for exposing stack data

1. **Read through one snapshot API.** A single `StackView` in `gvisorlink` assembles a consistent
   snapshot under the stack's own locking; handlers never touch stack internals.
2. **Never block the data path.** Snapshots are copied and bounded (max entries per table, with a
   `truncated` flag). Capture and flow detail are opt-in and rate limited.
3. **Writes are declarative and go through segment-state** (reservations, range, policy). Direct
   stack mutations (static neighbor, flush neighbor, close flow) are explicit admin actions that
   are logged as events.

## API (client dashboard, token-guarded like the rest)

```
GET    /api/l2/devices                       -> merged device list with lease, reservation, health
GET    /api/l2/devices/{mac}                 -> details + recent events
PUT    /api/l2/reservations/{mac}            {ip, name}        -> validate, new revision
DELETE /api/l2/reservations/{mac}
POST   /api/l2/devices/{mac}/release         -> drop lease
POST   /api/l2/devices/{mac}/probe           -> ARP probe / ping, returns RTT
POST   /api/l2/devices/{mac}/policy          {action: block|quarantine|normal}
GET    /api/l2/dhcp                          -> pool, leases, servers seen
PUT    /api/l2/dhcp/range                    {start, end, lease_seconds}
GET    /api/l2/arp                           -> neighbor cache (NUD state) + conflicts
GET    /api/stack/nics                       -> NICInfo, per-NIC stats, drop reasons
GET    /api/stack/stats                      -> IP/ICMP/UDP/TCP/ARP protocol counters
GET    /api/stack/routes                     -> route table, addresses, forwarding
GET    /api/stack/nat                        -> rules, translated flows
GET    /api/stack/flows?mac=&proto=&port=    -> live flow table, top talkers
POST   /api/stack/capture                    {nic, filter, limit}  -> start; GET stream/pcap; DELETE stop
POST   /api/stack/neighbors/{ip}/flush       -> drop neighbor entry (logged)
GET    /api/l2/events?mac=&type=&since=      -> timeline
GET    /api/l2/segment                       -> state, revision, per-exit sync
```

All writes return the new `segment-state` revision and the per-exit publish result. Validation
errors are specific ("10.78.0.12 is held by PS5 (c0:15...)"), never a bare 400.

## Visual language

Reuse the dashboard's tokens. Rows are dense and tabular (`font-variant-numeric: tabular-nums`),
state is a colored dot plus a word (never color alone), drawer slides in from the right, empty states
explain the next action. Keyboard: `/` search, `j/k` rows, `r` reserve, `Esc` closes the drawer.

## Build order

0. `StackView` snapshot API in `gvisorlink` (NICs, neighbors, routes, stats, flows, NAT) with bounds
   and tests. Everything below reads it.
1. Read-only **Devices**, **DHCP**, **ARP**, **Flows** and **Stack** views, plus the events ring buffer.
2. Reservation edit (write path, validation, revision bump) and the Reserve action.
3. **ARP & conflicts**: neighbor table dump, conflict rules, rogue-server detection.
4. Policy actions (block/quarantine) and row tools (probe, wake).
5. **Capture** view (sniffer wrapper, pcap export).
6. **Segment** view with per-exit sync status, change log and revert; control-plane read API.

## Open decisions

1. **Where the UI lives.** Recommendation: the client dashboard (it owns the data and auth), and the
   control plane serves a read-only fleet view later.
2. **Block/Quarantine enforcement.** Do we drop at the client bridge (simple, effective for devices
   behind it) or also at the exits? Recommendation: client bridge only at first.
3. **Event retention.** Recommendation: 10,000 events or 7 days, persisted.
4. **Multi-segment.** The state already has `segment_id`. Recommendation: single segment in the UI now,
   a segment switcher later.

## Implemented (backend)

Build step 0 and the read-only API for steps 1 and 3 are in `native-edge`. Writes, policy, capture and the
events ring buffer are not.

- `gvisorlink/stackview.go`, `gvisorlink/l2view.go`, `gvisorlink/flowtrack.go`: `Link.View()` returns the
  shared `StackView` with `NICs`, `Stats`, `Routes`, `NAT`, `Flows`, `Devices`, `Device`, `DHCP`, `ARP`,
  `Segment`. Results are plain structs (no gVisor types), copied under each component's own lock, capped at
  1000 rows per table (`SetLimit`) with `truncated`. `View().API()` adapts it to the dashboard.
- `lan/l2macs.go`: `L2Bridge.MACTable(limit)` (mac, port, age, first/last seen, bytes and frames each way)
  and `Counters()`. `lan.LocalCounters` gained per-device DHCP counts (`DHCPFor`, `View`).
- `dashboard/stack_api.go`: GET-only, token-guarded `/api/stack/{nics,stats,routes,nat,flows}`,
  `/api/l2/{devices,devices/{mac},dhcp,arp,segment}`; `/api/stack/capture` answers 501.
  `dashboard.Options.Stack` (a `StackSource`) supplies the data; nil answers 503.

Wiring (client daemon to tray): the dashboard runs in the tray process and the `Link` in the client daemon, so
the daemon publishes and the tray reads one file.

- `gvisorlink/stackpublish.go`: `StackView.Publish(ctx, path, interval, active)` rebuilds every view every 2 s
  while the link is active and replaces `.runtime/stack-view.json` atomically (temp file in the same directory,
  then rename). It skips a rebuild when the file is younger than 3/4 of the interval, holds no stack lock while
  marshalling, and returns with the context. `cmd/client/stackview.go` calls it from `main.go` and sets
  `SetBridge(activeL2.Load)` and `SetPushStats(l2SegPusher.Load().Stats)`; flag `-stack-view` (default
  `.runtime/stack-view.json`, empty disables).
- File: `{"generated":unix,"seq":n,"nics":..,"stats":..,"routes":..,"nat":..,"flows":..(unfiltered, capped),
  "devices":..,"dhcp":..,"arp":..,"segment":..,"device_details":{"<lower-case mac>":{..}}}` with details for at most
  256 devices, built by the same code as `Device(mac)`.
- `dashboard/stack_file.go`: `dashboard.NewFileStack(path)` implements `StackSource` over that file (re-checked at
  most every 500 ms, cached by mtime and size). The tray passes the file next to the status file
  (`<status dir>/stack-view.json`). A missing, corrupt or incomplete file answers 503 with
  `{"error":"stack view not published yet"|"stack view file is corrupt or incomplete"|..., "unavailable":[..]}`
  (the same 503 as a nil source); an unknown device in a good file is 404. A document older than 15 s is served
  with `"stale":true` and `"age_seconds"`. `Flows(mac, proto, port)` filters the published table with the backend
  semantics (proto exact, mac is the owning device, port matches either end, top talkers recomputed) and can only
  narrow what the daemon published.
- Contract: in `/api/l2/devices/{mac}`, `flows` is the device row's integer count and `flow_list` is the list of
  the device's flow rows (the first backend cut put the list under `flows`). `widget_network.js` reads
  `flow_list` and still tolerates a list under `flows`.

- `gvisorlink/ethertypes.go`: per-NIC (app, bond, lan) and per-direction (rx into the stack, tx out of it) counts of Ethernet frames the stack cannot handle, i.e. every EtherType except 0x0800 and 0x0806, looking through up to two 802.1Q/802.1ad tags. At most 32 distinct EtherTypes per NIC (overflow row `other`), last source MAC and unix time per row, ICMPv6 types classified when an IPv6 frame's next header is 58; no lock for IPv4/ARP, no allocation per frame.
- `Stats()` (so `/api/stack/stats` and the published `stats` section) gained additive fields `ethertypes` (`{"<nic>":[{"ethertype":"0x86dd","name":"IPv6","rx":n,"tx":n,"last_mac":"..","last_seen":unix}]}`) and `ipv6_icmp` (`{"<nic>":{"neighbor_solicit":n,..}}`, rx and tx together); they explain the NIC drop reason `unknown_l3_protocol`.

Not obtainable from gVisor, reported as empty or zero with an `unavailable` note in the response:
conntrack entries and NAT source ports (`conntrack_available: false`), per-rule NAT hits, route metrics
(the value is the lookup position), a spoofing getter (true only for the app NIC), TCP state machine state
(derived from flags and replies instead). Not obtainable elsewhere: other DHCP servers on the segment
(`servers_seen` lists only the client), per-exit sync state and the time of the last successful push, and
flows of bridged LAN devices (they are switched at layer 2; their bytes come from the bridge MAC table).
