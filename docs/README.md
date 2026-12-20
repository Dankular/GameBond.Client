# Documentation index (client)

Status as of 2026-12-20. **Current** = matches the code today. **Reference** = accurate background, not kept in step.
**Archive** = historical; do not use to understand how the system works now.

## Current
| Document | What it covers |
| --- | --- |
| [bond-throughput-investigation.md](bond-throughput-investigation.md) | Throughput investigation notes and what each finding turned out to be |
| [adaptive-resequencing.md](adaptive-resequencing.md) | Receiver wait for the second copy under first-packet-wins |
| [client-authoritative-l2.md](client-authoritative-l2.md) | The client owns the LAN: DHCP, NAT, every exit its own gateway |
| [client-routed-nat-and-exits.md](client-routed-nat-and-exits.md) | Routed LAN path and independent exits |
| [gateway-config.md](gateway-config.md) | The gateway-config mailbox (`.runtime/gw`) |
| [lan-devices.md](lan-devices.md), [adoption.md](adoption.md) | Connected devices, adopting new ones |
| [line-bringup.md](line-bringup.md), [multiple-uplinks.md](multiple-uplinks.md) | Adding and configuring lines |
| [exit-flow-balancing.md](exit-flow-balancing.md) | Per-flow exit balancing (`exit_flow_balance`) |
| [desktop-startup.md](desktop-startup.md), [admin-portal.md](admin-portal.md), [captive-hotspot.md](captive-hotspot.md), [l2-admin-ui.md](l2-admin-ui.md) | Widget startup, admin portal, hotspot portal, L2 admin UI |
| [openwrt-parity.md](openwrt-parity.md) | Feature-parity goals against OpenWRT/LuCI (a goals list, not a status) |

## Reference
`reference/openwrt/`: LuCI menu dumps and screenshots used for the parity work. `screenshots/`: images used in the README.

## Archive (`archive/`)
| Folder | Contents |
| --- | --- |
| `legacy/` | The Python-to-Go migration: ledger, plan, remaining tasks, side-by-side with OpenMPTCProuter, the superseded router plan, the 2026-11-05 status review, the QoS review of 0.3.4, the market gap analysis. They describe a codebase that no longer exists. |
| `research/` | `findings.md` and four reviews from reverse-engineering Speedify 17.2.1. Evidence for design ideas, not a description of GameBond. |
| `plans/` | The 2026-11-13 implementation plans and design specs (captive portal, local network layer 3, benchmark suite, Linux router capabilities) and the unbuilt three-line design. Built or abandoned. |
