#!/usr/bin/env bash
# Monitor V2 Prometheus sampling profile (V2.0-E E1; V2.0-D F02).
#
#   ./deploy/scrape-profile.sh plan   --v1-dir DIR     # print, change nothing
#   sudo ./deploy/scrape-profile.sh apply  --v1-dir DIR --confirm-cutover
#   sudo ./deploy/scrape-profile.sh revert --v1-dir DIR --confirm-cutover
#
# The V2 profile (ETC_DIR/v2-scrape.env: player Ping 2 s, ISP 1 s, infra
# 2 s) only takes effect when it is explicitly loaded after the V1
# environment file for the shared Prometheus and Bigscreen services. V1's
# own default (PLAYER_PING_SCRAPE_INTERVAL=5s) and files are never edited.
# apply is refused while V2 runs in shadow mode (Roadmap 8.1: no extra
# load and no change to V1 configuration before the Owner-signed cut-over);
# revert recreates the same services with the V1 values only.
# V2 itself computes Ping/Players every 1 s (monitor_refresh_interval) and
# composes snapshots every 500 ms; those need no Prometheus change.

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source-path=SCRIPTDIR source=lib.sh
. "$HERE/lib.sh"

parse_common "$@"
set -- "${REST_ARGS[@]+"${REST_ARGS[@]}"}"
ACTION="${1:-plan}"
[ $# -eq 0 ] || shift
V1_DIR=""
CONFIRM=0
while [ $# -gt 0 ]; do
  case "$1" in
    --v1-dir) V1_DIR="${2:?}"; shift 2 ;;
    --confirm-cutover) CONFIRM=1; shift ;;
    *) die "unknown option: $1" ;;
  esac
done
[ -n "$V1_DIR" ] || die "--v1-dir (the V1 librenms+grafana directory) is required"
[ -f "$V1_DIR/docker-compose.yml" ] || die "no docker-compose.yml in $V1_DIR"
PROFILE="$(p "$ETC_DIR/v2-scrape.env")"
[ -f "$PROFILE" ] || die "V2 scrape profile missing: $PROFILE (run install.sh)"
SERVICES=(prometheus bigscreen)

v1_env_args=()
if [ -f "$V1_DIR/.env" ]; then v1_env_args=(--env-file "$V1_DIR/.env"); fi

value_of() { sed -n "s/^$1=//p" "$2" 2>/dev/null | tail -n 1; }

show() {
  local k v1 v2
  printf '%-30s %-12s %-12s\n' VARIABLE V1 V2-PROFILE
  for k in PLAYER_PING_SCRAPE_INTERVAL ISP_PING_SCRAPE_INTERVAL INFRA_PING_SCRAPE_INTERVAL PROMETHEUS_SCRAPE_INTERVAL; do
    v1="$(value_of "$k" "$V1_DIR/.env")"
    v2="$(value_of "$k" "$PROFILE")"
    printf '%-30s %-12s %-12s\n' "$k" "${v1:-(default)}" "${v2:--}"
  done
}

shadow_on() {
  local cfg
  cfg="$(config_path)"
  [ -f "$cfg" ] || return 0
  # shadow_mode defaults to true; only an explicit false turns it off.
  ! grep -Eq '"shadow_mode"[[:space:]]*:[[:space:]]*false' "$cfg"
}

compose() {
  run docker compose --project-directory "$V1_DIR" -f "$V1_DIR/docker-compose.yml" "$@"
}

case "$ACTION" in
  plan)
    show
    log "apply would run: docker compose ${v1_env_args[*]} --env-file $PROFILE up -d --no-deps ${SERVICES[*]}"
    ;;
  apply)
    [ "$CONFIRM" = 1 ] || die "apply changes the shared Prometheus sampling; add --confirm-cutover"
    require_root
    if shadow_on; then
      die "V2 runs in shadow mode; the V2 sampling profile is applied only after the Owner-signed cut-over"
    fi
    compose "${v1_env_args[@]}" --env-file "$PROFILE" up -d --no-deps "${SERVICES[@]}"
    record "scrape-profile apply $PROFILE"
    log "V2 sampling profile applied"
    ;;
  revert)
    [ "$CONFIRM" = 1 ] || die "revert changes the shared Prometheus sampling; add --confirm-cutover"
    require_root
    compose "${v1_env_args[@]}" up -d --no-deps "${SERVICES[@]}"
    record "scrape-profile revert"
    log "V1 sampling values restored"
    ;;
  *) die "action must be plan, apply or revert" ;;
esac
