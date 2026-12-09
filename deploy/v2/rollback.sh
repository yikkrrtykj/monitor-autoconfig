#!/usr/bin/env bash
set -euo pipefail

# shellcheck source-path=SCRIPTDIR
# shellcheck source=lib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"

usage() {
  cat >&2 <<'EOF'
usage: rollback.sh [common flags] --level <program|data> [--to RELEASE] [--backup BACKUP_DIR] [--with-program]
EOF
  exit 2
}

resolve_release_arg() {
  local arg releases_dir
  arg="$1"
  releases_dir="$(p "$PREFIX")/releases"
  if [ -d "$arg" ]; then
    readlink -f "$arg"
    return 0
  fi
  if [ -d "${releases_dir}/${arg}" ]; then
    readlink -f "${releases_dir}/${arg}"
    return 0
  fi
  die "release not found: ${arg}"
}

pick_previous_release() {
  local releases_dir cur_real prev_link cand dir
  releases_dir="$(p "$PREFIX")/releases"
  cur_real="$1"
  prev_link="$(p "$PREFIX")/previous"
  if [ -e "$prev_link" ]; then
    cand="$(readlink -f "$prev_link")"
    if [ "$cand" != "$cur_real" ] && [ -x "${cand}/bin/monitor" ]; then
      printf '%s\n' "$cand"
      return 0
    fi
  fi
  cand=""
  while IFS= read -r dir; do
    [ -n "$dir" ] || continue
    dir="$(readlink -f "$dir")"
    if [ "$dir" != "$cur_real" ] && [ -x "${dir}/bin/monitor" ]; then
      cand="$dir"
      break
    fi
  done < <(find "$releases_dir" -mindepth 1 -maxdepth 1 -type d ! -name '.*' -printf '%T@ %p\n' | sort -nr | cut -d' ' -f2-)
  [ -n "$cand" ] || die "no alternate release found under ${releases_dir}; pass --to"
  printf '%s\n' "$cand"
}

refresh_units() {
  local rel_dir mode unit_dir src_main src_prom src_bb src_snmp
  rel_dir="$1"
  mode="$2"
  unit_dir="$(p "$UNIT_DIR")"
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
  local level to_rel backup_dir with_program i ts
  local cfg data cur_link cur_real target_rel mode stage_dir pre_dir db_file ext
  local target_ver cur_ver target_max db_schema restore_cfg target_cfg

  parse_common "$@"
  level=""
  to_rel=""
  backup_dir=""
  with_program=0

  i=0
  while [ "$i" -lt "${#REST[@]}" ]; do
    case "${REST[$i]}" in
      --level)
        i=$((i + 1))
        [ "$i" -lt "${#REST[@]}" ] || die "--level requires program or data"
        level="${REST[$i]}"
        ;;
      --to)
        i=$((i + 1))
        [ "$i" -lt "${#REST[@]}" ] || die "--to requires a release path or version"
        to_rel="${REST[$i]}"
        ;;
      --backup)
        i=$((i + 1))
        [ "$i" -lt "${#REST[@]}" ] || die "--backup requires a backup directory path"
        backup_dir="${REST[$i]}"
        ;;
      --with-program)
        with_program=1
        ;;
      *)
        die "unknown argument: ${REST[$i]}"
        ;;
    esac
    i=$((i + 1))
  done

  case "$level" in
    program|data) ;;
    *) usage ;;
  esac

  require_root
  acquire_deploy_lock
  check_journal rollback

  cfg="$(config_path)"
  data="$(p "$DATA_DIR")"
  cur_link="$(p "$PREFIX")/current"
  [ -f "$cfg" ] || die "missing configuration: ${cfg}"
  [ -e "$cur_link" ] || die "missing current release link: ${cur_link}"
  cur_real="$(readlink -f "$cur_link")"

  mode="$(installed_deploy_mode)"
  load_installed_listens

  if [ "$level" = "program" ]; then
    if [ -n "$to_rel" ]; then
      target_rel="$(resolve_release_arg "$to_rel")"
    else
      target_rel="$(pick_previous_release "$cur_real")"
    fi
  else
    [ -n "$backup_dir" ] || die "--backup is required with --level data"
    [ -d "$backup_dir" ] || die "backup directory not found: ${backup_dir}"
    if [ "$with_program" = "1" ]; then
      if [ -n "$to_rel" ]; then
        target_rel="$(resolve_release_arg "$to_rel")"
      else
        target_rel="$(pick_previous_release "$cur_real")"
      fi
    elif [ -n "$to_rel" ]; then
      target_rel="$(resolve_release_arg "$to_rel")"
    else
      target_rel="$cur_real"
    fi
  fi

  [ -x "${target_rel}/bin/monitor" ] || die "target release missing executable bin/monitor: ${target_rel}"
  if [ "$mode" = "standalone" ]; then
    has_standalone_binaries "$target_rel" || die "standalone rollback target missing exporters/prometheus: ${target_rel}"
  fi
  target_ver="$(basename "$target_rel")"
  cur_ver="$(basename "$cur_real")"

  if [ "$DRY_RUN" = "1" ]; then
    record "dry-run: pre-stop validation and rollback level=${level} target=${target_rel}"
    return 0
  fi

  # PRE-STOP VALIDATION & ISOLATED STAGING: everything up to stop_services
  # only reads or adds files, so an invalid argument, an unusable backup or an
  # incompatible schema never stops the running service.
  # The target program is run with the configuration it was released with
  # (an older program may reject newer fields); that snapshot is restored.
  restore_cfg=0
  target_cfg="$cfg"
  if [ "$target_ver" != "$cur_ver" ]; then
    if has_etc_snapshot "$target_ver"; then
      restore_cfg=1
      target_cfg="$(state_dir)/etc-${target_ver}/config.json"
    else
      log "WARNING: no configuration snapshot of ${target_ver}; the current configuration is kept"
    fi
  fi
  target_max="$(release_max_schema "$target_rel")" || \
    die "rollback refused before stop: cannot determine which schema ${target_ver} supports (no schema-check, release metadata or registry entry)"
  stage_dir=""
  ts="$(date -u +%Y%m%dT%H%M%SZ)"
  if [ "$level" = "program" ]; then
    db_schema="$(db_schema_version "$cfg" "" "${cur_real}/bin/monitor" "${target_rel}/bin/monitor")" || \
      die "rollback refused before stop: cannot read the database schema read-only"
    [ "$db_schema" -le "$target_max" ] || \
      die "rollback refused before stop: active DB schema ${db_schema} is newer than ${target_ver} supports (${target_max}); use --level data --backup <backup_dir> --with-program --to ${target_ver}"
  else
    run_monitor_bin "${target_rel}/bin/monitor" "" backup-verify -config "$target_cfg" -dir "$backup_dir" >/dev/null || \
      die "rollback refused before stop: backup-verify failed for ${backup_dir}"
    stage_dir="${data}.restore-${ts}.$$"
    install -d -m 0700 "$stage_dir"
    if [ "$MANAGE_USER" = "1" ] && [ "$(id -u)" -eq 0 ] && id -u "$SERVICE_USER" >/dev/null 2>&1; then
      chown "${SERVICE_USER}:${SERVICE_USER}" "$stage_dir"
    fi
    register_temp_path "$stage_dir"
    run_monitor_bin "${target_rel}/bin/monitor" "" backup-restore -config "$target_cfg" -dir "$backup_dir" -target "${stage_dir}/monitor.db" >/dev/null || \
      die "rollback refused before stop: isolated backup-restore staging failed"
    db_schema="$(db_schema_version "$cfg" "$stage_dir" "${cur_real}/bin/monitor" "${target_rel}/bin/monitor")" || \
      die "rollback refused before stop: cannot read the restored backup schema"
    [ "$db_schema" -le "$target_max" ] || \
      die "rollback refused before stop: restored backup schema ${db_schema} is newer than ${target_ver} supports (${target_max})"
  fi

  # All pre-stop checks succeeded; now stop services and perform the swap.
  journal_begin rollback "level=${level}" "from=${cur_ver}" "to=${target_ver}" "backup=${backup_dir}"
  stop_services "$mode"
  journal_phase stopped

  pre_dir=""
  if [ "$level" = "data" ]; then
    # The replaced database (with everything written while the newer release
    # ran) is kept, never deleted.
    pre_dir="${data}/pre-rollback-${ts}"
    install -d -m 0700 "$pre_dir"
    for ext in "" "-wal" "-shm" "-journal"; do
      db_file="${data}/monitor.db${ext}"
      if [ -e "$db_file" ]; then
        mv -- "$db_file" "${pre_dir}/"
      fi
    done
    journal_phase "db_preserved:${pre_dir}"
    mv -- "${stage_dir}/monitor.db" "${data}/monitor.db"
    chmod 0640 "${data}/monitor.db"
    if [ "$MANAGE_USER" = "1" ] && [ "$(id -u)" -eq 0 ] && id -u "$SERVICE_USER" >/dev/null 2>&1; then
      chown -R "${SERVICE_USER}:${SERVICE_USER}" "$pre_dir"
      chown "${SERVICE_USER}:${SERVICE_USER}" "${data}/monitor.db"
    fi
    journal_phase db_restored
  fi

  if [ "$target_rel" != "$cur_real" ]; then
    snapshot_etc "$cur_ver"
    if [ "$restore_cfg" = "1" ]; then
      restore_etc "$target_ver"
      journal_phase config_restored
    fi
    switch_link "releases/${cur_ver}" "$(p "$PREFIX")/previous"
    switch_link "releases/${target_ver}" "$cur_link"
    refresh_units "$target_rel" "$mode"
    journal_phase switched
  fi

  # The Prometheus TSDB (standalone) is never touched by a rollback.
  start_services "$mode"
  wait_ready 90
  journal_end

  if [ -n "$pre_dir" ]; then
    record "rollback-done level=data backup=${backup_dir} program=${target_ver} schema=${db_schema} pre_rollback=${pre_dir} readiness=${READINESS}"
  else
    record "rollback-done level=program target=${target_ver} schema=${db_schema} readiness=${READINESS}"
  fi
}

main "$@"
