# Gateway feature parity with OpenWRT

Goal: in most situations an admin should be able to do on the GameBond gateway what they do on
OpenWRT/LuCI, from one UI, with every layer of the gVisor netstack as the source of truth. Beyond
parity, we add what OpenWRT cannot do: bonded multi-uplink with packet duplication and per-flow path
steering. See `l2-admin-ui.md` for the L2 views and `client-authoritative-l2.md` for segment state.

Not goals: Wi-Fi radios, hardware switch/VLAN chips, opkg packages, a Linux shell. The Archer stays
an access point; we manage what is behind and through it.

## Principles

1. **One declarative config** (`gateway-config`, UCI-like, JSON, versioned). Every UI action edits
   it. The client owns it and declares it to the control plane and exits, like `segment-state`.
2. **Apply with rollback.** LuCI's "apply, then confirm within N s or revert" is the model. Every
   change is validated, diffed, applied, and reverted automatically if the admin does not confirm.
   A mistake must never cut the admin off from the tunnel.
3. **Observe everything, explain failures.** Each rule shows hit counters; each drop has a reason.
4. **Safe defaults, no silent drops.** Same rule as the L2 work.

## Feature map

Legend: HAVE = in the stack today, GVIS = gVisor supports it, we write the glue, BUILD = new code
beyond glue, N/A = out of scope.

### Network
| OpenWRT | Here | Status |
|---|---|---|
| Interfaces, zones (lan/wan) | NICs app/bond/lan, segments, VLANs (`vlans[].gateway`) | HAVE |
| Static IP per interface, MTU | NIC addresses, MTU | GVIS |
| WAN DHCP/PPPoE client | Per-line userspace PPPoE client (`docs/pppoe.md`); DHCP on a line is still the OS's | PPPoE HAVE (Linux tested over lo, Windows unverified), DHCP N/A |
| Static routes, metrics | route table (`SetRouteTable`) | GVIS (needs real metric/order model) |
| Policy routing, mwan3 failover/balance | Bond link policy, per-flow steering, multi-exit failover | HAVE core, BUILD rules UI (we exceed mwan3) |
| VLANs / bridges | L2 bridge with VLAN, QinQ handling | HAVE |
| IPv6 (RA, DHCPv6, prefix delegation) | stack has only IPv4+ARP | BUILD (enable ipv6/ndp/icmpv6, RA, DHCPv6) |
| Diagnostics: ping, traceroute, nslookup | from the stack, per NIC | GVIS |

### DHCP & DNS (dnsmasq)
| OpenWRT | Here | Status |
|---|---|---|
| DHCP pool, lease time, static leases | `gvisorlink` DHCP, reservations, dynamic pool | HAVE |
| DHCP options (NTP 42, domain 15/119, classless routes 121, PXE 66/67), per-host/tag options | | BUILD |
| Decline/Inform/Release, conflict hold | | HAVE |
| Hostnames, local domain, `/etc/hosts` records, CNAME, wildcard | DNS handler `gvisorlink/dns.go` | BUILD records |
| Forwarders, per-domain conditional forwarding | | BUILD |
| DoH/DoT upstream, DNS cache sizing, rebind protection | Go stdlib | BUILD |
| Ad/tracker blocklists (adblock) | | BUILD (list manager + fast matcher) |
| Per-device DNS policy | we know MAC→IP | BUILD (exceeds dnsmasq) |
| DHCP relay, DHCPv6/RA | exit has a relay | BUILD v6 |

### Firewall (fw4/nftables)
| OpenWRT | Here | Status |
|---|---|---|
| Zones, forwarding rules, default policies | stack iptables tables | GVIS, BUILD zone model |
| Traffic rules (allow/deny/reject, proto, ports, src/dst, time of day) | | GVIS + BUILD |
| Port forwards (DNAT), 1:1 NAT, DMZ | | GVIS (DNAT/REDIRECT) + BUILD |
| Masquerade, SNAT, MSS clamping | masquerade installed | HAVE masq, BUILD rest |
| Custom rules, IP sets | | BUILD (sets) |
| Per-rule hit counters, rule log | gVisor has no per-rule counters | BUILD (wrap targets) |
| UPnP IGD / NAT-PMP / PCP (matters for consoles: NAT type) | | BUILD (SSDP+SOAP, PCP) |
| Connection tracking view, kill connection | conntrack internal to gVisor | BUILD (small patch to the pinned gVisor to export it) |

### QoS & traffic
| OpenWRT | Here | Status |
|---|---|---|
| SQM (fq_codel/cake) | queues exist for the bond (`queues[]`); no per-device qdisc | BUILD (fq_codel in Go; cake-like host fairness) |
| Per-device bandwidth limits | | BUILD |
| DSCP/WMM marking, classify by port/app | | BUILD |
| Traffic accounting (nlbwmon), realtime graphs | bridge per-MAC bytes, flows | HAVE data, BUILD history store |

### Services
| OpenWRT | Here | Status |
|---|---|---|
| WireGuard server/client | wireguard-go has a netstack mode built for gVisor | BUILD (good fit) |
| OpenVPN | | N/A |
| DDNS, Wake-on-LAN, NTP server, mDNS reflector | | BUILD each (small) |
| SSH/uhttpd/Samba/cron | | N/A (our API/UI replaces; scheduled tasks BUILD) |

### Status & logs
| OpenWRT | Here | Status |
|---|---|---|
| Overview, routes, ARP, DHCP leases, connections | `l2-admin-ui.md` views | HAVE/in progress |
| Realtime graphs per interface and per device | | BUILD (ring buffers, 1 s) |
| System log, kernel log, event stream | event ring buffer planned | BUILD |
| Packet capture (tcpdump) | sniffer endpoint per NIC | GVIS, BUILD |

### System
| OpenWRT | Here | Status |
|---|---|---|
| UCI config, commit/apply/rollback | `gateway-config` + commit-confirm | BUILD (core of the project) |
| Backup/restore config, factory reset | export/import config, revisions | BUILD |
| Users, API tokens, audit log | one token today | BUILD roles + audit |
| Firmware upgrade | `tools/deploy.sh`, control plane applies exits | partial; BUILD self-update |
| Packages (opkg) | | N/A (plugin interface later) |
| ubus / JSON-RPC | REST API + CLI (`gbctl`, uci-like) | BUILD |

## Beyond OpenWRT

- Bond-aware policy: duplicate game traffic across uplinks, send bulk on one, pin by device/app/port.
- Multi-exit control plane with failover and no table loss (client owns state).
- Per-device live stack view (link, ARP, lease, flows, DNS, packets) and packet history/replay.
- Fault injection per device for testing.
- Self-checking invariants with automatic repair.

## Config domains (the schema)

`network`, `dhcp`, `dns`, `firewall`, `qos`, `steering`, `services`, `system`. Each is a JSON object
with its own schema and validator; the document has one revision. The UI is generated from the
schema plus hand-built views for the heavy ones (devices, firewall, flows).

## Phases

- **P0, usable router core**: `gateway-config` store with diff, apply, confirm/rollback and
  backup/restore; firewall zones, traffic rules, port forwards, masquerade rules with hit counters;
  static leases and DNS records in the UI; event ring buffer; audit log.
- **P1, gaming and operations**: UPnP/NAT-PMP/PCP; per-device bandwidth limits and fq_codel; bond
  steering rules; conntrack view and kill (gVisor patch); traffic history and realtime graphs;
  diagnostics and packet capture; WoL, DDNS.
- **P2, breadth**: IPv6 end to end; DHCP options; DNS blocklists, DoH/DoT, conditional forwarding;
  WireGuard via wireguard-go netstack; mDNS reflector, NTP, scheduled tasks; roles and tokens.
- **P3, polish**: plugin interface, self-update, `gbctl`, schema-driven UI for every domain.

## Open decisions

1. Config format: JSON (matches `segment-state`) versus UCI text. Recommendation: JSON, with a
   `gbctl uci`-style CLI on top for muscle memory.
2. Rollback window default. Recommendation: 90 s, as LuCI.
3. Whether firewall zones are user-visible concepts (OpenWRT style) or hidden behind per-device
   rules. Recommendation: zones, because OpenWRT users expect them and it composes with VLANs.
4. Scope of P0. Recommendation: firewall plus config/rollback first, because everything else
   needs the transactional store and the safety net.
