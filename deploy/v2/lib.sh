#!/usr/bin/env bash
# Shared helpers of the Monitor V2 deployment scripts (V2.0-E E1/E2).
# Sourced only; every path is placed under ROOT (empty in production, a
# staging directory in tests). Nothing here touches the V1 stack.

set -euo pipefail

ROOT="${ROOT:-}"
PREFIX="${PREFIX:-/opt/monitor-v2}"
ETC_DIR="${ETC_DIR:-/etc/monitor-v2}"
DATA_DIR="${DATA_DIR:-/var/lib/monitor-v2}"
SERVICE_USER="${SERVICE_USER:-monitor-v2}"
UNIT_NAME="monitor-v2.service"
UNIT_DIR="${UNIT_DIR:-/etc/systemd/system}"
LISTEN="${LISTEN:-127.0.0.1:8080}"
USE_SYSTEMD=1
MANAGE_USER=1
DRY_RUN=0

log() { printf '[monitor-v2] %s\n' "$*" >&2; }
die() { printf '[monitor-v2] ERROR: %s\n' "$*" >&2; exit 1; }

# run executes a command, or prints it in dry-run mode.
run() {
  if [ "$DRY_RUN" = 1 ]; then
    printf '[dry-run]' >&2
    printf ' %q' "$@" >&2
    printf '\n' >&2
    return 0
  fi
  "$@"
}

p() { printf '%s%s' "$ROOT" "$1"; }

# parse_common consumes the options shared by every script and leaves the
# rest in REST_ARGS.
parse_common() {
  REST_ARGS=()
  while [ $# -gt 0 ]; do
    case "$1" in
      --root) ROOT="${2:?--root needs a value}"; shift 2 ;;
      --prefix) PREFIX="${2:?}"; shift 2 ;;
      --etc) ETC_DIR="${2:?}"; shift 2 ;;
      --data) DATA_DIR="${2:?}"; shift 2 ;;
      --user) SERVICE_USER="${2:?}"; shift 2 ;;
      --listen) LISTEN="${2:?}"; shift 2 ;;
      --no-systemd) USE_SYSTEMD=0; shift ;;
      --no-user) MANAGE_USER=0; shift ;;
      --dry-run) DRY_RUN=1; shift ;;
      *) REST_ARGS+=("$1"); shift ;;
    esac
  done
  case "$PREFIX$ETC_DIR$DATA_DIR" in
    *librenms+grafana*) die "V2 paths must not be inside the V1 deployment" ;;
  esac
  for d in "$PREFIX" "$ETC_DIR" "$DATA_DIR"; do
    case "$d" in
      /*) ;;
      *) die "paths must be absolute: $d" ;;
    esac
  done
}

require_root() {
  if [ -z "$ROOT" ] && [ "$(id -u)" != 0 ]; then
    die "run as root (or use --root for a staging install)"
  fi
}

# as_service runs a command as the service user when installing for real.
as_service() {
  if [ "$MANAGE_USER" = 1 ] && [ "$(id -u)" = 0 ] && id "$SERVICE_USER" >/dev/null 2>&1; then
    run runuser -u "$SERVICE_USER" -- "$@"
  else
    run "$@"
  fi
}

# monitor_cmd runs the installed binary as the service user. A staging
# install (--root) points the binary at the staging data directory.
monitor_cmd() {
  local bin="${MONITOR_BIN:-$(monitor_bin)}"
  if [ -n "$ROOT" ]; then
    MONITOR_DATA_DIR="$(p "$DATA_DIR")" as_service "$bin" "$@"
  else
    as_service "$bin" "$@"
  fi
}

config_path() { p "$ETC_DIR/config.json"; }
current_link() { p "$PREFIX/current"; }
previous_link() { p "$PREFIX/previous"; }
monitor_bin() { printf '%s/bin/monitor' "$(current_link)"; }

current_version() {
  local link
  link="$(current_link)"
  if [ -L "$link" ]; then
    basename "$(readlink "$link")"
  fi
}

# verify_package checks SHA256SUMS of a release package directory.
verify_package() {
  local pkg="$1"
  [ -f "$pkg/SHA256SUMS" ] || die "package has no SHA256SUMS: $pkg"
  ( cd "$pkg" && sha256sum --quiet --strict -c SHA256SUMS ) || die "package checksum verification failed"
  [ -x "$pkg/bin/monitor" ] || die "package has no bin/monitor"
}

package_version() {
  local v
  v="$("$1/bin/monitor" version)"
  case "$v" in
    ''|*/*|*' '*|.*) die "invalid package version: $v" ;;
  esac
  printf '%s' "$v"
}

# switch_link points a symlink at target atomically.
switch_link() {
  local target="$1" link="$2"
  run ln -sfn "$target" "$link.tmp"
  run mv -T "$link.tmp" "$link"
}

systemctl_do() {
  if [ "$USE_SYSTEMD" = 1 ]; then
    run systemctl "$@"
  fi
}

service_active() {
  [ "$USE_SYSTEMD" = 1 ] && systemctl is-active --quiet "$UNIT_NAME"
}

# wait_ready polls /readyz on the loopback listener.
wait_ready() {
  local timeout="${1:-60}" i=0
  if [ "$USE_SYSTEMD" != 1 ] || [ "$DRY_RUN" = 1 ]; then
    return 0
  fi
  command -v curl >/dev/null 2>&1 || { log "curl missing: readiness not checked"; return 0; }
  while [ "$i" -lt "$timeout" ]; do
    if curl -fsS --max-time 3 "http://$LISTEN/readyz" >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
    i=$((i + 1))
  done
  return 1
}

# record appends one line to the deployment log (kept under the data
# directory, never deleted by these scripts).
record() {
  local f
  f="$(p "$DATA_DIR")/deploy.log"
  if [ "$DRY_RUN" = 1 ] || [ ! -d "$(p "$DATA_DIR")" ]; then
    return 0
  fi
  printf '%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >>"$f"
}
