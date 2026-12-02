#!/usr/bin/env bash
# Runs the B1-3 real-agent tests against isolated third-party SNMP agents on
# loopback: snmpsim (synthetic fixtures from fixtures/v2/b1-snmp) and
# net-snmp snmpd (its own host MIB, random community). Never contacts any
# other agent or device.
#
# usage: tools/v2/snmp_isolated.sh <snmpsim-command-responder> <snmp.test binary>
set -euo pipefail
responder=$1
testbin=$2
root=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d)
pids=()
cleanup() {
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; wait "$p" 2>/dev/null || true; done
  rm -rf "$work"
}
trap cleanup EXIT
mkdir -p "$work/data" "$work/cache"
cp "$root"/fixtures/v2/b1-snmp/*.snmprec "$work/data/"
simport=$((20000 + RANDOM % 20000))
drop=()
if [ "$(id -u)" = 0 ]; then
  # snmpsim refuses to run as root.
  chmod 755 "$work"
  chown -R nobody "$work/data" "$work/cache"
  drop=(--process-user=nobody --process-group="$(id -gn nobody)")
fi
"$responder" --data-dir="$work/data" --cache-dir="$work/cache" --agent-udpv4-endpoint="127.0.0.1:$simport" \
  "${drop[@]}" > "$work/snmpsim.log" 2>&1 &
pids+=($!)
dport=$((simport + 1))
community=$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')
cat > "$work/snmpd.conf" <<CONF
agentaddress udp:127.0.0.1:$dport
rocommunity $community 127.0.0.1
CONF
chmod 600 "$work/snmpd.conf"
# Keep snmpd's persistent state inside the work directory (non-root runs).
mkdir -p "$work/persist"
export SNMP_PERSISTENT_DIR="$work/persist"
snmpd -f -Lf "$work/snmpd.log" -C -c "$work/snmpd.conf" -p "$work/snmpd.pid" &
pids+=($!)
ready() {
  for _ in $(seq 1 120); do
    if snmpget -v2c -c "$1" -t 1 -r 0 "127.0.0.1:$2" 1.3.6.1.2.1.1.3.0 > /dev/null 2>&1; then return 0; fi
    sleep 0.5
  done
  echo "agent on port $2 did not start" >&2
  tail -20 "$work/snmpsim.log" "$work/snmpd.log" >&2 || true
  return 1
}
ready synthetic-cisco-stack "$simport"
ready "$community" "$dport"
cd "$root/internal/ingest/snmp"
MONITOR_V2_SNMPSIM_ADDR="127.0.0.1:$simport" MONITOR_V2_SNMPD_ADDR="127.0.0.1:$dport" MONITOR_V2_SNMPD_COMMUNITY="$community" \
  "$testbin" -test.v -test.run '^TestReal(SNMPSim|Snmpd)$' -test.timeout=180s 2>&1 | tee "$work/test.log"
if grep -q -- '--- SKIP' "$work/test.log"; then echo "real-agent test skipped" >&2; exit 1; fi
