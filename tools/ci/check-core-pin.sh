#!/usr/bin/env bash
# check-core-pin.sh GO_MOD
#
# Checks the GameBond.Core commit a go.mod pins against Core's main branch:
#   - the pin must exist and be an ancestor of main (a pin on a rewritten or unpublished commit
#     breaks every image build, which is how server images stopped building on Nov 16);
#   - being far behind main is reported as a warning so drift is visible before it hurts.
# Needs the gh CLI with GH_TOKEN set.
set -euo pipefail
gomod=${1:?usage: check-core-pin.sh GO_MOD}
MAX_BEHIND=${MAX_BEHIND:-40}
short=$(grep 'github.com/Dankular/GameBond.Core ' "$gomod" | awk '{print $2}' | sed 's/.*-//' | head -1)
[ -n "$short" ] || { echo "::error::$gomod pins no GameBond.Core"; exit 1; }
if ! out=$(gh api "repos/Dankular/GameBond.Core/compare/$short...main" --jq '[.status,.ahead_by,.behind_by]|@tsv' 2>&1); then
  echo "::error::$gomod pins GameBond.Core $short, which GitHub cannot find: $out"
  exit 1
fi
read -r status ahead behind <<<"$out"
case "$status" in
  identical) echo "GameBond.Core pin $short is main." ;;
  ahead) # main is ahead of the pin: the pin is an ancestor of main
    echo "GameBond.Core pin $short is $ahead commit(s) behind main."
    [ "$ahead" -le "$MAX_BEHIND" ] || echo "::warning::$gomod pins GameBond.Core $short, $ahead commits behind main (limit $MAX_BEHIND); bump it" ;;
  *) echo "::error::$gomod pins GameBond.Core $short, which is not an ancestor of main (status $status, $behind commit(s) only on the pin). Push it to main or re-pin."
     exit 1 ;;
esac
