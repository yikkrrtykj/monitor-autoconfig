#!/usr/bin/env bash
set -euo pipefail

# shellcheck source-path=SCRIPTDIR
# shellcheck source=lib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"

remove_unit_file() {
  local unit_dir name unit_path
  unit_dir="$(p "$UNIT_DIR")"
  name="$1"
  unit_path="${unit_dir}/${name}"
  systemctl_do disable --now "$name" >/dev/null 2>&1 || true
  if [ "$DRY_RUN" = "1" ]; then
    record "dry-run: rm -f ${unit_path}"
  else
    rm -f -- "$unit_path"
  fi
}

main() {
  local purge_data backup_dir confirm_host i cfg data etc prefix real_host backup_real data_real keys_copy

  parse_common "$@"
  purge_data=0
  backup_dir=""
  confirm_host=""

  i=0
  while [ "$i" -lt "${#REST[@]}" ]; do
    case "${REST[$i]}" in
      --purge-data)
        purge_data=1
        ;;
      --backup)
        i=$((i + 1))
        [ "$i" -lt "${#REST[@]}" ] || die "--backup requires an external verified backup directory"
        backup_dir="${REST[$i]}"
        ;;
      --confirm-host)
        i=$((i + 1))
        [ "$i" -lt "${#REST[@]}" ] || die "--confirm-host requires hostname"
        confirm_host="${REST[$i]}"
        ;;
      *)
        die "unknown argument: ${REST[$i]}"
        ;;
    esac
    i=$((i + 1))
  done

  require_root
  acquire_deploy_lock

  cfg="$(config_path)"
  data="$(p "$DATA_DIR")"
  etc="$(p "$ETC_DIR")"
  prefix="$(p "$PREFIX")"
  keys_copy=""

  if [ "$purge_data" = "1" ]; then
    real_host="$(hostname)"
    [ -n "$confirm_host" ] && [ "$confirm_host" = "$real_host" ] || \
      die "--purge-data requires --confirm-host ${real_host}"
    [ -n "$backup_dir" ] || die "--purge-data requires --backup DIR (a verified backup kept outside ${DATA_DIR})"
    [ -d "$backup_dir" ] || die "backup directory not found: ${backup_dir}"
    backup_real="$(readlink -f "$backup_dir")"
    data_real="$(readlink -f "$data")"
    case "${backup_real}/" in
      "${data_real}/"*) die "the backup must be kept outside the data directory (${data})" ;;
    esac
    [ -x "$(monitor_bin)" ] || die "the installed binary is needed to verify the backup"
    [ -f "$cfg" ] || die "missing configuration needed to verify backup: ${cfg}"
    monitor_cmd backup-verify -config "$cfg" -dir "$backup_real" >/dev/null || \
      die "backup verification failed; nothing removed"
    if [ "$DRY_RUN" = "0" ]; then
      keys_copy="${backup_real%/}.keys"
      [ ! -e "$keys_copy" ] || die "${keys_copy} already exists; refusing to overwrite keys copy"
      [ -d "${data}/keys" ] || die "keys directory missing: ${data}/keys"
      cp -a "${data}/keys" "$keys_copy"
      chmod 0700 "$keys_copy"
    fi
  fi

  remove_unit_file "$UNIT_NAME"
  remove_unit_file "monitor-v2-prometheus.service"
  remove_unit_file "monitor-v2-snmp-exporter.service"
  remove_unit_file "monitor-v2-blackbox.service"
  systemctl_do daemon-reload || true

  if [ "$DRY_RUN" = "1" ]; then
    record "dry-run: uninstall Monitor V2 prefix=${prefix} purge_data=${purge_data}"
    return 0
  fi

  if [ -d "$prefix" ]; then
    rm -rf --one-file-system -- "$prefix"
  fi

  if [ "$purge_data" = "1" ]; then
    release_deploy_lock
    rm -rf --one-file-system -- "$data" "$etc"
    log "uninstalled Monitor V2 and purged ${data} and ${etc} (backup at ${backup_real}, keys at ${keys_copy})"
  else
    record "uninstall-done preserved ${data} and ${etc}"
  fi
}

main "$@"
