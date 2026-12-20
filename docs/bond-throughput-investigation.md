# Bonded throughput investigation (2026-12-18)

Why two 80 Mbit/s lines gave far less than one, found with an end-to-end emulation. Written so nobody repeats the
work. Each statement is marked **measured** (a run in the rig, numbers given), **source** (read in the code), or
**unverified**.

Constraint that stays: first-packet-wins with full duplication. Striping is rejected (it defeats first-packet-wins).

## Outcome on the live system (2026-12-19 and 20)

Measured on the running exits with per-second counters, not in the rig. Details and commits are in the Core changelog.
What actually held throughput below the line rate, in the order found:

1. **CoDel** counted pacer hold time as queue delay and dropped ~0.4% of downloads (every TCP flow stuck near 4-5 Mbit/s). Removed.
2. **Redundancy copies buried the weak line**: copies bypass the pacer, so line 2 held 120-190 ms of its own queue, and the exit queue expired ~1-2% of packets. Copies now keep off a bloated line (small game/voice copies always go).
3. **Head-of-line blocking on a pinned flow**: one packet waiting for a busy pinned line held every flow behind it. Flows now spill at 128 queued packets.
4. **The exit queue was too small for a flow-start burst** (1.3-1.7k rejections per start). Now 8192 packets / 16 MiB; `MaxAge` bounds the delay.
5. **The pacer lost its burst credit to copies**: a copy restarted the line's rate clock, so a line carrying primaries and copies released ~1 packet per wake-up (49.6 of ~92 Mbit/s in simulation). Copies now get the same credit.

After these the exit queue stays shallow, expiries went from 5,210 to 14 over three 16-flow runs, and a run reached 98 Mbit/s. What remains in short tests is mostly the **servers' own TCP slow start** and their per-connection throttling; the bond's windows and pacer are not binding.

Things tried that did not help: a polling loop in place of the 1 ms epoll sleep (`spin_window_us`; no gain, 2-core exit at load 2.9; off), and the `GB_SRV_SPIN` rig knob below predicted a gain the live exit did not show. Treat rig numbers here as hypotheses, not results.

## The rig

`netstack/emu_bond_test.go`, skipped unless `GB_EMU=1`. gVisor TCP (the wireguard-go netstack the client uses) ->
real `client.Client` -> two shaped UDP lines (rate, drop-tail queue, FIFO delay + jitter, loss, both directions) ->
real `bond.Session` driven like `GameBond.Server/edge/runtime_linux.go` -> second gVisor stack. Nothing on the bond
side is mocked. It needs a Core that has `SessionOptions.StrictDuplication` (local checkout), so run it with a
`go.work` that uses `netstack`, `native-edge` and `Core`:

    go work init ./netstack ./native-edge ../GameBond.Core
    GB_EMU=1 GB_CASE=fast20j5_slow45j15 GB_SECS=20 GB_INITIAL=60 go test -v -run 'TestEmuBond/fast20j5_slow45j15$/upload' ./netstack

Knobs: `GB_FASTLANE` (Mbit/s threshold, 0 off), `GB_STRICT=1`, `GB_STRIPE`, `GB_INITIAL` (initial rate Mbit/s,
default 1), `GB_SECS`, `GB_CC` (cubic default; gVisor's own default is reno), `GB_TRACE=1` (per-second TCP state and
per-hop packet rates), `GB_SKEW=1` (when each packet's two copies left the client), `GB_JITTER_SCALE/UP/DOWN`,
`GB_SRV_SPIN=1` (server loop polls instead of 1 ms waits), `TestEmuTCPOnly` (control: no bond).
`clockpoc/` measures wake-up precision of the wait strategies on its own.

Pitfalls found while building it (both made early numbers wrong): a heap with equal due times reorders a "FIFO"
line, and the client MTU must be inner MTU + `bond.Overhead` + 24. The client's `Server` address is the proxy; lines
are told apart by uplink source IP (127.0.0.N).

## Results (80 Mbit/s lines; fast 20 ms +-5 ms, slow 45 ms +-15 ms; CUBIC; 20 s upload)

| Setup | Steady throughput | Notes |
|---|---|---|
| one line alone | ~70 Mbit/s | **measured**, both 20 ms and 45 ms lines |
| two lines, default (duplicated, lane off) | ~20-36 Mbit/s, varies by run | **measured**; spurious TCP recoveries |
| two lines, `StrictDuplication` | **~68 Mbit/s** | **measured**; 0 retransmits, 0 late, every packet on both lines |
| two lines, fast lane (20 Mbit/s threshold) | ~69 Mbit/s | **measured**; data once on best line, parity on the other |
| two lines, striping 20 | ~16 Mbit/s | **measured**; 974 late packets. Rejected anyway. |
| TCP only, 1% of packets 25 ms late, none lost | 3.7 Mbit/s (75 with none late) | **measured** control |

Cold start at the default `initial_rate` 1 Mbit/s ramps over ~10 s before reaching ~69 (**measured**); with 60 it is
46 Mbit/s in the first second.

## Causes

1. **Packets leave on one line only (measured, source).** In the default mode ~1.5% of bulk packets are sent on one
   line, about half on the slow one. The two copies of every other packet leave within ~4 ms of each other, so this is
   not duplicates racing. In `sender.go` the bulk scheduler only considers lines that are ready now; when the fast
   line is paced (TCP bursts) the packet goes out on the slow line and `duplicate()` skips the second copy
   (`BulkDupSkipped`). A lone packet on the slow line arrives ~25 ms behind its neighbours, TCP treats that as loss,
   backs off, and the lines sit idle (peak queue < 6 ms, 0 drops).
2. **Existing remedy, never enabled (source, measured).** `Sender.SetStrictDuplication` / `copyGate` holds a packet
   until its duplicate fits on another line. Nothing called it. It is now `SessionOptions.StrictDuplication` and
   `client.Config.StrictDuplication` (default off, no behaviour change). On: 68 Mbit/s, zero singles.
3. **Fast lane is off by default and no repo config sets `fast_lane_above_mbps`** (source: grep of JSON/YAML/MD in all
   three repos; `stripe_above_mbps` is 0). Live nodes were not inspected (**unverified**).
4. **Server downloads are limited by a 1 ms wait floor (source, measured).** `edge/runtime_linux.go` waits
   `ceil((next-now)/1ms)` clamped to 0..2 in `EpollWait`. In the rig, download held ~19-20 Mbit/s; polling instead
   started at 47-64 Mbit/s with no queue expiry (single runs; the rig uses Go timers, not `epoll_wait`). The client
   already has a spin window for this. `clockpoc` (this VM): `epoll_wait(ms)` and `time.Sleep` wake ~1 ms late at
   50-200 us targets; `nanosleep` ~85 us p99 at 26% CPU; sleep+spin 14-35 us at 100% of a core.
5. **Low initial rate (measured).** `bonding_initial_rate_mbps: 1` queues TCP's first burst, RTT reads 109 ms against
   a 47 ms base, and CUBIC leaves slow start at cwnd 27.

## Startup rate sweep (StrictDuplication on, 15 s upload; `GB_INITIAL` = initial rate, Mbit/s) (measured)

| Lines | initial 1 (default) | 20 | 40 | 60-100 |
|---|---|---|---|---|
| 80+80 Mbit/s, 20 ms / 45 ms | 36 Mbit/s mean, ~10 s to 69 | 51, ~8 s | 67, ~2 s | 68, ~2 s |
| 80+80 Mbit/s, 15 ms both | 42, ~9 s | 59 | 68 | 68 |
| 80 Mbit/s single line | see rig | 63 | 67 | 68 |
| 20+20 Mbit/s | 12.6, retx 14 | 17.6, retx 81 | - | 17.5, retx 131-146 |
| 80 + 15 Mbit/s mobile | 36 | 62 | - | 68, retx 0 |

All 80 Mbit/s runs: 0 retransmits, 0 late. On 20 Mbit/s lines a high initial rate overshoots once (~150 queue drops
per line, ~100 retransmits), TCP recovers within a second and steady state is the same (17.9 Mbit/s). Caveat: the rig
gives every line a policy of 80 Mbit/s, so the 20 Mbit/s runs do not test seeding the rate from a correct policy.
**Unverified:** whether the initial rate could be seeded from `PathPolicy` upload/download Mbit/s.

Cost to note: `StrictDuplication` sends every packet down both lines, so a 15 Mbit/s line next to an 80 Mbit/s one is
offered ~60-70 Mbit/s and drops ~80% of it at its queue (TCP is unaffected because the fast copy wins). On a real
mobile line that is wasted data volume and queueing delay for other traffic on that line. Not measured beyond drops.

## Still open

- **Fast copy lost (1% random loss on both lines): still ~2.5 Mbit/s even with `StrictDuplication`** (**measured**).
  The slow line's copy fills the hole ~25 ms later, which TCP reads as reordering (41 of 41 recoveries spurious,
  `lost=0`). A resequencing hold sized to the line skew should fix it without touching first-packet-wins.
  **Attempt, inconclusive:** a default-off `Receiver` override (TCP `FirstArrival` off, timeout fixed at 30/50 ms) did
  not change `late`/spurious counts at all. Not committed. Likely cause (**unverified**): the receiver rebuilds its
  reorder state with `DefaultReorderConfig()` (`receiver.go` ~line 521), resetting the override.
- **1% random loss, baselines (measured, 15 s, `StrictDuplication` on, initial 60):** one 80 Mbit/s line alone 2.5 Mbit/s
  (real TCP loss, 34 fast retransmits); two uneven lines 2.3 Mbit/s (no gain from duplication, 43 late packets);
  **two similar-delay lines (15 ms both) start at 68 Mbit/s then decay to 4-8 Mbit/s** with `late=267`, `lost=0` and
  only 2 TCP retransmits. In that run the bond's own budgets did not back off (rate 100, `backoffs=0`) and its queues
  were empty, while the TCP sender had cwnd 286 / rtt 35 ms (room for ~8000 pkt/s) but emitted ~740 pkt/s.
  **Cause not found (unverified).** Duplication should make 1% loss on each line nearly invisible (both copies lost
  ~0.01%), so this is where the bond is still penalised relative to what it should deliver.
- The fast lane does not engage under random loss (`lanePackets=0` at 1% loss; reason not traced).
- The "reorder hold" (~100 ms in the rig, adaptive formula in `Receiver.updateReorderBudget`) is not applied to TCP
  while `FirstArrivalTCP` is on (`deadlineFlushes=0` in every run), so it is not the latency source for TCP here.
- Only gVisor TCP was tested; Windows/Linux endpoints are **unverified**. All numbers are one or two runs.

## Next steps

1. Enable `StrictDuplication` in client and server configs behind a flag; test on a real two-line setup.
2. Server loop: poll below 1 ms like the client, or use `nanosleep` for the gaps.
3. Find why the receiver hold override had no effect; then re-run the 1% loss case with a skew-sized hold.
4. Raise `bonding_initial_rate_mbps`, or seed it from measured line rate.

## Loss decay on similar-delay lines (1% random loss per line), sender internals

Rig additions: `tcpInfo()` now also prints gVisor's private `Endpoint.snd.TCPSenderState` (outstanding, SndWnd,
SndNxt-SndUna, dup acks, fast-recovery flag) via reflect. Case `sym80_15ms_loss1pct`, upload, `GB_STRICT=1 GB_INITIAL=60`, 12 s.

**Measured (two runs, single-run variance is large: mean 8.6 and 17.9 Mbit/s):**
- The TCP sender is window-limited, not stalled: `outstanding == cwnd` every second, SndWnd ~520 KB (receiver window is not the limit),
  RTT 35 ms, RTO 200 ms, 0 timeouts. The earlier "cwnd 286 but only 740 pkt/s" reading was therefore wrong as a stall; at RTT 35 ms
  cwnd 21-127 packets of 1200 B is 5-35 Mbit/s, which matches the observed rate.
- ssthresh steps down 19 -> 67 -> 93 over a run: 3 recoveries (3 retransmits, 2 spurious) in 12 s. After each one cwnd regrows
  by only ~15 packets/s (CUBIC from a small Wmax), far too slowly to get back to the ~2000-packet BDP.
- Bond side in the same run: server reorder `late=178 skipped=178 lost=0`, i.e. about 0.8% of packets reach the receiver after
  the cursor passed them (roughly the single-copy loss rate), delivered anyway, `deadlineFlushes=0`; budgets healthy
  (backoffs=0, queues ~empty, 0 queue drops, only the ~1% random drops per line).

**Source-read / inferred, NOT verified:**
- Reading: each late packet is a copy whose twin was lost on the other line, arriving behind the next packet. Whether the
  reorder distance is big enough to trigger gVisor's recovery (dupthresh/RACK) for the 2 spurious cases is not measured.
- Order-of-magnitude check (inference, not a test): ~3 recoveries per ~8400 packets is ~3.6e-4 events/packet; the Reno/Mathis
  bound for that is ~17 Mbit/s at 35 ms, the same order as the 8-18 Mbit/s seen. So the decay looks like "a few recovery
  events cap a loss-based CC", not a bond stall. Untested.

**Next (not done):** log the reorder distance (packets and ms) of each `late` packet at the server delivery point; TCP-only control with
~3e-4 loss to confirm the cap; then try a TCP-only resequencing hold sized to the copy skew (the earlier override likely reset by
`receiver.go` ~521, unverified).

## Cause of the 1% loss decay found, and a fix that works on similar lines (rig, single 8 s runs)

**Measured cause:** with first-arrival TCP delivery, a packet whose copy on the first line is lost is delivered when its twin
arrives, 2-15 sequence numbers after the packets that overtook it (late-distance histogram at the server reorder buffer,
`late` 157-268 per run, mostly 2-7, up to 15; two runs). gVisor's duplicate-ACK threshold is 3, so these are read as loss:
3-4 recoveries per 8-12 s (2-3 spurious), each cutting CUBIC's window, which then regrows ~15 packets/s. That is why
throughput decays from ~68 to 4-8 Mbit/s with healthy bond budgets.

**Fix tested (default off, TEMPORARY env knob `GB_TCPHOLD_MS`, in `Core/bond/debug_latedist.go` + hooks in `receiver.go`
updateReorderBudget and `reorder.go` DefaultReorderConfig):** make TCP wait for the twin instead of first-arrival delivery
(`FirstArrivalTCP=false`) with a hole timeout sized to the measured copy skew. Nothing is lost or reordered at line level; FPW
is untouched; only packets behind a hole (~1%) wait.
- Similar lines, 1% loss/line, fixed 10 ms: **67.1 Mbit/s steady for 8 s, 0 retransmits, late=0** (control 24.5).
  Fixed 20 ms: 54.4 (4 real double losses flushed at the timeout, 4 retransmits).
  Adaptive (`auto`: 1.25*skewPeak + 4*jitter + 2 ms = 12.1 ms): 56.5, 2 retransmits (2 deadline flushes).
- Uneven lines (20 ms vs 45 ms, +-5/+-15 jitter), 1% loss: **not fixed.** Fixed 35 ms: 5.2 (twin arrives later than 35 ms,
  7 deadline flushes); fixed 50 ms: 24.4; auto (65.5 ms): 9.8, 0 deadline flushes yet late=6 and 3 spurious recoveries.
  Why late packets still occur with a 65 ms hold is NOT known (unverified; candidates: another flush path in reorder.go, or
  head-of-line stalls inflating the sender's RTT estimate).

Also open: the hold delays every packet behind a hole by up to the twin's lag (fine at 12 ms, costly at 65 ms for games);
needs a per-line-count / UDP-excluded design and a production flag before it replaces the temporary knob.
`quick.sh` prints a late-distance line after each case.

## Evidence-based TCP hold implemented (`EvidenceHold`, default off) — supersedes the `GB_TCPHOLD_MS` knob

Design and reasoning: `docs/adaptive-resequencing.md`. Code: `Core/bond/reorder.go` (`PushVia`, `lineMark`, `settled`, `goneAt`),
`receiver.go` (`SetEvidenceHold`), `SessionOptions.EvidenceHold`, client `Config.EvidenceHold`; rig knob `GB_EVIDENCE=1`
(`quick.sh` passes it through). Temporary env knobs removed.

**How it works (source-read, plus the measurements below):** the receiver records, per flow and per line, the highest number seen.
Per-path frame sequence numbers exist and lines deliver in send order (rig lines are FIFO; real lines are assumed so, unverified). For a TCP flow on 2+
active lines, a packet ahead of a hole is held instead of delivered. The hole is filled by the twin when it arrives. If every active
line has already delivered `evidenceSlack` (8) numbers past the missing one, it cannot arrive on its own: the repair is requested
from the sender's cache at once (`Missing` bypasses its delay) and the flow waits for it, bounded by the existing adaptive timeout.
No fixed hold time; double-lost packets are repaired in order instead of surfacing to TCP as loss.

**Measured (rig, strict duplication, initial 60 Mbit/s):**
| case (upload) | before | evidence hold |
|---|---|---|
| similar lines 80/15 ms, 1% loss/line, 5 s suite | 26-43 (decays) | 62.3 (8 s run: 64.4, late=0, spurious=0) |
| uneven 20/45 ms, 1% loss/line, 5 s suite | 2-3 | 37.1 (20 s run: 33.0 mean, late=0, spurious=0, 0 timeouts) |
| clean single / similar / uneven | 65 / 66 / 65 | 65.3 / 66.0 / 65.0 (unchanged) |
Core `go test ./...` passes; two unit tests in `reorder_evidence_test.go`.

**Not done / unverified:** the uneven loss case is below the 40 Mbit/s target (33-37; 20 s run shows 277 TCP retransmits across only 6 recoveries,
cause not examined); mean of single runs, noisy; behaviour with a line killed mid-run, with scaled jitter, and when only one copy is sent
(non-strict mode) is not tested; real lines being FIFO and the effect on non-gVisor TCP stacks are unverified; download direction
still limited by the server 1 ms wait floor (not evidence-hold related, not re-tested with the hold on the client side).

## Evidence hold, round 2: startup coverage, line-kill test (rig, single runs)

**Finding (measured, trace of a 15 s uneven run):** the remaining uneven-line shortfall was not retransmits. The sender took one loss in
the first second (ssthresh=7) and CUBIC then regrew slowly for ~12 s. Cause (source-read + consistent with the trace): the hold only
engaged once the flow itself had delivered on two lines, so a new flow's first RTT ran on first-arrival.
**Change:** line activity is now tracked reorder-wide (`Reorder.lineSeen`); a line that carries other flows but not yet this one still
"owes" a new flow's holes for 250 ms (`orderedFlow.born`).

**Measured after the change:** similar lines 1% loss: 65.1 (5 s), 64.7 (15 s); uneven lines 1% loss: 38.0 (5 s), 29.0 (15 s; 3 real
recoveries, 0 spurious), quick suite 36.0; clean cases 65.5 / 67.0 / 65.3 (unchanged). Uneven loss target of 40 is still not met reliably.
Core `go test ./bond` passes.

**Line killed mid-run (new rig knob `GB_KILL=line:seconds`, uneven lines, no random loss, 14 s, hold off vs on):** 0 retransmits, 0 timeouts,
0 lost, in all four runs (kill line 1 or line 0 at 6 s). Throughput dips for ~4 s (to ~24-44 Mbit/s) and recovers to ~65-70. Mean 57.8 / 57.3 off,
58.0 / 56.0 on, so the hold neither stalls the flow nor changes the failover dip (the dip is the same without it; its cause is not examined).
Line activity expires after 250 ms, which is what releases the hold.

**Still open:** uneven-line loss at 29-38 vs target 40 (single runs, noisy; remaining recoveries are double losses repaired too late
or not at all); killed-line dip itself; scaled jitter; non-strict (single-copy) mode; real-line FIFO assumption; non-gVisor TCP; downloads (1 ms floor).

## Server wait floor patch, and the line-kill dip investigation (not solved)

**Server loop (GameBond.Server `edge/runtime_linux.go`, committed):** when packets are queued and the next paced release is under 1 ms away,
`EpollWait` is called with 0 instead of the ceil-to-1-ms wait (same idea as the client's `spinWindow`). Compiles against local Core
(`go build`, `go vet`). NOT verified end to end: the rig mirrors the loop rather than running it, so the only evidence is the earlier rig result
(polling instead of the 1 ms wait: downloads started at 47-64 Mbit/s instead of ~19). Needs a run on real hardware; CPU cost while spinning is unmeasured.

**Line killed at 6 s (uneven lines, no random loss; rig knobs `GB_KILL=line:sec`, `GB_KILL_DIR=up|down`, `GB_FAILOVER=1`, `GB_TRACE=paths`):**
throughput falls 70 -> ~25, ~35, ~45, ~40, then recovers to ~64-70 at ~5 s after the kill; 0 TCP retransmits/timeouts. Measured, same dip in all of:
failover replay off/on, evidence hold off/on, strict duplication on. Ruled out: (1) the strict-duplication gate waiting on the quiet line
(changed `copyGate` to ignore at-risk lines: dip identical, change reverted); (2) failover replay being off in the rig; (3) the evidence hold.
Observed: the client queue is nearly empty during the dip, the app sender is window-limited (cwnd ~700-1000, TCP RTT 79 -> 107-128 ms),
so the loss of rate is RTT inflation, not the bond queue. Killing only the client->server direction leaves it at 30-40 Mbit/s until the end of
the 12 s run (no recovery); killing only server->client recovers at ~5 s. At the kill the server flags the dead line `suspect` immediately,
while the client's snapshot shows it `ready=true suspect=false` until `ready=false` ~5 s later (measured; why is not traced).
Cause of the RTT inflation: UNKNOWN. Next: instrument per-packet latency at the client receive and server inject points across the kill.

## Line-kill dip: cause found and fixed (Core `budget.go`, `TailLost` cursor)

Found by a research subagent (profile + per-stage timestamps), re-verified by me. **Cause (measured + source-read):** `Sender.Maintenance` runs `tailProbe`
every loop iteration; `Budget.TailLost` re-walked `b.order` from the front over every entry already marked lost. A dead line never acks, so its
entries pile up (10k+ at ~2,500 frames/s) until `expire`; the client `Run` loop then runs slower than its input and packets wait in the
`c.submit` channel (170-245 ms mean after the kill, ~0.1 ms before), which the snapshot's `QueuedPackets` does not count. CPU profile of the kill run:
Maintenance 28%, tailProbe 21.6%, TailLost 20.5% flat (no-kill run: 11.7% / 1.5%). This also explains why the dip was independent of failover,
evidence hold and strict duplication, why ACKs were unaffected, and why an upload-only kill never recovered.
**Fix:** `Budget.tailCur` cursor; scan resumes after the last overdue entry; cleared at both `order.Remove` sites. Entries are never un-lost
(no `lost = false` in budget.go/sack.go). **Measured (my runs, kill line 1 at 6 s, failover+strict+evidence):** both directions 67.4 / 64.1 Mbit/s mean,
no dip; upload-only 64.6 / 60.2 (was stuck at 30-40); 0 retransmits. Core `go test ./bond` passes (137 s).
**Not done:** quick suite not re-run with the fix; real hardware; other front-to-back scans of `b.order` (SackMissed, LostPending,
SackWithObservations) not examined; why the client snapshot shows the dead line ready and not suspect for ~5 s is still unexplained.

## Research round (three subagents) and what changed (all rig, single runs; numbers noisy on a shared 4-CPU box)

1. **Line-kill dip:** fixed, see the section above (`Budget.tailCur`).
2. **Double-loss recoveries on uneven lines (agent trace + my re-run):** timeline of a double-lost packet (measured, 8 holes): hole opens +0; evidence marks it gone +35-37 ms
   (slow line passes by 8 numbers); repair request leaves at once on both lines; sender resends within 0.03 ms; repair arrives +79-83 ms, under the 105-115 ms hold
   timeout (0 deadline flushes, 0 late). The TCP recoveries were NOT slow repairs: the ~330 packets released together when the hold ends were rejected by the
   server's inject queue (256-packet per-class cap): `Inject.Rejected` equalled TCP retransmits in 4 runs. **Fix:** `injectBulkClassFloor`=2048 (same as the transmit
   side's `bulkClassFloor`) and a 4096-packet inject queue. Uneven 1% loss, 15 s: 46.6 / 48.3 (was 29-38). Not checked: download direction (client inject queue);
   production config (`configs/server.example.json` uses class capacity 256, live nodes not inspected). Untested idea: ask for the repair earlier (~+10 ms) to cut the ~80 ms wait.
3. **Stress test of the evidence hold (agent, 2 reps per config, hold OFF -> ON, Mbit/s):** never worse with the hold. Uneven 1% loss: 2-4 -> 28-33 (jitter x2: 31-33, x4: 21);
   8 parallel flows uneven 1% loss: 20 -> 56-59; lines that reorder (`GB_LINE_REORDER=1`) similar 1% loss: 2.6-5.4 -> 61; interactive TCP (200 B / 20 ms, 12 KB / 100 ms) latency unchanged;
   UDP is first-arrival and never held (source-read, `reorder.go` FirstArrivalUDP test precedes the TCP clause). Bugs found and fixed (tests in `reorder_evidence_bugs_test.go`): an idle flow coming back
   got a stale-line "gone" verdict; line tables never shrank on NAT rebinds. I found and fixed a third: in the first 25-45 ms of a session only the fast line is known, so
   the flow ran first-arrival and a lost opening packet caused a spurious recovery with ssthresh 7 (about 15% of 5 s runs ramped at 5-8 Mbit/s); the receiver now passes its ready-line count.
   Still open from the agent: TCP timeouts (RTO) appear with the hold on in parallel-flow and some single-flow runs (cause UNVERIFIED, hypothesis: hold plus repair wait pushes delay past RTO);
   one reordering-line run collapsed to 0.1 Mbit/s for 5 s with 16 RTOs and did not reproduce in 4 reruns; non-strict (single-copy) mode barely exercised; FEC-recovered packets use plain `Push` (flush held numbers below them);
   snapshot/restore does not carry line state; fast-lane mode untested; real (non-gVisor) TCP stacks and real non-FIFO lines untested.
**Result after all of this (5 s quick suite, evidence hold on):** clean 65.3 / 65.8 / 64.6; similar 1% loss 64.3; uneven 1% loss 26.6 in the suite run but 33-64 across 16 separate 5 s runs (worst 13.7, 17.9;
median ~47); downloads ~20-24 (server wait patch not in the rig's mirrored loop). Core `go test ./...` passes.

## TCP retransmit timeouts under the evidence hold (partly traced, cause not found)

Hunt: 15 s uneven-line 1% loss runs, hold on, until `timeouts>=1`. Caught in run 4 of 4 (earlier 3 runs: 0 timeouts; means 48.1 / 43.7 / 56.4 / 54.3).
The caught run held 63-68 Mbit/s to t=7 s, then at ~t=8 s: cwnd 736 -> 200, TCP RTT 71 -> 153 ms, 1 RTO with 388 slow-start retransmits, then a ~7 s regrowth
(41-55 Mbit/s). Server side at the end of that run: `deadlineFlushes=1`, `late=1` at distance 64+, `lost=0`, inject queue `rejected=0`. Reading (measured counters, inference
for the sequence): one hole was not repaired within the 104 ms hold timeout, was released by the deadline, and the repaired packet then arrived as a late packet. Why that one repair missed
the deadline (request or resend lost, request rate limit with several concurrent holes, or jitter on the slow line) is NOT determined; the earlier agent timeline of 8 ordinary holes had the repair
arriving at +79-83 ms against the 105-115 ms timeout, so the margin is ~25 ms. Next: log hole open / request / resend / arrival for every hole in a long run and find the outlier.

## Round 3: three research agents, serialised through a run queue (`scratchpad/rigq`), and what was applied

**Applied (Core `reorder.go`, concurrent hole detection):** repair agent traced every hole in 24 baseline 15 s uneven-loss runs (5 had a deadline flush, 1 an RTO). Normal
double-lost holes: gone +34-37 ms, request received +55-62, arrival +80-87, hold timeout ~104 (margin ~20 ms). Outliers: 3 lost request/resend on the fast line, 2 a second
hole judged "gone" late because `Missing`/`settled` only judged the first gap (source-read). Fix: `Missing` also asks for later gaps once every active line has passed them
(`goneLimit`, scan throttled to 2 ms per flow). My re-run: 10 x 15 s, mean 62.0 Mbit/s, 0 timeouts, 1 run with a flush (baseline 5/24 with a flush); full quick suite uneven 1% loss 61.6.
A second batch of 10 was cancelled to save CPU. Not applied: the agent's `RepairFastDup` (repair request and resend twice on the fast line; bandwidth cost unmeasured; 1/10 flush alone).
Core `go test ./...` passes; new unit test for two concurrent holes.

**Reported, not applied:**
- *Download cap:* confirmed in the rig. With a mirror of the Server patch (poll when a release is <1 ms away and packets are queued) downloads reach 66-67 Mbit/s single line, 65.7-65.9 uneven
  (mirror with 1 ms waits: 19-20). Real loop on real hardware and polling CPU cost unverified. Lossy download varied 43-64 with no TCP loss (cause not examined).
- *Framing overhead is the whole gap to the no-bond control (measured):* 1200 B payload, 1252 B inner IP, 1365 B on the wire (61 Overhead + 24 striped header + 28 IP/UDP): ceiling 70.3 vs 76.7 Mbit/s without the bond;
  measured 69.9-70.0 (one line), 69.0-69.6 (two). The earlier "1280 B frames" source-read was wrong. `compact_frames` (off by default): +1.4-1.7 Mbit/s (70.4-71.0), needs both ends. A 12-byte striped header would add ~0.6 (arithmetic).
- *CPU ceiling (rig, shares 4 CPUs with gVisor and the shaper):* 2 x 1000 Mbit/s duplicated = 275-316 Mbit/s, client `Run` loop one goroutine 80-93% busy. Top costs: `sendto` per frame 13-25% of samples, `Sender.Bulk` 36-65% of Run,
  repair-cache copy (`repair.go:133`) 10-16%, housekeeping every loop pass. A 250 us housekeeping throttle gave +14% at the ceiling (331 vs 289); untested with loss/kill. `sendmmsg`/GSO not prototyped (largest remaining item).
- *Startup ramp:* after ~3 s the budget rate is not the limit; TCP is (initial 1 Mbit/s pacer queues the first burst, RTT reads 105 ms vs 32, CUBIC exits slow start at cwnd 27). Seeding each path at 0.5 x its policy rate
  (`Budget.SeedFromPolicy`, re-seeded after the handshake rebuild at client_receiver.go ~127) reached 90% in 2-3 s with 0 retransmits and 0 queue drops on 80/80, 20/20 and uneven lines (default: not reached in ~10 s).
  Depends on policy accuracy: policy 80 on a real 20 line repeats the overshoot (~200 drops). Possible bug, not investigated: under strict duplication a slow line's pacer caps the whole flow at that line's rate.

## Startup seed (`PolicySeed`, off by default)

`SessionOptions.PolicySeed` / `client.Config.PolicySeed` (rig: `GB_SEED`): a path still in its first startup and with no ack yet starts at `PolicySeed` x its policy rate
(upload on the client, download on the server) instead of the global initial rate. Never lowers a rate, capped by the maximum, ignored for bad policies; 0.5 recommended.
MEASURED (rig, one 5 s run each, uneven 1% loss case, `GB_INITIAL=1`): 5.7 Mbit/s without the seed, 40.9 with 0.5. With `GB_INITIAL=60` (quick.sh default) the seed changes nothing structural.
Core `go test ./...` passes; unit test `TestSeedFromPolicy`. UNVERIFIED: live policy accuracy (a policy far above the real line overshoots, ~200 queue drops in the agent's test) and the real client/server configs do not set it yet.
Note: the rig VM was restarted before these runs; the uneven-loss upload read 40-47 Mbit/s here with the seed off as well, against 61.6 earlier, so absolute numbers are not comparable across the restart (cause not examined).

## Housekeeping throttle (`client.Config.HousekeepingInterval`, off by default)

The client loop ran carrier tick, receiver tick, failover tick and sender maintenance on every pass, including spin passes while a backlog drains. `HousekeepingInterval` (rig: `GB_HOUSE_US`)
runs them at most once per interval; 0 keeps the old behaviour. Efficiency agent, MEASURED in the rig at the CPU ceiling (2 x 1000 Mbit/s duplicated): 331 vs 289 Mbit/s with 250 us (+14%, 3 reps).
Same-box pass after wiring it into the real client (one run each, 0 vs 250 us): sym80_15ms 65.6 / 65.6, uneven 1% loss 56.5 / 61.1, sym80 12 s with line 1 killed at 5 s 67.8 / 68.0 (no TCP timeouts either way).
Below the CPU ceiling it makes no measurable difference (single runs, noisy); the live gain is UNVERIFIED. The earlier 40-47 on the uneven loss case after the VM restart was not reproduced (56-61 here), so it was most likely warm-up noise (not examined).
Not done: sendmmsg/GSO, repair-cache copy removal, eligible-path memo (agent measured no gain: 280 vs 286).

## Round 4: sendmmsg batching, repair-cache copy, RepairFastDup (all options, off by default except the cache copy)

- **`client.Config.SendBatch` (rig `GB_SENDMMSG`)**, Linux only: plain-UDP uplink frames are queued per uplink and sent with one `sendmmsg` per uplink at the end of each loop pass (max 64 per call; a refused datagram is dropped and the rest go out).
  Source-read: `Encode` allocates a fresh buffer per frame and nothing pools them, so queued frames stay valid. MEASURED BUG found and fixed in testing: `doRebind` swaps and closes the uplink socket, so the batcher kept a closed fd and the flow died ~4 s after a line kill
  (0 Mbit/s, 3 TCP timeouts, reproduced twice); `batcher.rebind` now follows the rebind: kill case 68.0 Mbit/s, 0 timeouts. Throughput gain NOT measured (the rig at 80 Mbit/s is not CPU bound; the ceiling cases exist only in the agent's scratch copy). Carrier (TCP/TLS) uplinks, ECN/DSCP writes and standby probes still write directly.
- **Repair cache**: duplicated copies of one packet now share one cached payload instead of copying it per line (cached bytes are never modified: source-read). Core tests pass.
- **`RepairFastDup` (`SessionOptions.RepairFastDup`, `client.Config.RepairFastDup`, rig `GB_FASTDUP`)**: each repair request twice on the fastest line, each resend twice. UNPROVEN: uneven 1% loss 8 s runs read 62.1, 64.4, 43.3 (and 22.5 in the full pass) with it on, 64.4 and 65.2 with it off, but the case also read 40.4 with it off, so it is bimodal and these runs do not separate the effect. Needs a many-run comparison on a quiet machine before it is turned on.
- Full pass with seed + throttle + sendmmsg + fast-dup: Core `go test ./...` passes; clean cases 65.0-65.6 Mbit/s upload; kill case 67.9, 0 timeouts.

## Round 5: 16-byte striped header (`ShortStriped` / `short_striped`, off by default)

New frame kind `StripedShort` (26): body header flow(8) epoch(4) number(4) instead of flow(8) number(8) epoch(8): 8 bytes less per payload frame. Negotiation: each side that has the option on appends `;s16` to the build id in
its VersionReq/VersionInfo (display-only field; the `|ecn=1` extension slot is untouched, so an older peer's ECN parsing still sees exactly `ecn=1`; unit-tested). A side sends the short form only to a path whose peer advertised it,
only while the flow number and the path epoch fit 32 bits (path epochs are now generated as 32-bit values; a larger number falls back to the full form per frame). Receivers always accept it and rebuild the canonical Striped payload right after
decode, so reorder, repair and migration logic see one format. All seven Striped send sites (bulk, three repair resends, FEC copy, failover replay) go through `Sender.stripedFrame`.
MEASURED (rig, both ends on, one run each, sym80_15ms 10 s): steady ~70.1 Mbit/s vs ~69.7 with it off (+0.4, as arithmetic predicted: 8 B of 1365); kill case 68.5 vs 68.4, 0 timeouts. Core `go test ./...` passes.
UNVERIFIED: against a real older server (the negotiation falls back to the full form by construction, tested only at unit level), and the repair-size accounting still budgets the 24-byte form (slightly conservative).

## Round 6: the four items left open, run to ground

1. **Failing Server tests (SOURCE-READ + fixed, `go test ./...` in Server now passes with no failures).** `gateway`: the BFD mutation test called only `Validate`, but an off-subnet BFD neighbor is rejected by `validateVRRPAddressesOnSubnet`
   (vrrp_linux.go:159), as the first half of the same test already used; the test now checks both. `cmd/edge`: the "member does not admit gateway VLAN" check wrongly rejected members on a PVLAN secondary VLAN (their primary VLAN is the gateway's)
   and MVR receivers (own VLAN, exit is the multicast VLAN): both are now exempt, and a new test pins that a plain member on the wrong VLAN is still rejected; the duplicate-TAP test expected a message that no longer exists in the code (the rejection itself is correct).
   `edge`: the PVLAN tag-rewrite test sent a tagged frame into an access port and expected a tagged egress; Core drops tagged frames on access ingress and strips on access egress, so the test now sends untagged, checks the untagged egress to the gateway only, and checks the tagged frame is `vlan_filtered`.
   `l2gw`: the IPv6 test skips when the kernel has no IPv6 (this sandbox has no `/proc/net/if_inet6`).
2. **"Dead line still ready=true after a kill" (SOURCE-READ + MEASURED trace): not a data-path bug.** The per-path `ready` in the trace is the handshake flag, which only flips when the hello poll restarts the handshake (about 5 s after the kill here).
   Whether a path is used is decided by `eligibleWith`: `p.ready && now - p.last < 3 s` plus BFD, and `ReadyPaths` uses the same 3 s test, so a silent line leaves use after 3 s whatever the flag says. Kill-case throughput stays 68 Mbit/s with 0 timeouts.
3. **"Slow line caps the flow under strict duplication" (MEASURED, one 10 s run each): no.** fast80_mobile15 (80 + 15 Mbit/s lines): 68.0-68.9 Mbit/s steady strict, 65-68 non-strict, against 69.8 for a single 80 line.
4. **The uneven-loss swing (MEASURED, explained).** In a slow run the data latency app->exit averaged 51-58 ms with the fast line's one-way delay at ~24 ms and the slow line's at ~57 ms. With 1% loss on the fast line a hole opens about every 17 ms and waits ~33 ms for its twin from the slow line,
   so in-order delivery effectively runs at the slow line's latency, TCP's RTT inflates, and the ramp is slow. A 25 s run: 33 Mbit/s in the first second, ~50 for the next 5 s, then 65-71 steady, mean 63.0. Runs of 5-8 s end mid-ramp, hence 22-65 on identical settings. This is the price of holding for the twin
   (the alternative, releasing past the hole, is the spurious-recovery problem the evidence hold fixed); what would shorten the ramp is TCP seeing less delay (not tried). The 22.5 Mbit/s full-pass reading is the same effect at its worst; it is not evidence against `repair_fast_dup`, and not evidence for it either.
