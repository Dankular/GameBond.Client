# PPPoE uplinks and the PPPoE concentrator

A bonded line can be a userspace PPPoE session instead of an OS-configured adapter. The client dials the
ISP itself over raw Ethernet frames and the bond sends its UDP through the session. The protocol lives in
`GameBond.Core/pppoe`; the client glue is `native-edge/pppoeline` plus `uplink.Spec.Virtual`.

## What is implemented

Labels: **MEASURED** = a test in this repo ran and passed here; **SOURCE** = read from code, not run;
**UNVERIFIED** = not run anywhere yet.

| Piece | State |
|---|---|
| PADI/PADO/PADR/PADS/PADT, Host-Uniq, AC-Cookie, Service-Name and AC-Name filters, retries with backoff | MEASURED (in-memory segment, incl. frame loss) |
| RFC 4638 PPP-Max-Payload (MTU up to 1500), falls back to 1492 when the concentrator does not echo it | MEASURED |
| 802.1Q tag in the frame (`vlan`) | MEASURED in memory; Linux tag restore from `PACKET_AUXDATA` is SOURCE only |
| LCP (MRU, magic number, loop detection, echo keepalive, Protocol-Reject) | MEASURED |
| PAP, CHAP-MD5, MS-CHAPv2 with mutual authentication | MEASURED; MS-CHAPv2 against the RFC 2759 section 9.2 vectors |
| IPCP with RFC 1877 DNS options; IPv6CP interface identifiers | MEASURED |
| Reconnect with backoff, socket survives redial, line parked while the session is down | MEASURED (bonding client through a session kill and redial) |
| Userspace IPv4/UDP socket and ICMP echo reply over the session | MEASURED |
| Linux raw frames (AF_PACKET + kernel BPF filter) | MEASURED over `lo` only, not on a physical NIC |
| Windows raw frames (Packet Filter driver, as for `lan_devices`) | compiles (`GOOS=windows go vet`); **UNVERIFIED** on a Windows host |
| Concentrator (`pppoe.Server`): address pool, DNS offer, PAP/CHAP/MS-CHAPv2, session kick | MEASURED against the client |

## Not implemented

- DHCPv6 / router advertisements / prefix delegation. IPv6CP only gives the link-local identifiers.
- IPv6 data through the bond: the uplink socket is IPv4/UDP only.
- ECN/DSCP marking, sendmmsg batching and the stream-carrier fallback on a PPPoE line (they need a kernel
  socket; the client skips them for these lines).
- `local_exit`, `udp_direct` and the public-IP probe on a PPPoE slot (they bind kernel sockets and would
  silently use the wrong line, so they refuse instead).
- Windows: dial on a dedicated NIC only; the driver puts the adapter in tunnel mode.
- The concentrator is a library with callbacks. It is not yet attached to the gVisor LAN stack.
- Throughput on real hardware has not been measured.

## Client config

Reserve a `bind` slot for the line (its value is ignored) and describe the session in `pppoe_lines`:

```json
"bind": [["192.168.1.50"], ["0.0.0.0"]],
"pppoe_lines": [{
  "slot": 1,
  "interface": "eth1",
  "username": "user@isp",
  "password": "secret",
  "auth": "any",
  "service_name": "",
  "vlan": 0,
  "mtu": 1492,
  "ipv6": false
}]
```

- Linux: `interface` is the NIC. For a tagged ISP VLAN, create a sub-interface (`eth1.911`) and use that
  with `vlan: 0`; in-frame tags also work but depend on the driver (tag restore is untested on hardware).
  Needs `CAP_NET_RAW`. Do not also run `pppd` or the kernel PPPoE client on that NIC.
- Windows: `interface_id` is the adapter GUID, as for `lan_devices`.
- `auth`: `any`, or a comma list of `pap`, `chap`, `mschapv2`.
- While the session is down the slot is unavailable, like a missing adapter; it returns on its own after a
  redial. The session address changes on redial like any ISP address, so the bond path re-learns it.
- Keep the tunnel outer MTU at or below the session MTU minus 28 (IPv4+UDP). The sender gets `ErrTooBig`
  for anything larger.

## Router use

`pppoe.ClampMSS(pkt, mtu)` rewrites the MSS of forwarded TCP SYNs for a 1492 link. It is not yet called from
the gVisor forwarding path.
