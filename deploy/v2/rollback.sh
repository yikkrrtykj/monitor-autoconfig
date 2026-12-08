#!/usr/bin/env bash
# Monitor V2 tiered rollback (V2.0-E E2; MIGRATION-ROLLBACK, Roadmap 8.2).
#
#   Program rollback (database kept as is):
#     sudo ./deploy/rollback.sh --level program
#   Data rollback (restore an authenticated backup, then optionally the
#   program that wrote it):
#     sudo ./deploy/rollback.sh --level data --backup DIR [--with-program]
#
# A program rollback is refused when the previous release cannot open the
# current schema. A data rollback verifies the backup, restores it to an
# isolated path, moves the current database aside (kept, never deleted)
# and promotes the restored copy. Nothing touches the V1 stack.

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source-path=SCRIPTDIR source=lib.sh
. "$HERE/lib.sh"

parse_common "$@"
LEVEL=""
BACKUP=""
WITH_PROGRAM=0
set -- "${REST_ARGS[@]+"${REST_ARGS[@]}"}"
while [ $# -gt 0 ]; do
  case "$1" in
    --level) LEVEL="${2:?}"; shift 2 ;;
    --backup) BACKUP="${2:?}"; shift 2 ;;
    --with-program) WITH_PROGRAM=1; shift ;;
    *) die "unknown option: $1" ;;
  esac
done
require_root
CONFIG="$(config_path)"
CUR="$(current_version)"
[ -n "$CUR" ] || die "Monitor V2 is not installed"
PREV=""
if [ -L "$(previous_link)" ]; then PREV="$(basename "$(readlink "$(previous_link)")")"; fi

program_rollback() {
  [ -n "$PREV" ] || die "no previous release recorded"
  [ -x "$(p "$PREFIX/releases/$PREV/bin/monitor")" ] || die "previous release $PREV is missing"
  # The previous binary refuses a schema newer than it knows.
  if ! MONITOR_BIN="$(p "$PREFIX/releases/$PREV/bin/monitor")" monitor_cmd migrate -config "$CONFIG" >/dev/null; then
    die "release $PREV cannot open the current database (schema is newer); use --level data --backup DIR --with-program"
  fi
  switch_link "releases/$CUR" "$(previous_link)"
  switch_link "releases/$PREV" "$(current_link)"
  record "rollback-program $CUR -> $PREV"
  log "program rolled back $CUR -> $PREV"
}

data_rollback() {
  [ -n "$BACKUP" ] || die "--backup DIR is required for a data rollback"
  [ -d "$BACKUP" ] || die "backup directory not found: $BACKUP"
  local bin
  bin="$(p "$PREFIX/current/bin/monitor")"
  if [ "$WITH_PROGRAM" = 1 ]; then
    [ -n "$PREV" ] || die "no previous release recorded"
    bin="$(p "$PREFIX/releases/$PREV/bin/monitor")"
  fi
  local ts data stage aside
  ts="$(date -u +%Y%m%dT%H%M%SZ)"
  data="$(p "$DATA_DIR")"
  stage="$data.restore-$ts"
  aside="$data/pre-rollback-$ts"
  MONITOR_BIN="$bin" monitor_cmd backup-verify -config "$CONFIG" -dir "$BACKUP" >/dev/null || die "backup verification failed; nothing changed"
  run install -d -m 0700 "$stage"
  if [ "$MANAGE_USER" = 1 ] && [ "$(id -u)" = 0 ]; then run chown "$SERVICE_USER:$SERVICE_USER" "$stage"; fi
  MONITOR_BIN="$bin" monitor_cmd backup-restore -config "$CONFIG" -dir "$BACKUP" -target "$stage/monitor.db" >/dev/null || die "restore to $stage failed; nothing changed"
  # Promote: the current database is moved aside, never deleted.
  run install -d -m 0700 "$aside"
  local f
  for f in monitor.db monitor.db-wal monitor.db-shm; do
    if [ -e "$data/$f" ]; then run mv "$data/$f" "$aside/$f"; fi
  done
  run mv "$stage/monitor.db" "$data/monitor.db"
  run rmdir "$stage"
  if [ "$MANAGE_USER" = 1 ] && [ "$(id -u)" = 0 ]; then run chown "$SERVICE_USER:$SERVICE_USER" "$data/monitor.db"; fi
  record "rollback-data backup=$BACKUP previous-database=$aside"
  log "data restored from $BACKUP; previous database kept in $aside"
  if [ "$WITH_PROGRAM" = 1 ]; then
    switch_link "releases/$CUR" "$(previous_link)"
    switch_link "releases/$PREV" "$(current_link)"
    record "rollback-program $CUR -> $PREV"
    log "program rolled back $CUR -> $PREV"
  fi
}

systemctl_do stop "$UNIT_NAME"
case "$LEVEL" in
  program) program_rollback ;;
  data) data_rollback ;;
  *) die "--level program|data is required" ;;
esac
systemctl_do start "$UNIT_NAME"
wait_ready 90 || die "service did not become ready after rollback; see journalctl -u $UNIT_NAME"
