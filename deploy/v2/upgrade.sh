#!/usr/bin/env bash
set -euo pipefail

# shellcheck source-path=SCRIPTDIR
# shellcheck source=lib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"

copy_release_dir() {
  local rel_base new_ver rel_dir tmp_dir
  new_ver="$1"
  rel_base="$(p "$PREFIX")/releases"
  rel_dir="${rel_base}/${new_ver}"
  if [ -d "$rel_dir" ]; then
    if ! (cd "$rel_dir" && sha256sum --quiet --strict -c SHA256SUMS >/dev/null 2>&1) ||
       ! cmp -s "${rel_dir}/SHA256SUMS" "${PKG}/SHA256SUMS"; then
      die "release ${new_ver} already exists with different content"
    fi
    printf '%s\n' "$rel_dir"
    return 0
  fi
  if [ "$DRY_RUN" = "1" ]; then
    record "dry-run: stage upgrade release in ${rel_dir}"
    printf '%s\n' "$rel_dir"
    return 0
  fi
  mkdir -p "$rel_base"
  tmp_dir="${rel_base}/.${new_ver}.tmp.$$"
  rm -rf -- "$tmp_dir"
  mkdir -p "$tmp_dir"
  cp -a "${PKG}/." "${tmp_dir}/"
  chmod -R go-w "$tmp_dir"
  mv -T -- "$tmp_dir" "$rel_dir"
  printf '%s\n' "$rel_dir"
}

refresh_units() {
  local rel_dir mode unit_dir src_main src_prom src_bb src_snmp
  rel_dir="$1"
  mode="$2"
  unit_dir="$(p "$UNIT_DIR")"
  if [ "$DRY_RUN" = "1" ]; then
    return 0
  fi
  mkdir -p "$unit_dir"
  src_main="$(pkg_asset "$rel_dir" "systemd/monitor-v2.service")"
  render_template "$src_main" "${unit_dir}/${UNIT_NAME}"
  chmod 0644 "${unit_dir}/${UNIT_NAME}"
  if [ "$mode" = "standalone" ]; then
    src_prom="$(pkg_asset "$rel_dir" "systemd/monitor-v2-prometheus.service")"
    src_bb="$(pkg_asset "$rel_dir" "systemd/monitor-v2-blackbox.service")"
    src_snmp="$(pkg_asset "$rel_dir" "systemd/monitor-v2-snmp-exporter.service")"
    render_template "$src_prom" "${unit_dir}/monitor-v2-prometheus.service"
    render_template "$src_bb" "${unit_dir}/monitor-v2-blackbox.service"
    render_template "$src_snmp" "${unit_dir}/monitor-v2-snmp-exporter.service"
    chmod 0644 \
      "${unit_dir}/monitor-v2-prometheus.service" \
      "${unit_dir}/monitor-v2-blackbox.service" \
      "${unit_dir}/monitor-v2-snmp-exporter.service"
  fi
}

validate_standalone_upgrade() {
  local rel_dir etc rules_cfg prom_cfg bb_cfg snmp_up snmp_mod snmp_auth promtool_bin bb_bin snmp_bin
  rel_dir="$1"
  etc="$(p "$ETC_DIR")"
  rules_cfg="${etc}/prometheus/monitor-v2.rules.yml"
  prom_cfg="${etc}/prometheus/prometheus.yml"
  bb_cfg="${etc}/blackbox/config.yml"
  snmp_up="${etc}/snmp/upstream.yml"
  snmp_mod="${etc}/snmp/modules.yml"
  snmp_auth="${etc}/snmp/auth.yml"

  promtool_bin="${rel_dir}/bin/promtool"
  if [ ! -x "$promtool_bin" ]; then
    promtool_bin="$(command -v promtool || true)"
  fi
  if [ -n "$promtool_bin" ] && [ -x "$promtool_bin" ] && [ -f "$prom_cfg" ]; then
    "$promtool_bin" check rules "$rules_cfg" >/dev/null || die "promtool check rules failed after upgrade"
    "$promtool_bin" check config "$prom_cfg" >/dev/null || die "promtool check config failed after upgrade"
  fi

  bb_bin="${rel_dir}/bin/blackbox_exporter"
  if [ -x "$bb_bin" ] && [ -f "$bb_cfg" ]; then
    "$bb_bin" --config.file="$bb_cfg" --config.check >/dev/null || die "blackbox_exporter config check failed after upgrade"
  fi

  snmp_bin="${rel_dir}/bin/snmp_exporter"
  if [ -x "$snmp_bin" ] && [ -f "$snmp_up" ] && [ -f "$snmp_mod" ] && [ -f "$snmp_auth" ]; then
    "$snmp_bin" --config.file="$snmp_up" --config.file="$snmp_mod" --config.file="$snmp_auth" --dry-run >/dev/null || \
      die "snmp_exporter config dry-run failed after upgrade"
  fi
}

stop_services() {
  local mode
  mode="$1"
  systemctl_do stop "$UNIT_NAME" || true
  if [ "$mode" = "standalone" ]; then
    systemctl_do stop monitor-v2-prometheus.service monitor-v2-snmp-exporter.service monitor-v2-blackbox.service || true
  fi
}

start_services() {
  local mode
  mode="$1"
  systemctl_do daemon-reload
  if [ "$mode" = "standalone" ]; then
    systemctl_do start monitor-v2-blackbox.service monitor-v2-snmp-exporter.service monitor-v2-prometheus.service
    wait_http_url "http://${BLACKBOX_LISTEN}/-/healthy" 30
    wait_http_url "http://${SNMP_LISTEN}/-/healthy" 30
    wait_http_url "http://${PROM_LISTEN}/-/ready" 45
  fi
  systemctl_do start "$UNIT_NAME"
}

main() {
  local etc cfg cur_link old_rel old_ver mode new_ver new_rel old_schema new_schema
  local backup_json backup_dir snmp_up_src

  parse_common "$@"
  if [ "${#REST[@]}" -gt 0 ]; then
    die "unexpected argument: ${REST[0]}"
  fi
  require_root
  verify_package
  acquire_deploy_lock

  etc="$(p "$ETC_DIR")"
  cfg="$(config_path)"
  cur_link="$(p "$PREFIX")/current"
  [ -f "$cfg" ] || die "missing configuration: ${cfg} (run install.sh first)"
  [ -e "$cur_link" ] || die "missing active release link: ${cur_link}"
  old_rel="$(readlink -f "$cur_link")"
  [ -d "$old_rel" ] || die "broken current release target: ${cur_link}"
  old_ver="$(basename "$old_rel")"

  new_ver="$(package_version "$PKG")"
  if [ "$old_ver" = "$new_ver" ]; then
    printf 'Monitor V2 %s is already active; nothing to do\n' "$new_ver"
    return 0
  fi

  mode="$(installed_deploy_mode)"
  load_installed_listens
  if [ -n "$DEPLOY_MODE" ] && [ "$DEPLOY_MODE" != "$mode" ]; then
    die "installed deploy mode is ${mode}, refusing upgrade with --mode ${DEPLOY_MODE}"
  fi
  if [ "$mode" = "standalone" ]; then
    has_standalone_binaries "$PKG" || die "standalone upgrade package missing exporters/prometheus: ${PKG}"
  fi

  if [ "$DRY_RUN" = "1" ]; then
    record "dry-run: pre-stop schema-check with ${PKG}/bin/monitor and online backup-create + backup-verify"
    return 0
  fi

  # Pre-stop validation & online verified backup BEFORE stopping the live service.
  old_schema="$(schema_version_ro "${PKG}/bin/monitor" "$cfg" 0)" || die "pre-stop schema compatibility check failed for ${PKG}; service left running"
  backup_json="$(monitor_cmd backup-create -config "$cfg")" || die "pre-stop online backup-create failed; service left running"
  backup_dir="$(json_str_from_text "$backup_json" "path" || true)"
  [ -n "$backup_dir" ] || die "backup-create did not return backup path: ${backup_json}"
  monitor_cmd backup-verify -config "$cfg" -dir "$backup_dir" >/dev/null || die "pre-stop backup-verify failed for ${backup_dir}; service left running"

  new_rel="$(copy_release_dir "$new_ver")"

  stop_services "$mode"
  switch_link "releases/${old_ver}" "$(p "$PREFIX")/previous"
  switch_link "releases/$(basename "$new_rel")" "$cur_link"

  if ! monitor_cmd migrate -config "$cfg" >/dev/null; then
    log "ERROR: migration failed; rolling program symlink back to ${old_rel}"
    switch_link "releases/${old_ver}" "$cur_link"
    if schema_check_ro "${old_rel}/bin/monitor" "$cfg" 0 >/dev/null; then
      refresh_units "$old_rel" "$mode"
      start_services "$mode"
    else
      log "ERROR: active database is incompatible with previous release ${old_rel}; run rollback.sh --level data --backup ${backup_dir} --with-program"
    fi
    die "upgrade failed during migration; backup at ${backup_dir}"
  fi

  new_schema="$(schema_version_ro "$(monitor_bin)" "$cfg" 0)"

  if [ "$mode" = "standalone" ]; then
    cp "$(pkg_asset "$new_rel" "prometheus/monitor-v2.rules.yml")" "${etc}/prometheus/monitor-v2.rules.yml"
    chmod 0644 "${etc}/prometheus/monitor-v2.rules.yml"
    snmp_up_src="$(pkg_has_asset "$new_rel" "standalone/snmp-upstream.yml" || true)"
    if [ -n "$snmp_up_src" ]; then
      cp "$snmp_up_src" "${etc}/snmp/upstream.yml"
      chmod 0644 "${etc}/snmp/upstream.yml"
    fi
    cp "$(pkg_asset "$new_rel" "standalone/snmp-modules.yml")" "${etc}/snmp/modules.yml"
    chmod 0644 "${etc}/snmp/modules.yml"
    validate_standalone_upgrade "$new_rel"
  fi

  refresh_units "$new_rel" "$mode"

  if ! (start_services "$mode" && wait_ready 90); then
    log "ERROR: new release failed readiness check; attempting rollback"
    stop_services "$mode"
    switch_link "releases/${old_ver}" "$cur_link"
    if schema_check_ro "${old_rel}/bin/monitor" "$cfg" 0 >/dev/null; then
      refresh_units "$old_rel" "$mode"
      if start_services "$mode" && wait_ready 90; then
        die "upgrade failed health check; restored previous release ${old_rel} (backup: ${backup_dir})"
      fi
    fi
    die "upgrade failed health check and DB schema (${new_schema}) cannot auto-downgrade cleanly; run rollback.sh --level data --backup ${backup_dir} --with-program"
  fi

  record "upgrade-done version=${new_ver} mode=${mode} schema=${old_schema}->${new_schema} backup=${backup_dir}"
}

main "$@"
