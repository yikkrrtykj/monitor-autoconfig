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

# stage_standalone_etc REL DIR renders the configuration the new release
# would install (rules, SNMP modules, Prometheus config) into DIR and checks
# it with the release's own tools, before anything is stopped.
stage_standalone_etc() {
  local rel_dir stage etc promtool_bin bb_bin snmp_bin snmp_up_src
  rel_dir="$1"
  stage="$2"
  etc="$(p "$ETC_DIR")"
  install -d -m 0700 "${stage}/prometheus" "${stage}/blackbox" "${stage}/snmp"
  cp "$(pkg_asset "$rel_dir" "prometheus/monitor-v2.rules.yml")" "${stage}/prometheus/monitor-v2.rules.yml"
  # Rendered with the real paths (it is installed as is); checked with
  # --syntax-only because the referenced rule file is the staged copy.
  render_template "$(pkg_asset "$rel_dir" "standalone/prometheus.yml.tmpl")" "${stage}/prometheus/prometheus.yml"
  if [ -f "${etc}/blackbox/config.yml" ]; then
    cp -p "${etc}/blackbox/config.yml" "${stage}/blackbox/config.yml"
  else
    cp "$(pkg_asset "$rel_dir" "standalone/blackbox.yml")" "${stage}/blackbox/config.yml"
  fi
  snmp_up_src="$(pkg_has_asset "$rel_dir" "standalone/snmp-upstream.yml" || true)"
  if [ -n "$snmp_up_src" ]; then
    cp "$snmp_up_src" "${stage}/snmp/upstream.yml"
  elif [ -f "${etc}/snmp/upstream.yml" ]; then
    cp -p "${etc}/snmp/upstream.yml" "${stage}/snmp/upstream.yml"
  fi
  cp "$(pkg_asset "$rel_dir" "standalone/snmp-modules.yml")" "${stage}/snmp/modules.yml"

  promtool_bin="${rel_dir}/bin/promtool"
  [ -x "$promtool_bin" ] || promtool_bin="$(command -v promtool || true)"
  [ -n "$promtool_bin" ] && [ -x "$promtool_bin" ] || die "promtool missing: cannot validate the new Prometheus configuration; service left running"
  "$promtool_bin" check rules "${stage}/prometheus/monitor-v2.rules.yml" >/dev/null || die "new rules fail promtool check; service left running"
  "$promtool_bin" check config --syntax-only "${stage}/prometheus/prometheus.yml" >/dev/null || die "new prometheus.yml fails promtool check; service left running"
  bb_bin="${rel_dir}/bin/blackbox_exporter"
  "$bb_bin" --config.file="${stage}/blackbox/config.yml" --config.check >/dev/null 2>&1 || die "blackbox configuration rejected by the new exporter; service left running"
  snmp_bin="${rel_dir}/bin/snmp_exporter"
  if [ -f "${stage}/snmp/upstream.yml" ] && [ -f "${etc}/snmp/auth.yml" ]; then
    "$snmp_bin" --config.file="${stage}/snmp/upstream.yml" --config.file="${stage}/snmp/modules.yml" --config.file="${etc}/snmp/auth.yml" --dry-run >/dev/null 2>&1 || \
      die "SNMP configuration rejected by the new exporter; service left running"
  fi
}

# apply_standalone_etc DIR installs the staged files (the old ones are in the
# etc snapshot). blackbox/config.yml and snmp/auth.yml stay as they are.
apply_standalone_etc() {
  local stage etc f
  stage="$1"
  etc="$(p "$ETC_DIR")"
  for f in prometheus/monitor-v2.rules.yml prometheus/prometheus.yml snmp/modules.yml snmp/upstream.yml; do
    [ -f "${stage}/${f}" ] || continue
    cp "${stage}/${f}" "${etc}/${f}.new.$$"
    chmod 0644 "${etc}/${f}.new.$$"
    mv -f -- "${etc}/${f}.new.$$" "${etc}/${f}"
  done
  if [ "$MANAGE_USER" = "1" ] && [ "$(id -u)" -eq 0 ] && id -u "$SERVICE_USER" >/dev/null 2>&1; then
    chown -R "root:${SERVICE_USER}" "${etc}/prometheus" "${etc}/snmp/modules.yml"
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

# restore_old ... returns the previous program, configuration and units and
# starts them when the database is still within what the old program opens.
restore_old() {
  local mode old_rel old_ver old_max cur_link cfg db_now
  mode="$1"
  old_rel="$2"
  old_ver="$3"
  old_max="$4"
  cfg="$(config_path)"
  cur_link="$(p "$PREFIX")/current"
  stop_services "$mode"
  switch_link "releases/${old_ver}" "$cur_link"
  restore_etc "$old_ver"
  refresh_units "$old_rel" "$mode"
  db_now="$(db_schema_version "$cfg" "" "${PKG}/bin/monitor" || true)"
  if [ -z "$db_now" ] || [ "$db_now" -gt "$old_max" ]; then
    journal_phase "needs_data_rollback"
    log "ERROR: database schema ${db_now:-unknown} cannot be opened by ${old_ver} (max ${old_max}); services left stopped"
    return 1
  fi
  journal_phase "restoring_old"
  start_services "$mode" && wait_ready 90
}

main() {
  local etc cfg cur_link old_rel old_ver mode new_ver new_rel old_schema new_schema new_max old_max
  local backup_json backup_dir stage

  parse_common "$@"
  if [ "${#REST[@]}" -gt 0 ]; then
    die "unexpected argument: ${REST[0]}"
  fi
  require_root
  verify_package
  acquire_deploy_lock
  check_journal upgrade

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
    record "dry-run: pre-stop schema check, online backup-create + backup-verify, staged config validation"
    return 0
  fi

  # Everything below up to stop_services only reads or adds files: a failure
  # leaves the running service untouched.
  new_max="$(release_max_schema "$PKG")" || die "cannot determine the schema of ${PKG}; service left running"
  old_schema="$(db_schema_version "$cfg" "" "${PKG}/bin/monitor" "${old_rel}/bin/monitor")" || \
    die "cannot read the database schema read-only; service left running"
  [ "$old_schema" -le "$new_max" ] || die "database schema ${old_schema} is newer than ${new_ver} (${new_max}); service left running"
  old_max="$(release_max_schema "$old_rel" || true)"
  # A running release has migrated the database to the newest schema it knows.
  [ -n "$old_max" ] || old_max="$old_schema"
  registry_set "$old_ver" "$old_max"
  registry_set "$new_ver" "$new_max"

  backup_json="$(monitor_cmd backup-create -config "$cfg")" || die "pre-stop online backup-create failed; service left running"
  backup_dir="$(json_str_from_text "$backup_json" "path" || true)"
  [ -n "$backup_dir" ] || die "backup-create did not return backup path: ${backup_json}"
  monitor_cmd backup-verify -config "$cfg" -dir "$backup_dir" >/dev/null || die "pre-stop backup-verify failed for ${backup_dir}; service left running"

  new_rel="$(copy_release_dir "$new_ver")"
  if [ "$mode" = "standalone" ]; then
    stage="$(mktemp -d)"
    register_temp_path "$stage"
    stage_standalone_etc "$new_rel" "$stage"
  fi
  snapshot_etc "$old_ver"

  journal_begin upgrade "old=${old_ver}" "new=${new_ver}" "backup=${backup_dir}" "old_schema=${old_schema}" "mode=${mode}"
  stop_services "$mode"
  journal_phase stopped
  switch_link "releases/${old_ver}" "$(p "$PREFIX")/previous"
  switch_link "releases/$(basename "$new_rel")" "$cur_link"
  journal_phase switched

  if ! monitor_cmd migrate -config "$cfg" >/dev/null; then
    log "ERROR: migration failed; restoring ${old_ver}"
    if restore_old "$mode" "$old_rel" "$old_ver" "$old_max"; then
      journal_end
      record "upgrade-failed-restored version=${new_ver} restored=${old_ver} stage=migrate readiness=${READINESS} backup=${backup_dir}"
      die "upgrade failed during migration; ${old_ver} restored (backup: ${backup_dir})"
    fi
    die "upgrade failed during migration and ${old_ver} cannot open the database; run rollback.sh --level data --backup ${backup_dir} --with-program --to ${old_ver}"
  fi
  journal_phase migrated
  new_schema="$(db_schema_version "$cfg" "" "$(monitor_bin)")" || die "cannot read schema after migration"

  if [ "$mode" = "standalone" ]; then
    apply_standalone_etc "$stage"
    journal_phase config_applied
  fi
  refresh_units "$new_rel" "$mode"

  if ! (start_services "$mode" && wait_ready 90); then
    log "ERROR: ${new_ver} failed its readiness check; restoring ${old_ver}"
    if restore_old "$mode" "$old_rel" "$old_ver" "$old_max"; then
      journal_end
      record "upgrade-failed-restored version=${new_ver} restored=${old_ver} stage=readiness readiness=${READINESS} backup=${backup_dir}"
      die "upgrade failed its readiness check; ${old_ver} restored (backup: ${backup_dir})"
    fi
    die "upgrade failed its readiness check and schema ${new_schema} is newer than ${old_ver} supports; run rollback.sh --level data --backup ${backup_dir} --with-program --to ${old_ver}"
  fi

  journal_end
  record "upgrade-done version=${new_ver} mode=${mode} schema=${old_schema}->${new_schema} readiness=${READINESS} backup=${backup_dir}"
}

main "$@"
