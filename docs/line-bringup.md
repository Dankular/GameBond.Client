# Adding a line (checklist)

Applies to the third ISP line and any later one (up to 8 lines). Lines are data: the config,
status and dashboard take whatever is listed, nothing is tied to "Ethernet" or "Hotspot".

Role reminder: `primary` and `secondary` carry traffic, `backup` is cold standby (it carries
nothing while a primary is alive), `never` disables the line. A new line is brought up with
a **group** and `always_copy`, not with the backup role.

## 1. Find the adapter

- Dashboard: Setup (or Settings, Select networks) lists the machine's adapters with index,
  stable id and gateway. Plug the line in first and note its row.
- Or from a shell: `Get-NetAdapter | Format-Table Name, InterfaceIndex, InterfaceGuid, Status`.
- The adapter needs its own gateway. A line without one is not offered.

## 2. Add it to the client config

Use the Setup / Select networks dialog if you can; it appends to `interface_indices`,
`interface_ids` and `bind` for you. By hand, add one entry to each list, keeping the three
lists the same length and the same order (the order is the line's slot, and slots never move):

- `bind`: one entry per line, `["<local address or 0.0.0.0>"]`.
- `interface_indices`: the adapter index, or 0 to follow by address only.
- `interface_ids`: the stable adapter GUID (survives DHCP and index changes).
- `interface_names`: the label the UI shows (for example "Starlink"). Optional; the UI falls
  back to "Line N".

Then give the line a policy in `link_policies`, keyed by its interface index (or by its slot
number when `interface_indices` holds 0 for it):

```json
"interface_names": ["Ethernet", "Phone hotspot", "Slow line"],
"link_policies": {
  "11": { "role": "primary", "groups": [0] },
  "12": { "role": "primary", "groups": [0], "note": "metered" },
  "23": { "role": "primary", "upload_mbps": 20, "download_mbps": 80,
          "note": "slow, unmetered", "groups": [1], "always_copy": true }
},
"gameplay_groups": [0, 1],
"bulk_groups": [0]
```

What this does: Ethernet and the hotspot are group 0, the new line is group 1 with
`always_copy`. Gameplay is bound to groups 0 and 1, so game traffic rides all three lines.
Bulk is bound to group 0, so it stripes over Ethernet and the hotspot only. The slow line
still gets one backbone copy of bulk (always_copy) for redundancy, without capping the others.
`parity_groups` is optional; unset it follows `bulk_groups`.

The same fields are in Settings, Link roles and limits: role, upload/download cap (Mbps,
0 = none), note, groups, always-copy, and the three class group lists. Groups and
always-copy are client-side only; they are never sent to the server.

Rules the client enforces at start (it refuses to run otherwise): group numbers are whole
numbers 0 to 31, a class may only name a group some line belongs to, and every line needs a
valid policy. Changes apply after reconnecting.

## 3. Verify before trusting it

Reconnect, then in the dashboard (Topology and the Issues tables) check the new line:

- It appears with its name, a role badge if it is not primary, and its group badges.
- Public IP is filled in and differs from the other lines. Same address as another line
  means it is not actually using its own uplink (or carrier NAT shares the address).
- RTT is stable and sensible for the carrier, and jitter stays low over several minutes at a
  quiet and a busy time. BFD state is `up` with no flapping downs.
- Loss stays near zero in the loss table; capacity matches the cap you set.
- Play or run a game flow and confirm it is duplicated on all three lines (per-line wire
  counters all rise) while bulk grows mainly on the group 0 lines.

Leave it in this state (group 1 plus always_copy) until the numbers hold up.

## 4. Promote it

Promotion is a groups change, not a role change. In the config or in Settings:

- To let it stripe bulk, add its group to the class: `"bulk_groups": [0, 1]`.
- Or move it into the main group: `"groups": [0]` on that line and drop `always_copy`.
- Raise or remove its caps if the measured speed allows.

Reconnect and repeat the checks in step 3. To roll back, restore the previous groups.
To take a line out, set its role to `never` (the slot stays, so nothing else shifts).
