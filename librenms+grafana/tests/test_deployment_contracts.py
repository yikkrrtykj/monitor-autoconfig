import ast
import importlib.util
import json
import os
import re
import shlex
import shutil
import subprocess
import sys
from pathlib import Path


ROOT = Path(__file__).resolve().parents[1]
USER_REFERENCE = "../docs/REFERENCE.md"


def read(name: str) -> str:
    return (ROOT / name).read_text(encoding="utf-8")


def _render_prometheus_config(tmp_path: Path, auto_value: str, overrides=None) -> str:
    tmp_path.mkdir(parents=True, exist_ok=True)
    shell = shutil.which("sh")
    if not shell:
        windows_shell = Path(r"C:\Program Files\Git\usr\bin\sh.exe")
        shell = str(windows_shell) if windows_shell.is_file() else ""
    if not shell:
        raise RuntimeError("POSIX shell is unavailable")
    source = read("prometheus-gen-config.sh").split("exec /bin/prometheus", 1)[0]
    harness = tmp_path / "prometheus-gen-config.sh"
    harness.write_text(source, encoding="utf-8", newline="\n")
    output = tmp_path / "prometheus.yml"
    env = os.environ.copy()
    env.pop("ISP_GATEWAY_AUTO_DISCOVER", None)
    env.update({
        "PATH": os.pathsep.join((str(Path(shell).parent), env.get("PATH", ""))),
        "PROMETHEUS_CONFIG_FILE": output.as_posix(),
        "BIGSCREEN_ISP_AUTO_DISCOVER": auto_value,
        "BIGSCREEN_ISP_IPS": "ISP-A:203.0.113.2",
        "ISP_PING": "",
        "CORE_SWITCH_PING": "",
        "DIST_SWITCH_PING": "",
        "FIREWALL_PING": "",
        "FIREWALL_SNMP_TARGETS": "",
        "FIREWALL_UNIT_SNMP_TARGETS": "",
        "SERVER_PING": "",
        "UNIFI_CONTROLLER_URL": "",
    })
    env.update(overrides or {})
    completed = subprocess.run(
        [shell, str(harness)], cwd=tmp_path, env=env,
        capture_output=True, text=True, timeout=20, check=False,
    )
    assert completed.returncode == 0, completed.stderr
    return output.read_text(encoding="utf-8")


def test_prometheus_auto_isp_uses_only_discovered_file_targets(tmp_path):
    for enabled in ("true", "1", "yes", "on", "TRUE", "YES", "ON"):
        rendered = _render_prometheus_config(tmp_path / enabled.lower(), enabled)
        assert "203.0.113.2" not in rendered
        assert "isp_targets.json" in rendered


def test_hillstone_ha_scalar_job_preserves_switch_and_uptime_contract(tmp_path):
    rendered = _render_prometheus_config(tmp_path, "true", {
        "CORE_SWITCH_PING": "core:192.0.2.20", "DIST_SWITCH_PING": "edge:192.0.2.21",
        "INTERCONNECT_SNMP_TARGETS": "stack:192.0.2.22",
        "FIREWALL_PING": "vip:192.0.2.1", "FIREWALL_SNMP_TARGETS": "192.0.2.1",
        "FIREWALL_UNIT_SNMP_TARGETS": "fw-a:192.0.2.11,fw-b:192.0.2.12",
        "SNMP_UPTIME_SCRAPE_INTERVAL": "600s", "SWITCH_IFMIB_SCRAPE_INTERVAL": "30s",
    })
    def job(name):
        return rendered.split(f'  - job_name: "{name}"', 1)[1].split('  - job_name:', 1)[0]
    ha = job("infra-fw-ha-snmp")
    assert "scrape_interval: 60s" in ha and "module: [hillstone_ha]" in ha
    assert '"192.0.2.11"' in ha and '"192.0.2.12"' in ha
    assert 'display_name: "fw-a"' in ha and 'display_name: "fw-b"' in ha
    assert 'target_label: target_ip' in ha and 'source_labels: [__param_target]' in ha
    assert all(ip not in ha for ip in ("192.0.2.1\"", "192.0.2.20", "192.0.2.21", "192.0.2.22"))
    assert "file_sd_configs" not in ha and "if_mib" not in ha
    uptime = job("infra-fw-unit-snmp")
    assert "scrape_interval: 600s" in uptime and "module: [system_uptime]" in uptime
    assert '"192.0.2.11"' in uptime and '"192.0.2.12"' in uptime
    switch = job("infra-switch-ifmib")
    assert "scrape_interval: 30s" in switch and "module: [if_mib, if_stack]" in switch
    assert '"192.0.2.22"' in switch and '"192.0.2.20"' not in switch
    assert "scrape_interval: 600s" in job("infra-switch-snmp")
    assert 'module: [if_mib]' in job("firewall-snmp")
    assert "hillstone_ha" not in job("firewall-snmp")
    empty = _render_prometheus_config(tmp_path / "empty", "true")
    empty_ha = empty.split('  - job_name: "infra-fw-ha-snmp"', 1)[1].split('  - job_name:', 1)[0]
    assert "targets: []" in empty_ha


def test_hillstone_ha_exporter_loads_one_get_no_walk_or_retries():
    compose = read("docker-compose.yml")
    fragment = compose.split("cat > /tmp/snmp-hillstone-ha.yml <<'EOF'", 1)[1].split("        EOF", 1)[0]
    assert "hillstone_ha:" in fragment
    get = fragment.split("get:", 1)[1].split("retries:", 1)[0]
    assert get.strip() == "- 1.3.6.1.4.1.28557.2.2.1.8.0"
    assert "walk:" not in fragment and "retries: 0" in fragment and "timeout: 2s" in fragment
    assert fragment.count("- name:") == 1 and "- name: sysHAStatus" in fragment
    assert "oid: 1.3.6.1.4.1.28557.2.2.1.8\n" in fragment
    assert "type: gauge" in fragment
    assert "--config.file=/tmp/snmp-hillstone-ha.yml" in compose


def test_prometheus_manual_isp_retains_public_ip_fallback(tmp_path):
    for index, disabled in enumerate(("false", "0", "no", "off", "")):
        rendered = _render_prometheus_config(tmp_path / f"manual-{index}", disabled)
        assert "203.0.113.2" in rendered


def test_every_runtime_resolver_rejects_conflicting_auto_flags(tmp_path):
    shell = shutil.which("sh") or r"C:\Program Files\Git\usr\bin\sh.exe"
    marker = 'ISP_AUTO_DISCOVERY="$(resolve_isp_auto_discovery)" || exit 1'
    for script_name in (
        "prometheus-gen-config.sh",
        "librenms-auto-config.sh",
        "render-grafana-provisioning.sh",
    ):
        source = read(script_name)
        block = source[source.index("is_true() {"):source.index(marker) + len(marker)]
        harness = tmp_path / script_name
        harness.write_text(
            "#!/bin/sh\nset -eu\n" + block + "\nprintf '%s' \"$ISP_AUTO_DISCOVERY\"\n",
            encoding="utf-8",
            newline="\n",
        )
        conflict_env = os.environ.copy()
        conflict_env.update({
            "PATH": os.pathsep.join((str(Path(shell).parent), conflict_env.get("PATH", ""))),
            "ISP_GATEWAY_AUTO_DISCOVER": "true",
            "BIGSCREEN_ISP_AUTO_DISCOVER": "false",
        })
        conflict = subprocess.run(
            [shell, str(harness)], env=conflict_env,
            capture_output=True, text=True, timeout=10, check=False,
        )
        assert conflict.returncode == 1
        assert "flags disagree" in conflict.stderr

        reverse_env = dict(conflict_env)
        reverse_env.update({
            "ISP_GATEWAY_AUTO_DISCOVER": "false",
            "BIGSCREEN_ISP_AUTO_DISCOVER": "true",
        })
        reverse = subprocess.run(
            [shell, str(harness)], env=reverse_env,
            capture_output=True, text=True, timeout=10, check=False,
        )
        assert reverse.returncode == 1
        assert "flags disagree" in reverse.stderr

        equal_env = dict(conflict_env)
        equal_env.update({
            "ISP_GATEWAY_AUTO_DISCOVER": "yes",
            "BIGSCREEN_ISP_AUTO_DISCOVER": "1",
        })
        equal = subprocess.run(
            [shell, str(harness)], env=equal_env,
            capture_output=True, text=True, timeout=10, check=False,
        )
        assert equal.returncode == 0
        assert equal.stdout == "yes"

        for legacy_value in ("true", "false"):
            legacy_env = os.environ.copy()
            legacy_env["PATH"] = os.pathsep.join((
                str(Path(shell).parent), legacy_env.get("PATH", "")
            ))
            legacy_env.pop("ISP_GATEWAY_AUTO_DISCOVER", None)
            legacy_env["BIGSCREEN_ISP_AUTO_DISCOVER"] = legacy_value
            legacy = subprocess.run(
                [shell, str(harness)], env=legacy_env,
                capture_output=True, text=True, timeout=10, check=False,
            )
            assert legacy.returncode == 0
            assert legacy.stdout == legacy_value


def test_isp_auto_mode_and_native_inventory_are_wired_to_every_runtime_consumer():
    compose = read("docker-compose.yml")
    prometheus = compose.split("  prometheus:", 1)[1].split("  alertmanager:", 1)[0]
    bridge = compose.split("  alertmanager-feishu-bridge:", 1)[1].split(
        "  snmp-exporter:", 1
    )[0]
    librenms_config = compose.split("  librenms-config:", 1)[1].split(
        "  grafana:", 1
    )[0]

    canonical_contract = (
        'ISP_GATEWAY_AUTO_DISCOVER: '
        '"${ISP_GATEWAY_AUTO_DISCOVER-${BIGSCREEN_ISP_AUTO_DISCOVER-true}}"'
    )
    legacy_contract = (
        'BIGSCREEN_ISP_AUTO_DISCOVER: '
        '"${ISP_GATEWAY_AUTO_DISCOVER-${BIGSCREEN_ISP_AUTO_DISCOVER-true}}"'
    )
    assert canonical_contract in prometheus
    assert canonical_contract in librenms_config
    assert legacy_contract in prometheus
    assert legacy_contract in librenms_config
    assert compose.count(canonical_contract) == 4
    assert compose.count(legacy_contract) == 4
    assert 'ISP_AUTO_DISCOVERY_B64="$$(b64 "$${ISP_GATEWAY_AUTO_DISCOVER-true}")"' in compose
    assert 'ISP_TARGETS_FILE: "/etc/prometheus/targets/topology/isp_targets.json"' in bridge


def test_librenms_speed_overrides_use_the_exact_identity_resolver():
    compose = read("docker-compose.yml")
    auto_config = read("librenms-auto-config.sh")

    assert "./isp-bandwidth-resolver.py:/isp-bandwidth-resolver.py:ro" in compose
    assert "['python3', '/isp-bandwidth-resolver.py']" in auto_config
    assert "'_resolver_ips'" in auto_config
    assert "$portSpeed" not in auto_config
    assert "$wanIndex" not in auto_config


def test_deploy_entrypoint_is_executable_in_git():
    tracked = subprocess.run(
        ["git", "ls-files", "-s", "--", "librenms+grafana/deploy.sh"],
        cwd=ROOT.parent,
        check=True,
        capture_output=True,
        text=True,
    ).stdout.strip()

    assert tracked.split()[0] == "100755"


def test_release_images_are_pinned_and_defaults_are_consistent():
    compose = read("docker-compose.yml")
    example = read(".env.example")

    assert ":latest" not in compose
    assert "librenms/librenms:26.6.1" in compose
    assert "crazymax/rrdcached:1.9.0-r4" in compose
    assert "SNMP_COMMUNITY=global" in example
    assert "COMPOSE_PROFILES=\n" in example
    assert "SNMP_COMMUNITY:-public" not in compose
    assert "python:3.13-slim" in compose
    assert "monitor-platform-api:local" in compose


def test_user_facing_default_password_is_exact_across_deployment_sources():
    password = "global123!@#"
    compose = read("docker-compose.yml")
    example = read(".env.example")
    platform_auth = read("platform_api/auth.py")
    platform_settings = read("platform_api/settings.py")
    librenms_setup = read("librenms-auto-config.sh")
    grafana_setup = read("grafana-setup.sh")
    pre_match = read("pre-match-check.sh")

    for key in (
        "GRAFANA_PASSWORD",
        "LIBRENMS_ADMIN_PASSWORD",
        "PLATFORM_ADMIN_PASSWORD",
    ):
        assert f"{key}={password}\n" in example
    assert compose.count("${GRAFANA_PASSWORD:-global123!@#}") == 2
    assert compose.count("${LIBRENMS_ADMIN_PASSWORD:-global123!@#}") == 2
    assert compose.count("${PLATFORM_ADMIN_PASSWORD:-global123!@#}") == 1
    assert 'default_password: str = "global123!@#"' in platform_auth
    assert '"PLATFORM_ADMIN_PASSWORD", "global123!@#",' in platform_settings
    assert 'LIBRENMS_ADMIN_PASSWORD="${LIBRENMS_ADMIN_PASSWORD:-global123!@#}"' in librenms_setup
    assert "$password = getenv('LIBRENMS_ADMIN_PASSWORD') ?: 'global123!@#';" in librenms_setup
    assert 'GRAFANA_PASSWORD="${GRAFANA_PASSWORD:-global123!@#}"' in grafana_setup
    assert 'GRAFANA_PASSWORD="${GRAFANA_PASSWORD:-global123!@#}"' in pre_match
    for document in ("../README.md", USER_REFERENCE):
        account_line = next(
            (line for line in read(document).splitlines() if "默认密码" in line),
            "",
        )
        for product in ("Grafana", "LibreNMS", "控制台"):
            assert product in account_line, document
        assert "`admin`" in account_line and f"`{password}`" in account_line, document

    # User-facing password convergence must not change internal MariaDB or SNMP credentials.
    assert "SNMP_COMMUNITY=global\n" in example
    assert "MYSQL_ROOT_PASSWORD: librenms_root" in compose
    assert "GRAFANA_PASSWORD=root" not in example
    assert "LIBRENMS_ADMIN_PASSWORD=librenms123" not in example
    assert "PLATFORM_ADMIN_PASSWORD=global\n" not in example


def test_player_target_generator_streams_and_refreshes_stage_fdb():
    compose = read("docker-compose.yml")
    example = read(".env.example")

    # Tournament-switch discovery must produce visible progress instead of
    # buffering every line until the full run ends.
    assert "python3 -u /generate-player-targets.py 2>&1" in compose
    assert 'output="$$(python3 /generate-player-targets.py' not in compose
    # Quiet live clients are prompted before the stage MAC table is read.
    assert 'PLAYER_REFRESH_FDB: "${PLAYER_REFRESH_FDB:-true}"' in compose
    assert "PLAYER_REFRESH_FDB=true" in example
    assert 'PROMETHEUS_URL: "http://prometheus:9090"' in compose
    assert 'PLAYER_TARGET_HISTORY_LOOKBACK: "${PLAYER_TARGET_HISTORY_LOOKBACK:-24h}"' in compose
    assert "PLAYER_TARGET_HISTORY_LOOKBACK=24h" in example
    assert 'PLAYER_SWITCH_FULL_SCAN_INTERVAL: "${PLAYER_SWITCH_FULL_SCAN_INTERVAL:-21600}"' in compose
    assert "PLAYER_SWITCH_FULL_SCAN_INTERVAL=21600" in example
    player_service = compose.split("  player-targets:", 1)[1].split("  topology-collector:", 1)[0]
    assert "./target_utils.py:/target_utils.py:ro" in player_service
    assert 'EVENT_NAME: "${EVENT_NAME:-}"' in player_service
    assert "env-export-shell /config/.env" in player_service
    assert "EVENT_NAME TOURNAMENT_SWITCHES" in player_service
    assert "SWITCH_DISCOVERY_RANGE" not in player_service
    assert 'export PLAYER_SWITCH_FORCE_FULL_SCAN=true' in compose


def test_runtime_env_batch_load_is_safe_and_complete_for_container_consumers(tmp_path):
    compose = read("docker-compose.yml")
    platform_config_path = ROOT / "platform_config.py"
    platform_config_tree = ast.parse(platform_config_path.read_text(encoding="utf-8"))
    local_dependencies = set()
    for node in ast.walk(platform_config_tree):
        if isinstance(node, ast.ImportFrom) and node.module:
            module = node.module.split(".", 1)[0]
            if (ROOT / f"{module}.py").is_file():
                local_dependencies.add(module)
        elif isinstance(node, ast.Import):
            for imported in node.names:
                module = imported.name.split(".", 1)[0]
                if (ROOT / f"{module}.py").is_file():
                    local_dependencies.add(module)

    assert local_dependencies == {"version_info"}
    service_blocks = {
        "player-targets": compose.split("  player-targets:", 1)[1].split(
            "  topology-collector:", 1
        )[0],
        "topology-collector": compose.split("  topology-collector:", 1)[1].split(
            "  bigscreen:", 1
        )[0],
    }
    assert compose.count("python3 /platform_config.py env-export-shell /config/.env") == 2

    for service_name, service_block in service_blocks.items():
        assert service_block.count("python3 /platform_config.py env-export-shell") == 1
        assert "python3 /platform_config.py env-get" not in service_block
        assert "load_env_key()" not in service_block
        assert "for key in" not in service_block
        assert 'eval "$$runtime_env_exports"' in service_block
        assert "source /config/.env" not in service_block
        assert "./platform_config.py:/platform_config.py:ro" in service_block
        for dependency in local_dependencies:
            assert f"./{dependency}.py:/{dependency}.py:ro" in service_block

        runtime_root = tmp_path / service_name
        runtime_root.mkdir()
        shutil.copy2(platform_config_path, runtime_root / "platform_config.py")
        for dependency in local_dependencies:
            shutil.copy2(ROOT / f"{dependency}.py", runtime_root / f"{dependency}.py")

        def run_cli(*arguments):
            return subprocess.run(
                [sys.executable, str(runtime_root / "platform_config.py"), *arguments],
                cwd=runtime_root,
                capture_output=True,
                text=True,
                check=False,
            )

        env_file = runtime_root / ".env"
        env_file.write_text("EVENT_NAME=\n", encoding="utf-8")
        empty_result = run_cli("env-get", str(env_file), "EVENT_NAME")
        assert empty_result.returncode == 0
        assert empty_result.stdout == ""
        assert empty_result.stderr == ""

        env_file.write_text("EVENT_NAME=Singapore\n", encoding="utf-8")
        populated_result = run_cli("env-get", str(env_file), "EVENT_NAME")
        assert populated_result.returncode == 0
        assert populated_result.stdout == "Singapore"
        assert populated_result.stderr == ""

        missing_result = run_cli("env-get", str(env_file), "MISSING_VALUE")
        assert missing_result.returncode != 0
        assert missing_result.stdout == ""

        expected_values = {
            "EVENT_NAME": "",
            "SWITCH_DISCOVERY_RETENTION_SECONDS": "86400",
            "PASSWORD": "global123!@#",
            "JSON": '{"a":"b c"}',
            "TEXT": "hello world",
            "DOLLAR": "$HOME $(printf unsafe)",
            "QUOTE": 'it\'s "quoted"',
        }
        env_file.write_text(
            "SWITCH_DISCOVERY_RETENTION_SECONDS=86400  # keep offline devices for 24h\n"
            + "\n".join(
                f"{key}={value}"
                for key, value in expected_values.items()
                if key != "SWITCH_DISCOVERY_RETENTION_SECONDS"
            )
            + "\n",
            encoding="utf-8",
        )
        retention_result = run_cli(
            "env-get", str(env_file), "SWITCH_DISCOVERY_RETENTION_SECONDS"
        )
        assert retention_result.returncode == 0
        assert retention_result.stdout == "86400"
        assert retention_result.stderr == ""
        batch_result = run_cli(
            "env-export-shell",
            str(env_file),
            *expected_values,
            "MISSING_VALUE",
        )
        assert batch_result.returncode == 0
        assert batch_result.stderr == ""

        exported_values = {}
        for line in batch_result.stdout.splitlines():
            command, assignment = shlex.split(line, posix=True)
            key, value = assignment.split("=", 1)
            assert command == "export"
            exported_values[key] = value
        assert exported_values == expected_values
        assert "MISSING_VALUE" not in batch_result.stdout

        invalid_key_result = run_cli(
            "env-export-shell", str(env_file), "EVENT_NAME;printf unsafe"
        )
        assert invalid_key_result.returncode != 0
        assert invalid_key_result.stdout == ""
        assert "invalid environment key" in invalid_key_result.stderr


def test_fresh_appliance_has_no_implicit_network_scan_targets():
    compose = read("docker-compose.yml")
    example = read(".env.example")
    auto_config = read("librenms-auto-config.sh")

    for key in (
        "LIBRENMS_DISCOVERY_TARGETS",
        "FIREWALL_DISCOVERY_RANGE",
        "CORE_SWITCH_PING",
        "DIST_SWITCH_PING",
        "TOURNAMENT_SWITCHES",
        "PLAYER_SUBNETS",
        "WIRELESS_SUBNETS",
        "PLAYER_GATEWAYS",
    ):
        assert f"{key}=\n" in example

    assert 'LIBRENMS_CORE_IP: "${LIBRENMS_CORE_IP:-}"' in compose
    assert compose.count(
        'LIBRENMS_DISCOVERY_TARGETS: "${LIBRENMS_DISCOVERY_TARGETS:-}"'
    ) == 2
    assert 'FIREWALL_DISCOVERY_RANGE: "${FIREWALL_DISCOVERY_RANGE:-}"' in compose
    assert 'CORE_IP="${_core:-}"' in auto_config
    assert 'DISCOVERY_TARGETS="${LIBRENMS_DISCOVERY_TARGETS:-}"' in auto_config
    assert 'FIREWALL_DISCOVERY_RANGE="${FIREWALL_DISCOVERY_RANGE:-}"' in auto_config
    for unsafe_default in (
        '${LIBRENMS_CORE_IP:-192.168.10.254}',
        '${LIBRENMS_DISCOVERY_TARGETS:-192.168.10.1-100,192.168.10.254}',
        '${FIREWALL_DISCOVERY_RANGE:-192.168.9.0/24}',
        'CORE_IP="${_core:-192.168.10.254}"',
    ):
        assert unsafe_default not in compose
        assert unsafe_default not in auto_config


def test_sysname_changes_are_confirmed_before_notification():
    compose = read("docker-compose.yml")
    example = read(".env.example")

    assert 'SYSNAME_CHANGE_CONFIRM_POLLS: "${SYSNAME_CHANGE_CONFIRM_POLLS:-2}"' in compose
    assert "SYSNAME_CHANGE_CONFIRM_POLLS=2" in example


def test_ap_ping_uses_controller_heartbeat_without_switch_polling():
    compose = read("docker-compose.yml")
    example = read(".env.example")
    bridge = read("alertmanager-feishu-bridge.py")

    assert (
        'UNIFI_AP_CONTROLLER_LAST_SEEN_MAX_AGE_SECONDS: '
        '"${UNIFI_AP_CONTROLLER_LAST_SEEN_MAX_AGE_SECONDS:-30}"'
    ) in compose
    assert "UNIFI_AP_CONTROLLER_LAST_SEEN_MAX_AGE_SECONDS=30" in example
    assert 'device.get("last_seen")' in bridge
    assert "_unifi_controller_heartbeat_fresh" in bridge


def test_feishu_ws_sidecar_is_profile_gated_and_optional():
    compose = read("docker-compose.yml")
    env = read(".env.example")
    apply = read("apply-env.sh")
    platform_dockerfile = read("docker/platform-api/Dockerfile")
    # The long-connection sidecar only runs behind the feishu profile, so a
    # deployment without a self-built app never starts it.
    assert "feishu-ws:" in compose
    assert 'profiles: ["feishu"]' in compose
    # Setting the app id auto-activates the profile so operators don't hand-edit
    # COMPOSE_PROFILES after pasting the secret.
    assert "FEISHU_APP_ID" in apply and "feishu" in apply
    # Console apply runs inside platform-api, so the sidecar must not require a
    # second local build context that only exists on the host filesystem.
    feishu_service = compose.split("  feishu-ws:", 1)[1].split("  player-targets:", 1)[0]
    assert "${PLATFORM_API_IMAGE:-monitor-platform-api:local}" in feishu_service
    assert "docker/feishu-ws" not in feishu_service
    assert "pull_policy: never" in feishu_service
    assert "lark-oapi==1.7.1" in platform_dockerfile
    assert "DEVICE_PENDING_DELETE_ENABLED=false" in env
    assert "公司长期 Monitoring VM" in env
    assert "card.action.trigger" in env
    assert "FEISHU_APP_ID=" in env


def test_alert_bridge_mounts_its_split_runtime_modules():
    compose = read("docker-compose.yml")
    bridge_service = compose.split("  alertmanager-feishu-bridge:", 1)[1].split("  librenms:", 1)[0]

    assert "./alertmanager-feishu-bridge.py:/app/bridge.py:ro" in bridge_service
    assert "./feishu_bridge:/app/feishu_bridge:ro" in bridge_service
    for old_mount in (
        "./bridge_interconnect_watcher.py:/app/bridge_interconnect_watcher.py:ro",
        "./bridge_isp_watcher.py:/app/bridge_isp_watcher.py:ro",
        "./bridge_online_identity.py:/app/bridge_online_identity.py:ro",
        "./bridge_resource_watcher.py:/app/bridge_resource_watcher.py:ro",
        "./bridge_sysname_watcher.py:/app/bridge_sysname_watcher.py:ro",
        "./feishu_delivery.py:/app/feishu_delivery.py:ro",
    ):
        assert old_mount not in bridge_service
    assert "./librenms_client.py:/app/librenms_client.py:ro" in bridge_service
    assert "./network_syslog.py:/app/network_syslog.py:ro" in bridge_service
    assert "./lag_ownership.py:/app/lag_ownership.py:ro" in bridge_service
    assert 'LIBRENMS_API_TIMEOUT: "${LIBRENMS_API_TIMEOUT:-5}"' in bridge_service
    assert 'INTERCONNECT_STATE_FILE: "${INTERCONNECT_STATE_FILE:-}"' in bridge_service
    assert "- bridge-state:/bridge-state" in bridge_service


def test_alert_bridge_runtime_modules_are_packaged_without_legacy_roots():
    package = ROOT / "feishu_bridge"
    bridge = read("alertmanager-feishu-bridge.py")
    expected_modules = {
        "alert_reason.py": "from feishu_bridge.alert_reason import (",
        "card_presentation.py": "from feishu_bridge.card_presentation import (",
        "delivery.py": "from feishu_bridge.delivery import FeishuDelivery",
        "device_model.py": "from feishu_bridge.device_model import (",
        "device_name.py": "from feishu_bridge.device_name import (",
        "interconnect_watcher.py": "from feishu_bridge.interconnect_watcher import InterconnectWatcher",
        "isp_watcher.py": "from feishu_bridge.isp_watcher import IspBandwidthWatcher",
        "inspection_pagination.py": "from feishu_bridge.inspection_pagination import (",
        "online_identity.py": "from feishu_bridge.online_identity import OnlineIdentityService",
        "resource_watcher.py": "from feishu_bridge.resource_watcher import ResourceWatcher",
        "sysname_watcher.py": "from feishu_bridge.sysname_watcher import SysnameChangeWatcher",
    }

    assert package.is_dir()
    assert (package / "__init__.py").is_file()
    for module_name, import_line in expected_modules.items():
        assert (package / module_name).is_file()
        assert import_line in bridge

    for old_name in (
        "feishu_delivery.py",
        "bridge_interconnect_watcher.py",
        "bridge_isp_watcher.py",
        "bridge_online_identity.py",
        "bridge_resource_watcher.py",
        "bridge_sysname_watcher.py",
    ):
        assert not (ROOT / old_name).exists()

    for shared_name in ("network_syslog.py", "lag_ownership.py", "librenms_client.py"):
        assert (ROOT / shared_name).is_file()
        assert not (package / shared_name).exists()


def test_alert_bridge_delegates_interconnect_watching_without_moving_shared_domains():
    bridge = read("alertmanager-feishu-bridge.py")
    watcher = read("feishu_bridge/interconnect_watcher.py")

    assert "from feishu_bridge.interconnect_watcher import InterconnectWatcher" in bridge
    assert "_INTERCONNECT_WATCHER = InterconnectWatcher(" in bridge
    assert "return _INTERCONNECT_WATCHER.run()" in bridge
    assert 'start_watcher("interconnect", interconnect_watcher)' in bridge
    assert "INTERCONNECT_ALERT_ENABLED =" in bridge
    assert "INTERCONNECT_ALERT_FOR_SECONDS =" in bridge
    assert "INTERCONNECT_ALERT_POLL_INTERVAL =" in bridge
    assert "INTERCONNECT_ALERT_JOBS =" in bridge
    assert "INTERCONNECT_PORT_FILTER =" in bridge
    assert "INTERCONNECT_STATE_FILE =" in bridge
    assert "LINK_ERRDISABLE_EVENTS = {}" in bridge
    assert "LINK_AGGREGATE_EVENTS = {}" in bridge
    assert "LINK_EVENT_MERGE_LOCK = threading.Lock()" in bridge
    assert "def find_errdisable_merge_candidate(" in bridge
    assert "def complete_interconnect_merge(" in bridge
    assert "def load_topology_edges(" in bridge
    assert "load_topology_edges=load_topology_edges" in bridge
    assert "normalize_label=_norm_label" in bridge
    assert "audit_port_key=_audit_port_key" in bridge
    assert "find_merge_candidate=find_errdisable_merge_candidate" in bridge
    assert "complete_merge=complete_interconnect_merge" in bridge
    for helper in (
        "build_topology_parents",
        "is_down_symptom",
        "count_down_descendants",
        "recovery_ready",
        "device_retirement_due",
    ):
        assert f"def {helper}(" in bridge
        assert f"def {helper}(" not in watcher
    assert "class InterconnectWatcher:" in watcher
    assert "def load_interconnect_alert_states(" in watcher
    assert "def save_interconnect_alert_states(" in watcher
    assert "def classify_interconnect(" in watcher
    assert "def build_peer_map(" in watcher
    assert "def resolve_peer_switch(" in watcher
    for helper in (
        "load_interconnect_alert_states",
        "save_interconnect_alert_states",
        "classify_interconnect",
        "fetch_interconnect_members",
        "fetch_interconnect_ports",
        "build_peer_map",
        "resolve_peer_switch",
    ):
        assert f"def {helper}(" not in bridge
    assert "watched aggregates total={len(ports)} degraded={degraded}" in watcher
    assert "down={down}" not in watcher
    assert "import alertmanager" not in watcher
    assert "os.environ" not in watcher
    assert "threading" not in watcher


def test_alert_bridge_delegates_sysname_watching_to_its_split_runtime_module():
    bridge = read("alertmanager-feishu-bridge.py")
    watcher = read("feishu_bridge/sysname_watcher.py")

    assert "from feishu_bridge.sysname_watcher import SysnameChangeWatcher" in bridge
    assert "_SYSNAME_WATCHER = SysnameChangeWatcher(" in bridge
    assert "return _SYSNAME_WATCHER.run()" in bridge
    assert 'start_watcher("sysname-change", sysname_change_watcher)' in bridge
    assert "SYSNAME_CHANGE_ALERT_ENABLED =" in bridge
    assert "SYSNAME_CHANGE_POLL_INTERVAL =" in bridge
    assert "SYSNAME_CHANGE_CONFIRM_POLLS =" in bridge
    assert "SYSNAME_STATE_FILE =" in bridge
    assert "pending_changes = {}" not in bridge
    assert "pending_changes = {}" in watcher


def test_alert_bridge_delegates_online_identity_to_its_split_runtime_module():
    bridge = read("alertmanager-feishu-bridge.py")
    service = read("feishu_bridge/online_identity.py")

    assert "from feishu_bridge.online_identity import OnlineIdentityService" in bridge
    assert "_ONLINE_IDENTITY = OnlineIdentityService(" in bridge
    assert "state_file=DEVICE_ONLINE_STATE_FILE" in bridge
    assert "return _ONLINE_IDENTITY.mark_notified(*values)" in bridge
    assert "return _ONLINE_IDENTITY.migrate(primary, *legacy_values)" in bridge
    assert "return _ONLINE_IDENTITY.send_once(card, *identity_values)" in bridge
    assert "return _ONLINE_IDENTITY.send_new_lifecycle(card, *identity_values)" in bridge
    assert "DEVICE_ONLINE_STATE_LOCK" not in bridge
    assert "DEVICE_ONLINE_INFLIGHT" not in bridge
    assert "_load_json_set(DEVICE_ONLINE_STATE_FILE)" not in bridge
    assert "_save_json_set(DEVICE_ONLINE_STATE_FILE" not in bridge
    assert "_ONLINE_IDENTITY.known_identities()" in bridge
    assert "import threading" in service
    assert "import alertmanager" not in service
    assert "import feishu" not in service
    assert "import librenms" not in service


def test_named_volume_and_bind_mount_contract_is_not_mixed():
    compose = read("docker-compose.yml")

    assert "- prometheus-data:/prometheus" in compose
    assert "- grafana-data:/var/lib/grafana" in compose
    assert "./prometheus-data:/prometheus-data" not in compose
    assert "./grafana-data:/grafana-data" not in compose
    assert "  librenms-db-data:\n" not in compose
    assert "  librenms-data:\n" not in compose


def test_bigscreen_runtime_config_is_encoded_before_javascript_embedding():
    compose = read("docker-compose.yml")

    assert 'TITLE_B64="$$(b64 "$${BIGSCREEN_TITLE:-}")"' in compose
    assert 'title: decodeConfigValue("$$TITLE_B64")' in compose
    assert 'TEAM_ORDERS_B64="$$(b64 "$${BIGSCREEN_TEAM_ORDERS:-}")"' in compose
    assert 'teamOrders: decodeConfigValue("$$TEAM_ORDERS_B64")' in compose
    bigscreen = compose.split("\n  bigscreen:\n", 1)[1].split("\n  grafana-setup:\n", 1)[0]
    assert 'FIREWALL_PING: "${FIREWALL_PING:-}"' in bigscreen
    assert 'FIREWALL_TARGETS_B64="$$(b64 "$${FIREWALL_PING:-}")"' in bigscreen
    assert 'firewallPing: decodeConfigValue("$$FIREWALL_TARGETS_B64")' in bigscreen
    assert 'title: "$${BIGSCREEN_TITLE:-}"' not in compose


def test_control_basic_section_only_contains_event_name_and_layout():
    config_editor = read("bigscreen/config/config-editor.js")
    config_model = read("bigscreen/config/config-model.js")
    basic = config_editor.split("<h3>基础</h3>", 1)[1].split("</section>", 1)[0]

    assert 'configInput("event.name", "赛事名称"' in basic
    assert 'configInput("event.default_layout", "默认赛制"' in basic
    assert "teamOrderConfigMarkup()" in basic
    assert "data-team-order-slot" in config_editor
    assert "data-team-order-reset" in config_editor
    assert "event.security_mode" not in basic
    assert "event.public_base_url" not in basic
    assert "delete value.event.security_mode" in config_model
    assert "delete value.event.public_base_url" in config_model


def test_bigscreen_config_model_is_loaded_before_app_and_owns_only_pure_helpers():
    app = read("bigscreen/app.js")
    config_editor = read("bigscreen/config/config-editor.js")
    config_model = read("bigscreen/config/config-model.js")
    index = read("bigscreen/index.html")

    assert "model: window.BSConfigModel" in app
    assert "} = model;" in config_editor
    for name in (
        "cloneControlConfig",
        "asConfigArray",
        "configScalar",
        "csvText",
        "splitConfigList",
        "controlConfigDefaults",
        "configPathGet",
        "configPathSet",
        "expandIpRangeText",
    ):
        assert f"function {name}(" in config_model
        assert f"function {name}(" not in app
        assert f"function {name}(" not in config_editor
    assert "document." not in config_model
    assert "fetch(" not in config_model
    assert "postPlatform" not in config_model
    assert "dirty" not in config_model
    assert "applyInProgress" not in config_model
    assert "config/config-model.js?v=20261125bc" in index
    assert index.index("config/config-model.js?v=20261125bc") < index.index("config/config-editor.js?v=20261126a")


def test_bigscreen_config_editor_is_loaded_before_app_and_owns_editor_state_and_dom():
    app = read("bigscreen/app.js")
    config_editor = read("bigscreen/config/config-editor.js")
    index = read("bigscreen/index.html")

    assert "function createConfigEditor(" in config_editor
    assert "return { bind, render, isApplyInProgress };" in config_editor
    assert "const configEditor = createConfigEditor({" in app
    assert "configEditor.render(snapshot.platformConfig, snapshot.dhcpSettings)" in app
    assert "configEditor.isApplyInProgress()" in app
    assert "configEditor.bind()" in app
    for token in (
        "function renderControlConfigForm(",
        "function collectControlConfigForm(",
        "function renderConfigEditor(",
        "function runConfigAction(",
        "dataset.telnetDirty",
        "configResultSticky",
        "controlConfigImportFile",
    ):
        assert token in config_editor
        assert token not in app
    assert "config/config-editor.js?v=20261126a" in index
    assert index.index("config/config-model.js?v=20261125bc") < index.index("config/config-editor.js?v=20261126a")
    assert index.index("config/config-editor.js?v=20261126a") < index.index("app.js?v=20261202i18nfix")


def test_bigscreen_dhcp_model_is_loaded_before_app_and_owns_only_pure_helpers():
    app = read("bigscreen/app.js")
    dhcp_model = read("bigscreen/dhcp/dhcp-model.js")
    dhcp_panel = read("bigscreen/dhcp/dhcp-panel.js")
    index = read("bigscreen/index.html")

    assert "} = model;" in dhcp_panel
    for name in (
        "dhcpRangeAddresses",
        "compactDhcpAddresses",
        "dhcpPoolKey",
        "dhcpIpv4Number",
        "dhcpPoolMatchesSearch",
        "dhcpPoolMatchesFilter",
        "dhcpPoolSortValue",
        "compareDhcpPools",
        "buildDhcpAddressContext",
        "dhcpAddressState",
    ):
        assert f"function {name}(" in dhcp_model
        assert f"function {name}(" not in app
        assert f"function {name}(" not in dhcp_panel
    for token in (
        "document.",
        "querySelector",
        "fetch(",
        "BSApi",
        "setTimeout",
        "setInterval",
        "activePageId",
        "dhcpTimer",
        "dhcpSelectedPoolKey",
        "dhcpPoolSearchText",
        "dhcpPoolFilterValue",
    ):
        assert token not in dhcp_model
    assert "dhcp/dhcp-model.js?v=20260827a" in index
    assert index.index("dhcp/dhcp-model.js?v=20260827a") < index.index("dhcp/dhcp-panel.js?v=20261202i18n")


def test_bigscreen_dhcp_panel_owns_page_state_dom_api_and_refresh_lifecycle():
    app = read("bigscreen/app.js")
    panel = read("bigscreen/dhcp/dhcp-panel.js")
    index = read("bigscreen/index.html")

    assert "const { createDhcpPanel } = window.BSDhcpPanel;" in app
    assert "const dhcpPanel = createDhcpPanel({" in app
    assert "return { start, stop, redraw, hasScheduledRefresh };" in panel
    assert "dhcpPanel.start()" in app
    assert "dhcpPanel.stop()" in app
    assert "dhcpPanel.hasScheduledRefresh()" in app
    for token in (
        "dhcpTimer",
        "dhcpSeq",
        "dhcpRefreshing",
        "dhcpHasData",
        "dhcpLastPayload",
        "dhcpBindingPayload",
        "dhcpBindingsRefreshing",
        "dhcpSelectedPoolKey",
        "dhcpPoolSearchText",
        "dhcpPoolFilterValue",
    ):
        assert token in panel
        assert token not in app
    for name in (
        "dhcpSummaryCard",
        "dhcpPoolCard",
        "renderDhcpPoolBrowser",
        "dhcpAddressMap",
        "renderDhcpDashboard",
        "refreshDhcpBindings",
        "scheduleDhcpRefresh",
        "refreshDhcpDashboard",
    ):
        assert f"function {name}(" in panel
        assert f"function {name}(" not in app
    for selector in (
        "dhcpStatus",
        "dhcpSummary",
        "dhcpPools",
        "dhcpRefresh",
        "dhcpBindings",
        "dhcpBindingsStatus",
        "dhcpPoolSearch",
        "dhcpPoolFilter",
        "dhcpPoolCount",
        "dhcpFootnote",
        "dhcpConnection",
    ):
        assert selector in panel
        assert selector not in app
    assert "fetchDhcpDashboard(force)" in panel
    assert "fetchDhcpBindings()" in panel
    assert "fetchDhcpDashboard(" not in app
    assert "fetchDhcpBindings(" not in app
    assert 'document.addEventListener("visibilitychange"' in panel
    assert 'document.addEventListener("visibilitychange"' not in app
    assert "Math.max(30, Number(seconds || 60)) * 1000" in panel
    assert "seq !== dhcpSeq" in panel
    assert "dhcp/dhcp-panel.js?v=20261202i18n" in index
    assert index.index("dhcp/dhcp-model.js?v=20260827a") < index.index("dhcp/dhcp-panel.js?v=20261202i18n")
    assert index.index("dhcp/dhcp-panel.js?v=20261202i18n") < index.index("app.js?v=20261202i18nfix")


def test_control_number_inputs_do_not_expose_or_react_to_wheel_spinners():
    config_editor = read("bigscreen/config/config-editor.js")
    css = read("bigscreen/platform.css")

    assert 'configForm.addEventListener("wheel"' in config_editor
    assert 'input.type === "number"' in config_editor
    assert "input.blur()" in config_editor
    assert 'input[type="number"]::-webkit-inner-spin-button' in css
    assert "-webkit-appearance: none" in css
    assert "-moz-appearance: textfield" in css


def test_switch_editor_reserves_a_full_column_for_management_ip():
    css = read("bigscreen/platform.css")
    block = css.split(
        '.config-list[data-config-list="stage_switches"] .config-list-row,', 1,
    )[1].split("}", 1)[0]

    assert 'data-config-list="access_switches"' in block
    assert (
        "grid-template-columns: minmax(0, 0.85fr) "
        "minmax(0, 1fr) 58px;"
    ) in block


def test_screen_title_links_back_to_home():
    html = read("bigscreen/index.html")
    css = read("bigscreen/platform.css")

    assert 'class="screen-title-link"' in html
    assert 'id="screenHomeLink" href="/" aria-label="返回首页"' in html
    assert ".screen-title-link" in css


def test_all_bigscreen_pages_have_mobile_layout_contracts():
    app = read("bigscreen/app.js")
    wireless_panel = read("bigscreen/wireless/wireless-panel.js")
    css = read("bigscreen/platform.css")
    html = read("bigscreen/index.html")

    assert "@media (max-width: 960px)" in css
    assert ".screen.tournament-mode .tournament-panel" in css
    assert ".screen.tournament-mode .panel-grid" in css
    assert ".match-board" in css
    assert ".evidence-panel" in css
    assert ".topology-panel" in css
    assert ".wireless-table-row span::before" in css
    assert ".control-panel" in css
    assert ".dhcp-toolbar .dhcp-actions" in css
    assert ".ap-placement" in css
    assert 'data-label="IP"' in wireless_panel
    assert 'window.scrollTo({ top: 0, left: 0, behavior: "auto" })' in app
    assert "platform.css?v=20261202i18n" in html
    assert "app.js?v=20261202i18nfix" in html
    assert 'id="apPlacementSection"' in html


def test_bigscreen_ap_placement_b1_contract():
    app = read("bigscreen/app.js")
    api = read("bigscreen/api.js")
    index = read("bigscreen/index.html")
    compose = read("docker-compose.yml")
    config = read("bigscreen/config.js")
    env_example = read(".env.example")

    # The wireless page owns the new section; it must be an independent sibling
    # after the board and before the inspector, and loaded before app.js.
    assert index.index('id="wirelessBoard"') < index.index('id="apPlacementSection"')
    assert index.index('id="apPlacementSection"') < index.index('id="wirelessInspector"')
    assert index.index("wireless/wireless-panel.js") < index.index("ap-placement.js?v=20261202i18n")
    assert index.index("ap-placement.js?v=20261202i18n") < index.index("app.js?v=20261202i18nfix")
    assert "ap-placement.js?v=20261202i18n" in index

    # The data path stays authenticated and never reads the raw shadow file.
    assert 'platformApi("/network/ap-placement"' in api
    assert "fetchApPlacement" in api
    assert "ap-placement.json" not in api
    assert "createApPlacementPanel" in app
    assert "apPlacementEnabled" in app
    assert "stopWirelessPanel" in app

    # Feature flag is encoded through the existing runtime-config mechanism and
    # defaults to disabled in both deployment and static-preview config.
    assert 'BIGSCREEN_AP_PLACEMENT_ENABLED: "${BIGSCREEN_AP_PLACEMENT_ENABLED:-false}"' in compose
    assert 'AP_PLACEMENT_ENABLED_B64="$$(b64 "$${BIGSCREEN_AP_PLACEMENT_ENABLED:-false}")"' in compose
    assert 'apPlacementEnabled: decodeConfigValue("$$AP_PLACEMENT_ENABLED_B64")' in compose
    assert 'apPlacementEnabled: "false"' in config
    assert "BIGSCREEN_AP_PLACEMENT_ENABLED=false" in env_example


def test_pending_delete_is_deployment_gated_without_hiding_feishu_app_config():
    config_editor = read("bigscreen/config/config-editor.js")

    assert 'configInput("alerts.feishu_robot_token", "飞书机器人 Token"' in config_editor
    assert 'configInput("alerts.feishu_app_id", "飞书应用 App ID"' in config_editor
    assert 'configInput("alerts.feishu_app_secret", "飞书应用 App Secret"' in config_editor
    assert 'configInput("alerts.feishu_chat_id", "告警及巡检群名称或 Chat ID"' in config_editor
    assert "下载/上传" in config_editor
    assert "1000/100" in config_editor

    ws = read("feishu-ws-client.py")
    assert "poll_site_group_commands" in ws
    assert "/open-apis/im/v1/messages?" in ws
    assert 'f"{BRIDGE_URL}/bot/query"' in ws
    assert "def route_event_command(" in ws
    assert "shared-group event routing is degraded" in ws
    assert ".register_p2_im_message_receive_v1(on_message)" in ws
    assert "if INSPECTION_PAGINATION_ENABLED or DEVICE_PENDING_DELETE_ENABLED:" in ws
    assert ".register_p2_card_action_trigger(on_card_action)" in ws
    assert "def on_card_action(" in ws
    assert "def resolve_via_bridge(" in ws

    compose = read("docker-compose.yml")
    env_example = read(".env.example")
    feishu_service = compose.split("  feishu-ws:", 1)[1].split("  player-targets:", 1)[0]
    assert 'FEISHU_CHAT_ID: "${FEISHU_CHAT_ID:-}"' in feishu_service
    assert 'EVENT_NAME: "${EVENT_NAME:-}"' in feishu_service
    assert 'FEISHU_GLOBAL_HELP_RESPONDER: "${FEISHU_GLOBAL_HELP_RESPONDER:-false}"' in feishu_service
    assert 'FEISHU_BOT_OPEN_ID: "${FEISHU_BOT_OPEN_ID:-}"' in feishu_service
    assert "FEISHU_GLOBAL_HELP_RESPONDER=false" in env_example
    assert "FEISHU_BOT_OPEN_ID=" in env_example
    assert 'DEVICE_PENDING_DELETE_ENABLED: "${DEVICE_PENDING_DELETE_ENABLED:-false}"' in feishu_service
    assert 'INSPECTION_PAGINATION_ENABLED: "${INSPECTION_PAGINATION_ENABLED:-false}"' in feishu_service
    bridge_service = compose.split("  alertmanager-feishu-bridge:", 1)[1].split("  librenms:", 1)[0]
    bridge_service_only = compose.split("  alertmanager-feishu-bridge:", 1)[1].split(
        "  snmp-exporter:", 1
    )[0]
    assert 'DEVICE_PENDING_DELETE_ENABLED: "${DEVICE_PENDING_DELETE_ENABLED:-false}"' in bridge_service
    assert 'INSPECTION_PAGINATION_ENABLED: "${INSPECTION_PAGINATION_ENABLED:-false}"' in bridge_service
    assert 'SERVER_IP: "${SERVER_IP:-}"' in bridge_service
    assert 'BIGSCREEN_PORT: "${BIGSCREEN_PORT:-8088}"' in bridge_service
    assert "FEISHU_GLOBAL_HELP_RESPONDER" not in bridge_service_only
    assert "FEISHU_BOT_OPEN_ID" not in bridge_service_only
    assert "DEVICE_PENDING_DELETE_APP_RETRY_SECONDS" not in compose

    bridge = read("alertmanager-feishu-bridge.py")
    assert '"DEVICE_PENDING_DELETE_ENABLED", "false"' in bridge
    assert '"INSPECTION_PAGINATION_ENABLED", "false"' in bridge
    assert "INSPECTION_PAGINATION_ENABLED=false" in env_example
    assert "and job in jobs" in bridge
    assert "def control_console_url(" in bridge
    assert 'f"http://{SERVER_IP or \'VM-IP\'}:{BIGSCREEN_PORT}/control"' in bridge
    assert 'def resolve_pending_delete(' in bridge
    assert '"/retire/resolve"' in bridge
    assert "pending_interactive_notified" not in bridge

    reference = read(USER_REFERENCE)
    assert "DEVICE_PENDING_DELETE_ENABLED=false" in reference
    assert "DEVICE_PENDING_DELETE_ENABLED=true" in reference
    assert "公司服务器升级前必须补上" in reference


def test_manual_feishu_feature_flags_survive_config_merge(tmp_path):
    spec = importlib.util.spec_from_file_location(
        "platform_config_global_help_contract", ROOT / "platform_config.py",
    )
    platform_config = importlib.util.module_from_spec(spec)
    assert spec.loader
    spec.loader.exec_module(platform_config)

    env_file = tmp_path / ".env"
    env_file.write_text(
        "EVENT_NAME=Old\n"
        "FEISHU_GLOBAL_HELP_RESPONDER=true\n"
        "FEISHU_BOT_OPEN_ID=ou_bot\n"
        "INSPECTION_PAGINATION_ENABLED=true\n",
        encoding="utf-8",
    )
    merged = platform_config.merge_env_file(env_file, {"EVENT_NAME": "PGS"})
    assert "EVENT_NAME=PGS" in merged
    assert "FEISHU_GLOBAL_HELP_RESPONDER=true" in merged
    assert "FEISHU_BOT_OPEN_ID=ou_bot" in merged
    assert "INSPECTION_PAGINATION_ENABLED=true" in merged


def test_device_auto_delete_defaults_are_safe_and_bridge_scoped():
    compose = read("docker-compose.yml")
    example = read(".env.example")
    bridge_service = compose.split("  alertmanager-feishu-bridge:", 1)[1].split(
        "  snmp-exporter:", 1
    )[0]

    defaults = {
        "DEVICE_PENDING_DELETE_ENABLED": "false",
        "DEVICE_AUTO_DELETE_ENABLED": "false",
        "DEVICE_AUTO_DELETE_AFTER_SECONDS": "604800",
        "DEVICE_AUTO_DELETE_CHECK_INTERVAL_SECONDS": "3600",
        "DEVICE_AUTO_DELETE_DRY_RUN": "true",
        "DEVICE_AUTO_DELETE_DRY_RUN_NOTIFY": "false",
    }
    for key, value in defaults.items():
        assert f"{key}={value}\n" in example
        assert f'{key}: "${{{key}:-{value}}}"' in bridge_service

    assert "DEVICE_PENDING_DELETE_ENABLED and DEVICE_AUTO_DELETE_ENABLED" in read(
        "alertmanager-feishu-bridge.py"
    )
    reference = read(USER_REFERENCE)
    assert "DEVICE_AUTO_DELETE_DRY_RUN=true" in reference
    assert "DEVICE_AUTO_DELETE_DRY_RUN_NOTIFY=true" in reference
    assert "DEVICE_AUTO_DELETE_ENABLED=true" in reference
    assert "DELETE FROM devices" not in read("alertmanager-feishu-bridge.py")


def test_bridge_auto_delete_receives_only_explicit_protection_targets():
    compose = read("docker-compose.yml")
    bridge_service = compose.split("  alertmanager-feishu-bridge:", 1)[1].split(
        "  snmp-exporter:", 1
    )[0]
    bridge = read("alertmanager-feishu-bridge.py")

    for key in (
        "LIBRENMS_CORE_IP",
        "CORE_SWITCH_PING",
        "DIST_SWITCH_PING",
        "TOURNAMENT_SWITCHES",
        "FIREWALL_PING",
        "FIREWALL_SNMP_TARGETS",
        "FIREWALL_UNIT_SNMP_TARGETS",
        "SERVER_PING",
        "ISP_PING",
        "BIGSCREEN_ISP_IPS",
        "PLAYER_GATEWAYS",
        "INTERCONNECT_SNMP_TARGETS",
        "TOPOLOGY_DEVICES",
        "TOPOLOGY_ARP_DEVICES",
    ):
        assert f'{key}: "${{{key}:-}}"' in bridge_service
        assert f'"{key}"' in bridge
    for range_key in (
        "LIBRENMS_DISCOVERY_TARGETS",
        "FIREWALL_DISCOVERY_RANGE",
        "SWITCH_DISCOVERY_RANGE",
    ):
        assert f"{range_key}:" not in bridge_service
        assert f'"{range_key}"' not in bridge.split(
            "DEVICE_AUTO_DELETE_PROTECTION_KEYS =", 1
        )[1].split(")", 1)[0]
    assert "./target_utils.py:/app/target_utils.py:ro" in bridge_service


def test_ha_firewall_targets_reach_correct_runtime_consumers():
    compose = read("docker-compose.yml")
    auto_config = read("librenms-auto-config.sh")
    librenms_config = compose.split("  librenms-config:", 1)[1].split(
        "  grafana:", 1
    )[0]
    topology = compose.split("  topology-collector:", 1)[1].split(
        "  bigscreen:", 1
    )[0]

    assert 'FIREWALL_UNIT_SNMP_TARGETS: "${FIREWALL_UNIT_SNMP_TARGETS:-}"' in librenms_config
    assert "./target_utils.py:/target_utils.py:ro" in librenms_config
    assert '_fw_librenms_snmp="${FIREWALL_UNIT_SNMP_TARGETS:-$FIREWALL_SNMP_TARGETS}"' in auto_config
    assert 'parse_named_targets "$_fw_librenms_snmp"' in auto_config
    assert 'add_device_api "$name" "$ip" "$FIREWALL_SNMP_COMMUNITY"' in auto_config
    assert 'parse_named_targets "$FIREWALL_SNMP_TARGETS"' in auto_config
    assert auto_config.count("if (str_contains($raw, ':'))") >= 2
    assert auto_config.count("$ip = $raw;") >= 2
    assert 'FIREWALL_UNIT_SNMP_TARGETS: "${FIREWALL_UNIT_SNMP_TARGETS:-}"' in topology
    assert "FIREWALL_SNMP_TARGETS FIREWALL_UNIT_SNMP_TARGETS" in topology
    # The ordinary immediate scan remains switch-only; firewall ranges stay in
    # LibreNMS nets[] and explicit firewall add uses its own community.
    assert 'expand_targets "$DISCOVERY_TARGETS"' in auto_config
    assert 'expand_targets "${DISCOVERY_TARGETS},${FIREWALL_DISCOVERY_RANGE}"' not in auto_config


def test_retired_isp_history_is_filtered_by_current_prometheus_targets():
    controller = read("bigscreen/infra/infra-controller.js")
    assert "infraCurrentTargets" in controller
    assert "fetchTopologyTargets()" in controller
    assert "!infraCurrentTargets.has(name)" in controller


def test_loss_heatmap_splits_large_device_lists_into_two_columns():
    app = read("bigscreen/app.js")
    infra_controller = read("bigscreen/infra/infra-controller.js")
    heatmap = read("bigscreen/charts/loss-heatmap.js")
    index = read("bigscreen/index.html")
    css = read("bigscreen/style.css")

    assert "const { createLossHeatmapRenderer } = window.BSLossHeatmap;" in app
    assert "const renderLossHeatmap = createLossHeatmapRenderer({" in app
    assert 'renderLossHeatmap("lossHeatmap", activeLossSeries)' in infra_controller
    assert 'renderLossHeatmap("lossHeatmap", [])' in infra_controller
    assert 'renderNoData(document.getElementById("lossHeatmap"))' not in app
    assert "function renderHeatmap(" not in app
    assert "const splitColumns = series.length > 12" in heatmap
    assert "series.slice(0, splitAt)" in heatmap
    assert "series.slice(splitAt)" in heatmap
    assert "const bucketCount = 60" in heatmap
    assert 'point.v > 0.5 ? "bad" : point.v > 0.01 ? "warn" : "good"' in heatmap
    assert "charts/loss-heatmap.js?v=20261202i18n" in index
    assert index.index("charts/loss-heatmap.js?v=20261202i18n") < index.index("app.js?v=20261202i18nfix")
    assert ".heatmap.heatmap-split" in css
    assert "grid-template-columns: repeat(2, minmax(0, 1fr))" in css
    assert ".heatmap-axis-times > span" in css
    assert "white-space: nowrap" in css


def test_isp_and_evidence_use_business_specific_line_chart_facades():
    app = read("bigscreen/app.js")
    infra_controller = read("bigscreen/infra/infra-controller.js")
    isp_chart = read("bigscreen/charts/isp-chart.js")
    evidence_chart = read("bigscreen/charts/evidence-chart.js")
    evidence_panel = read("bigscreen/evidence/evidence-panel.js")
    index = read("bigscreen/index.html")

    assert "const { createIspChartRenderer } = window.BSIspChart;" in app
    assert "const { createEvidenceChartRenderer } = window.BSEvidenceChart;" in app
    assert "const { createEvidencePanel } = window.BSEvidencePanel;" in app
    assert "const renderIspChart = createIspChartRenderer({" in app
    assert "const renderEvidenceCharts = createEvidenceChartRenderer({" in app
    assert "const evidencePanel = createEvidencePanel({" in app
    assert "renderLineChart(" not in app
    assert "renderIspChart({" in infra_controller
    assert "renderEvidenceCharts({" not in app
    assert "renderEvidenceCharts({" in evidence_panel
    assert "createIspCarousel" not in isp_chart
    assert "ispChartMaxBps(result.name, !result.metadataConflict)" in isp_chart
    assert 'calcs: ["last", "max"]' in isp_chart
    assert "renderEvidenceSummary(summaryContainerId" in evidence_chart
    assert "const latencyGap = Math.max(5, estimateStepSeconds(latencySeries) * 3)" in evidence_chart
    assert "const successGap = Math.max(5, estimateStepSeconds(successSeries) * 3)" in evidence_chart
    assert 'calcs: ["last", "min"]' in evidence_chart
    assert 'color: "#73d17a"' in evidence_chart
    assert "charts/isp-chart.js?v=20261202i18n" in index
    assert "charts/evidence-chart.js?v=20261202i18n" in index
    assert "evidence/evidence-panel.js?v=20261202i18nfix" in index
    assert index.index("charts/line-chart.js?v=20261202i18n") < index.index("charts/isp-chart.js?v=20261202i18n")
    assert index.index("charts/line-chart.js?v=20261202i18n") < index.index("charts/evidence-chart.js?v=20261202i18n")
    assert index.index("charts/isp-chart.js?v=20261202i18n") < index.index("app.js?v=20261202i18nfix")
    assert index.index("charts/evidence-chart.js?v=20261202i18n") < index.index("evidence/evidence-panel.js?v=20261202i18nfix")
    assert index.index("evidence/evidence-panel.js?v=20261202i18nfix") < index.index("app.js?v=20261202i18nfix")


def test_wireless_panel_is_loaded_after_players_and_owns_page_controller():
    app = read("bigscreen/app.js")
    panel = read("bigscreen/wireless/wireless-panel.js")
    index = read("bigscreen/index.html")

    assert "const { createWirelessPanel } = window.BSWirelessPanel;" in app
    assert "const wirelessPanel = createWirelessPanel({" in app
    assert "wirelessPanel.start(page)" in app
    assert "wirelessPanel.stop()" in app
    assert "wirelessPanel.hasScheduledRefresh()" in app
    assert "return { start, stop, redraw, hasScheduledRefresh, clearInspector, fetchApStatus };" in panel
    for token in (
        "let wirelessTimer = null;",
        "function renderWirelessKpis(",
        "function renderWirelessControls(",
        "function renderWirelessBoard(",
        "function fetchApStatus(",
        "function renderApStrip(",
        "function refreshWirelessOverview(",
        'document.getElementById("wirelessSummary")',
        'document.getElementById("wirelessBoard")',
        'document.getElementById("wirelessRescan")',
        'fetchPlayerSnapshot(\'role="player",network="wireless"\')',
        'unpoller_device_info{type="uap"}',
    ):
        assert token in panel
        assert token not in app
    assert "function showWireless(page)" in app
    assert "triggerRescan," in app
    assert "players.js?v=20261202i18n" in index
    assert "wireless/wireless-panel.js?v=20261202i18n" in index
    assert index.index("players.js?v=20261202i18n") < index.index("wireless/wireless-panel.js?v=20261202i18n")
    assert index.index("wireless/wireless-panel.js?v=20261202i18n") < index.index("app.js?v=20261202i18nfix")


def test_tournament_panel_is_loaded_after_players_and_owns_page_controller():
    app = read("bigscreen/app.js")
    panel = read("bigscreen/tournament/tournament-panel.js")
    index = read("bigscreen/index.html")

    assert "const { createTournamentPanel } = window.BSTournamentPanel;" in app
    assert "const tournamentPanel = createTournamentPanel({" in app
    assert "tournamentPanel.start(page)" in app
    assert "tournamentPanel.stop()" in app
    assert "tournamentPanel.refresh(current)" in app
    assert "tournamentPanel.hasScheduledRefresh()" in app
    assert "return { start, stop, refresh, redraw, hasScheduledRefresh };" in panel
    for token in (
        "let tournamentTimer = null;",
        "let tournamentSeq = 0;",
        "function configuredTournamentPage(",
        "function renderSparkline(",
        "function renderTournamentSummary(",
        "function renderTournamentBoard(",
        "function tournamentTrendQuery(",
        "function renderTournamentTrend(",
        "async function refresh(",
        'document.getElementById("tournamentSummary")',
        'document.getElementById("tournamentBoard")',
        'document.getElementById("tournamentTrendChart")',
        'document.getElementById("tournamentRefresh")',
        'avg by (team,seat) (probe_icmp_duration_seconds{${selector},phase="rtt"})',
        "window.setInterval(() => refresh(page), 5000)",
    ):
        assert token in panel
        assert token not in app
    for shared_token in (
        "function teamName(",
        "function tournamentSelector(",
        "function latencyUrlForPlayer(",
        "async function fetchPlayerSnapshot(",
    ):
        assert shared_token in app
        assert shared_token not in panel
    assert "function showTournament(page)" in app
    assert "infraController.start();" in app
    assert "infraController.enterTournamentMode();" in app
    assert "startInfraRefresh" not in app
    assert "ispCarousel" not in panel
    assert "controlPanel" not in panel
    assert "players.js?v=20261202i18n" in index
    assert "tournament/tournament-panel.js?v=20261202i18n" in index
    assert index.index("players.js?v=20261202i18n") < index.index("tournament/tournament-panel.js?v=20261202i18n")
    assert index.index("tournament/tournament-panel.js?v=20261202i18n") < index.index("app.js?v=20261202i18nfix")


def test_infra_controller_owns_refresh_rendering_and_isp_lifecycle():
    app = read("bigscreen/app.js")
    controller = read("bigscreen/infra/infra-controller.js")
    index = read("bigscreen/index.html")

    assert "const { createInfraController } = window.BSInfraController;" in app
    assert "const infraController = createInfraController({" in app
    assert "overviewPanel.start();" in app
    assert "infraController.enterTournamentMode();" in app
    assert "infraController.start();" in app
    assert "infraController.stop();" in app
    assert "infraController.hasScheduledRefresh()" in app
    assert "infraController.refreshForResize();" in app
    assert "return { createInfraController };" in controller
    assert "return {\n      start,\n      stop,\n      redraw,\n      enterInfraMode,\n      enterTournamentMode,\n      hasScheduledRefresh,\n      refreshForResize\n    };" in controller
    for token in (
        "let gaugeTimer = null;",
        "let chartTimer = null;",
        "let seenUpTimer = null;",
        "let infraSeenUp = null;",
        "let infraCurrentTargets = null;",
        "let gaugeSeq = 0;",
        "let chartSeq = 0;",
        "let stageDeviceRegexCache = null;",
        "let ispTrafficResults = [];",
        "function stageDevicePattern()",
        "function renderGaugeGrid(",
        "function renderIspPanels(",
        "async function refreshInfraSeenUp()",
        "async function refreshGauges()",
        "async function refreshCharts()",
        "const ispCarousel = createIspCarousel({",
        "window.setInterval(refreshGauges, 5000)",
        "window.setInterval(refreshCharts, 5000)",
        "window.setInterval(refreshInfraSeenUp, 30000)",
        "prometheusRangeCached(pingTrendQuery, metricName, 2)",
        "prometheusRangeCached(pingSuccessTrendQuery, metricName, 2)",
        "buildInfrastructurePingPresentation({",
    ):
        assert token in controller
        assert token not in app
    for shared_token in (
        "function activePage()",
        "function shouldRender(",
        "const renderSignatures = new Map();",
        "function renderNoData(",
        "function setVisible(",
        "function activeInfraPingQuery",
    ):
        if shared_token == "function activeInfraPingQuery":
            assert "activeInfraPingQuery," in app
        else:
            assert shared_token in app
        assert shared_token not in controller
    assert "isStageFilterActive: () => Boolean(activePage().kind)" in app
    assert "onDataSuccess: () => { lastDataSuccessAt = Date.now(); }" in app
    assert "clearRenderSignatures: () => renderSignatures.clear()" in app
    assert "infra/infra-controller.js?v=20261202i18n" in index
    assert index.index("isp-carousel.js?v=20260731a") < index.index("infra/infra-controller.js?v=20261202i18n")
    assert index.index("infra/infra-controller.js?v=20261202i18n") < index.index("app.js?v=20261202i18nfix")


def test_iperf_controller_is_loaded_after_pure_helpers_and_owns_browser_state_machine():
    app = read("bigscreen/app.js")
    controller = read("bigscreen/control/iperf-controller.js")
    delivery = read("bigscreen/control/delivery-panel.js")
    index = read("bigscreen/index.html")

    assert "const { createIperfController } = window.BSIperfController;" in app
    assert "const iperfController = createIperfController({" in app
    assert "iperfController.ensureMounted(element)" in delivery
    assert "iperfController.ensureMounted(element)" not in app
    assert "return { ensureMounted };" in controller
    assert "start()" not in controller
    assert "stop()" not in controller
    for token in (
        "let iperfPresets",
        "let pendingIperfRequest",
        "let activeIperfTaskId",
        "let iperfProgressTimer",
        "let iperfProgressRefreshing",
        'id="iperfConfirm"',
        'id="iperfProgress"',
        'id="iperfHistory"',
        'const iperfTaskStorageKey = "bigscreen.iperfTaskId"',
        "window.setInterval(refreshIperfProgress, 500)",
        "error.status === 409 && runningTaskId",
        '/不存在|过期/.test(status.error || "")',
        'postPlatform("/network/iperf3/stop"',
    ):
        assert token in controller
        assert token not in app
    assert "control/iperf-controller.js?v=20260912a" in index
    assert index.index("iperf.js?v=20260912a") < index.index("control/iperf-controller.js?v=20260912a")
    assert index.index("control/iperf-controller.js?v=20260912a") < index.index("control/delivery-panel.js?v=20260912b")
    assert index.index("control/delivery-panel.js?v=20260912b") < index.index("app.js?v=20261202i18nfix")


def test_delivery_panel_owns_operator_actions_and_mounts_existing_iperf_controller_once():
    app = read("bigscreen/app.js")
    panel = read("bigscreen/control/delivery-panel.js")
    controller = read("bigscreen/control/iperf-controller.js")
    index = read("bigscreen/index.html")

    assert "const { createDeliveryPanel } = window.BSDeliveryPanel;" in app
    assert "const deliveryPanel = createDeliveryPanel({" in app
    assert "deliveryPanel.render();" in app
    assert "return { render };" in panel
    assert "start" not in panel
    assert "stop" not in panel
    for token in (
        'document.getElementById("controlDelivery")',
        'element.dataset.built === "1"',
        'id="preCheckBtn"',
        'id="testAlertBtn"',
        'id="retirePendingRefreshBtn"',
        'id="retirePendingList"',
        'postPlatform("/pre-check", {})',
        'postPlatform("/test-alert", {})',
        'postPlatform("/network/retire/resolve", {',
        "fetchRetirePending()",
        "initial.enabled !== true",
        "iperfController.ensureMounted(element)",
    ):
        assert token in panel
        assert token not in app
    for controller_token in (
        "let pendingIperfRequest",
        "let activeIperfTaskId",
        "let iperfProgressTimer",
        "sessionStorage",
        "window.setInterval(refreshIperfProgress, 500)",
        "error.status === 409 && runningTaskId",
    ):
        assert controller_token in controller
        assert controller_token not in panel
    assert "control/delivery-panel.js?v=20260912b" in index
    assert index.index("control/iperf-controller.js?v=20260912a") < index.index("control/delivery-panel.js?v=20260912b")
    assert index.index("control/delivery-panel.js?v=20260912b") < index.index("control/auth-controller.js?v=20260908a")
    assert index.index("control/auth-controller.js?v=20260908a") < index.index("app.js?v=20261202i18nfix")


def test_auth_controller_owns_control_auth_ui_actions_and_reliable_status_cache():
    app = read("bigscreen/app.js")
    api = read("bigscreen/api.js")
    controller = read("bigscreen/control/auth-controller.js")
    index = read("bigscreen/index.html")

    assert "const { createAuthController, createControlRefreshLifecycle } = window.BSAuthController;" in app
    assert "const authController = createAuthController({" in app
    assert "const controlRefreshLifecycle = createControlRefreshLifecycle();" in app
    assert "authController.bind();" in app
    assert "await authController.ensureAuthenticated()" in app
    assert "return { bind, ensureAuthenticated, invalidate };" in controller
    assert "return { start, stop, invalidate, execute };" in controller
    assert "return controlRefreshLifecycle.execute(async (isCurrent) => {" in app
    assert "if (!isCurrent()) return { discarded: true };" in app
    apply_actions = app.split("onApplyStart: () => {", 1)[1].split("\n    }", 1)[0]
    assert apply_actions.index("invalidateTopologyEdges();") < apply_actions.index("invalidateControlRefresh();")
    assert "controlRefreshLifecycle.stop();" in app
    assert "controlRefreshLifecycle.start();" in app
    assert "function invalidateControlRefresh() {" in app
    assert "controlRefreshLifecycle.invalidate();" in app
    assert "authController.invalidate();" in app
    login_actions = app.split("onAuthenticated: () => {", 1)[1].split("\n    }", 1)[0]
    assert login_actions.index("invalidateTopologyEdges();") < login_actions.index("networkSession.invalidate();")
    assert "networkSession.invalidate();" in login_actions
    assert login_actions.index("invalidateControlRefresh();") < login_actions.index("refreshControlPanel();")
    logout_actions = app.split("onLoggedOut: () => {", 1)[1].split("\n    }", 1)[0]
    assert logout_actions.index("invalidateTopologyEdges();") < logout_actions.index("networkSession.expired();")
    assert "networkSession.expired();" in logout_actions
    assert logout_actions.index("invalidateControlRefresh();") < logout_actions.index("lastControlReport = null;")
    assert "const token = beginAuthRequest(true);" in controller
    assert "if (!commitAuthRequest(token)) return null;" in controller
    logout_body = controller[controller.index("async function logout("):controller.index("function bind(")]
    assert logout_body.index("invalidate();") < logout_body.index("renderAuth(lastControlAuth);")
    assert logout_body.index("renderAuth(lastControlAuth);") < logout_body.index("await logoutPlatformAuth();")
    for token in (
        "let lastControlAuth = null;",
        "function setAuthMessage(",
        "function renderAuth(",
        "async function ensureAuthenticated(",
        "async function submitLogin(",
        "async function logout(",
        'document.getElementById("controlAuth")',
        'document.getElementById("controlShell")',
        'document.getElementById("controlLoginForm")',
        'document.getElementById("controlLogout")',
        "status && status.transient && lastControlAuth && lastControlAuth.authenticated",
        "loginForm.addEventListener(\"submit\", submitLogin)",
        "logoutBtn.addEventListener(\"click\", logout)",
    ):
        assert token in controller
        assert token not in app
    for app_token in (
        "let controlTimer = null;",
        "async function refreshControlPanel(",
        "function setupControlPanel(",
        "function startControlRefresh(",
        "function stopControlRefresh(",
        'document.getElementById("controlRefresh")',
        'document.getElementById("controlRescan")',
        "configEditor.bind();",
        "incidentRegistry.bind();",
        "window.setInterval(refreshControlPanel, 10000)",
    ):
        assert app_token in app
        assert app_token not in controller
    for removed_token in (
        "controlPasswordForm",
        "controlCurrentPassword",
        "controlNewPassword",
        "controlConfirmPassword",
        "submitPasswordChange",
        "changePlatformPassword",
        "mustChangePassword",
        "首次登录需要修改密码",
        "默认密码只能用于首次进入",
    ):
        assert removed_token not in controller
        assert removed_token not in index
        assert removed_token not in app
        assert removed_token not in api
    assert "control/auth-controller.js?v=20260908a" in index
    assert index.index("control/auth-controller.js?v=20260908a") < index.index("app.js?v=20261202i18nfix")


def test_incident_registry_owns_control_record_rendering_and_write_actions():
    app = read("bigscreen/app.js")
    registry = read("bigscreen/control/incident-registry.js")
    index = read("bigscreen/index.html")

    assert "const { createIncidentRegistry } = window.BSIncidentRegistry;" in app
    assert "const incidentRegistry = createIncidentRegistry({" in app
    assert "getControlReport: () => lastControlReport" in app
    assert "incidentRegistry.render(snapshot.incidents);" in app
    assert "incidentRegistry.bind();" in app
    assert "return { bind, render };" in registry
    for token in (
        "let lastIncidents = [];",
        "function render(payload)",
        "async function createIncident()",
        'document.getElementById("controlIncidentList")',
        'document.getElementById("controlIncidentTitle")',
        'document.getElementById("controlIncidentCreate")',
        'postPlatform("/incidents",',
        "patchPlatform(`/incidents/${button.dataset.resolveIncident}`",
        'status: "resolved"',
        'eventType: "recovery"',
    ):
        assert token in registry
        assert token not in app
    for app_token in (
        "let lastControlReport = null;",
        "function renderControlIncidentFlow(snapshot)",
        "async function collectControlSnapshot()",
        "function renderControlPanel(snapshot)",
        "fetchIncidents(),",
    ):
        assert app_token in app
        assert app_token not in registry
    assert "control/incident-registry.js?v=20260828a" in index
    assert index.index("control/auth-controller.js?v=20260908a") < index.index("control/incident-registry.js?v=20260828a")
    assert index.index("control/incident-registry.js?v=20260828a") < index.index("app.js?v=20261202i18nfix")


def test_topology_browser_controller_is_extracted_without_owning_refresh_or_data_fetch():
    app = read("bigscreen/app.js")
    panel = read("bigscreen/charts/topology-panel.js")
    index = read("bigscreen/index.html")

    assert "const { createTopologyPanel } = window.BSTopologyPanel;" in app
    assert "const topologyPanel = createTopologyPanel({" in app
    assert "topologyPanel.isAvailable()" in app
    assert "topologyPanel.prepare(targets, edges, apData)" in app
    assert "topologyPanel.render({ layout, width })" in app
    assert "topologyPanel.updateLatency(layout.nodes)" in app
    assert "topologyPanel.showError(error.message || \"\")" in app
    assert "topologyPanel.clearDetail()" in app
    assert "topologyPanel.resetView()" in app
    assert "function bindTopologyNodeEvents" not in app
    assert "function setupTopoPanZoom" not in app
    assert "function updateTopologyLatencyTexts" not in app
    assert 'getElementById("topologyCanvas")' not in app
    assert "function refreshTopology" in app
    assert "function topologySignature" in app
    assert "function startTopologyRefresh" in app
    assert "function stopTopologyRefresh" in app
    assert "fetchTopologyTargets()" not in panel
    assert "fetchTopologyEdges()" not in panel
    assert "prometheus" not in panel.lower()
    assert "topologyTimer" not in panel
    assert "topologySeq" not in panel
    assert "topologySignature" not in panel
    assert "shouldRender" not in panel
    assert "charts/port-panel.js?v=20261202i18n" in index
    assert "charts/topology-panel.js?v=20261202i18n" in index
    assert index.index("topology.js?v=20261202i18n") < index.index("charts/port-panel.js?v=20261202i18n")
    assert index.index("charts/port-panel.js?v=20261202i18n") < index.index("charts/topology-panel.js?v=20261202i18n")
    assert index.index("charts/topology-panel.js?v=20261202i18n") < index.index("app.js?v=20261202i18nfix")


def test_grafana_device_names_survive_low_frequency_snmp_scrapes():
    dashboard = read("grafana-provisioning/dashboard-json/event-infra.json")

    # sysName is intentionally scraped every ten minutes. Keep its last value
    # available to Grafana so Ping and loss rows do not alternate between the
    # hostname and target IP during Prometheus' shorter lookback interval.
    # The instant Ping gauge still resolves legacy target names through the
    # slowly-scraped sysName metric. Range panels use the stable instance label
    # already attached by Prometheus and avoid a fragile range-vector join.
    assert dashboard.count("last_over_time(sysName") == 2
    assert "max by (target_ip,sysName) (sysName{" not in dashboard


def test_grafana_range_panels_request_time_series_data():
    dashboard = json.loads(read("grafana-provisioning/dashboard-json/event-infra.json"))

    for panel_id in (200, 300, 401):
        panel = next(item for item in dashboard["panels"] if item["id"] == panel_id)
        target = panel["targets"][0]
        assert target["format"] == "time_series"
        assert target["instant"] is False
        assert target["range"] is True

    uptime = next(item for item in dashboard["panels"] if item["id"] == 101)
    assert "last_over_time(sysUpTime" in uptime["targets"][0]["expr"]
    assert "group_left(snmp_name)" not in uptime["targets"][0]["expr"]


def test_librenms_home_removes_unconfigured_server_stats_widget():
    config = read("librenms-auto-config.sh")
    compose = read("docker-compose.yml")
    example = read(".env.example")

    assert "$key === 'server_stats'" in config
    assert "$addWidget('server-stats'" not in config
    assert "LIBRENMS_HOME_SERVER_STATS" not in compose
    assert "LIBRENMS_HOME_SERVER_STATS" not in example


def test_grafana_ping_trend_keeps_short_spikes_across_refresh_alignment():
    dashboard = json.loads(read("grafana-provisioning/dashboard-json/event-infra.json"))
    panel = next(item for item in dashboard["panels"] if item["id"] == 200)
    target = panel["targets"][0]

    # Grafana's automatic range-query step changes alignment on every refresh.
    # Read every raw 2-second probe through a fixed window so a one-sample spike
    # cannot appear or disappear just because the query timestamps moved.
    assert target["interval"] == "2s"
    assert target["expr"].count(
        'max_over_time(probe_icmp_duration_seconds{job=~'
    ) == 1
    assert "[10s]" in target["expr"]


def test_bigscreen_ping_trend_uses_job_aware_rtt_presentation():
    api = read("bigscreen/api.js")
    app = read("bigscreen/app.js")
    infra_controller = read("bigscreen/infra/infra-controller.js")
    line_chart = read("bigscreen/charts/line-chart.js")
    ping_chart = read("bigscreen/charts/ping-chart.js")
    evidence_chart = read("bigscreen/charts/evidence-chart.js")
    evidence_panel = read("bigscreen/evidence/evidence-panel.js")
    ping_transform = read("bigscreen/metrics/ping-transform.js")
    pages = read("bigscreen/pages.js")
    index = read("bigscreen/index.html")
    platform_config = read("platform_config.py")
    env_example = read(".env.example")

    # Keep the raw 2-second source stable and retain job metadata so the adapter
    # can select management-RTT or latency presentation without IP heuristics.
    assert "const end = Math.floor(now / step) * step;" in api
    assert 'const cacheKey = `${query}|${win.step}`;' in api
    assert 'max by (instance, job) (probe_icmp_duration_seconds{job=~' in pages
    assert 'phase="rtt"})' in pages
    ping_trend = next(
        line for line in pages.splitlines()
        if line.strip().startswith("pingTrend:")
    )
    ping_success_trend = next(
        line for line in pages.splitlines()
        if line.strip().startswith("pingSuccessTrend:")
    )
    infrastructure_trend_jobs = "infra-core-ping|infra-dist-ping|infra-fw-ping"
    assert infrastructure_trend_jobs in ping_trend
    assert infrastructure_trend_jobs in ping_success_trend
    assert 'max by (instance, job) (probe_success{job=~' in ping_success_trend
    assert "infra-dist-ping" in ping_trend
    assert "infra-srv-ping" not in ping_trend
    assert "infra-srv-ping" not in ping_success_trend
    assert "max_over_time(probe_icmp_duration_seconds" not in pages
    assert "prometheusRangeCached(pingTrendQuery, metricName, 2)" in infra_controller
    assert "prometheusRangeCached(pingSuccessTrendQuery, metricName, 2)" in infra_controller
    assert "const pingSuccessTrendQuery = queries.pingSuccessTrend || \"\";" in infra_controller
    assert (
        "const activePingSuccessSeries = "
        "visibleInfraSeries(mergeInfraSeries(renameListWithInfraMap("
        "filterDeployed(pingSuccessSeries, (s) => s.name), nameMap), \"max\"));"
    ) in infra_controller
    assert "const { buildInfrastructurePingPresentation } = window.BSPingTransform;" in app
    assert "buildInfrastructurePingPresentation({" in infra_controller
    assert "latencySeries: rawActivePingSeries" in infra_controller
    assert "successSeries: activePingSuccessSeries" in infra_controller
    assert "buildInfrastructurePingPresentation(rawActivePingSeries)" not in infra_controller
    legacy_spike_helper = "suppressIsolated" + "LatencySpikes"
    assert legacy_spike_helper not in app
    assert legacy_spike_helper not in read("bigscreen/utils.js")
    assert "const ns = { buildInfrastructurePingPresentation };" in ping_transform
    assert '"infra-core-ping"' in ping_transform
    assert '"infra-dist-ping"' in ping_transform
    assert '"infra-fw-ping"' in ping_transform
    assert "192.168." not in ping_transform
    assert 'const MANAGEMENT_RTT_PRESENTATION_MODE = "management-rtt";' in ping_transform
    assert 'const LATENCY_PRESENTATION_MODE = "latency";' in ping_transform
    assert "windowSeconds: 30" in ping_transform
    assert "minimumWindowPoints: 3" in ping_transform
    assert "quantile: 0.2" in ping_transform
    assert "emaAlpha: 0.5" in ping_transform
    assert "group.jobs.add(job);" in ping_transform
    assert "Array.from(group.jobs).every" in ping_transform
    assert "managementRttPresentation(timestamp, rawValue)" in ping_transform
    assert "nearestRankQuantile" in ping_transform
    assert 'v: null, status: "warming"' in ping_transform
    assert 'v: null, status: "online"' not in ping_transform
    assert 'v: 0, status: "online"' not in ping_transform
    assert "presentationMode," in ping_transform
    assert 'firewall_ping = named_targets([firewall], "ip")' in platform_config
    assert '"FIREWALL_PING": firewall_ping' in platform_config
    assert '"FIREWALL_SNMP_TARGETS": firewall_snmp or firewall_ping' in platform_config
    assert "控制台会和 FIREWALL_SNMP_TARGETS 使用同一组 IP" in env_example
    assert "correctedPingSeries" not in app
    assert "activePingSeries" not in app
    assert "smoothLatencyJitter" not in app
    assert "nearby.sort" not in ping_transform
    assert "return previous.v" in ping_transform
    assert "infra-srv-ping" in pages
    assert "smoothNormalLatencyJitter" not in app
    assert "baselineWindowSeconds: 60" in ping_transform
    assert "minimumBaselinePoints: 6" in ping_transform
    assert "minimumThreshold: 0.008" in ping_transform
    assert "medianMultiplier: 3" in ping_transform
    assert "madScale: 1.4826" in ping_transform
    assert "madMultiplier: 6" in ping_transform
    assert "persistentRunSeconds: 4" in ping_transform
    assert "fallbackNominalStepSeconds: 2" in ping_transform
    assert "maximumCandidateGapSteps: 1.5" in ping_transform
    assert "smoothingWindowPoints: 3" in ping_transform
    assert "emaAlpha: 0.5" in ping_transform
    assert "rawValue > threshold" in ping_transform
    assert "timestamp - run.startT >= SUCCESS_AWARE_DISPLAY_POLICY.persistentRunSeconds" in ping_transform
    assert "highRun.forEach" not in ping_transform
    assert "resetPresentationState();" in ping_transform
    assert 'currentStatus = "unknown";' in ping_transform
    assert "threshold: 0.02" in ping_transform
    assert "minConsecutive: 2" in ping_transform
    assert "maxGapSeconds: 3" in ping_transform
    assert "replacementRadius: 5" in ping_transform
    assert "replacementWindowSeconds: 15" in ping_transform
    assert "const { createPingChartRenderer } = window.BSPingChart;" in app
    assert "const renderPingChart = createPingChartRenderer({" in app
    assert "renderPingChart({" in infra_controller
    assert 'containerId: "pingTrendChart"' in infra_controller
    assert "series: displayLatencySeries" in infra_controller
    assert "The adapter already applies trailing causal smoothing" in ping_chart
    assert "smooth: false" in ping_chart
    assert "smooth: true" not in ping_chart
    assert "const pingGap = Math.max(5, estimateStepSeconds(series) * 3)" in ping_chart
    assert 'shouldRender("pingTrendChart", seriesSignature(displayLatencySeries))' in infra_controller
    assert "breakGapSeconds: pingGap" in ping_chart
    assert "renderInfraTrendCards" not in app
    assert ".infra-trend-grid" not in read("bigscreen/platform.css")
    assert "minMax: 0.005" in ping_chart
    assert "maxRoundStep: 0.01" in ping_chart
    assert "roundUpToStep(rawMax, maxRoundStep)" in line_chart
    assert "const tournamentPingLegend = tournamentMode" in ping_chart
    assert '{ legend: "bottom", legendNamesOnly: true, calcs: [] }' in ping_chart
    assert "...tournamentPingLegend" in ping_chart
    assert ".screen.tournament-mode .trend-panel .bottom-legend.names-only-legend" in read("bigscreen/platform.css")

    # Seat-based evidence first resolves the current Prometheus target and
    # does not silently reuse a manual IP left over from an earlier route.
    assert "resolveEvidenceCurrentIps(team, seat, network)" in evidence_panel
    assert "return active && seq === evidenceSeq;" in evidence_panel
    assert 'document.getElementById("evidenceIp").value = ip || ""' in evidence_panel
    assert '"evidenceTeam", "evidenceSeat", "evidenceNetwork"' in evidence_panel
    assert "当前没有可查询的 IP" in evidence_panel
    assert "evidencePanel.start()" in app
    assert "evidencePanel.stop()" in app
    assert "function queryEvidence(" not in app
    assert "function setupEvidencePanel(" not in app
    assert 'document.getElementById("evidenceTeam")' not in app

    # The headline switch value is a responsive median, not the single lowest
    # sample in a minute (which becomes zero after one failed probe).
    ping_gauge = next(
        line.strip() for line in pages.splitlines()
        if line.strip().startswith("pingGauge:")
    )
    loss_query = next(
        line.strip() for line in pages.splitlines()
        if line.strip().startswith("loss:")
    )
    assert ping_gauge == (
        "pingGauge: 'avg by (instance, job) (quantile_over_time(0.5, "
        "probe_icmp_duration_seconds{job=~\"infra-core-ping|infra-dist-ping|infra-fw-ping\","
        "phase=\"rtt\"}[30s])) or avg by (instance, job) (quantile_over_time(0.5, "
        "probe_icmp_duration_seconds{job=~\"infra-isp-ping|infra-srv-ping\",phase=\"rtt\"}[30s]))',"
    )
    assert loss_query == (
        "loss: 'max by (instance, job, target_ip) (1 - avg_over_time("
        "probe_success{job=~\"infra-isp-ping|infra-core-ping|infra-dist-ping|infra-fw-ping\"}[30s]))'"
    )
    assert "min_over_time(probe_icmp_duration_seconds" not in pages
    assert pages.count("quantile_over_time(0.5, probe_icmp_duration_seconds") == 2
    assert pages.count("[30s]") == 3
    assert "pages.js?v=20261116a" in index
    assert "players.js?v=20261202i18n" in index
    assert "api.js?v=20261202i18n" in index
    assert "app.js?v=20261202i18nfix" in index
    assert "utils.js?v=20261202i18n" in index
    assert "charts/line-chart.js?v=20261202i18n" in index
    assert "charts/ping-chart.js?v=20260826a" in index
    assert "metrics/ping-transform.js?v=20260826b" in index
    assert index.index("utils.js?v=20261202i18n") < index.index("charts/line-chart.js?v=20261202i18n")
    assert index.index("charts/line-chart.js?v=20261202i18n") < index.index("charts/ping-chart.js?v=20260826a")
    assert index.index("charts/ping-chart.js?v=20260826a") < index.index("app.js?v=20261202i18nfix")
    assert index.index("metrics/ping-transform.js?v=20260826b") < index.index("app.js?v=20261202i18nfix")
    assert "step: true" in evidence_chart
    assert "breakGapSeconds" in evidence_chart
    assert 'if (player.ip) params.set("ip", player.ip)' in app


def test_bigscreen_line_chart_supports_explicit_failure_points():
    line_chart = read("bigscreen/charts/line-chart.js")
    utils = read("bigscreen/utils.js")

    assert 'point.status !== "failure"' in utils
    assert 'point.status !== "unknown"' in utils
    assert "Number.isFinite(point.v)" in utils
    assert "lineSeriesStats(item.values)" in line_chart
    assert "lineFailurePoints(item.values)" in line_chart
    assert 'class="chart-failure-marker"' in line_chart
    assert 'stroke:#ff4d66' in line_chart
    assert "${failureMarkers}" in line_chart
    assert "options.smooth" in line_chart


def test_bigscreen_ping_legend_uses_authoritative_series_status():
    app = read("bigscreen/app.js")
    line_chart = read("bigscreen/charts/line-chart.js")
    ping_chart = read("bigscreen/charts/ping-chart.js")
    utils = read("bigscreen/utils.js")
    css = read("bigscreen/style.css")
    index = read("bigscreen/index.html")

    renderer_sources = app + line_chart + ping_chart
    assert "const series = seriesList.filter(lineSeriesHasTimeline);" in line_chart
    assert "lineSeriesCurrentDisplay(item, stats)" in line_chart
    assert "currentStatusLegend: true" in ping_chart
    assert '(currentStatusLegend ? ["last", "max"] : ["mean", "max"])' in line_chart
    assert 'currentDisplay.currentStatus === "offline"' in line_chart
    assert '<span class="legend-current-status legend-status-offline">OFFLINE</span>' in line_chart
    assert 'const MANAGEMENT_REACHABILITY_MODE = "management-reachability";' not in renderer_sources
    assert "isManagementReachabilitySeries(item)" not in renderer_sources
    assert '{ currentStatus: "online", label: "ONLINE", value: null }' not in renderer_sources
    assert "splitOnlineStatusOnGaps" not in renderer_sources
    assert 'class="chart-reachability-line"' not in renderer_sources
    assert 'class="chart-reachability-separator"' not in renderer_sources
    assert "reachabilityLaneLayout" not in renderer_sources
    assert "axisPadTop: 48" not in renderer_sources
    assert "...Array.from(statsBySeries.values())" in line_chart
    assert "const segments = splitPointsOnGaps(item.values, options.breakGapSeconds);" in line_chart
    assert "const failureMarkerY = height - pad.bottom - 6;" in line_chart
    assert '.legend-current-status.legend-status-offline' in css
    assert "color: #ff4d66;" in css
    assert 'if (currentStatus === "offline")' in utils
    assert 'if (currentStatus === "unknown")' in utils
    assert 'label: "OFFLINE"' in utils
    assert 'label: "--"' in utils
    assert 'const currentStatus = item.currentStatus === undefined ? "" : `#${item.currentStatus}`;' in utils
    assert "style.css?v=20261202i18n" in index
    assert "utils.js?v=20261202i18n" in index
    assert "app.js?v=20261202i18nfix" in index


def test_player_targets_keep_recently_offline_seats_visible_for_five_minutes():
    compose = read("docker-compose.yml")
    example = read(".env.example")
    assert 'PLAYER_OFFLINE_GRACE_SECONDS: "${PLAYER_OFFLINE_GRACE_SECONDS:-300}"' in compose
    assert "PLAYER_VERIFY_PING PLAYER_OFFLINE_GRACE_SECONDS" in compose
    assert 'PLAYER_TARGETS_REFRESH_INTERVAL: "${PLAYER_TARGETS_REFRESH_INTERVAL:-60}"' in compose
    assert 'interval="$${PLAYER_TARGETS_REFRESH_INTERVAL:-60}"' in compose
    assert "PLAYER_TARGETS_REFRESH_INTERVAL=60" in example


def test_tournament_isp_carousel_is_isolated_from_normal_infrastructure_view():
    app = read("bigscreen/app.js")
    infra_controller = read("bigscreen/infra/infra-controller.js")
    css = read("bigscreen/platform.css")
    index = read("bigscreen/index.html")

    assert "createIspCarousel" in app
    assert "intervalMs: 10000" in infra_controller
    assert 'screen.className = "screen infra-mode";' in app
    assert 'screen.className = `screen tournament-mode' in app
    assert '.screen.tournament-mode .isp-grid.isp-paged' in css
    assert "isp-carousel.js?v=20260731a" in index
    assert "platform.css?v=20261202i18n" in index


def test_topology_isp_discovery_can_read_librenms_interface_inventory():
    compose = read("docker-compose.yml")
    topology = compose.split("  topology-collector:", 1)[1].split("  bigscreen:", 1)[0]

    assert "./librenms-data:/librenms-data:ro" in topology
    assert 'LIBRENMS_URL: "http://librenms:8000"' in topology
    assert 'LIBRENMS_TOKEN_FILE: "/librenms-data/librenms-api-token"' in topology
    assert "./librenms_client.py:/librenms_client.py:ro" in topology
    assert 'LIBRENMS_API_TIMEOUT: "${LIBRENMS_API_TIMEOUT:-5}"' in topology
    assert 'ISP_DISCOVERY_SOURCE: "${ISP_DISCOVERY_SOURCE:-hybrid}"' in topology
    assert 'ISP_LIBRENMS_POLL_MAX_AGE_SECONDS: "${ISP_LIBRENMS_POLL_MAX_AGE_SECONDS:-600}"' in topology
    assert "ISP_GATEWAY_AUTO_DISCOVER BIGSCREEN_ISP_AUTO_DISCOVER ISP_DISCOVERY_SOURCE ISP_LIBRENMS_POLL_MAX_AGE_SECONDS" in topology
    assert 'ISP_DISCOVERY_STATE_FILE: "/targets/isp-discovery-state.json"' in topology
    assert 'BIGSCREEN_ISP_IPS: "${BIGSCREEN_ISP_IPS:-}"' in topology
    assert "FIREWALL_WAN_IF_FILTER BIGSCREEN_ISP_NAMES BIGSCREEN_ISP_IPS ISP_PING" in topology
    assert 'TOPOLOGY_DATA_SOURCE: "${TOPOLOGY_DATA_SOURCE:-hybrid}"' in topology
    assert 'TOPOLOGY_LIBRENMS_POLL_MAX_AGE_SECONDS: "${TOPOLOGY_LIBRENMS_POLL_MAX_AGE_SECONDS:-600}"' in topology
    assert 'TOPOLOGY_LIBRENMS_DISCOVERY_MAX_AGE_SECONDS: "${TOPOLOGY_LIBRENMS_DISCOVERY_MAX_AGE_SECONDS:-28800}"' in topology
    assert 'TOPOLOGY_SERVER_ATTACHMENT_SOURCE: "${TOPOLOGY_SERVER_ATTACHMENT_SOURCE:-hybrid}"' in topology
    assert 'TOPOLOGY_LIBRENMS_ARP_MAX_AGE_SECONDS: "${TOPOLOGY_LIBRENMS_ARP_MAX_AGE_SECONDS:-900}"' in topology
    assert 'TOPOLOGY_LIBRENMS_FDB_MAX_AGE_SECONDS: "${TOPOLOGY_LIBRENMS_FDB_MAX_AGE_SECONDS:-900}"' in topology
    assert "TOPOLOGY_SERVER_ATTACHMENT_SOURCE TOPOLOGY_LIBRENMS_ARP_MAX_AGE_SECONDS TOPOLOGY_LIBRENMS_FDB_MAX_AGE_SECONDS" in topology
    assert "./target_utils.py:/target_utils.py:ro" in topology
    assert 'TOPOLOGY_SNMP_TIMEOUT: "${TOPOLOGY_SNMP_TIMEOUT:-2}"' in topology
    assert 'TOPOLOGY_SNMP_RETRIES: "${TOPOLOGY_SNMP_RETRIES:-0}"' in topology
    assert 'TOPOLOGY_POLL_WORKERS: "${TOPOLOGY_POLL_WORKERS:-1}"' in topology
    assert 'TOPOLOGY_SNMP_DELAY_MS: "${TOPOLOGY_SNMP_DELAY_MS:-500}"' in topology


def test_platform_network_read_api_mounts_authoritative_runtime_inputs_read_only():
    compose = read("docker-compose.yml")
    service = compose.split("  platform-api:", 1)[1].split("  librenms:", 1)[0]

    assert "topology-data:/etc/prometheus/targets/topology:ro" in service
    assert "./librenms-data:/librenms-data:ro" in service
    assert 'PLATFORM_NETWORK_LIBRENMS_URL: "${PLATFORM_NETWORK_LIBRENMS_URL:-http://librenms:8000}"' in service
    assert 'PLATFORM_NETWORK_PROMETHEUS_URL: "${PLATFORM_NETWORK_PROMETHEUS_URL:-http://prometheus:9090}"' in service
    assert 'PLATFORM_NETWORK_TOPOLOGY_FILE: "${PLATFORM_NETWORK_TOPOLOGY_FILE:-/etc/prometheus/targets/topology/edges.json}"' in service
    assert (ROOT / "platform_api" / "network_read.py").is_file()


def test_large_ping_trend_keeps_every_switch_identifiable():
    line_chart = read("bigscreen/charts/line-chart.js")
    ping_chart = read("bigscreen/charts/ping-chart.js")
    css = read("bigscreen/style.css")
    index = read("bigscreen/index.html")

    assert "sortLegendByMax: true" in ping_chart
    assert "const legendSeries = options.sortLegendByMax" in line_chart
    assert 'series.length > 24' in line_chart
    assert '"ultra-series"' in line_chart
    assert ".compact-series .side-legend" in css
    assert ".ultra-series .side-legend" in css
    assert "grid-template-columns: repeat(3, minmax(0, 1fr))" in css
    assert "style.css?v=20261202i18n" in index
    assert "app.js?v=20261202i18nfix" in index


def test_feishu_bridge_does_not_create_librenms_transport():
    auto_config = read("librenms-auto-config.sh")

    assert "configure_feishu_transport" not in auto_config
    assert "INSERT INTO alert_transports" not in auto_config


def test_existing_librenms_devices_receive_current_snmp_credentials():
    auto_config = read("librenms-auto-config.sh")

    assert '"snmpver": os.environ["DEVICE_SNMPVER"]' in auto_config
    assert "sync_device_snmp_api" in auto_config
    assert 'curl -s -X PATCH "$LIBRENMS_URL/api/v0/devices/$ip"' in auto_config
    assert '"field": ["community", "snmpver", "port", "transport", "snmp_disable", "disabled"]' in auto_config


def test_existing_ping_only_targets_are_migrated_away_from_snmp():
    auto_config = read("librenms-auto-config.sh")

    assert "ping_device_payload" in auto_config
    assert '"snmp_disable": True' in auto_config
    assert '"display_template": name' in auto_config
    assert "sync_ping_device_api" in auto_config
    assert '"field": ["snmp_disable", "os", "sysName", "hardware", "display", "disabled"]' in auto_config
    assert '"data": [1, "ping", name, "ICMP", name, 0]' in auto_config
    assert 'if sync_ping_device_api "$name" "$ip"; then' in auto_config
    assert "existing device converted to ping-only" in auto_config


def test_stale_player_subnet_devices_are_retired_from_librenms_polling():
    compose = read("docker-compose.yml")
    auto_config = read("librenms-auto-config.sh")
    config_service = compose.split("  librenms-config:", 1)[1].split("  grafana:", 1)[0]

    assert 'PLAYER_SUBNETS: "${PLAYER_SUBNETS:-}"' in config_service
    assert 'PLAYER_GATEWAYS: "${PLAYER_GATEWAYS:-}"' in config_service
    assert "retire_unmanaged_player_devices" in auto_config
    assert "disable_librenms_device_api" in auto_config
    assert '{"field":["disabled"],"data":[1]}' in auto_config


def test_librenms_discovery_icmp_gates_snmp_checks():
    auto_config = read("librenms-auto-config.sh")

    assert 'fping -a -r 0 -t "$LIBRENMS_DISCOVERY_PING_TIMEOUT_MS"' in auto_config
    assert 'done < "$discovery_reachable"' in auto_config
    assert auto_config.index("ping_filter_targets \"$discovery_candidates\"") < auto_config.index(
        'while read -r ip; do\n  [ -z "$ip" ] && continue\n\n  # 不再按 IP'
    )


def test_cisco_stackwise_uses_dedicated_low_frequency_snmp_module():
    compose = read("docker-compose.yml")
    prometheus = read("prometheus-gen-config.sh")
    env = read(".env.example")

    assert "cisco_stackwise:" in compose
    assert "1.3.6.1.4.1.9.9.500.1.2.1.1.6" in compose
    assert '--config.file=/tmp/snmp-stackwise.yml' in compose
    assert "./discover-stackwise-targets.py:/discover-stackwise-targets.py:ro" in compose
    assert 'STACKWISE_TARGETS_FILE: "/targets/stackwise_targets.json"' in compose
    assert "python3 /discover-stackwise-targets.py" in compose
    assert (
        'write_snmp_job "infra-switch-stackwise" ""                           '
        '"cisco_stackwise" "$STACKWISE_SCRAPE_INTERVAL" "$STACKWISE_TARGETS_FILE"'
    ) in prometheus
    assert 'write_snmp_job "infra-switch-stackwise" "$SWITCH_SNMP_TARGETS"' not in prometheus
    assert 'SWITCH_IFMIB_SCRAPE_INTERVAL: "${SWITCH_IFMIB_SCRAPE_INTERVAL:-30s}"' in compose
    assert 'STACKWISE_SCRAPE_INTERVAL: "${STACKWISE_SCRAPE_INTERVAL:-60s}"' in compose
    assert "SWITCH_IFMIB_SCRAPE_INTERVAL=30s" in env
    assert "STACKWISE_SCRAPE_INTERVAL=60s" in env
    for script_name in ("deploy.sh", "apply-env.sh"):
        script = read(script_name)
        assert "migrate_env_default SWITCH_IFMIB_SCRAPE_INTERVAL 10s 30s" in script
        assert "migrate_env_default STACKWISE_SCRAPE_INTERVAL 30s 60s" in script
    assert "STACKWISE_DISCOVERY_TIMEOUT=1" in env


def test_interconnect_job_collects_port_channel_member_relationships():
    compose = read("docker-compose.yml")
    prometheus = read("prometheus-gen-config.sh")
    snmp = read("snmp.yml")

    assert "cat > /tmp/snmp-ifstack.yml" in compose
    assert "ifStackStatus" in compose
    assert "pagpGroupIfIndex" in compose
    assert "1.3.6.1.4.1.9.9.98.1.1.1.1.8" in compose
    assert "dot3adAggActorAdminKey" in compose
    assert "1.2.840.10006.300.43.1.1.1.1.6" in compose
    assert "dot3adAggPortActorAdminKey" in compose
    assert "1.2.840.10006.300.43.1.2.1.1.4" in compose
    assert "dot3adAggPortAttachedAggID" in compose
    assert "1.2.840.10006.300.43.1.2.1.1.13" in compose
    assert "ActorSystemID" not in compose
    assert "--config.file=/tmp/snmp-ifstack.yml" in compose
    assert "./lag_ownership.py:/app/lag_ownership.py:ro" in compose
    assert "./lag_ownership.py:/lag_ownership.py:ro" in compose
    assert (
        'write_snmp_job "infra-switch-ifmib"  "$INTERCONNECT_SNMP_TARGETS"     '
        '"if_mib, if_stack"'
    ) in prometheus
    assert prometheus.count('write_snmp_job "infra-switch-ifmib"') == 1
    # if_stack is the sole owner of this table. Keeping it in if_mib used to
    # walk the same table twice in one scrape (and on every firewall too).
    assert "      - ifStackTable" not in snmp
    assert "      - sysUpTime" not in snmp
    assert "retries: 0" in snmp
    assert "timeout: 2s" in snmp


def test_cisco_resource_alert_uses_small_low_frequency_snmp_module_and_hidden_thresholds():
    compose = read("docker-compose.yml")
    prometheus = read("prometheus-gen-config.sh")
    config_editor = read("bigscreen/config/config-editor.js")
    env = read(".env.example")

    assert "cisco_resources:" in compose
    assert "1.3.6.1.4.1.9.9.109.1.1.1.1.8" in compose
    assert "1.3.6.1.4.1.9.9.48.1.1.1.6" in compose
    assert '--config.file=/tmp/snmp-cisco-resources.yml' in compose
    assert 'write_snmp_job "infra-switch-resources"' in prometheus
    assert '"cisco_resources" "$SWITCH_RESOURCE_SCRAPE_INTERVAL"' in prometheus
    assert "SWITCH_RESOURCE_SCRAPE_INTERVAL=120s" in env
    assert 'configInput("alerts.cpu_alert_percent"' not in config_editor
    assert 'configInput("alerts.memory_alert_percent"' not in config_editor
    assert "DEVICE_CPU_ALERT_PERCENT=70" in env
    assert "DEVICE_MEMORY_ALERT_PERCENT=80" in env


def test_poll_pressure_defaults_and_existing_env_are_migrated():
    compose = read("docker-compose.yml")
    example = read(".env.example")

    assert 'PLAYER_SWITCH_PROBE_WORKERS: "${PLAYER_SWITCH_PROBE_WORKERS:-8}"' in compose
    assert 'PLAYER_SNMP_DELAY_MS: "${PLAYER_SNMP_DELAY_MS:-100}"' in compose
    assert 'SWITCH_DISCOVERY_WORKERS: "${SWITCH_DISCOVERY_WORKERS:-8}"' in compose
    assert "PLAYER_SWITCH_PROBE_WORKERS=8" in example
    assert "PLAYER_SWITCH_FULL_SCAN_INTERVAL=21600" in example
    assert "PLAYER_SNMP_DELAY_MS=100" in example
    assert "SWITCH_DISCOVERY_WORKERS=8" in example
    assert "TOPOLOGY_POLL_WORKERS=1" in example
    assert "TOPOLOGY_SNMP_DELAY_MS=500" in example
    assert "TOPOLOGY_DATA_SOURCE=hybrid" in example
    assert "TOPOLOGY_LIBRENMS_POLL_MAX_AGE_SECONDS=600" in example
    assert "TOPOLOGY_LIBRENMS_DISCOVERY_MAX_AGE_SECONDS=28800" in example
    assert "TOPOLOGY_SERVER_ATTACHMENT_SOURCE=hybrid" in example
    assert "TOPOLOGY_LIBRENMS_ARP_MAX_AGE_SECONDS=900" in example
    assert "TOPOLOGY_LIBRENMS_FDB_MAX_AGE_SECONDS=900" in example
    assert "ISP_DISCOVERY_SOURCE=hybrid" in example
    assert "ISP_LIBRENMS_POLL_MAX_AGE_SECONDS=600" in example
    for script_name in ("deploy.sh", "apply-env.sh"):
        script = read(script_name)
        assert "migrate_env_default SWITCH_RESOURCE_SCRAPE_INTERVAL 60s 120s" in script
        assert "migrate_env_default SWITCH_DISCOVERY_WORKERS 32 8" in script
        assert "migrate_env_default PLAYER_SWITCH_PROBE_WORKERS 32 8" in script
        assert "migrate_env_default PLAYER_SWITCH_FULL_SCAN_INTERVAL 1800 21600" in script
        assert "migrate_env_default PLAYER_TARGETS_REFRESH_INTERVAL 300 60" in script
        assert "migrate_env_default TOPOLOGY_POLL_WORKERS 2 1" in script
        assert "migrate_env_default TOPOLOGY_SNMP_DELAY_MS 250 500" in script

def test_gateway_mac_flap_alert_is_configurable_and_enabled_by_default():
    compose = read("docker-compose.yml")
    config_editor = read("bigscreen/config/config-editor.js")
    platform_config = read("platform_config.py")
    event_config = read("platform_api/event_config.py")
    env = read(".env.example")

    assert "native_vlan_mismatch,mac_flap,errdisable,bpduguard,loopback" in compose
    assert "SYSLOG_GATEWAY_MACS" in compose
    assert "SYSLOG_GATEWAY_UPLINK_PORTS" in compose
    assert "SYSLOG_MAC_FLAP_WINDOW_SECONDS" in compose
    assert "SYSLOG_MAC_FLAP_THRESHOLD" in compose
    for path, label in (
        ("alerts.gateway_macs", "关键网关 MAC"),
        ("alerts.gateway_uplink_ports", "网关正常上联接口"),
        ("alerts.mac_flap_window_seconds", "MAC 漂移统计窗口"),
        ("alerts.mac_flap_threshold", "普通 MAC 告警次数"),
        ("alerts.cpu_alert_percent", "交换机 CPU 告警阈值"),
        ("alerts.memory_alert_percent", "交换机内存告警阈值"),
    ):
        assert f'configInput("{path}"' not in config_editor
        assert label not in config_editor
    for field in (
        "gateway_macs", "gateway_uplink_ports", "mac_flap_window_seconds",
        "mac_flap_threshold", "cpu_alert_percent", "memory_alert_percent",
    ):
        assert field in platform_config
        assert field in event_config
    assert "SYSLOG_MAC_FLAP_WINDOW_SECONDS=60" in env
    assert "SYSLOG_MAC_FLAP_THRESHOLD=3" in env


def test_apply_failure_does_not_mass_delete_services():
    script = read("apply-env.sh")

    assert "cleanup_conflicting_containers" not in script
    assert 'docker rm -f "$name"' not in script
    assert "PLATFORM_API_SELF_APPLY" in script


def test_platform_diagnostics_remain_wired_but_normal_console_summary_is_simple():
    compose = read("docker-compose.yml")
    deploy = read("deploy.sh")
    example = read("event-config.example.yml")
    api = read("bigscreen/api.js")
    app = read("bigscreen/app.js")
    platform = read("bigscreen/platform.js")
    config_editor = read("bigscreen/config/config-editor.js")

    assert (ROOT.parent / "VERSION").read_text(encoding="utf-8").strip()
    assert example.startswith("schema_version: 1\n")
    assert "../VERSION:/workspace/VERSION:ro" in compose
    assert 'PLATFORM_VERSION_FILE: "/workspace/VERSION"' in compose
    assert 'PLATFORM_GIT_COMMIT: "${PLATFORM_GIT_COMMIT:-unknown}"' in compose
    assert 'export PLATFORM_GIT_COMMIT="$platform_git_commit"' in deploy
    assert 'platformApi("/version"' in api
    assert 'label: "平台版本"' in platform
    assert "buildControlStatusRows" in app
    assert 'label: "Git Commit"' not in app
    assert 'label: "配置版本"' not in app
    assert 'label: "平台 API"' not in app
    assert "configTooNew" in config_editor


def test_abandoned_offline_bundle_workflow_is_not_shipped():
    client = read("bigscreen/api.js")
    config_editor = read("bigscreen/config/config-editor.js")

    assert not (ROOT / "offline-package.sh").exists()
    assert not (ROOT / "install-offline.sh").exists()
    assert "fetchDeliveryManifest" not in client
    for document in ("../README.md", "../docs/INSTALLATION.md", USER_REFERENCE):
        content = read(document)
        assert "offline-package.sh" not in content, document
        assert "install-offline.sh" not in content, document
        assert "事故和部署清单" not in content, document
    assert "VM/OVA" in read(USER_REFERENCE)
    assert '/\\.zip$/i.test(file.name)' in config_editor
    assert 'text.slice(0, 2) === "PK"' in config_editor
    assert "不支持导入压缩包" in config_editor
    assert "请选择 event-config.yml 配置文件" in config_editor
    assert 'postPlatform("/config/validate"' in config_editor


def test_librenms_source_patch_checks_content_instead_of_fixed_line_numbers():
    entrypoint = read("entrypoint-librenms.sh")

    assert "rrd_echo_count" in entrypoint
    assert "55s/echo" not in entrypoint
    assert "82s/echo" not in entrypoint


def test_timestamp_consumers_have_read_only_timezone_database_and_override():
    import re
    compose = read("docker-compose.yml")
    services = dict(re.findall(r"^  ([a-z][a-z0-9-]*):\n(.*?)(?=^  [a-z][a-z0-9-]*:|\Z)", compose, re.M | re.S))
    for name in ("alertmanager-feishu-bridge", "topology-collector"):
        assert "/usr/share/zoneinfo:/usr/share/zoneinfo:ro" in services[name]
        assert 'LIBRENMS_TIMEZONE: "${LIBRENMS_TIMEZONE:-}"' in services[name]
        assert "TZ: Asia/Shanghai" in services[name]

def _compose_topology_collector_block() -> str:
    compose = read("docker-compose.yml")
    return compose.split("\n  topology-collector:\n", 1)[1].split("\n  platform-api:\n", 1)[0]


def _collector_python_mounts(block: str) -> dict[str, dict[str, object]]:
    pattern = re.compile(
        r"^\s*-\s+\./([A-Za-z0-9_.-]+\.py):(/[A-Za-z0-9_./-]+\.py)(?::(ro|rw))?\s*$",
        re.MULTILINE,
    )
    mounts = {}
    for match in pattern.finditer(block):
        mounts[match.group(1)] = {
            "target": match.group(2),
            "readonly": match.group(3) == "ro",
        }
    return mounts


def _direct_local_imports(relative_path: str) -> set[str]:
    tree = ast.parse(read(relative_path))
    names = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.ImportFrom):
            if node.level == 0 and node.module:
                names.add(node.module.split(".")[0])
        elif isinstance(node, ast.Import):
            for alias in node.names:
                names.add(alias.name.split(".")[0])
    return {name for name in names if (ROOT / f"{name}.py").is_file()}


def _transitive_local_imports(start_file: str) -> set[str]:
    required = set()
    pending = _direct_local_imports(start_file)
    while pending:
        name = pending.pop()
        if name in required:
            continue
        required.add(name)
        pending |= _direct_local_imports(f"{name}.py")
    return required


def test_topology_collector_mounts_ap_placement_module():
    compose = read("docker-compose.yml")
    collector = _compose_topology_collector_block()
    mounts = _collector_python_mounts(collector)

    assert "ap_placement.py" in mounts
    assert mounts["ap_placement.py"] == {
        "target": "/ap_placement.py",
        "readonly": True,
    }
    assert "- ./ap_placement.py:/ap_placement.py:ro" in collector
    assert compose.count("./ap_placement.py:/ap_placement.py:ro") == 1


def test_topology_collector_local_imports_and_config_are_stable():
    collector = _compose_topology_collector_block()
    mounts = _collector_python_mounts(collector)
    required = _transitive_local_imports("generate-topology-edges.py")

    assert "ap_placement" in required
    for name in sorted(required):
        mount = mounts.get(f"{name}.py")
        assert mount is not None, f"topology-collector must mount {name}.py"
        assert mount == {"target": f"/{name}.py", "readonly": True}

    assert "image: ${PLAYER_TOOLS_IMAGE:-monitor-player-tools:local}" in collector
    assert "context: ./docker/player-tools" in collector
    assert "container_name: topology-collector" in collector
    assert "restart: unless-stopped" in collector
    assert 'TOPOLOGY_OUTPUT_DIR: "/targets"' in collector
    assert 'TOPOLOGY_AP_SHADOW_MAX_LOOKUPS: "${TOPOLOGY_AP_SHADOW_MAX_LOOKUPS:-16}"' in collector
    for name, default in (
            ("TOPOLOGY_CORE_AP_HINT_MAX_AGE_SECONDS", "604800"),
            ("TOPOLOGY_CORE_AP_HINT_MAX_LOOKUPS", "8"),
            ("TOPOLOGY_CORE_AP_HINT_MAX_GETS", "24")):
        assert f'{name}: "${{{name}:-{default}}}"' in collector
        assert f"{name}={default}" in read(".env.example")
    assert "留空不画核心 AP" not in read(".env.example")
    assert "python3 /generate-topology-edges.py" in collector


def test_bigscreen_bilingual_i18n_contract():
    index = read("bigscreen/index.html")
    i18n_js = read("bigscreen/i18n.js")
    app = read("bigscreen/app.js")

    # Lightweight vanilla JS dictionary loaded after config.js and before UI modules.
    assert "i18n.js?v=20261202i18nfix" in index
    assert index.index("config.js") < index.index("i18n.js?v=20261202i18nfix")
    assert index.index("i18n.js?v=20261202i18nfix") < index.index("utils.js?v=20261202i18n")
    assert index.index("i18n.js?v=20261202i18nfix") < index.index("api.js?v=20261202i18n")
    assert index.index("i18n.js?v=20261202i18nfix") < index.index("app.js?v=20261202i18nfix")

    # Global switcher in header; zero external CDN dependencies in index.html.
    assert 'id="langSwitch"' in index
    assert 'data-lang="zh-CN"' in index
    assert 'data-lang="en"' in index
    assert "https://" not in index
    assert "http://" not in index
    assert "//cdn" not in index.lower()

    # Forbidden patterns: no MutationObserver scanning, no navigator.language override.
    assert "MutationObserver" not in i18n_js
    assert "navigator.language" not in i18n_js
    assert 'DEFAULT_LOCALE = "zh-CN"' in i18n_js
    assert 'STORAGE_KEY = "bigscreen.lang.v1"' in i18n_js

    # Route key strips lang param so language switch never restarts timers or polling.
    assert "stripLangParam" in app
    assert "i18n.onChange(" in app
