#!/usr/bin/env bash
# Monitor V2 offline install (V2.0-E E1/E2).
#
#   sudo ./deploy/install.sh [--prefix /opt/monitor-v2] [--etc /etc/monitor-v2]
#        [--data /var/lib/monitor-v2] [--listen 127.0.0.1:8080] [--dry-run]
#
# Run from an extracted release package (bin/, deploy/, docs/, SHA256SUMS).
# No network access. Idempotent: an existing configuration, data directory
# and the same release are kept; history is never removed. A new install
# starts in shadow mode (no notification ever leaves the host) and never
# touches the V1 stack.

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source-path=SCRIPTDIR source=lib.sh
. "$HERE/lib.sh"

PKG="$(cd "$HERE/.." && pwd)"
parse_common "$@"
[ ${#REST_ARGS[@]} -eq 0 ] || die "unknown option: ${REST_ARGS[0]}"
require_root

verify_package "$PKG"
VERSION="$(package_version "$PKG")"
RELEASE="$(p "$PREFIX/releases/$VERSION")"
log "installing Monitor V2 $VERSION"

if [ "$MANAGE_USER" = 1 ] && ! id "$SERVICE_USER" >/dev/null 2>&1; then
  run useradd --system --home-dir "$DATA_DIR" --no-create-home --shell /usr/sbin/nologin "$SERVICE_USER"
fi

run install -d -m 0755 "$(p "$PREFIX")" "$(p "$PREFIX/releases")"
run install -d -m 0750 "$(p "$ETC_DIR")"
run install -d -m 0700 "$(p "$DATA_DIR")"
if [ "$MANAGE_USER" = 1 ] && [ "$(id -u)" = 0 ]; then
  run chown "$SERVICE_USER:$SERVICE_USER" "$(p "$DATA_DIR")"
  run chgrp "$SERVICE_USER" "$(p "$ETC_DIR")"
fi

# install_release copies the package into releases/<version> (once).
install_release() {
  if [ -d "$RELEASE" ]; then
    if ! ( cd "$RELEASE" && sha256sum --quiet --strict -c SHA256SUMS ) >/dev/null 2>&1 ||
       ! cmp -s "$RELEASE/SHA256SUMS" "$PKG/SHA256SUMS"; then
      die "release $VERSION is installed with different content; refusing to overwrite"
    fi
    log "release $VERSION already installed"
    return 0
  fi
  run mkdir -p "$RELEASE.tmp"
  run cp -a "$PKG/." "$RELEASE.tmp/"
  run chmod -R go-w "$RELEASE.tmp"
  run mv -T "$RELEASE.tmp" "$RELEASE"
}
install_release

CONFIG="$(config_path)"
if [ -e "$CONFIG" ]; then
  log "keeping existing configuration $CONFIG"
else
  tmp="$CONFIG.tmp"
  if [ "$DRY_RUN" = 1 ]; then
    log "[dry-run] write $CONFIG (shadow_mode true, listen $LISTEN)"
  else
    sed -e "s#\"127.0.0.1:8080\"#\"$LISTEN\"#" -e "s#\"/var/lib/monitor-v2\"#\"$DATA_DIR\"#" \
      "$PKG/deploy/config.example.json" >"$tmp"
    chmod 0640 "$tmp"
    if [ "$MANAGE_USER" = 1 ] && [ "$(id -u)" = 0 ]; then chgrp "$SERVICE_USER" "$tmp"; fi
    mv -T "$tmp" "$CONFIG"
  fi
fi
# The V2 Prometheus scrape profile (player 2 s) is installed for an
# explicit apply after cut-over; V1 keeps its 5 s default until then.
SCRAPE="$(p "$ETC_DIR/v2-scrape.env")"
if [ ! -e "$SCRAPE" ]; then
  run install -m 0644 "$PKG/deploy/prometheus/v2-scrape.env.example" "$SCRAPE"
fi

first=0
[ -n "$(current_version)" ] || first=1
if [ "$first" = 1 ]; then
  switch_link "releases/$VERSION" "$(current_link)"
elif [ "$(current_version)" != "$VERSION" ]; then
  die "Monitor V2 $(current_version) is installed; use deploy/upgrade.sh for $VERSION"
fi

# Migrate only when the service is not running (the server owns the
# database while it runs).
if ! service_active; then
  monitor_cmd migrate -config "$CONFIG"
fi

if [ "$USE_SYSTEMD" = 1 ]; then
  unit="$(p "$UNIT_DIR/$UNIT_NAME")"
  if [ "$DRY_RUN" = 1 ]; then
    log "[dry-run] write $unit"
  else
    sed -e "s#@USER@#$SERVICE_USER#g" -e "s#@PREFIX@#$PREFIX#g" -e "s#@ETC@#$ETC_DIR#g" -e "s#@DATA@#$DATA_DIR#g" \
      "$PKG/deploy/systemd/monitor-v2.service" >"$unit.tmp"
    chmod 0644 "$unit.tmp"
    mv -T "$unit.tmp" "$unit"
  fi
  systemctl_do daemon-reload
  systemctl_do enable --now "$UNIT_NAME"
  wait_ready 60 || die "service did not become ready; see journalctl -u $UNIT_NAME"
fi
record "install $VERSION"
log "installed $VERSION (shadow mode unless the configuration says otherwise)"
log "next: $(monitor_bin | sed "s#^$ROOT##") user-create -config $ETC_DIR/config.json -username <admin> (then user-grant -role admin)"
