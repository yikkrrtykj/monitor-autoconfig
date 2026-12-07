#!/usr/bin/env bash
# Runs the B2 infrastructure test against a real, isolated Prometheus:
# loopback only, data backfilled from fixtures/v2/b2-infra/metrics.om
# (synthetic, tools/v2/gen_b2_prom_fixture.py). Never contacts any other
# Prometheus, SNMP agent or device.
#
# usage: tools/v2/infra_prometheus_isolated.sh <prometheus-release-dir> <infra.test binary>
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
"$release/promtool" tsdb create-blocks-from openmetrics "$root/fixtures/v2/b2-infra/metrics.om" "$work/data" > /dev/null
"$release/prometheus" --config.file="$work/prometheus.yml" --storage.tsdb.path="$work/data" \
  --storage.tsdb.retention.time=100y --web.listen-address="127.0.0.1:$port" --log.level=warn > "$work/prometheus.log" 2>&1 &
pid=$!
for _ in $(seq 1 60); do
  if curl -fsS "$url/-/ready" > /dev/null 2>&1; then break; fi
  sleep 0.5
done
curl -fsS "$url/-/ready" > /dev/null || { cat "$work/prometheus.log" >&2; exit 1; }
cd "$root/internal/infra"
MONITOR_V2_PROMETHEUS_URL="$url" "$testbin" -test.v -test.run '^(TestRealPrometheusInfra|TestRealPrometheusPortMetrics|TestRealPrometheusWANHistory)$' -test.timeout=120s
