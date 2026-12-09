#!/usr/bin/env bash
set -euo pipefail

# shellcheck source-path=SCRIPTDIR
# shellcheck source=lib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"

render_shadow_config() {
  local src dst esc_data esc_listen
  src="$1"
  dst="$2"
  esc_data="$(sed_escape "$(p "$DATA_DIR")")"
  esc_listen="$(sed_escape "$LISTEN")"
  sed \
    -e "s|\"127.0.0.1:8080\"|\"${esc_listen}\"|g" \
    -e "s|\"/var/lib/monitor-v2\"|\"${esc_data}\"|g" \
    "$src" >"$dst"
}

render_standalone_config() {
  local src dst esc_etc esc_data esc_listen esc_prom
  src="$1"
  dst="$2"
  esc_etc="$(sed_escape "$(p "$ETC_DIR")")"
  esc_data="$(sed_escape "$(p "$DATA_DIR")")"
  esc_listen="$(sed_escape "$LISTEN")"
  esc_prom="$(sed_escape "$PROM_LISTEN")"
  sed \
    -e "s|\"127.0.0.1:8080\"|\"${esc_listen}\"|g" \
    -e "s|\"http://127.0.0.1:19090\"|\"http://${esc_prom}\"|g" \
    -e "s|\": \"/etc/monitor-v2|\": \"${esc_etc}|g" \
    -e "s|\": \"/var/lib/monitor-v2|\": \"${esc_data}|g" \
    "$src" >"$dst"
}

ensure_service_user() {
  if [ "$MANAGE_USER" = "0" ] || [ "$DRY_RUN" = "1" ]; then
    return 0
  fi
  if ! getent passwd "$SERVICE_USER" >/dev/null 2>&1; then
    local nologin_bin
    nologin_bin="/usr/sbin/nologin"
    if [ ! -x "$nologin_bin" ]; then
      nologin_bin="/sbin/nologin"
    fi
    useradd --system --no-create-home --shell "$nologin_bin" "$SERVICE_USER"
  fi
}

install_release_dir() {
  local rel_base rel_dir ver tmp_dir cur_link cur_ver
  ver="$1"
  rel_base="$(p "$PREFIX")/releases"
  rel_dir="${rel_base}/${ver}"
  cur_link="$(p "$PREFIX")/current"
  if [ "$DRY_RUN" = "1" ]; then
    record "dry-run: install release ${ver} into ${rel_dir}"
    return 0
  fi
  if [ -e "$cur_link" ]; then
    cur_ver="$(basename "$(readlink -f "$cur_link")")"
    if [ "$cur_ver" != "$ver" ]; then
      die "Monitor V2 ${cur_ver} is already installed at ${cur_link}; use upgrade.sh to upgrade to ${ver}"
    fi
  fi
  if [ -d "$rel_dir" ]; then
    if ! (cd "$rel_dir" && sha256sum --quiet --strict -c SHA256SUMS >/dev/null 2>&1) ||
       ! cmp -s "${rel_dir}/SHA256SUMS" "${PKG}/SHA256SUMS"; then
      die "release ${ver} is already installed with different content; refusing to overwrite"
    fi
    log "release ${ver} already installed"
    switch_link "releases/${ver}" "$cur_link"
    return 0
  fi
  mkdir -p "$rel_base"
  tmp_dir="${rel_base}/.${ver}.tmp.$$"
  rm -rf -- "$tmp_dir"
  mkdir -p "$tmp_dir"
  cp -a "${PKG}/." "${tmp_dir}/"
  chmod -R go-w "$tmp_dir"
  mv -T -- "$tmp_dir" "$rel_dir"
  switch_link "releases/${ver}" "$cur_link"
}

validate_standalone_stack() {
  local etc prom_cfg rules_cfg bb_cfg snmp_up snmp_mod snmp_auth promtool_bin bb_bin snmp_bin
  etc="$(p "$ETC_DIR")"
  prom_cfg="${etc}/prometheus/prometheus.yml"
  rules_cfg="${etc}/prometheus/monitor-v2.rules.yml"
  bb_cfg="${etc}/blackbox/config.yml"
  snmp_up="${etc}/snmp/upstream.yml"
  snmp_mod="${etc}/snmp/modules.yml"
  snmp_auth="${etc}/snmp/auth.yml"

  promtool_bin="${PKG}/bin/promtool"
  if [ ! -x "$promtool_bin" ]; then
    promtool_bin="$(command -v promtool || true)"
  fi
  if [ -n "$promtool_bin" ] && [ -x "$promtool_bin" ]; then
    "$promtool_bin" check rules "$rules_cfg" >/dev/null || die "promtool check rules failed: ${rules_cfg}"
    "$promtool_bin" check config "$prom_cfg" >/dev/null || die "promtool check config failed: ${prom_cfg}"
  else
    log "WARNING: promtool not bundled or in PATH; skipped static validation of ${prom_cfg}"
  fi

  bb_bin="${PKG}/bin/blackbox_exporter"
  if [ -x "$bb_bin" ]; then
    "$bb_bin" --config.file="$bb_cfg" --config.check >/dev/null || die "blackbox_exporter config check failed: ${bb_cfg}"
  fi

  snmp_bin="${PKG}/bin/snmp_exporter"
  if [ -x "$snmp_bin" ] && [ -f "$snmp_up" ]; then
    "$snmp_bin" --config.file="$snmp_up" --config.file="$snmp_mod" --config.file="$snmp_auth" --dry-run >/dev/null || \
      die "snmp_exporter config dry-run failed"
  fi
}

install_units() {
  local mode unit_dir src_main src_prom src_bb src_snmp
  mode="$1"
  unit_dir="$(p "$UNIT_DIR")"
  if [ "$DRY_RUN" = "1" ]; then
    record "dry-run: render systemd units into ${unit_dir} (mode=${mode})"
    return 0
  fi
  mkdir -p "$unit_dir"
  src_main="$(pkg_asset "$PKG" "systemd/monitor-v2.service")"
  render_template "$src_main" "${unit_dir}/${UNIT_NAME}"
  chmod 0644 "${unit_dir}/${UNIT_NAME}"
  if [ "$mode" = "standalone" ]; then
    src_prom="$(pkg_asset "$PKG" "systemd/monitor-v2-prometheus.service")"
    src_bb="$(pkg_asset "$PKG" "systemd/monitor-v2-blackbox.service")"
    src_snmp="$(pkg_asset "$PKG" "systemd/monitor-v2-snmp-exporter.service")"
    render_template "$src_prom" "${unit_dir}/monitor-v2-prometheus.service"
    render_template "$src_bb" "${unit_dir}/monitor-v2-blackbox.service"
    render_template "$src_snmp" "${unit_dir}/monitor-v2-snmp-exporter.service"
    chmod 0644 \
      "${unit_dir}/monitor-v2-prometheus.service" \
      "${unit_dir}/monitor-v2-blackbox.service" \
      "${unit_dir}/monitor-v2-snmp-exporter.service"
  fi
}

main() {
  local mode ver etc data cfg prom_cfg rules_cfg bb_cfg snmp_mod snmp_auth snmp_up_src scrape_env max_schema db_schema

  parse_common "$@"
  if [ "${#REST[@]}" -gt 0 ]; then
    die "unexpected argument: ${REST[0]}"
  fi
  require_root
  verify_package

  mode="${DEPLOY_MODE:-shadow}"
  if [ "$mode" = "standalone" ]; then
    has_standalone_binaries "$PKG" || die "package missing standalone binaries (prometheus, blackbox_exporter, snmp_exporter): ${PKG}"
  fi

  acquire_deploy_lock
  check_journal install
  ensure_service_user

  ver="$(package_version "$PKG")"
  # install_release_dir refuses another installed version and stages the
  # release atomically, so the journal starts after it.
  install_release_dir "$ver"
  journal_begin install "version=${ver}" "mode=${mode}"

  etc="$(p "$ETC_DIR")"
  data="$(p "$DATA_DIR")"
  cfg="${etc}/config.json"

  if [ "$DRY_RUN" = "0" ]; then
    mkdir -p "$etc" "$data" "${data}/backups"
    chmod 0750 "$etc"
    chmod 0700 "$data" "${data}/backups"
    if [ "$mode" = "standalone" ]; then
      mkdir -p \
        "${etc}/prometheus" \
        "${etc}/blackbox" \
        "${etc}/snmp" \
        "${data}/prometheus" \
        "${data}/targets/custom" \
        "${data}/targets/players" \
        "${data}/targets/infra" \
        "${data}/targets/snmp" \
        "${data}/targets/ap"
      chmod 0750 "${etc}/prometheus" "${etc}/blackbox" "${etc}/snmp"
    fi

    if [ ! -f "$cfg" ]; then
      if [ "$mode" = "standalone" ]; then
        render_standalone_config "$(pkg_asset "$PKG" "config.standalone.example.json")" "$cfg"
      else
        render_shadow_config "$(pkg_asset "$PKG" "config.example.json")" "$cfg"
      fi
      chmod 0640 "$cfg"
    fi

    scrape_env="${etc}/v2-scrape.env"
    if [ ! -f "$scrape_env" ]; then
      cp "$(pkg_asset "$PKG" "prometheus/v2-scrape.env.example")" "$scrape_env"
      chmod 0644 "$scrape_env"
    fi

    if [ "$mode" = "standalone" ]; then
      if [ ! -f "${etc}/monitor.json" ]; then
        printf '{"workspaces": []}\n' >"${etc}/monitor.json"
        chmod 0640 "${etc}/monitor.json"
      fi
      if [ ! -f "${etc}/infra.json" ]; then
        printf '{"workspaces": []}\n' >"${etc}/infra.json"
        chmod 0640 "${etc}/infra.json"
      fi

      rules_cfg="${etc}/prometheus/monitor-v2.rules.yml"
      cp "$(pkg_asset "$PKG" "prometheus/monitor-v2.rules.yml")" "$rules_cfg"
      chmod 0644 "$rules_cfg"

      prom_cfg="${etc}/prometheus/prometheus.yml"
      if [ ! -f "$prom_cfg" ]; then
        render_template "$(pkg_asset "$PKG" "standalone/prometheus.yml.tmpl")" "$prom_cfg"
        chmod 0644 "$prom_cfg"
      fi

      bb_cfg="${etc}/blackbox/config.yml"
      if [ ! -f "$bb_cfg" ]; then
        cp "$(pkg_asset "$PKG" "standalone/blackbox.yml")" "$bb_cfg"
        chmod 0644 "$bb_cfg"
      fi

      snmp_up_src="$(pkg_has_asset "$PKG" "standalone/snmp-upstream.yml" || true)"
      if [ -n "$snmp_up_src" ]; then
        cp "$snmp_up_src" "${etc}/snmp/upstream.yml"
        chmod 0644 "${etc}/snmp/upstream.yml"
      fi

      snmp_mod="${etc}/snmp/modules.yml"
      cp "$(pkg_asset "$PKG" "standalone/snmp-modules.yml")" "$snmp_mod"
      chmod 0644 "$snmp_mod"

      snmp_auth="${etc}/snmp/auth.yml"
      if [ ! -f "$snmp_auth" ]; then
        cp "$(pkg_asset "$PKG" "standalone/snmp-auth.yml.example")" "$snmp_auth"
        chmod 0600 "$snmp_auth"
      fi
      if grep -q "CHANGE_ME_SNMP_COMMUNITY" "$snmp_auth"; then
        log "WARNING: edit ${snmp_auth} to configure your real SNMP community before enabling device SNMP scrapes"
      fi

      validate_standalone_stack
    fi

    if [ "$MANAGE_USER" = "1" ] && [ "$(id -u)" -eq 0 ] && id -u "$SERVICE_USER" >/dev/null 2>&1; then
      chown -R "${SERVICE_USER}:${SERVICE_USER}" "$data"
      chown -R "root:${SERVICE_USER}" "$etc"
      if [ -f "${etc}/snmp/auth.yml" ]; then
        chown "${SERVICE_USER}:${SERVICE_USER}" "${etc}/snmp/auth.yml"
      fi
    fi

    if ! service_active; then
      monitor_cmd migrate -config "$cfg" >/dev/null
    fi
    max_schema="$(release_max_schema "$(p "$PREFIX")/current")" || die "cannot determine the schema of release ${ver}"
    db_schema="$(db_schema_version "$cfg" "" "$(monitor_bin)")" || die "cannot read the database schema after migration"
    [ "$db_schema" = "$max_schema" ] || die "database schema ${db_schema} does not match release ${ver} (${max_schema})"
    registry_set "$ver" "$max_schema"
    snapshot_etc "$ver"
  fi

  install_units "$mode"

  if [ -x "$(p "$PREFIX")/current/bin/iperf3" ]; then
    log "iperf3: bundled $(p "$PREFIX")/current/bin/iperf3 (first on the service PATH)"
  elif ! command -v iperf3 >/dev/null 2>&1; then
    log "INFO: this package has no bundled iperf3 and none is in PATH; on-demand iPerf diagnostics stay unavailable"
  fi

  systemctl_do daemon-reload
  if [ "$mode" = "standalone" ]; then
    systemctl_do enable --now monitor-v2-blackbox.service monitor-v2-snmp-exporter.service monitor-v2-prometheus.service
    wait_http_url "http://${BLACKBOX_LISTEN}/-/healthy" 30
    wait_http_url "http://${SNMP_LISTEN}/-/healthy" 30
    wait_http_url "http://${PROM_LISTEN}/-/ready" 45
  fi
  systemctl_do enable --now "$UNIT_NAME"
  wait_ready 60

  journal_end
  record "install-done version=${ver} mode=${mode} schema=${db_schema:-dry-run} readiness=${READINESS} notifications_enabled=false"
}

main "$@"
