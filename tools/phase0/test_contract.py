"""Cross-check versioned expectations against actual V1 code/config."""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
V1 = ROOT / "librenms+grafana"
FIXTURES = ROOT / "fixtures/v1/v1.0.1"


def test_physical_stage_fixture():
    script = """
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const scope = {window: {}};
vm.runInNewContext(fs.readFileSync(process.argv[1], 'utf8'), scope);
const expected = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
for (const [id, groups] of Object.entries(expected)) {
  const found = scope.window.BIGSCREEN_PAGES.find(page => page.id === id);
  assert.deepEqual(JSON.parse(JSON.stringify(found.groups)), groups);
}
"""
    subprocess.run(["node", "-e", script, str(V1 / "bigscreen/pages.js"), str(FIXTURES / "stage-layout.json")],
                   check=True, timeout=15)


def test_frozen_dashboard_and_scrape_rendering(tmp_path):
    bash = os.environ.get("MONITOR_PHASE0_BASH") or shutil.which("sh")
    assert bash, "V1 rendering requires a POSIX shell"
    path = V1 / "prometheus-gen-config.sh"
    source = path.read_text(encoding="utf-8").split("exec /bin/prometheus", 1)[0]
    harness = tmp_path / path.name
    harness.write_text(source, encoding="utf-8", newline="\n")
    cfg = tmp_path / "prometheus.yml"
    env = {key: os.environ[key] for key in ("PATH", "SYSTEMROOT", "TEMP", "TMP") if key in os.environ}
    env["PATH"] = os.pathsep.join((str(Path(bash).parent), env.get("PATH", "")))
    env["UNIFI_CONTROLLER_URL"] = "https://controller.invalid"
    env["PROMETHEUS_CONFIG_FILE"] = cfg.as_posix()
    subprocess.run([bash, str(harness)], cwd=tmp_path, env=env, check=True, timeout=20, capture_output=True)
    rendered = cfg.read_text(encoding="utf-8")
    sections = re.split(r'^  - job_name: "([^"]+)"\s*\n', rendered, flags=re.M)
    jobs = dict(zip(sections[1::2], sections[2::2], strict=True))
    assert 'static_configs:' in jobs["unifi"]
    assert '- targets: ["unpoller:9130"]' in jobs["unifi"]
    assert 'file_sd_configs:' in jobs["infra-ap-ping"]
    assert '"/etc/prometheus/targets/topology/ap-ping-targets.json"' in jobs["infra-ap-ping"]
    dashboard = json.loads((V1 / "grafana-provisioning/dashboard-json/unifi-ap.json").read_bytes())
    targets = [item for panel in dashboard["panels"] for item in panel.get("targets", [])]
    assert targets and all(row["datasource"]["uid"] == "prometheus" for row in targets)
    assert any("unpoller_device_info" in row["expr"] for row in targets)
    assert any("unpoller_device_stations" in row["expr"] for row in targets)


def test_frozen_traffic_history():
    if str(V1) not in sys.path:
        sys.path.insert(0, str(V1))
    from tests.test_platform_traffic_bc import fake, mapping
    from platform_api import traffic_bc

    fixture = json.loads((FIXTURES / "traffic-history.json").read_bytes())
    assert fixture["quality"] == "synthetic"
    for sample in fixture["scenarios"]:
        times = sample.get("timestamps", [60, 90, 120])
        for domain in ("remote_ob", "business_vlan"):
            rows = fake(domain, values=sample["sequence"], timestamps=times)
            result = traffic_bc.project(mapping(), rows, fixture["now"])["domains"][domain]["items"][0]
            assert result["rx"]["validity"] == sample["expectedValidity"], (domain, sample["id"])
            assert result["rx"]["bps"] == sample["expectedRx"], (domain, sample["id"])
            if domain == "remote_ob":
                assert result["sa_status"] == "UNKNOWN"


def test_contract_checks_survive_python_optimize():
    """check_contract must fail under python -O, where asserts are stripped."""
    probe = ("import sys; sys.path.insert(0, sys.argv[1]); import check_contract; "
             "check_contract.require(False, 'probe')")
    result = subprocess.run([sys.executable, "-O", "-c", probe, str(ROOT / "tools/phase0")],
                            capture_output=True, text=True, timeout=15)
    assert result.returncode != 0 and "contract check failed: probe" in result.stderr
