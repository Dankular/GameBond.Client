# gateway-config (P0 contract)

Single source of truth for P0 of `openwrt-parity.md`: one versioned config document, a transaction
manager with commit-confirm rollback, three appliers (firewall, DNS, DHCP leases), a file mailbox
between the tray (dashboard) and the daemon (owns the gVisor stack), and the HTTP API and UI on top.

All paths are relative to the client's `.runtime/` directory. The daemon owns the stack and is the
only writer of state; the tray only writes commands. Safety first: nothing here may ever be able to
cut the tunnel. Bond/tunnel traffic is outside the stack, so rules apply to the stack's NICs only
(`app`, `bond`, `lan`).

## 1. Document (JSON, version 1)

```json
{
  "version": 1,
  "revision": 1795600000000,
  "updated_at": "2026-11-26T09:00:00Z",
  "note": "free text",
  "firewall": {
    "defaults": {"input": "accept", "forward": "accept", "output": "accept"},
    "zones": [
      {"name": "lan", "nics": ["lan"],  "input": "accept", "forward": "accept", "masq": false},
      {"name": "wan", "nics": ["bond"], "input": "drop",   "forward": "drop",   "masq": true, "mss_clamp": true}
    ],
    "forwardings": [{"src": "lan", "dest": "wan"}],
    "rules": [
      {"id": "r1", "name": "Block guest to PS5", "enabled": true,
       "src": "lan", "dest": "lan", "proto": "tcp|udp|icmp|any",
       "src_ip": "10.78.0.12", "src_mac": "", "dest_ip": "10.78.0.10",
       "src_port": "", "dest_port": "80,443,8000-8100", "target": "accept|drop|reject", "log": false}
    ],
    "port_forwards": [
      {"id": "pf1", "name": "Game host", "enabled": true, "src_zone": "wan",
       "proto": "tcp|udp|tcpudp", "src_dport": "3074", "dest_ip": "10.78.0.10", "dest_port": "3074"}
    ],
    "nat": [
      {"id": "n1", "name": "Masq lan to wan", "enabled": true, "type": "masquerade|snat",
       "src_zone": "lan", "dest_zone": "wan", "src_ip": "", "snat_ip": ""}
    ]
  },
  "dns": {
    "local_domain": "lan",
    "upstreams": ["1.1.1.1", "8.8.8.8"],
    "records": [
      {"id": "d1", "name": "ps5.lan", "type": "A|CNAME", "value": "10.78.0.10", "ttl": 300}
    ]
  },
  "dhcp": {
    "range_start": "10.78.0.100", "range_end": "10.78.0.249", "lease_seconds": 86400,
    "leases": [{"mac": "c0:15:1b:b2:80:ac", "ip": "10.78.0.10", "name": "PS5"}]
  }
}
```

Rules: ids unique per list, stable (UI generates `r<uuid8>`), zones referenced must exist, NIC in at
most one zone, ports are `N`, `N-M` or comma lists, IPs/CIDRs valid, MAC lower-case colon form,
leases unique per MAC and IP and inside the dhcp subnet, DNS names RFC 1123, no CNAME loops.
Absent sections mean "keep today's behaviour" (see 4). Unknown fields are rejected on validate.

## 2. Go package `gatewaycfg` (daemon side)

```go
type Config struct{ ... }                       // the document, json tags as above
type ValidationError struct{ Path, Message string }
type Applier interface {
    Name() string                                // "firewall" | "dns" | "dhcp"
    Validate(c *Config) []ValidationError        // applier-specific checks (what the stack can really do)
    Apply(ctx context.Context, c *Config) error  // atomic, idempotent, all-or-nothing
    Status() map[string]any                      // rule counts, last error, etc.
}
type Manager struct{ ... }                       // NewManager(dir string, appliers ...Applier)
func (m *Manager) Validate(c *Config) []ValidationError
func (m *Manager) Diff(c *Config) []Change       // Change{Path, Op add|remove|change, Before, After any}
func (m *Manager) Apply(c *Config, note string, confirm time.Duration) error // stages as pending, applies, starts timer
func (m *Manager) Confirm(rev int64) error       // makes pending permanent
func (m *Manager) Revert() error                 // revert pending now
func (m *Manager) Restore(rev int64, confirm time.Duration) error
func (m *Manager) Run(ctx context.Context)       // mailbox loop + timers + startup recovery
```

Transaction rules:
- `Apply` validates (generic + every applier), then applies to every applier in order
  dns, dhcp, firewall. Any failure rolls back the already-applied ones to the previous confirmed
  config and returns the error; the stack is never left half-applied.
- A pending config must be confirmed within `confirm` (default 90 s, min 15, max 600) or it is
  reverted automatically (timer lives in the daemon). `confirm == 0` means apply permanently (used
  by import/restore from CLI only; the HTTP API always passes a value >= 15).
- On daemon start: if a pending (unconfirmed) config is found on disk, revert to the last confirmed
  revision before serving traffic. A crash must never leave an unconfirmed config active.
- Revisions are unix ms, strictly increasing. History `gw/history/<revision>.json` keeps the last
  100 confirmed or reverted documents plus metadata (who, note, state). Audit log `gw/audit.jsonl`
  gets one line per action {at, actor, action, revision, ok, error, diff_summary}.
- Config persisted atomically at `gw/config.json` (last confirmed) and `gw/pending.json`.

## 3. Mailbox (tray to daemon), files under `gw/`

- `gw/state.json` (daemon writes at most every 1 s and on every change, atomic):
```json
{"generated": 1795600000, "active_revision": 0, "confirmed_revision": 0,
 "pending": null,
 "pending_example": {"revision": 1, "applied_at": 1795600000, "confirm_deadline": 1795600090, "timeout_seconds": 90, "note": ""},
 "last_result": {"id": "", "action": "", "ok": true, "error": "", "errors": [{"path": "", "message": ""}], "at": 0},
 "appliers": {"firewall": {"ok": true, "rules": 0, "error": ""}, "dns": {}, "dhcp": {}},
 "history": [{"revision": 0, "at": 0, "actor": "dashboard", "note": "", "state": "confirmed|reverted|pending|failed"}],
 "defaults_in_effect": true}
```
- `gw/counters.json` (daemon, every 2 s): `{"generated":0,"rules":{"<id>":{"packets":0,"bytes":0}},"port_forwards":{...},"nat":{...}}`.
- Commands: tray writes `gw/cmd/<id>.json` (write temp then rename; `<id>` = 16 hex chars) with
  `{"id","action","actor","config":{...}|null,"revision":0,"note":"","confirm_seconds":90}` where
  action is `validate|diff|apply|confirm|revert|restore`. The daemon processes in order, deletes the cmd file,
  and writes `gw/ack/<id>.json` = `{"id","ok","error","errors":[...],"changes":[...],"state_revision":0}`
  (acks older than 5 min are pruned). The tray polls the ack file (25 ms to 2 s, 15 s timeout).
- Commands only from files created by the same OS user; the daemon rejects cmd files larger than 1 MiB.

## 4. Backwards compatible start

With no `gw/config.json` the daemon keeps today's behaviour byte for byte (existing masquerade,
forwarding, DHCP and DNS wiring). The first `apply` switches to gateway-config control. The state
reports `defaults_in_effect: true` until then, and `GET config` returns a document generated from
today's effective behaviour (zones lan/bond, forwarding lan to wan, masquerade, current DHCP and
reservations, current DNS upstreams) so the very first apply, unmodified, is a no-op.

## 5. HTTP API (tray, token-guarded like the rest; writes POST only; Origin must match)

```
GET  /api/gw/config            -> {"config": <doc>, "state": <state.json>}
GET  /api/gw/state             -> state.json
GET  /api/gw/counters          -> counters.json
POST /api/gw/validate  {config}                       -> {"ok":bool,"errors":[...]}
POST /api/gw/diff      {config}                       -> {"changes":[...]}
POST /api/gw/apply     {config,note,confirm_seconds}  -> ack (pending until confirm)
POST /api/gw/confirm   {revision}                     -> ack
POST /api/gw/revert    {}                             -> ack
POST /api/gw/restore   {revision,confirm_seconds}     -> ack
GET  /api/gw/history   -> {"history":[...]}
GET  /api/gw/history/{revision} -> the stored document
GET  /api/gw/audit?limit=100    -> {"entries":[...]}
GET  /api/gw/export             -> the active document as a download
POST /api/gw/import    {config,note,confirm_seconds}  -> same as apply
```
Errors: 400 with `{"error": "...", "errors": [{path,message}]}` for validation; 409 for confirm of a
stale revision; 504 `{"error":"daemon did not answer"}` when no ack arrives; 503 when `gw/state.json`
is missing or older than 15 s ("client daemon not running or too old").

## 6. UI (new sub-tab "Gateway" next to "L2 / LAN", new file `widget_gateway.js`)

Sections: Overview (state, active revision, appliers health, pending banner with live countdown and
Confirm / Revert buttons), Firewall (zones, forwardings, traffic rules table with hit counters,
drag to reorder), Port forwards, NAT, DNS (records, upstreams), DHCP (range, static leases with
"Reserve from device" using `/api/l2/devices`), History (diff against current, Restore), Audit,
Import/Export. Editing is local draft only; "Review changes" shows the diff (from `/api/gw/diff`);
"Apply" starts the confirm countdown; leaving the page does not revert (the daemon timer does).
Validation errors are shown inline at the offending row. All dynamic text via `textContent`.
