#!/usr/bin/env bash
# Monitor V2 safe uninstall (V2.0-E E2).
#
#   sudo ./deploy/uninstall.sh                 # program only; data and config kept
#   sudo ./deploy/uninstall.sh --purge-data --backup DIR --confirm-host HOSTNAME
#
# By default only the service and the program releases are removed; the
# configuration, the database, keys, backups, archives and logs stay. A
# purge needs a backup that verifies with the installed binary and the
# host name typed back; the backup keys are copied next to the backup
# first. It never touches the V1 stack.

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source-path=SCRIPTDIR source=lib.sh
. "$HERE/lib.sh"

parse_common "$@"
PURGE=0
BACKUP=""
CONFIRM=""
set -- "${REST_ARGS[@]+"${REST_ARGS[@]}"}"
while [ $# -gt 0 ]; do
  case "$1" in
    --purge-data) PURGE=1; shift ;;
    --backup) BACKUP="${2:?}"; shift 2 ;;
    --confirm-host) CONFIRM="${2:?}"; shift 2 ;;
    *) die "unknown option: $1" ;;
  esac
done
require_root
CONFIG="$(config_path)"

if [ "$PURGE" = 1 ]; then
  [ "$CONFIRM" = "$(hostname)" ] || die "--purge-data needs --confirm-host $(hostname)"
  [ -n "$BACKUP" ] || die "--purge-data needs --backup DIR (a verified backup kept outside $DATA_DIR)"
  case "$(cd "$BACKUP" && pwd)/" in
    "$(p "$DATA_DIR")"/*) die "the backup must be kept outside the data directory" ;;
  esac
  [ -x "$(monitor_bin)" ] || die "the installed binary is needed to verify the backup"
  monitor_cmd backup-verify -config "$CONFIG" -dir "$BACKUP" >/dev/null || die "backup verification failed; nothing removed"
  # The backup is useless without its keys: they are copied next to it
  # (0700) before anything is removed.
  KEYS_COPY="${BACKUP%/}.keys"
  [ ! -e "$KEYS_COPY" ] || die "$KEYS_COPY already exists"
  run cp -a "$(p "$DATA_DIR")/keys" "$KEYS_COPY"
  run chmod 0700 "$KEYS_COPY"
fi

systemctl_do disable --now "$UNIT_NAME" || true
unit="$(p "$UNIT_DIR/$UNIT_NAME")"
if [ -e "$unit" ]; then run rm -f "$unit"; fi
systemctl_do daemon-reload || true
record "uninstall program (purge=$PURGE)"
if [ -d "$(p "$PREFIX")" ]; then run rm -rf --one-file-system "$(p "$PREFIX")"; fi
if [ "$PURGE" = 1 ]; then
  run rm -rf --one-file-system "$(p "$DATA_DIR")" "$(p "$ETC_DIR")"
  log "removed program, configuration and data (backup kept at $BACKUP, its keys at $KEYS_COPY)"
else
  log "removed the program; kept $ETC_DIR and $DATA_DIR (history is never removed by default)"
fi
