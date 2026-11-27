# Three-line bond: design

Status: design only, nothing built. Context: a third ISP line (unmetered, slow, under 100 Mbit/s)
arrives in about two weeks, joining Ethernet (line 1) and the phone hotspot (line 2).

## Goals (decided with the user)

1. **Game and priority traffic**: duplicated on every healthy line. First packet wins, so more
   lines means more chances to win. A slow line still helps here because a game flow is a few
   hundred kbit/s.
2. **Bulk traffic**: striped across all lines in proportion to each line's measured capacity, so a
   slow line adds its share and never caps the others.
3. **Never degrade first-packet-wins or frame recovery** (replay window, FEC, SACK, repair cache,
   supervision). Every change below is on the send-side scheduling decision, not on the receiver.

## What exists today (GameBond.Core/bond)

- Per-path policy: `PathPolicy{Role (Primary/Backup/Never), Blocked, UploadMbps, DownloadMbps}`.
- Heavy-flow striping (`stripe.go`): a flow above `stripe_above_mbps` is sent once, the fair split
  picks the path. Repair cache still recovers losses. **Off in the live config (`stripe_above_mbps: 0`)**,
  so every flow is duplicated and throughput is capped at the slowest line. This is what the
  asymmetric test `TestAsymmetricLinkSpeedsDuplicatedCapsAtSlowerPath` documents.
- Slots are fixed arrays up to 8; adding a line is config (`interface_indices`, `interface_ids`,
  `interface_names`), the exit and dedup do not care how many lines.

## Problems a third, slow line exposes

1. **Striping is all-or-nothing.** `stripeCalm` requires every eligible path calm (loss under 0.3%,
   jitter under 20 ms, no BFD down, no steer, RTT inflation small). One marginal line vetoes
   striping for every flow, then holds the veto for 10 s. The two current lines already sit at
   17 to 19 ms jitter, close to the 20 ms limit. A slow line on another carrier will trip it often.
2. **Striping is off** in the live config, so the question above is not even reached today.
3. **Capacity weighting is unproven.** The fair split must follow measured capacity (and the
   per-line rate cap), not equal shares, or the slow line is overdriven and adds loss and reordering.
4. **Reordering window.** A line with a very different RTT widens the reorder wait. It must not
   delay game packets that already won on a faster line.
5. **UI and config** hardcode labels ("Link 1 Ethernet, Link 2 Hotspot"), have no per-line role,
   cap or note, and the topology assumes two rows.

## Design

### A. Per-path stripe eligibility (Core, send side)

Replace the global calm test with a per-path one:

- Each eligible path is **calm** or **rough**, using today's criteria per path.
- The stripe set is the calm paths. Striping stays on while the set has at least two paths.
- A rough path is excluded from striping only. It keeps receiving duplicated priority traffic and
  repair copies, so game redundancy is unchanged.
- Per-path hold (10 s) replaces the global hold; a flapping path cannot toggle everyone else.
- If the calm set drops below two, bulk falls back to duplication exactly as today.

### B. Capacity-weighted split

- Weight each path in the stripe set by its measured capacity, capped by its configured
  `UploadMbps`/`DownloadMbps` policy. The budget code already tracks per-path rate; reuse it.
- New paths start with a small weight and ramp, so a fresh slow line does not take a full share.
- Test: three simulated paths (10, 50, 100 Mbit with different RTTs) must deliver at least 80% of
  the combined rate, and no path may exceed its cap.

### C. Priority duplication stays on all lines

No change to the priority/game queue behaviour. Add a test that a game flow is duplicated on all
three lines with a slow line present, and that first-arrival counters stay correct (late copies
counted, none delivered twice).

### D. Per-line role and notes (config + UI)

Per line: name, role (primary / backup / never), rate cap, and a free note. Defaults come from the
adapter. The topology and tables render N lines from data, no hardcoded labels. No data budget
(the line is unmetered).

### E. Named groups and the backbone flag (supersedes the per-line role idea for line 3)

Facts from the Core source: roles are Primary, Secondary, Backup and Never. **Backup is cold
standby**: it carries nothing while any Primary is alive. So "bring line 3 up as Backup so it
carries game duplicates" does not work. Instead:

- Each line belongs to one or more **groups** (0 to 31, client-side config, never on the wire).
- Each traffic class (gameplay, bulk, parity) is bound to a list of groups; a class uses the live
  lines in its groups. With no groups configured, today's role logic is unchanged.
- An **always_copy** flag on a line sends it one extra copy of bulk even if it is outside the bulk
  group, so a slow line gives redundancy without carrying a share.
- Example: Ethernet [0], hotspot [0], new slow line [1] with always_copy; gameplay_groups [0,1]
  (game rides all three), bulk_groups [0] (bulk stripes on the two fast lines).
- Leaks to avoid: bulk duplicate candidates (copyPaths) and parity/repair must follow the class
  groups, and the stripe calm test must judge only the lines bulk may use.
- BFD-down handling: when groups or always_copy are configured, the duplicate target prefers lines
  BFD has not declared down (falls back to a down line only if nothing else is live). Legacy
  behaviour (send-and-hope to a BFD-down line) is kept when nothing is configured.

Bring-up of line 3: add it with a group and always_copy first, check public IP, RTT and jitter in the
UI, then widen `bulk_groups` once it proves stable.

## Phases

1. **Tests first (Core):** three-path simulations: asymmetric stripe delivery, game duplication
   with a slow line, a rough line not vetoing stripe, first-arrival correctness.
2. **Per-path calm and weighting (Core):** A and B above, behind the existing `stripe_above_mbps`.
3. **Enable striping** in the live config (start at a high threshold, lower it with data) on two lines
   today, which also fixes the current duplication cap before line 3 arrives.
4. **Config and UI for N lines (client/dashboard):** D.
5. **Line 3 bring-up** (when it arrives): add with its own group and always_copy, measure, then widen bulk groups.

## Open questions

- Should a rough line stay out of striping automatically, or should the admin pin it?
- Is carrier-grade NAT on the new line a concern for the exit's view of the path (each line's
  public address is now shown in the UI, so we will see it)?
