package main

import (
	"sort"
	"strconv"

	"github.com/Dankular/GameBond.Core/bond"
	"gamebond.local/nativeedge/client"
)

// lossCauses sorts every way a packet can fail to reach the far end into what we
// can act on. "upload" is what this side sent and the peer's selective acknowledgement
// showed dropped on a wire; "download" is what the reorder buffer gave up on; "local"
// is loss inside this machine, which no amount of redundancy on the wire can fix.
// heldNet is the copies lost on one link whose packet still got through on the other. A copy is "held" while its
// sibling is unaccounted for; the packets whose every copy was then lost were resent, so they leave the count.
func heldNet(held, resent uint64) uint64 {
	if resent >= held {
		return 0
	}
	return held - resent
}

func lossCauses(s client.Snapshot) map[string]any {
	var osErrors any
	if n, ok := osUDPReceiveErrors(); ok {
		osErrors = n
	}
	return map[string]any{
		"upload": map[string]any{
			"frames_lost_on_wire": s.Sender.SackLost, "resent_at_once": s.Sender.SackResent,
			"rescued_by_other_copy": heldNet(s.Sender.SackHeld, s.Sender.SackResent), "lost_on_both_links": s.Sender.SackResent, "unrecoverable": s.Sender.SackUnrecoverable,
			"unrecoverable_not_repairable": s.Sender.SackNotRepairable, "unrecoverable_expired": s.Sender.SackExpired, "unrecoverable_attempts_used": s.Sender.SackExhausted, "repairs_not_charged_while_all_lines_down": s.Sender.RepairAttemptsRefunded, "replays_skipped_copy_exists": s.Sender.ReplaySkipped, "recovery_peak_frames_per_10ms": s.Sender.RecoveryPeak10ms, "recovery_escapes": s.Sender.RecoveryEscapes, "lost_on_downed_link": s.Sender.DeadPathLost,
			"repair_copies_sent": s.Sender.RepairCopies,
			// The server asked this client to resend an upload packet and it could not: why.
			"repairs_refused": s.Sender.RepairUnavailableSent, "refused_not_cached": s.Sender.RepairNANotCached,
			"refused_too_old": s.Sender.RepairNAAged, "refused_attempts_used": s.Sender.RepairNAAttempts,
		},
		"download": map[string]any{
			"holes_given_up": s.Reorder.Skipped, "never_arrived": s.Reorder.Lost,
			"never_arrived_tcp": s.Reorder.LostTCP, "never_arrived_udp": s.Reorder.LostUDP, "never_arrived_other": s.Reorder.LostOther,
			"arrived_after_deadline": s.Reorder.Late, "rebuilt_from_parity": s.Receiver.FECRecovered,
			"repairs_asked": s.Sender.RepairRequests, "repairs_exhausted": s.Sender.RepairExhausted,
		},
		"refused": refusedDatagrams(s),
		"local": map[string]any{
			"delivery_queue_full": s.Loop.DeliverDropped, "socket_send_errors": s.Sender.SocketErrors,
			"queue_expired": s.Queue.Expired, "queue_rejected": s.Queue.Rejected, "wire_limited": s.Sender.WireLimited,
			"queue_expired_by_tag": expiredByTag(s), "queue_expired_top_flows": expiredTopFlows(s),
			"loop_stalls": s.Receiver.LoopStalls, "loop_stall_max_ms": s.Receiver.LoopStallMaxMS,
			"queue_expired_bulk": s.Queue.ExpiredBulk, "queue_expired_untried": s.Queue.ExpiredBulkUntried,
			"queue_expired_all_lines_down": s.Queue.ExpiredBulkAllDown, "queue_expired_after_pump_gap": s.Queue.ExpiredBulkAfterGap,
			"queue_expired_wait_max_ms": s.Queue.ExpiredBulkWaitMaxMS, "queue_expired_wait_sum_ms": s.Queue.ExpiredBulkWaitSumMS,
			"pump_gap_max_ms": s.Queue.PumpGapMaxMS, "pump_gap_over_50ms": s.Queue.PumpGapOver50ms, "pump_gap_over_250ms": s.Queue.PumpGapOver250ms,
			"reorder_buffer_dropped": s.Reorder.DroppedPackets, "reorder_capacity_flushes": s.Reorder.CapacityFlushes,
			"os_udp_receive_errors": osErrors,
		},
	}
}

// refusedDatagrams says why datagrams were refused and on which line. "damaged" are the kinds that wire damage or truncation
// produces (the frame never authenticated); "intact" arrived whole and authenticated, so the fault is in what the peer sent
// or in this side's state, not on the wire.
func refusedDatagrams(s client.Snapshot) map[string]any {
	names := bond.MalformedKindNames()
	kinds := map[string]any{}
	var damaged, intact uint64
	for k, n := range s.Receiver.MalformedBy {
		if n == 0 || k >= len(names) {
			continue
		}
		wire := bond.MalformedKind(k).DamagedInFlight()
		if wire {
			damaged += n
		} else {
			intact += n
		}
		kinds[names[k]] = map[string]any{"count": n, "damaged_in_flight": wire, "sample": s.Receiver.MalformedSample[k]}
	}
	lines := map[string]any{}
	for _, p := range s.Paths {
		if len(p.Refused) > 0 {
			lines[strconv.Itoa(p.Local)] = p.Refused
		}
	}
	return map[string]any{"kinds": kinds, "by_line": lines, "damaged_in_flight": damaged, "arrived_intact": intact}
}

// expiredByTag lists the class tags that lost packets in the send queue, as "tag": count.
func expiredByTag(s client.Snapshot) map[string]uint64 {
	out := map[string]uint64{}
	for tag, n := range s.Queue.ExpiredByTag {
		if n > 0 {
			out[strconv.Itoa(tag)] = n
		}
	}
	return out
}

// expiredTopFlows names the flows that lost the most packets in the send queue, worst first, with how long their expired
// packets had waited.
func expiredTopFlows(s client.Snapshot) []map[string]any {
	flows := make([]bond.ExpiredFlow, 0, len(s.Queue.ExpiredFlows))
	for _, e := range s.Queue.ExpiredFlows {
		if e.Count > 0 {
			flows = append(flows, e)
		}
	}
	sort.Slice(flows, func(i, j int) bool { return flows[i].Count > flows[j].Count })
	out := make([]map[string]any, 0, len(flows))
	for _, e := range flows {
		out = append(out, map[string]any{"flow": e.Flow, "expired": e.Count, "priority": e.Priority, "wait_min_ms": e.MinWaitMS, "wait_max_ms": e.MaxWaitMS})
	}
	return out
}
