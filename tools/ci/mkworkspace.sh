#!/usr/bin/env bash
# mkworkspace.sh CORE_DIR MODULE_DIR...
#
# Writes a go.work in the current directory that uses CORE_DIR and every MODULE_DIR, and points every
# Core version any of them pins at the CORE_DIR checkout. The three GameBond repositories develop
# against each other in one workspace; CI builds the same shape from sibling checkouts so that what
# is tested is what a developer would build.
set -euo pipefail
core=${1:?usage: mkworkspace.sh CORE_DIR MODULE_DIR...}
shift
rm -f go.work go.work.sum
go work init "$core" "$@"
for d in "$core" "$@"; do
  [ -f "$d/go.mod" ] || { echo "mkworkspace: $d/go.mod missing" >&2; exit 1; }
done
versions=$(for d in "$core" "$@"; do
  { grep -h 'github.com/Dankular/GameBond.Core ' "$d/go.mod" || true; } | awk '{print $2}'
done | sort -u)
for v in $versions; do
  go work edit -replace="github.com/Dankular/GameBond.Core@$v=./$core"
done
go work sync >/dev/null 2>&1 || true
cat go.work
