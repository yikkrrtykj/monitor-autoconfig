#!/bin/sh
# Run TestRealBlackbox against a real Blackbox Exporter and Prometheus on
# loopback only. The Prometheus configuration is produced by the V1
# generator (librenms+grafana/prometheus-gen-config.sh, without its final
# exec) so job names and relabelling are V1's own; only exporter addresses
# are pointed at loopback, and one extra http_2xx job is appended.
#
# usage: blackbox_isolated.sh <prometheus dir> <blackbox dir> <prom.test>
set -eu

PROM_DIR=$1
BB_DIR=$2
TEST_BIN=$3
ROOT=$(cd "$(dirname "$0")/../.." && pwd)
WORK=$(mktemp -d)
PIDS=""
cleanup() {
  for p in $PIDS; do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT INT TERM

free_port() {
  python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'
}
BB_PORT=$(free_port)
PROM_PORT=$(free_port)

# Blackbox modules exactly as V1 docker-compose.yml writes them.
cat > "$WORK/blackbox.yml" <<'BB'
modules:
  icmp:
    prober: icmp
    timeout: 1s
    icmp:
      preferred_ip_protocol: ip4
  http_2xx:
    prober: http
    timeout: 5s
    http:
      valid_http_versions: ["HTTP/1.1", "HTTP/2.0"]
      valid_status_codes: []
      method: GET
      preferred_ip_protocol: ip4
BB

sed '/^exec \/bin\/prometheus/,$d' "$ROOT/librenms+grafana/prometheus-gen-config.sh" > "$WORK/gen.sh"
PROMETHEUS_CONFIG_FILE="$WORK/v1.yml" \
  CORE_SWITCH_PING="core-a:127.0.0.1" FIREWALL_PING="fw-a:192.0.2.1" SERVER_PING="srv-a:127.0.0.2" \
  PLAYER_TARGETS_FILE="$WORK/none.json" sh "$WORK/gen.sh" >/dev/null

python3 -I - "$WORK/v1.yml" "$WORK/prometheus.yml" "$BB_PORT" "$PROM_PORT" <<'PY'
import sys
src, dst, bb, prom = sys.argv[1:]
out, job = [], None
for line in open(src):
    s = line.strip()
    if s.startswith('- job_name:'):
        job = s.split('"')[1]
    if 'blackbox-exporter:9115' in line:
        # infra-srv-ping: its exporter address is closed (exporter down).
        port = '1' if job == 'infra-srv-ping' else bb
        line = line.replace('blackbox-exporter:9115', '127.0.0.1:' + port)
    line = line.replace('snmp-exporter:9116', '127.0.0.1:1').replace('prometheus:9090', '127.0.0.1:' + prom)
    out.append(line)
out.append('''  - job_name: "app-http"
    scrape_interval: 2s
    metrics_path: /probe
    params:
      module: [http_2xx]
    static_configs:
      - targets: ["127.0.0.3"]
    relabel_configs:
      - source_labels: [__address__]
        target_label: __param_target
      - source_labels: [__param_target]
        target_label: target_ip
      - target_label: __param_target
        replacement: "http://127.0.0.3:1/"
      - target_label: __address__
        replacement: 127.0.0.1:%s
''' % bb)
open(dst, 'w').write(''.join(out))
PY
if grep -nE 'blackbox-exporter:|snmp-exporter:|prometheus:9090' "$WORK/prometheus.yml"; then
  echo "non-loopback exporter left in config" >&2; exit 1
fi

"$BB_DIR/blackbox_exporter" --config.file="$WORK/blackbox.yml" --web.listen-address="127.0.0.1:$BB_PORT" >"$WORK/bb.log" 2>&1 &
PIDS="$PIDS $!"
"$PROM_DIR/prometheus" --config.file="$WORK/prometheus.yml" --storage.tsdb.path="$WORK/data" \
  --web.listen-address="127.0.0.1:$PROM_PORT" >"$WORK/prom.log" 2>&1 &
PIDS="$PIDS $!"

# Some sandboxes answer every raw ICMP echo; record it instead of
# pretending the loss case was verified (CI requires the verified line).
FAKE_ICMP=0
i=0
until curl -fsS "http://127.0.0.1:$BB_PORT/-/healthy" >/dev/null 2>&1; do
  i=$((i+1)); [ $i -lt 30 ] || { cat "$WORK/bb.log" >&2; exit 1; }; sleep 1
done
if curl -fsS "http://127.0.0.1:$BB_PORT/probe?module=icmp&target=192.0.2.1" | grep -qx 'probe_success 1'; then
  FAKE_ICMP=1
  echo "WARNING: this environment answers ICMP to 192.0.2.1; the loss case cannot be verified here" >&2
fi

# Wait for at least 25 s of samples (2 s ICMP scrape interval).
i=0
until curl -fsS "http://127.0.0.1:$PROM_PORT/-/ready" >/dev/null 2>&1; do
  i=$((i+1)); [ $i -lt 60 ] || { cat "$WORK/prom.log" >&2; exit 1; }; sleep 1
done
sleep 30
"$PROM_DIR/prometheus" --version 2>&1 | head -1
"$BB_DIR/blackbox_exporter" --version 2>&1 | head -1
MONITOR_V2_BLACKBOX_FAKE_ICMP=$FAKE_ICMP MONITOR_V2_BLACKBOX_PROM_URL="http://127.0.0.1:$PROM_PORT" "$TEST_BIN" -test.run '^TestRealBlackbox$' -test.v
