#!/usr/bin/env bash
# Shared deployment library for Monitor V2 (install, upgrade, rollback,
# scrape-profile, uninstall). Keep dependencies limited to standard POSIX/GNU
# coreutils, flock, tar, sha256sum, curl, and optional systemd tools.

ROOT="${ROOT:-}"
PREFIX="${PREFIX:-/opt/monitor-v2}"
ETC_DIR="${ETC_DIR:-/etc/monitor-v2}"
DATA_DIR="${DATA_DIR:-/var/lib/monitor-v2}"
SERVICE_USER="${SERVICE_USER:-monitor-v2}"
UNIT_NAME="${UNIT_NAME:-monitor-v2.service}"
UNIT_DIR="${UNIT_DIR:-/etc/systemd/system}"
LISTEN="${LISTEN:-127.0.0.1:8080}"
PROM_LISTEN="${PROM_LISTEN:-127.0.0.1:19090}"
BLACKBOX_LISTEN="${BLACKBOX_LISTEN:-127.0.0.1:19115}"
SNMP_LISTEN="${SNMP_LISTEN:-127.0.0.1:19116}"
PROM_LISTEN_SET=0
BLACKBOX_LISTEN_SET=0
SNMP_LISTEN_SET=0
DEPLOY_MODE="${DEPLOY_MODE:-}"
USE_SYSTEMD="${USE_SYSTEMD:-1}"
MANAGE_USER="${MANAGE_USER:-1}"
DRY_RUN="${DRY_RUN:-0}"
PKG="${PKG:-}"

LIB_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEPLOY_LOCK_FD=9
# shellcheck disable=SC2034
REST=()
TEMP_PATHS=()

log() {
  printf '[monitor-v2] %s\n' "$*" >&2
}

die() {
  printf '[monitor-v2] ERROR: %s\n' "$*" >&2
  exit 1
}

record() {
  local data_dir
  printf '[monitor-v2] %s\n' "$*"
  data_dir="$(p "$DATA_DIR")"
  if [ "$DRY_RUN" = "0" ] && [ -d "$data_dir" ]; then
    printf '%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >>"${data_dir}/deploy.log"
  fi
}

cleanup_temp_paths() {
  local path
  for path in "${TEMP_PATHS[@]}"; do
    if [ -n "$path" ] && [ -e "$path" ]; then
      rm -rf -- "$path"
    fi
  done
}

register_temp_path() {
  TEMP_PATHS+=("$1")
  trap cleanup_temp_paths EXIT
}

p() {
  local target
  target="$1"
  if [ -z "$ROOT" ]; then
    printf '%s\n' "$target"
  else
    printf '%s/%s\n' "${ROOT%/}" "${target#/}"
  fi
}

parse_common() {
  local d
  REST=()
  while [ $# -gt 0 ]; do
    case "$1" in
      --package|--pkg)
        [ $# -ge 2 ] || die "$1 requires a path argument"
        PKG="$2"
        shift 2
        ;;
      --root)
        [ $# -ge 2 ] || die "$1 requires a directory argument"
        ROOT="$2"
        shift 2
        ;;
      --prefix)
        [ $# -ge 2 ] || die "$1 requires a path argument"
        PREFIX="$2"
        shift 2
        ;;
      --etc|--etc-dir)
        [ $# -ge 2 ] || die "$1 requires a path argument"
        ETC_DIR="$2"
        shift 2
        ;;
      --data|--data-dir)
        [ $# -ge 2 ] || die "$1 requires a path argument"
        DATA_DIR="$2"
        shift 2
        ;;
      --user|--service-user)
        [ $# -ge 2 ] || die "$1 requires a username"
        SERVICE_USER="$2"
        shift 2
        ;;
      --unit)
        [ $# -ge 2 ] || die "$1 requires a systemd unit name"
        UNIT_NAME="$2"
        shift 2
        ;;
      --unit-dir)
        [ $# -ge 2 ] || die "$1 requires a directory path"
        UNIT_DIR="$2"
        shift 2
        ;;
      --listen)
        [ $# -ge 2 ] || die "$1 requires host:port"
        LISTEN="$2"
        shift 2
        ;;
      --prom-listen)
        [ $# -ge 2 ] || die "$1 requires host:port"
        PROM_LISTEN="$2"
        PROM_LISTEN_SET=1
        shift 2
        ;;
      --blackbox-listen)
        [ $# -ge 2 ] || die "$1 requires host:port"
        BLACKBOX_LISTEN="$2"
        BLACKBOX_LISTEN_SET=1
        shift 2
        ;;
      --snmp-listen)
        [ $# -ge 2 ] || die "$1 requires host:port"
        SNMP_LISTEN="$2"
        SNMP_LISTEN_SET=1
        shift 2
        ;;
      --mode)
        [ $# -ge 2 ] || die "$1 requires shadow or standalone"
        case "$2" in
          shadow|standalone) DEPLOY_MODE="$2" ;;
          *) die "invalid --mode: $2 (expected shadow or standalone)" ;;
        esac
        shift 2
        ;;
      --no-systemd)
        USE_SYSTEMD=0
        shift
        ;;
      --no-user)
        MANAGE_USER=0
        shift
        ;;
      --dry-run)
        DRY_RUN=1
        shift
        ;;
      *)
        REST+=("$1")
        shift
        ;;
    esac
  done

  case "${PREFIX}${ETC_DIR}${DATA_DIR}" in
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
  if [ "$DRY_RUN" = "1" ] || [ -n "$ROOT" ] || [ "$(id -u)" -eq 0 ]; then
    return 0
  fi
  die "this command requires root privileges (or --root for staging)"
}

acquire_deploy_lock() {
  if [ "$DRY_RUN" = "1" ]; then
    log "dry-run: acquire deploy lock $(p "$DATA_DIR")/.deploy.lock"
    return 0
  fi
  local lock_dir lock_file
  lock_dir="$(p "$DATA_DIR")"
  mkdir -p "$lock_dir"
  chmod 0700 "$lock_dir"
  lock_file="${lock_dir}/.deploy.lock"
  command -v flock >/dev/null 2>&1 || die "flock command is required for deploy lock"
  exec 9>"$lock_file"
  flock -n "$DEPLOY_LOCK_FD" || die "another install/upgrade/rollback/uninstall holds $lock_file"
}

release_deploy_lock() {
  if [ "$DRY_RUN" = "1" ]; then
    return 0
  fi
  flock -u "$DEPLOY_LOCK_FD" >/dev/null 2>&1 || true
  exec 9>&- || true
}

as_service() {
  if [ "$DRY_RUN" = "1" ]; then
    log "dry-run as ${SERVICE_USER}: $*"
    return 0
  fi
  if [ "$MANAGE_USER" = "1" ] && [ "$(id -u)" -eq 0 ] && id -u "$SERVICE_USER" >/dev/null 2>&1; then
    runuser -u "$SERVICE_USER" -- "$@"
  else
    "$@"
  fi
}

monitor_bin() {
  printf '%s/current/bin/monitor\n' "$(p "$PREFIX")"
}

run_monitor_bin() {
  local bin data_override
  bin="$1"
  data_override="$2"
  shift 2
  if [ -n "$data_override" ]; then
    as_service env "MONITOR_DATA_DIR=${data_override}" "$bin" "$@"
  elif [ -n "$ROOT" ]; then
    as_service env "MONITOR_DATA_DIR=$(p "$DATA_DIR")" "$bin" "$@"
  else
    as_service "$bin" "$@"
  fi
}

monitor_cmd() {
  local bin
  bin="${MONITOR_BIN:-$(monitor_bin)}"
  run_monitor_bin "$bin" "" "$@"
}

resolve_package() {
  if [ -z "$PKG" ] && [ -x "${LIB_DIR}/../bin/monitor" ] && [ -f "${LIB_DIR}/../SHA256SUMS" ]; then
    PKG="$(cd "${LIB_DIR}/.." && pwd)"
  fi
  [ -n "$PKG" ] || die "--package is required"
  if [ -f "$PKG" ]; then
    local stage_dir sub
    stage_dir="$(mktemp -d)"
    register_temp_path "$stage_dir"
    tar -xzf "$PKG" -C "$stage_dir" || die "failed to extract package archive: $PKG"
    if [ -f "${stage_dir}/SHA256SUMS" ]; then
      PKG="$stage_dir"
    else
      sub="$(find "$stage_dir" -mindepth 1 -maxdepth 1 -type d | head -n1 || true)"
      [ -n "$sub" ] && [ -f "${sub}/SHA256SUMS" ] || die "package archive missing SHA256SUMS: $PKG"
      PKG="$sub"
    fi
  fi
}

verify_package() {
  resolve_package
  [ -d "$PKG" ] || die "package directory not found: $PKG"
  [ -f "${PKG}/SHA256SUMS" ] || die "package checksum file missing SHA256SUMS: $PKG"
  if grep -qE '(^|[[:space:]]|/)\.\.(/|$)' "${PKG}/SHA256SUMS"; then
    die "package checksum manifest contains forbidden path traversal"
  fi
  (cd "$PKG" && sha256sum --quiet --strict -c SHA256SUMS >/dev/null) || die "package checksum verification failed: $PKG"
  [ -x "${PKG}/bin/monitor" ] || die "package missing executable bin/monitor: $PKG"
}

package_version() {
  local pkg rel ver
  pkg="$1"
  rel="${pkg}/docs/RELEASE"
  ver=""
  if [ -f "$rel" ]; then
    ver="$(sed -n -e 's/^version=[[:space:]]*//p' -e 's/^Version:[[:space:]]*//p' "$rel" | head -n1 | tr -d '[:space:]')"
  fi
  if [ -z "$ver" ] && [ -x "${pkg}/bin/monitor" ]; then
    ver="$("${pkg}/bin/monitor" version 2>/dev/null | head -n1 | tr -d '[:space:]' || true)"
  fi
  if [ -z "$ver" ] && [ -f "${pkg}/VERSION" ]; then
    ver="$(head -n1 "${pkg}/VERSION" | tr -d '[:space:]')"
  fi
  case "$ver" in
    ''|*/*|*' '*|.*) die "invalid package version: ${ver:-<empty>}" ;;
  esac
  printf '%s\n' "$ver"
}

pkg_has_asset() {
  local pkg relpath candidate
  pkg="$1"
  relpath="$2"
  for candidate in \
    "${pkg}/deploy/v2/${relpath}" \
    "${pkg}/deploy/${relpath}" \
    "${pkg}/${relpath}"; do
    if [ -e "$candidate" ]; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done
  return 1
}

pkg_asset() {
  local found
  found="$(pkg_has_asset "$1" "$2" || true)"
  [ -n "$found" ] || die "package missing asset: $2"
  printf '%s\n' "$found"
}

has_standalone_binaries() {
  local rel_dir
  rel_dir="$1"
  [ -x "${rel_dir}/bin/monitor" ] &&
    [ -x "${rel_dir}/bin/prometheus" ] &&
    [ -x "${rel_dir}/bin/blackbox_exporter" ] &&
    [ -x "${rel_dir}/bin/snmp_exporter" ]
}

switch_link() {
  local target link tmp_link
  target="$1"
  link="$2"
  tmp_link="${link}.tmp.$$"
  if [ "$DRY_RUN" = "1" ]; then
    record "dry-run: ln -sfn $target $link"
    return 0
  fi
  ln -sfn -- "$target" "$tmp_link"
  mv -Tf -- "$tmp_link" "$link"
}

systemctl_do() {
  if [ "$DRY_RUN" = "1" ]; then
    log "dry-run: systemctl $*"
    return 0
  fi
  if [ "$USE_SYSTEMD" = "0" ]; then
    log "systemd disabled (--no-systemd): skipped systemctl $*"
    return 0
  fi
  systemctl "$@"
}

service_active() {
  [ "$USE_SYSTEMD" = "1" ] && [ "$DRY_RUN" = "0" ] && systemctl is-active --quiet "$UNIT_NAME"
}

config_path() {
  printf '%s/config.json\n' "$(p "$ETC_DIR")"
}

json_string_field() {
  local file key match
  file="$1"
  key="$2"
  [ -f "$file" ] || return 1
  match="$(grep -o "\"${key}\"[[:space:]]*:[[:space:]]*\"[^\"]*\"" "$file" | head -n1 || true)"
  [ -n "$match" ] || return 1
  printf '%s\n' "$match" | sed -n 's/.*:[[:space:]]*"\([^"]*\)"/\1/p'
}

json_bool_field() {
  local file key match
  file="$1"
  key="$2"
  [ -f "$file" ] || return 1
  match="$(grep -o "\"${key}\"[[:space:]]*:[[:space:]]*\(true\|false\)" "$file" | head -n1 || true)"
  [ -n "$match" ] || return 1
  printf '%s\n' "$match" | sed -n 's/.*:[[:space:]]*\(true\|false\)/\1/p'
}

json_str_from_text() {
  local text key match
  text="$1"
  key="$2"
  match="$(printf '%s\n' "$text" | grep -o "\"${key}\"[[:space:]]*:[[:space:]]*\"[^\"]*\"" | head -n1 || true)"
  [ -n "$match" ] || return 1
  printf '%s\n' "$match" | sed -n 's/.*:[[:space:]]*"\([^"]*\)"/\1/p'
}

json_int_from_text() {
  local text key match
  text="$1"
  key="$2"
  match="$(printf '%s\n' "$text" | grep -o "\"${key}\"[[:space:]]*:[[:space:]]*[0-9][0-9]*" | head -n1 || true)"
  [ -n "$match" ] || return 1
  printf '%s\n' "$match" | sed -n 's/.*:[[:space:]]*\([0-9][0-9]*\)/\1/p'
}

json_bool_from_text() {
  local text key match
  text="$1"
  key="$2"
  match="$(printf '%s\n' "$text" | grep -o "\"${key}\"[[:space:]]*:[[:space:]]*\(true\|false\)" | head -n1 || true)"
  [ -n "$match" ] || return 1
  printf '%s\n' "$match" | sed -n 's/.*:[[:space:]]*\(true\|false\)/\1/p'
}

unit_listen_addr() {
  local unit_file
  unit_file="$1"
  [ -f "$unit_file" ] || return 1
  sed -n 's/.*--web\.listen-address=\([^[:space:]]*\).*/\1/p' "$unit_file" | head -n1
}

load_installed_listens() {
  local cfg prom_cfg unit_dir val
  cfg="$(config_path)"
  unit_dir="$(p "$UNIT_DIR")"

  if [ "$PROM_LISTEN_SET" = "0" ]; then
    if [ -f "$cfg" ]; then
      prom_cfg="$(json_string_field "$cfg" "prometheus_url" || true)"
      if [ -n "$prom_cfg" ]; then
        prom_cfg="${prom_cfg#http://}"
        prom_cfg="${prom_cfg#https://}"
        prom_cfg="${prom_cfg%%/*}"
        if [ -n "$prom_cfg" ]; then
          PROM_LISTEN="$prom_cfg"
        fi
      fi
    fi
    val="$(unit_listen_addr "${unit_dir}/monitor-v2-prometheus.service" || true)"
    if [ -n "$val" ]; then
      PROM_LISTEN="$val"
    fi
  fi

  if [ "$BLACKBOX_LISTEN_SET" = "0" ]; then
    val="$(unit_listen_addr "${unit_dir}/monitor-v2-blackbox.service" || true)"
    if [ -n "$val" ]; then
      BLACKBOX_LISTEN="$val"
    fi
  fi

  if [ "$SNMP_LISTEN_SET" = "0" ]; then
    val="$(unit_listen_addr "${unit_dir}/monitor-v2-snmp-exporter.service" || true)"
    if [ -n "$val" ]; then
      SNMP_LISTEN="$val"
    fi
  fi
}

effective_listen() {
  local cfg parsed
  cfg="$(config_path)"
  if [ -f "$cfg" ]; then
    parsed="$(json_string_field "$cfg" "listen" || true)"
    if [ -n "$parsed" ]; then
      printf '%s\n' "$parsed"
      return 0
    fi
  fi
  printf '%s\n' "$LISTEN"
}

effective_prom_listen() {
  local cfg parsed
  cfg="$(config_path)"
  if [ -f "$cfg" ]; then
    parsed="$(json_string_field "$cfg" "prometheus_url" || true)"
    if [ -n "$parsed" ]; then
      parsed="${parsed#http://}"
      parsed="${parsed#https://}"
      parsed="${parsed%%/*}"
      if [ -n "$parsed" ]; then
        printf '%s\n' "$parsed"
        return 0
      fi
    fi
  fi
  printf '%s\n' "$PROM_LISTEN"
}

installed_deploy_mode() {
  local cfg mode shadow
  cfg="$(config_path)"
  if [ -f "$cfg" ]; then
    mode="$(json_string_field "$cfg" "deploy_mode" || true)"
    if [ "$mode" = "standalone" ] || [ "$mode" = "shadow" ]; then
      printf '%s\n' "$mode"
      return 0
    fi
    shadow="$(json_bool_field "$cfg" "shadow_mode" || true)"
    if [ "$shadow" = "false" ]; then
      printf 'standalone\n'
      return 0
    fi
    printf 'shadow\n'
    return 0
  fi
  if [ -f "$(p "$ETC_DIR")/prometheus/prometheus.yml" ] || [ -f "$(p "$UNIT_DIR")/monitor-v2-prometheus.service" ]; then
    printf 'standalone\n'
  else
    printf 'shadow\n'
  fi
}

# READINESS records whether readiness was actually verified. Without systemd
# the scripts do not start the services, so readiness is NOT VERIFIED and is
# recorded as such instead of being reported as passed.
# shellcheck disable=SC2034 # read by the sourcing scripts
READINESS="verified"

wait_http_url() {
  local url timeout deadline now code
  url="$1"
  timeout="${2:-60}"
  if [ "$DRY_RUN" = "1" ]; then
    return 0
  fi
  if [ "$USE_SYSTEMD" = "0" ]; then
    # shellcheck disable=SC2034
    READINESS="not_verified"
    log "readiness NOT VERIFIED for ${url}: --no-systemd, services were not started by this script"
    return 0
  fi
  command -v curl >/dev/null 2>&1 || die "curl is required to verify readiness of $url"
  deadline=$(( $(date +%s) + timeout ))
  while :; do
    code="$(curl -sS -o /dev/null -w '%{http_code}' --max-time 2 "$url" || true)"
    if [ "$code" = "200" ]; then
      return 0
    fi
    now="$(date +%s)"
    if [ "$now" -ge "$deadline" ]; then
      die "timed out waiting for HTTP 200 at $url (last code=$code)"
    fi
    sleep 1
  done
}

wait_ready() {
  local timeout addr
  timeout="${1:-60}"
  addr="$(effective_listen)"
  wait_http_url "http://${addr}/readyz" "$timeout"
}

schema_check_ro() {
  local bin cfg allow_missing data_override out compatible args
  bin="$1"
  cfg="$2"
  allow_missing="${3:-0}"
  data_override="${4:-}"
  [ -x "$bin" ] || die "monitor binary missing or not executable: $bin"
  args=(schema-check -config "$cfg")
  if [ "$allow_missing" = "1" ]; then
    args+=(-allow-missing)
  fi
  out="$(run_monitor_bin "$bin" "$data_override" "${args[@]}" 2>&1)" || {
    log "schema-check failed for ${bin}: ${out}"
    return 1
  }
  compatible="$(json_bool_from_text "$out" "compatible" || true)"
  if [ "$compatible" != "true" ]; then
    log "schema-check reported incompatible schema for ${bin}: ${out}"
    return 1
  fi
  printf '%s\n' "$out"
}

schema_version_ro() {
  local bin cfg allow_missing data_override out ver
  bin="$1"
  cfg="$2"
  allow_missing="${3:-0}"
  data_override="${4:-}"
  out="$(schema_check_ro "$bin" "$cfg" "$allow_missing" "$data_override")" || return 1
  ver="$(json_int_from_text "$out" "schema_version" || true)"
  [ -n "$ver" ] || die "schema-check output missing schema_version: $out"
  printf '%s\n' "$ver"
}

sed_escape() {
  printf '%s' "$1" | sed 's/[&|\\]/\\&/g'
}

render_template() {
  local src dst esc_prefix esc_etc esc_data esc_user esc_listen esc_prom esc_bb esc_snmp esc_targets
  src="$1"
  dst="$2"
  esc_prefix="$(sed_escape "$(p "$PREFIX")")"
  esc_etc="$(sed_escape "$(p "$ETC_DIR")")"
  esc_data="$(sed_escape "$(p "$DATA_DIR")")"
  esc_user="$(sed_escape "$SERVICE_USER")"
  esc_listen="$(sed_escape "$LISTEN")"
  esc_prom="$(sed_escape "$PROM_LISTEN")"
  esc_bb="$(sed_escape "$BLACKBOX_LISTEN")"
  esc_snmp="$(sed_escape "$SNMP_LISTEN")"
  esc_targets="$(sed_escape "$(p "$DATA_DIR")/targets")"
  sed \
    -e "s|@PREFIX@|${esc_prefix}|g" \
    -e "s|@ETC@|${esc_etc}|g" \
    -e "s|@DATA@|${esc_data}|g" \
    -e "s|@TARGETS@|${esc_targets}|g" \
    -e "s|@USER@|${esc_user}|g" \
    -e "s|@LISTEN@|${esc_listen}|g" \
    -e "s|@PROM_LISTEN@|${esc_prom}|g" \
    -e "s|@BLACKBOX_LISTEN@|${esc_bb}|g" \
    -e "s|@SNMP_LISTEN@|${esc_snmp}|g" \
    "$src" >"$dst"
}

# ---------------------------------------------------------------------------
# Deploy state: interruption journal, schema registry and config snapshots.
# Everything lives under DATA_DIR/deploy-state (0700) and survives upgrades.

state_dir() {
  printf '%s/deploy-state\n' "$(p "$DATA_DIR")"
}

journal_file() {
  printf '%s/inflight\n' "$(state_dir)"
}

# journal_begin OP KEY=VALUE... records an operation that changes the running
# system. It is removed only when the operation finishes (successfully or
# with a completed automatic recovery); an interrupted operation leaves it,
# and the next run refuses to continue until it is recovered.
journal_begin() {
  local op dir
  op="$1"
  shift
  [ "$DRY_RUN" = "1" ] && return 0
  dir="$(state_dir)"
  install -d -m 0700 "$dir"
  {
    printf 'op=%s\n' "$op"
    printf 'started=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    printf 'pid=%s\n' "$$"
    printf '%s\n' "$@"
    printf 'phase=started\n'
  } >"$(journal_file).tmp"
  mv -f -- "$(journal_file).tmp" "$(journal_file)"
}

journal_phase() {
  [ "$DRY_RUN" = "1" ] && return 0
  [ -f "$(journal_file)" ] || return 0
  printf 'phase=%s\n' "$1" >>"$(journal_file)"
  record "journal phase=$1"
  # Fault injection for the interruption tests: the operation dies exactly
  # as a power loss or kill -9 at this phase would leave it.
  if [ -n "${MONITOR_V2_DEPLOY_KILL_AT:-}" ] && [ "${MONITOR_V2_DEPLOY_KILL_AT}" = "$1" ]; then
    kill -9 "$$"
  fi
}

journal_end() {
  [ "$DRY_RUN" = "1" ] && return 0
  rm -f -- "$(journal_file)"
}

journal_get() {
  local key
  key="$1"
  [ -f "$(journal_file)" ] || return 1
  sed -n "s/^${key}=//p" "$(journal_file)" | tail -n1
}

# check_journal OP: refuses when an earlier operation was interrupted, unless
# OP is allowed to resume it (install resumes install; rollback is the
# recovery path for everything).
check_journal() {
  local op prev phase
  op="$1"
  [ -f "$(journal_file)" ] || return 0
  prev="$(journal_get op || true)"
  phase="$(journal_get phase || true)"
  if [ "$op" = "rollback" ] || { [ "$op" = "install" ] && [ "$prev" = "install" ]; }; then
    log "resuming after interrupted ${prev} (phase=${phase})"
    return 0
  fi
  log "an earlier ${prev} was interrupted at phase=${phase}:"
  sed 's/^/[monitor-v2]   /' "$(journal_file)" >&2
  die "recover first: rollback.sh --level program --to <old release>, or rollback.sh --level data --backup <backup> --with-program --to <old release> (both clear the journal on success)"
}

registry_file() {
  printf '%s/schema-registry\n' "$(state_dir)"
}

# registry_set VERSION SCHEMA remembers the highest schema a release runs on.
registry_set() {
  local ver schema f
  ver="$1"
  schema="$2"
  [ "$DRY_RUN" = "1" ] && return 0
  install -d -m 0700 "$(state_dir)"
  f="$(registry_file)"
  touch "$f"
  grep -v "^${ver} " "$f" >"${f}.tmp" || true
  printf '%s %s\n' "$ver" "$schema" >>"${f}.tmp"
  mv -f -- "${f}.tmp" "$f"
}

registry_get() {
  local f
  f="$(registry_file)"
  [ -f "$f" ] || return 1
  awk -v v="$1" '$1 == v { print $2 }' "$f" | tail -n1
}

# release_max_schema REL prints the newest schema the release's program can
# open: its own schema-check, else the release metadata, else the registry.
# Unknown is an error: callers refuse instead of guessing.
release_max_schema() {
  local rel out v
  rel="$1"
  # Probe the program against a database path that does not exist: no file
  # is created and only binary_schema is of interest.
  out="$(MONITOR_DATA_DIR="$(state_dir)/.probe-absent-$$" "${rel}/bin/monitor" schema-check -allow-missing 2>/dev/null || true)"
  v="$(json_int_from_text "$out" "binary_schema" || true)"
  if [ -z "$v" ] && [ -f "${rel}/docs/RELEASE" ]; then
    v="$(sed -n 's/^schema\(_version\)\{0,1\}=\([0-9][0-9]*\)$/\2/p' "${rel}/docs/RELEASE" | head -n1)"
  fi
  if [ -z "$v" ]; then
    v="$(registry_get "$(basename "$rel")" || true)"
  fi
  [ -n "$v" ] || return 1
  printf '%s\n' "$v"
}

# sqlite_header_user_version FILE reads PRAGMA user_version from the database
# header without opening it (offset 60, big-endian). Only valid when no WAL
# holds newer pages: a non-empty -wal file makes it unknown.
sqlite_header_user_version() {
  local db wal
  db="$1"
  wal="${db}-wal"
  [ -f "$db" ] || return 1
  if [ -s "$wal" ]; then
    return 1
  fi
  od -An -tu1 -j60 -N4 "$db" | awk 'NF == 4 { print $1 * 16777216 + $2 * 65536 + $3 * 256 + $4 }'
}

# db_schema_version CFG [DATA_OVERRIDE] [BIN...] prints the schema of the
# database read-only: through the first given binary that has schema-check,
# else from the file header. Never runs migrate.
db_schema_version() {
  local cfg data_override bin out v dbfile
  cfg="$1"
  data_override="$2"
  shift 2
  for bin in "$@"; do
    [ -x "$bin" ] || continue
    out="$(run_monitor_bin "$bin" "$data_override" schema-check -config "$cfg" 2>/dev/null || true)"
    v="$(json_int_from_text "$out" "schema_version" || true)"
    if [ -n "$v" ]; then
      printf '%s\n' "$v"
      return 0
    fi
  done
  if [ -n "$data_override" ]; then
    dbfile="${data_override}/monitor.db"
  else
    dbfile="$(p "$DATA_DIR")/monitor.db"
  fi
  sqlite_header_user_version "$dbfile"
}

# snapshot_etc VERSION copies the configuration a release runs with, so a
# rollback to that release restores it (an older program may reject newer
# config fields). SNMP credentials are not copied.
snapshot_etc() {
  local ver etc dst f
  ver="$1"
  [ "$DRY_RUN" = "1" ] && return 0
  etc="$(p "$ETC_DIR")"
  dst="$(state_dir)/etc-${ver}"
  install -d -m 0700 "$(state_dir)"
  rm -rf -- "${dst}.tmp"
  install -d -m 0700 "${dst}.tmp"
  for f in config.json monitor.json infra.json v2-scrape.env prometheus/prometheus.yml prometheus/monitor-v2.rules.yml \
    blackbox/config.yml snmp/upstream.yml snmp/modules.yml; do
    if [ -f "${etc}/${f}" ]; then
      install -d -m 0700 "$(dirname "${dst}.tmp/${f}")"
      cp -p -- "${etc}/${f}" "${dst}.tmp/${f}"
    fi
  done
  rm -rf -- "$dst"
  mv -T -- "${dst}.tmp" "$dst"
}

has_etc_snapshot() {
  [ -f "$(state_dir)/etc-${1}/config.json" ]
}

# restore_etc VERSION puts the snapshot of VERSION back (the current files
# were snapshotted under the current version first by the caller).
restore_etc() {
  local ver etc src f
  ver="$1"
  [ "$DRY_RUN" = "1" ] && return 0
  etc="$(p "$ETC_DIR")"
  src="$(state_dir)/etc-${ver}"
  (cd "$src" && find . -type f) | while IFS= read -r f; do
    f="${f#./}"
    install -d "$(dirname "${etc}/${f}")"
    cp -p -- "${src}/${f}" "${etc}/${f}.restore.$$"
    mv -f -- "${etc}/${f}.restore.$$" "${etc}/${f}"
  done
}
