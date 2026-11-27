# Client-authoritative L2: DHCP, tables and DNS

Status: migration steps 1, 2 and the client half of step 3 are implemented in `native-edge` (see
"Implemented (client)" at the end). Steps 4 and 5 and the control-plane half of step 3 are not.

## Why redo this

The bridge worked only because someone typed the right things into three places by hand.
Observed failures, all from one session:

1. **Laptop never got an address.** Its host entry in the exit config had no `client_dhcp: true`.
   The client saw the Discover, classified it `local`, and then answered nothing. The exit never
   saw it either. Result: `169.254.x.x`, no internet. Nothing logged an error.
2. **Host list lives in three places** (exit `server.json`, control-plane `topology.json` on each
   host, and the client's provisioning). They were edited separately and drifted.
3. **A config reload restarted the primary exit**, and the watchdog correctly promoted the other
   exit. That is fine for failover, but it means a one-line host change is a failover event.
4. **The client is the real L2 gateway** (gVisor stack answering DHCP/DNS/ARP at `10.78.0.2`) but
   it is configured from the outside. The thing that owns the tables does not declare them.

## Principle

**The client owns the segment. Everyone else follows what it declares.**

| Concern | Owner | Everyone else |
|---|---|---|
| DHCP leases, reservations | client | exits and control plane receive a read-only copy |
| DNS answers and local names | client | exits do not resolve for bridged devices |
| Device table (MAC, IP, name, port, first/last seen) | client | exits learn it, do not edit it |
| NAT / internet egress | primary exit | passthrough exits attach to it |
| Which exit is primary | control plane | client follows the role |

A device that appears on the bridge is handled by the client, with no pre-registration.
Reservations are an optional override, not a requirement for service.

## Design

### 1. One declared source: the client's segment state

The client keeps a single versioned document, `segment-state`:

```
revision, segment_id,
devices: [{mac, ip, name, kind: reserved|dynamic, lease_expires, last_seen, port}],
reservations: [{mac, ip, name}],
dns: {upstreams, local_names},
dhcp: {range, lease_seconds, gateway, mtu}
```

- Persisted on disk next to the client config, written atomically.
- `revision` increases on every change (new device, lease change, reservation edit).
- Reservations are edited in one place: the client config / admin UI. Exit configs stop carrying
  a `hosts` list for bridged devices.

### 2. Declaration channel (client to control plane and exits)

- The client pushes `segment-state` over its existing authenticated tunnel to the active exit, and
  to the control plane on a slow interval and on every revision bump (debounced to about 1 s).
- Transport reuses the provisioning channel in the reverse direction, so no new port and no new
  credentials.
- The control plane stores the latest accepted state and **publishes it to every exit** the same
  way it publishes topology today (PublishTopology), so a standby already has the tables when it is
  promoted.
- Exits treat the state as read-only input. They never answer DHCP for a bridged MAC.

### 3. No silent drops

- DHCP Discover from an unknown MAC gets an offer from the dynamic range. Today it is `local` with
  no reply.
- Any frame the client classifies `local` and does not answer is counted, with the MAC and reason,
  in `l2_bridge` stats. "Handled but not answered" must be visible.
- If the pool is exhausted, the client logs it and answers NAK, not silence.

### 4. Failover without table loss

Because the client holds the tables and the exits only mirror them, switching the primary exit
changes only NAT and egress. Leases, ARP and DNS state do not move, so the laptop's DHCP does not
depend on which exit is primary. Config edits to host lists no longer reload an exit, so they no
longer risk a promotion.

### 5. Control plane role

- Accepts `segment-state` from the client (authenticated, revision-checked, rejects older).
- Stores it, publishes it to all exits, exposes it read-only through the API for the admin portal.
- Keeps owning primary/standby, health and promotion. It does not edit leases.

## Migration

1. **Add `segment-state` and persistence** in the client, populated from current provisioning
   (PS5, Archer, Laptop). No behavior change yet.
2. **Make unknown MACs get dynamic leases** and add the "handled but not answered" counter.
   This alone fixes the laptop class of failure.
3. **Add the declaration push** and the control-plane store and publish. Run in shadow mode:
   compare against `topology.json` and alert on drift.
4. **Switch exits to read-only state**, delete `hosts` and `client_dhcp` from exit configs and
   topology, and drop the per-host flag.
5. **Admin UI** for reservations, backed by the client config.

Each step ships separately and can be rolled back by leaving the old fields in place until step 4.

## Tests

- Unit: unknown MAC gets an offer; exhausted pool gets a NAK; revision monotonic; stale push rejected.
- Integration: bring up client plus two exits in a lab, add a device with no pre-registration, kill the
  primary, confirm the device keeps its lease and DNS with no change to its address.
- Regression for this incident: laptop with a randomized MAC joins, gets an address within 5 s.
- Drift: change a reservation, confirm client, control plane and both exits agree within 2 s.

## Open decisions

1. Should reservations stay in the client config file, or become part of the control-plane database
   with the client reading them? Recommendation: client config, because the client already owns the tables.
2. Dynamic range for bridged devices: keep `10.78.0.100-249` and reserve `.1-.99` for static hosts.
3. How long to keep a dynamic lease. Recommendation: 24 h, renewal handled locally, unaffected by exit failover.
4. DNS: client answers local names and forwards the rest. Keep the current upstreams (1.1.1.1, 8.8.8.8).

## Implemented (client)

- **Unknown MACs get a lease.** `gvisorlink/dhcp.go` builds the DHCP server with a dynamic pool
  (default host numbers 100-249 of the provisioned subnet, 86400 s leases). Reservations and
  exit-provisioned `client_hosts` still win and are never handed to another device. A DISCOVER that
  cannot be served (pool exhausted, reservation held elsewhere) is logged and answered with DHCPNAK.
  Dynamic leases persist in `.runtime/l2-dhcp-leases.json`.
- **No silent drops.** `l2_bridge` stats (and `userspace-status.json`) carry `local_unanswered`,
  `local_unanswered_reasons` (per reason), `local_unanswered_recent` (last 8 with MAC) and `dhcp`
  (`discover`, `offer`, `request`, `ack`, `nak`, plus `release`/`other` when seen). Reasons:
  `dhcp_chaddr_spoof`, `dhcp_chaddr_mismatch`, `dhcp_malformed`, `dhcp_bad_options`,
  `dhcp_no_message_type`, `dhcp_source_outside_subnet`, `dhcp_other_server_selected`,
  `dhcp_unsupported_type`, `dhcp_pool_exhausted` (only if NAK is off), `dhcp_short_message`,
  `dhcp_no_server`, `dhcp_reply_write_failed`. Each reason logs on its 1st, 2nd, 4th, 8th... event.
- **segment-state document** (`segstate` package), persisted atomically to
  `.runtime/segment-state.json` (next to the status file). Wire format v1:
  `{"version":1,"segment_id","revision" (unix ms, strictly increasing),"updated_at" (RFC3339),
  "dhcp":{"range_start","range_end","lease_seconds","gateway","mtu"},"dns":{"upstreams"},
  "reservations":[{"mac","ip","name"}],"devices":[{"mac","ip","name","kind":"reserved|dynamic",
  "lease_expires","last_seen","port"}]}`. `lease_expires` and `last_seen` are omitted when unknown.
  The revision is assigned at flush time, bumps on any device, lease or reservation change, and
  changes are debounced for about 1 s. A refreshed `last_seen` alone does not create a revision.
  The status block `l2_bridge.segment_state` shows revision, device count and push counters.
- **Optional push** (default off). `l2_bridge.segment_state_push = {url, token_file,
  interval_seconds}` PUTs the document to `{url}/v1/segments/{segment_id}/state` with
  `Authorization: Bearer <token>` on every new revision and every interval (default 60 s). Failures
  are logged and retried with backoff (1 s doubling to 60 s); a 409 is treated as "control plane
  already has a newer revision" and not retried. The pusher runs on its own goroutine and only
  reads snapshots, so it cannot block the data path.

New config keys under `l2_bridge`: `segment_id` (default `home-lan`), `segment_state_push`
(`url`, `token_file`, `interval_seconds`), and under `l2_bridge.dhcp`: `range_start`, `range_end`.
`lease_seconds` now defaults to 86400.

