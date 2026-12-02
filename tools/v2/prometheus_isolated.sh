#!/usr/bin/env bash
# Runs the B0-4 integration test against a real, isolated Prometheus:
# loopback only, data from fixtures/v2/b0-prometheus (synthetic), recording
# rules from deploy/v2/prometheus backfilled with promtool. Never contacts
# any other Prometheus.
#
# usage: tools/v2/prometheus_isolated.sh <prometheus-release-dir> <prom.test binary>
set -euo pipefail
release=$1
testbin=$2
root=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d)
pid=""
cleanup() {
  if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi
  rm -rf "$work"
}
trap cleanup EXIT
port=$((20000 + RANDOM % 20000))
url="http://127.0.0.1:$port"
printf 'global:\n  scrape_interval: 1m\n' > "$work/prometheus.yml"
"$release/promtool" check rules "$root/deploy/v2/prometheus/monitor-v2.rules.yml"
"$release/promtool" tsdb create-blocks-from openmetrics "$root/fixtures/v2/b0-prometheus/metrics.om" "$work/data" > /dev/null
start() {
  "$release/prometheus" --config.file="$work/prometheus.yml" --storage.tsdb.path="$work/data" \
    --storage.tsdb.retention.time=100y --web.listen-address="127.0.0.1:$port" --log.level=warn > "$work/prometheus.log" 2>&1 &
  pid=$!
  for _ in $(seq 1 60); do
    if curl -fsS "$url/-/ready" > /dev/null 2>&1; then return 0; fi
    sleep 0.5
  done
  cat "$work/prometheus.log" >&2
  return 1
}
stop() { kill "$pid"; wait "$pid" 2>/dev/null || true; pid=""; }
start
# Rules are evaluated only until 11:30: afterwards the recorded series stops
# updating while the raw counters continue (freshness counterexample).
"$release/promtool" tsdb create-blocks-from rules --start 2026-11-20T08:00:00Z --end 2026-11-20T11:30:00Z \
  --url "$url" --output-dir "$work/rules" "$root/deploy/v2/prometheus/monitor-v2.rules.yml" > /dev/null
stop
mv "$work"/rules/* "$work/data/"
start
cd "$root/internal/ingest/prom"
MONITOR_V2_PROMETHEUS_URL="$url" "$testbin" -test.v -test.run '^TestRealPrometheus(MixedTemplate)?$' -test.timeout=120s
