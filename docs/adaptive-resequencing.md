# Workstream: adaptive resequencing for two-line first-packet-wins (loss and uneven delay)

Scope: its own focus, separate from startup rate and the server 1 ms wait floor. Constraint: full duplication and
first-packet-wins stay; no striping. Premise (owner): both copies of every packet are sent, so the packet is almost always
there; the receiver should wait for it intelligently instead of treating a missing first copy as loss.

## Problem (measured, see `bond-throughput-investigation.md`)
First-arrival TCP delivery turns a lost first copy into 2-15 packets of reordering, which TCP reads as loss. A fixed 10 ms hold
fixed similar lines (24.5 -> 67 Mbit/s at 1% loss/line). Uneven lines (25 ms apart, +-15 ms jitter) are not fixed by any fixed
hold tried (35 / 50 / auto 65 ms: 5 / 24 / 10 Mbit/s).

## Why a timer is the wrong tool (reasoning, not yet tested)
A timeout has to cover the worst-case twin lag, so it is too long for real double losses (both copies gone: the flow stalls
for the whole timeout) and too short when jitter spikes. The receiver can instead decide per hole from evidence.

## Proposed design: evidence-based hold ("wait for the twin only if it can still come")
1. When a hole opens at number N, classify it: (a) twin still in flight, (b) twin known lost, (c) unknown.
2. (a) Hold until the twin's expected arrival = fast copy's arrival + current per-line lag estimate (EWMA + jitter margin
   per line pair, not the global peak), capped.
3. (b) Release immediately and let TCP recover: both copies are gone, waiting only adds latency. Evidence sources to
   check: a gap in the twin line's own per-path numbering, or a later packet already arrived on the twin line.
   (A later packet arriving on the line that should carry N's twin, with N absent, is strong evidence N's twin was lost.)
4. Adapt: lag estimate per line pair; shrink the hold when no twin ever arrives late, grow it on late arrivals; hold off
   entirely for UDP/game traffic (keeps UDPTimeout) so latency-sensitive flows are untouched.
5. Self-heal: if a line dies or its lag blows up, drop to first-arrival for that pair (today's behaviour) rather than stall.

## Hooks that exist in the source (read, not exercised)
- Frame header carries `Sequence uint64` (`bond/codec.go:60,149`). Whether it is per session or per path is NOT verified;
  step 3 depends on it.
- `CopyLedger` keyed by sequence and path, `Duplicate(sequence, key, now)` returns kind and lag (`receiver.go:1247`).
  What it retains and for how long is NOT verified.
- `Receiver.skewPeakMS` and per-path `skewMaxMS` measure copy lag (`receiver.go` ~1105); the current auto hold uses the peak.
- `holeRange` records skipped runs under first arrival (`reorder.go:24`).

## Open questions (unverified)
- Why late packets still occurred with a 65 ms hold on uneven lines (0 deadline flushes, late=6, 3 spurious recoveries).
- Whether TCP endpoints other than gVisor (Linux, Windows) tolerate the same reorder distance.
- Latency cost to non-game TCP, and interaction with the 1 ms server wait floor.

## Plan and acceptance
1. Instrument: per hole, record twin arrival lag and whether the twin's line showed a gap (rig, no behaviour change).
2. Trace the uneven-line late-after-hold cause.
3. Implement 1-5 behind a `SessionOptions` flag (default off), replacing the temporary `GB_TCPHOLD_MS` knob.
4. Accept with `netstack/quick.sh`: similar lines at 1% loss >= 60 Mbit/s, uneven lines at 1% loss >= 40, clean cases unchanged,
   0 spurious recoveries beyond real double losses; then repeat with jitter scaled and a line killed mid-run.
