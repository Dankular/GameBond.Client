#!/usr/bin/env bash
# doctor.sh - read-only pre-flight for the whole GameBond system. Run it before and after any deploy.
#
#   tools/doctor.sh                 # checks the client and every exit
#   GAMEBOND_SSH_KEY=... tools/doctor.sh
#
# It changes nothing. Exit status 1 if any check FAILED (warnings do not fail).
#
# Catches the faults that have bitten us: an exit whose L2 broker address points at a node that is not
# the broker; an exit container that is not running or not healthy; exits running different builds;
# an exit that cannot attach to the L2 segment; a client that is unelevated, duplicated, or without
# promiscuous mode; an IPv6 prefix configured on a node with no IPv6.
set -u
ROOT=$(cd "$(dirname "$0")/.." && pwd)
KEY=${GAMEBOND_SSH_KEY:-/c/Users/sysadmin/Desktop/gpu_host_key.pem}
# name  host  container  config path on the node
NODES=(
  "ionos 194.164.124.139 gamebond-exit-server-1 /opt/gamebond/releases/exit-64b7d7a/configs/server.json"
  "sw01  195.154.119.136 gamebond-native-1      /opt/gamebond/releases/native-live/configs/local-server.json"
  "apps  138.199.201.16  gamebond-native-1      /opt/gamebond/releases/native-live/configs/local-server.json"
)
fail=0; warn=0
ok()   { echo "  ok    $*"; }
bad()  { echo "  FAIL  $*"; fail=1; }
note() { echo "  warn  $*"; warn=1; }
ssh_() { ssh -o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=accept-new -i "$KEY" "root@$1" "${@:2}" 2>/dev/null; }

echo "client"
st="$ROOT/.runtime/userspace-status.json"
if [ -f "$st" ]; then
  python - "$st" <<'EOF' || fail=1
import json,sys,time
d=json.load(open(sys.argv[1])); bad=0
def say(k,m):
    global bad
    print("  %-5s %s"%(k,m)); bad |= (k=="FAIL")
age=time.time()-d.get("updated_at",0)
say("ok" if age<15 else "FAIL","status file %ds old, state=%s"%(age,d.get("state")))
paths=d.get("transport",{}).get("paths",[])
say("ok" if paths and all(p.get("healthy") for p in paths) else "FAIL","uplinks: "+", ".join("%s=%s"%(p["name"],p.get("healthy")) for p in paths))
b=d.get("l2_bridge") or {}
say("ok" if b else "FAIL","LAN bridge present")
sys.exit(1 if bad else 0)
EOF
else
  bad "no status file (client not running)"
fi
n=$(tasklist.exe 2>/dev/null | grep -ci "gamebond-native-client")
[ "${n:-0}" -le 1 ] && ok "one client process (found ${n:-0})" || bad "$n client processes running; there must be exactly one"
grep -a '"status":"l2_promiscuous_' "$ROOT/.runtime/supervisor.log" 2>/dev/null | tail -1 | grep -q promiscuous_on \
  && ok "LAN adapter promiscuous mode is on" || bad "LAN adapter is not in promiscuous mode (client unelevated or adapter bounced)"

echo "exits"
declare -A IMG LISTEN REMOTE_
for row in "${NODES[@]}"; do
  read -r name host ctr cfg <<<"$row"
  echo " $name ($host)"
  out=$(ssh_ "$host" "docker inspect $ctr --format '{{.State.Status}} {{.State.Health.Status}} {{.Config.Image}}' 2>&1; python3 - $cfg <<'PY'
import json,sys
c=json.load(open(sys.argv[1])); l=c.get('l2',{})
print('CFG|%s|%s|%s' % (l.get('segment_listen_address',''), l.get('segment_remote_address',''), (l.get('bridge') or {}).get('ipv6_address','')))
PY
docker logs --tail 40 $ctr 2>&1 | grep -c 'broker attachment failed'; ip -6 route show default 2>/dev/null | head -1 | grep -c default")
  if [ -z "$out" ]; then bad "cannot reach $host over ssh"; continue; fi
  state=$(sed -n 1p <<<"$out"); cfgline=$(grep '^CFG|' <<<"$out"); attach=$(sed -n '/^CFG|/{n;p}' <<<"$out"); v6=$(tail -1 <<<"$out")
  read -r s h image <<<"$state"
  [ "$s" = running ] && ok "container running ($image)" || bad "container is $s"
  [ "$h" = healthy ] && ok "container healthy" || bad "container health is '$h'"
  IMG[$name]=$image
  IFS="|" read -r _ listen remote v6addr <<<"$cfgline"
  LISTEN[$name]=$listen; REMOTE_[$name]=$remote
  [ "${attach:-0}" = 0 ] && ok "no recent L2 broker attach failures" || bad "L2 broker attach failing ($attach recent errors)"
  [ -z "$v6addr" ] || [ "${v6:-0}" != 0 ] && ok "IPv6 config consistent with the node" || bad "l2.bridge.ipv6_address=$v6addr but this node has no IPv6 default route"
done

# every remote broker address must be the address some node actually listens on
broker=""
broker=${LISTEN[apps]:-10.79.0.2:49872}   # apps listens as the L2 broker; ionos and sw01 attach to it over the WG backbone
if [ -n "$broker" ]; then
  echo "broker $broker"
  for k in "${!REMOTE_[@]}"; do
    r=${REMOTE_[$k]}
    [ -z "$r" ] && continue
    [ "$r" = "$broker" ] && ok "$k attaches to the broker" || bad "$k points at $r, but the broker listens on $broker"
  done
fi
imgs=$(printf '%s\n' "${IMG[@]}" | sort -u | grep -c .)
[ "${imgs:-0}" -le 1 ] && ok "all exits run the same image" || note "exits run different images: $(printf '%s ' "${IMG[@]}")"

echo
[ "$fail" = 0 ] && echo "doctor: all checks passed$([ "$warn" = 1 ] && echo ' (with warnings)')" || echo "doctor: FAILED"
exit "$fail"
