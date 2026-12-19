#!/usr/bin/env bash
# Quick emulation suite: 5 s per run, summary lines only. Usage: ./quick.sh [GOWORK file]
# Needs a go.work that includes netstack, native-edge and a local GameBond.Core.
set -u
export GOWORK="${1:-${GOWORK:-}}"
cd "$(dirname "$0")"
export GB_EMU=1 GB_EVIDENCE="${GB_EVIDENCE-}" GB_SEED="${GB_SEED-}" GB_SECS="${GB_SECS:-5}" GB_STRICT="${GB_STRICT:-1}" GB_INITIAL="${GB_INITIAL:-60}"
go test -c -o /tmp/gb_quick.test . || exit 1
for c in single80_20ms sym80_15ms fast20j5_slow45j15 sym80_15ms_loss1pct fast20j5_slow45j15_loss1pct; do
  /tmp/gb_quick.test -test.run "TestEmuBond/^${c}\$" -test.v 2>&1 \
    | grep -E "^=== .* Mbit/s mean|TCP sender \(app\)|server reorder:" \
    | sed -E 's/lane=0 stripe=0 //; s/ +/ /g'
done
