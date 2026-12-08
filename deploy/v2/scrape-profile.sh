#!/usr/bin/env bash
set -euo pipefail

# shellcheck source-path=SCRIPTDIR
# shellcheck source=lib.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib.sh"

usage() {
  cat >&2 <<'EOF'
usage: scrape-profile.sh [common flags] [--v1-dir DIR] [--confirm-cutover] <plan|apply|revert>
  Shadow mode: requires --v1-dir (V1 directory with docker-compose.yml); apply/revert require --confirm-cutover and shadow_mode: false.
  Standalone mode (--mode standalone or auto-detected): validates and reloads Standalone Prometheus.
EOF
  exit 2
}

shadow_on() {
  local cfg shadow
  cfg="$(config_path)"
  if [ ! -f "$cfg" ]; then
    return 0
  fi
  shadow="$(json_bool_field "$cfg" "shadow_mode" || true)"
  [ "$shadow" != "false" ]
}

env_val() {
  local file key
  file="$1"
  key="$2"
  [ -f "$file" ] || return 0
  sed -n "s/^${key}=//p" "$file" | head -n1 | tr -d '"'
}

run_standalone_profile() {
  local action etc prom_cfg rules_cfg promtool_bin prom_addr code
  action="$1"
  etc="$(p "$ETC_DIR")"
  prom_cfg="${etc}/prometheus/prometheus.yml"
  rules_cfg="${etc}/prometheus/monitor-v2.rules.yml"

  if [ "$action" = "revert" ]; then
    die "revert applies only to V1 docker-compose overrides; Standalone owns ${prom_cfg} directly"
  fi
  [ -f "$prom_cfg" ] || die "Standalone Prometheus config missing: ${prom_cfg}"

  case "$action" in
    plan)
      printf 'Standalone scrape profile plan (%s):\n' "$prom_cfg"
      printf '  - V1 Docker Compose mutation: none (isolated Standalone stack)\n'
      printf '  - infra-isp-ping: 1s, infra/custom/player ping: 2s, infra-ap-ping: 5s\n'
      if [ -f "$rules_cfg" ]; then
        printf '  - rules file: %s\n' "$rules_cfg"
      fi
      grep -E '^[[:space:]]*-[[:space:]]*job_name:' "$prom_cfg" || true
      ;;
    apply)
      promtool_bin="$(p "$PREFIX")/current/bin/promtool"
      if [ ! -x "$promtool_bin" ]; then
        promtool_bin="$(command -v promtool || true)"
      fi
      [ -n "$promtool_bin" ] && [ -x "$promtool_bin" ] || die "promtool binary is required for Standalone scrape-profile apply"
      if [ -f "$rules_cfg" ]; then
        "$promtool_bin" check rules "$rules_cfg" >/dev/null || die "promtool check rules failed: ${rules_cfg}"
      fi
      "$promtool_bin" check config "$prom_cfg" >/dev/null || die "promtool check config failed: ${prom_cfg}"

      if [ "$DRY_RUN" = "1" ]; then
        record "dry-run: reload Standalone Prometheus via http://$(effective_prom_listen)/-/reload"
        return 0
      fi
      prom_addr="$(effective_prom_listen)"
      command -v curl >/dev/null 2>&1 || die "curl is required to reload Standalone Prometheus"
      code="$(curl -sS -X POST -o /dev/null -w '%{http_code}' --max-time 5 "http://${prom_addr}/-/reload" || true)"
      if [ "$code" = "200" ]; then
        record "reloaded Standalone Prometheus via http://${prom_addr}/-/reload"
        return 0
      fi
      if [ "$USE_SYSTEMD" = "1" ]; then
        systemctl_do reload monitor-v2-prometheus.service
        wait_http_url "http://${prom_addr}/-/ready" 30
        record "reloaded Standalone Prometheus via systemd"
        return 0
      fi
      die "failed to reload Standalone Prometheus at http://${prom_addr}/-/reload (http=${code})"
      ;;
    *)
      usage
      ;;
  esac
}

run_v1_profile() {
  local action v1_dir confirm_cutover env_file v1_env cur want key cmd_str
  action="$1"
  v1_dir="$2"
  confirm_cutover="$3"
  [ -n "$v1_dir" ] || die "--v1-dir is required in shadow mode (or pass --mode standalone)"
  [ -f "${v1_dir}/docker-compose.yml" ] || die "docker-compose.yml not found in ${v1_dir}"

  env_file="$(p "$ETC_DIR")/v2-scrape.env"
  [ -f "$env_file" ] || env_file="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/prometheus/v2-scrape.env.example"
  [ -f "$env_file" ] || die "scrape env file not found: ${env_file}"
  v1_env="${v1_dir}/.env"

  case "$action" in
    plan)
      printf '%-31s%-13s%s\n' "VARIABLE" "CURRENT" "V2_TARGET"
      while IFS='=' read -r key want; do
        case "$key" in
          ""|\#*) continue ;;
        esac
        want="${want%\"}"
        want="${want#\"}"
        cur="$(env_val "$v1_env" "$key")"
        if [ -z "$cur" ]; then
          cur="(default)"
        fi
        printf '%-31s%-13s%s\n' "$key" "$cur" "$want"
      done <"$env_file"
      ;;
    apply)
      if [ "$confirm_cutover" != "1" ]; then
        die "--confirm-cutover is required to apply V2 scrape profile to V1 docker-compose"
      fi
      if shadow_on; then
        die "refused: shadow mode is still active in $(config_path); V1 prometheus cannot be modified until shadow_mode is false"
      fi
      cmd_str="docker compose -f ${v1_dir}/docker-compose.yml"
      if [ -f "$v1_env" ]; then
        cmd_str="${cmd_str} --env-file ${v1_env}"
      fi
      cmd_str="${cmd_str} --env-file ${env_file} up -d --no-deps prometheus bigscreen"
      if [ "$DRY_RUN" = "1" ]; then
        printf '%s\n' "$cmd_str"
        return 0
      fi
      if [ -f "$v1_env" ]; then
        docker compose -f "${v1_dir}/docker-compose.yml" --env-file "$v1_env" --env-file "$env_file" up -d --no-deps prometheus bigscreen
      else
        docker compose -f "${v1_dir}/docker-compose.yml" --env-file "$env_file" up -d --no-deps prometheus bigscreen
      fi
      record "applied V2 scrape profile to ${v1_dir} via ${env_file}"
      ;;
    revert)
      if [ "$confirm_cutover" != "1" ]; then
        die "--confirm-cutover is required to revert V1 docker-compose scrape profile"
      fi
      cmd_str="docker compose -f ${v1_dir}/docker-compose.yml"
      if [ -f "$v1_env" ]; then
        cmd_str="${cmd_str} --env-file ${v1_env}"
      fi
      cmd_str="${cmd_str} up -d --no-deps prometheus bigscreen"
      if [ "$DRY_RUN" = "1" ]; then
        printf '%s\n' "$cmd_str"
        return 0
      fi
      if [ -f "$v1_env" ]; then
        docker compose -f "${v1_dir}/docker-compose.yml" --env-file "$v1_env" up -d --no-deps prometheus bigscreen
      else
        docker compose -f "${v1_dir}/docker-compose.yml" up -d --no-deps prometheus bigscreen
      fi
      record "reverted V1 scrape profile in ${v1_dir}"
      ;;
    *)
      usage
      ;;
  esac
}

main() {
  local v1_dir action confirm_cutover mode i

  parse_common "$@"
  v1_dir=""
  action=""
  confirm_cutover=0
  i=0
  while [ "$i" -lt "${#REST[@]}" ]; do
    case "${REST[$i]}" in
      --v1-dir)
        i=$((i + 1))
        [ "$i" -lt "${#REST[@]}" ] || die "--v1-dir requires a directory argument"
        v1_dir="${REST[$i]}"
        ;;
      --confirm-cutover)
        confirm_cutover=1
        ;;
      plan|apply|revert)
        [ -z "$action" ] || die "unexpected extra action: ${REST[$i]}"
        action="${REST[$i]}"
        ;;
      *)
        die "unknown argument: ${REST[$i]}"
        ;;
    esac
    i=$((i + 1))
  done

  [ -n "$action" ] || usage
  if [ -n "$v1_dir" ] && [ "$DEPLOY_MODE" = "standalone" ]; then
    die "cannot combine --mode standalone with --v1-dir"
  fi

  mode="$DEPLOY_MODE"
  if [ -z "$mode" ]; then
    if [ -n "$v1_dir" ]; then
      mode="shadow"
    else
      mode="$(installed_deploy_mode)"
    fi
  fi

  if [ "$mode" = "standalone" ]; then
    run_standalone_profile "$action"
  else
    run_v1_profile "$action" "$v1_dir" "$confirm_cutover"
  fi
}

main "$@"
