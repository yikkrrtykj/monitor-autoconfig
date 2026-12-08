#!/usr/bin/env bash
# Monitor V2 offline upgrade (V2.0-E E2).
#
#   sudo ./deploy/upgrade.sh [common options]
#
# Run from the NEW extracted release package. Steps: verify the package,
# take an authenticated backup with the running version, install the new
# release next to the old one, stop, migrate, start, check readiness.
# If the new version fails before it changed the schema, the program is
# rolled back automatically. A failure after a schema change is never
# "fixed" by restoring data automatically: the service stays stopped and
# the exact data-rollback command is printed (Owner decision). History is
# never deleted.

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source-path=SCRIPTDIR source=lib.sh
. "$HERE/lib.sh"

PKG="$(cd "$HERE/.." && pwd)"
parse_common "$@"
[ ${#REST_ARGS[@]} -eq 0 ] || die "unknown option: ${REST_ARGS[0]}"
require_root

verify_package "$PKG"
NEW="$(package_version "$PKG")"
OLD="$(current_version)"
[ -n "$OLD" ] || die "Monitor V2 is not installed; use deploy/install.sh"
if [ "$OLD" = "$NEW" ]; then
  log "already at $NEW; nothing to do"
  exit 0
fi
CONFIG="$(config_path)"
RELEASE="$(p "$PREFIX/releases/$NEW")"
[ ! -e "$RELEASE" ] || cmp -s "$RELEASE/SHA256SUMS" "$PKG/SHA256SUMS" || die "release $NEW exists with different content"

schema_of() {
  # migrate is idempotent and prints the schema it leaves the database at.
  monitor_cmd migrate -config "$CONFIG" | sed -n 's/^schema_version=//p'
}

log "upgrading Monitor V2 $OLD -> $NEW"
# 1. Authenticated backup with the running version (online, consistent).
BACKUP_JSON="$(monitor_cmd backup-create -config "$CONFIG")" || die "pre-upgrade backup failed; nothing changed"
BACKUP_DIR="$(printf '%s' "$BACKUP_JSON" | sed -n 's/.*"path":"\([^"]*\)".*/\1/p')"
[ -n "$BACKUP_DIR" ] || [ "$DRY_RUN" = 1 ] || die "could not read the backup path"
record "upgrade-start $OLD -> $NEW backup=$BACKUP_DIR"
log "backup: $BACKUP_DIR"

# 2. Install the new release beside the old one.
if [ ! -e "$RELEASE" ]; then
  run mkdir -p "$RELEASE.tmp"
  run cp -a "$PKG/." "$RELEASE.tmp/"
  run chmod -R go-w "$RELEASE.tmp"
  run mv -T "$RELEASE.tmp" "$RELEASE"
fi

# 3. Stop, record the schema, switch, migrate, start.
systemctl_do stop "$UNIT_NAME"
OLD_SCHEMA="$(schema_of)"
switch_link "releases/$OLD" "$(previous_link)"
switch_link "releases/$NEW" "$(current_link)"
if NEW_SCHEMA="$(schema_of)" && systemctl_do start "$UNIT_NAME" && wait_ready 90; then
  record "upgrade-done $OLD -> $NEW schema $OLD_SCHEMA -> $NEW_SCHEMA"
  log "upgraded to $NEW (schema $OLD_SCHEMA -> $NEW_SCHEMA); previous release kept for program rollback"
  exit 0
fi

# 4. Failure handling.
systemctl_do stop "$UNIT_NAME" || true
switch_link "releases/$OLD" "$(current_link)"
NOW_SCHEMA="$(schema_of 2>/dev/null || true)"
if [ -n "$NOW_SCHEMA" ] && [ "$NOW_SCHEMA" = "$OLD_SCHEMA" ]; then
  systemctl_do start "$UNIT_NAME" || true
  record "upgrade-failed $OLD -> $NEW program-rolled-back"
  die "upgrade to $NEW failed; program rolled back to $OLD (schema unchanged at $OLD_SCHEMA)"
fi
record "upgrade-failed $OLD -> $NEW schema-changed service-stopped backup=$BACKUP_DIR"
log "the new version changed the schema; $OLD cannot open it. The service is stopped."
log "data rollback (Owner decision):"
log "  sudo $PREFIX/releases/$OLD/deploy/rollback.sh --level data --backup $BACKUP_DIR"
die "upgrade to $NEW failed after a schema change"
