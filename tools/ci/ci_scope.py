#!/usr/bin/env python3
"""Classify changed repository paths into tiered V1, V2, and Phase 0 CI gates."""
from __future__ import annotations

import argparse
import os
from pathlib import Path, PurePosixPath
import subprocess
import sys

ALL_FLAGS = (
    "v1_pytest",
    "v1_python_syntax",
    "v1_shell",
    "v1_js",
    "v1_compose",
    "v1_smoke",
    "v1_dashboards",
    "v1_browser_ping",
    "v1_browser_bilingual",
    "v2_go",
    "v2_prometheus",
    "v2_snmp",
    "v2_contracts",
    "phase0_contracts",
    "phase0_replay",
    "phase0_benchmark",
    "phase0_sqlite",
)

ZERO_SHA = "0" * 40

V1_PYTEST_ROOT_DEPS = frozenset({
    "VERSION",
    ".gitignore",
    "README.md",
    "docs/INSTALLATION.md",
    "docs/REFERENCE.md",
    "docs/runbooks/company-deployment.md",
})

V1_COMPOSE_EXACT = frozenset({
    "librenms+grafana/docker-compose.yml",
    "librenms+grafana/.env.example",
    "librenms+grafana/event-config.example.yml",
    "librenms+grafana/bigscreen/nginx.conf",
    "librenms+grafana/bigscreen/index.html",
    "librenms+grafana/snmp.yml",
    "librenms+grafana/loki-config.yml",
    "librenms+grafana/promtail-config.yml",
    "librenms+grafana/rsyslog.conf",
    "VERSION",
})

V1_SMOKE_EXACT = frozenset({
    "librenms+grafana/scripts/smoke-test.sh",
    "librenms+grafana/deploy.sh",
    "librenms+grafana/docker-compose.yml",
    "librenms+grafana/.env.example",
})

V1_BROWSER_PING_EXACT = frozenset({
    "librenms+grafana/platform_config.py",
    "librenms+grafana/prometheus-gen-config.sh",
    "librenms+grafana/requirements-dev.txt",
    "librenms+grafana/tests/conftest.py",
    "librenms+grafana/tests/chromium_infra_overview.js",
    "librenms+grafana/tests/ping_domain_browser_fixture.py",
    "librenms+grafana/tests/test_traffic_bc_browser.py",
})

V2_GO_PREFIXES = (
    "cmd/",
    "internal/",
    "api/",
    "deploy/v2/",
    "fixtures/v2/",
    "fixtures/v1/",
    "tools/v2/",
    "librenms+grafana/tests/fixtures/config/",
    "librenms+grafana/tests/fixtures/snmp/",
)

V2_GO_EXACT = frozenset({
    "go.mod",
    "go.sum",
    "librenms+grafana/event-config.example.yml",
})

V2_GOLDEN_V1_SOURCES = frozenset({
    "librenms+grafana/platform_config.py",
    "librenms+grafana/version_info.py",
    "librenms+grafana/discover-isp-targets.py",
    "librenms+grafana/generate-player-targets.py",
    "librenms+grafana/target_utils.py",
    "librenms+grafana/librenms_client.py",
    "librenms+grafana/platform_api/__init__.py",
    "librenms+grafana/platform_api/traffic_bc.py",
    "librenms+grafana/bigscreen/pages.js",
    "librenms+grafana/prometheus-gen-config.sh",
})

KNOWN_TOP_LEVEL_DIRS = frozenset({
    ".github",
    "api",
    "cmd",
    "deploy",
    "docs",
    "fixtures",
    "internal",
    "librenms+grafana",
    "tools",
    "web",
})

FRONTEND_PACKAGE_FILES = frozenset({
    "package.json",
    "package-lock.json",
    "pnpm-lock.yaml",
    "yarn.lock",
    "pnpm-workspace.yaml",
    "tsconfig.json",
    "tsconfig.base.json",
})


def normalize_path(raw: str) -> str:
    path = raw.replace("\\", "/").strip()
    while path.startswith("./"):
        path = path[2:]
    return path


def _all_true_result(reason: str, changed: list[str] | None = None) -> dict[str, object]:
    flags = {name: True for name in ALL_FLAGS}
    return {
        "flags": flags,
        "changed_files": list(changed or []),
        "changed_count": len(changed or []),
        "scope_reason": reason,
    }


def _is_top_level_v1_python(path: str) -> bool:
    parts = PurePosixPath(path).parts
    return len(parts) == 2 and parts[0] == "librenms+grafana" and parts[1].endswith(".py")


def _is_dashboard_json(path: str) -> bool:
    parts = PurePosixPath(path).parts
    return (
        len(parts) == 4
        and parts[0] == "librenms+grafana"
        and parts[1] == "grafana-provisioning"
        and parts[2] == "dashboard-json"
        and parts[3].endswith(".json")
    )


def _is_v1_pytest_excluded_js(path: str) -> bool:
    name = PurePosixPath(path).name
    if path == "librenms+grafana/tests/fixtures/topology/ap-browser-acceptance.js":
        return True
    if path.startswith("librenms+grafana/tests/") and name.endswith(".js"):
        if name.startswith("test_bigscreen_") or name.startswith("chromium_"):
            return True
    return False


def _is_frontend_or_package_path(path: str) -> bool:
    if path.startswith("web/"):
        return True
    if path in FRONTEND_PACKAGE_FILES:
        return True
    return (
        PurePosixPath(path).parent == PurePosixPath(".")
        and (path.startswith("vite.config.") or path.startswith("playwright.config."))
    )


def _is_unknown_top_level_dir(path: str) -> bool:
    parts = PurePosixPath(path).parts
    return len(parts) >= 2 and parts[0] not in KNOWN_TOP_LEVEL_DIRS


def classify_paths(paths: list[str], *, force_all: bool = False, reason: str = "paths") -> dict[str, object]:
    if force_all:
        return _all_true_result(reason, paths)

    flags = {name: False for name in ALL_FLAGS}
    normalized = sorted({p for p in (normalize_path(item) for item in paths) if p})

    for path in normalized:
        name = PurePosixPath(path).name
        in_tools_ci = path.startswith("tools/ci/")
        is_full_qual_wf = path == ".github/workflows/full-qualification.yml"
        unknown_dir = _is_unknown_top_level_dir(path)

        # Common triggers per workflow (fail-closed on unknown new product dirs or full-qualification.yml)
        common_all = in_tools_ci or is_full_qual_wf or unknown_dir
        common_v1 = common_all or path == ".github/workflows/ci.yml"
        common_v2 = common_all or path == ".github/workflows/v2.yml"
        common_p0 = common_all or path == ".github/workflows/phase0.yml"

        if common_v1:
            for k in ALL_FLAGS:
                if k.startswith("v1_"):
                    flags[k] = True
        if common_v2:
            for k in ALL_FLAGS:
                if k.startswith("v2_"):
                    flags[k] = True
        if common_p0:
            for k in ALL_FLAGS:
                if k.startswith("phase0_"):
                    flags[k] = True

        # --- V1 flags ---
        if (
            (path.startswith("librenms+grafana/") and not path.startswith("librenms+grafana/docs/") and not _is_v1_pytest_excluded_js(path))
            or path in V1_PYTEST_ROOT_DEPS
        ):
            flags["v1_pytest"] = True

        if path.startswith("librenms+grafana/") and path.endswith(".py"):
            flags["v1_python_syntax"] = True

        if path.startswith("librenms+grafana/") and path.endswith(".sh"):
            flags["v1_shell"] = True

        if (path.startswith("librenms+grafana/") and path.endswith(".js")) or path.startswith("librenms+grafana/bigscreen/"):
            flags["v1_js"] = True

        if (
            path in V1_COMPOSE_EXACT
            or path.startswith("librenms+grafana/docker/")
            or (path.startswith("librenms+grafana/requirements") and path.endswith(".txt"))
            or _is_top_level_v1_python(path)
        ):
            flags["v1_compose"] = True

        if path in V1_SMOKE_EXACT or _is_top_level_v1_python(path) or _is_dashboard_json(path):
            flags["v1_smoke"] = True

        if _is_dashboard_json(path):
            flags["v1_dashboards"] = True

        if (
            path in V1_BROWSER_PING_EXACT
            or path.startswith("librenms+grafana/bigscreen/")
            or path.startswith("librenms+grafana/platform_api/")
            or (path.startswith("librenms+grafana/tests/") and name.startswith("chromium_ping_") and name.endswith(".js"))
            or (path.startswith("librenms+grafana/tests/") and name.startswith("test_custom_ping_") and name.endswith(".py"))
        ):
            flags["v1_browser_ping"] = True

        if (
            path.startswith("librenms+grafana/bigscreen/")
            or path in {
                "librenms+grafana/tests/test_bigscreen_bilingual_geometry.py",
                "librenms+grafana/tests/chromium_bilingual_ui.py",
            }
        ):
            flags["v1_browser_bilingual"] = True

        # --- V2 flags ---
        v2_go_base = path.startswith(V2_GO_PREFIXES) or path in V2_GO_EXACT or _is_frontend_or_package_path(path)
        if v2_go_base:
            flags["v2_go"] = True
            flags["v2_prometheus"] = True
            flags["v2_snmp"] = True
            flags["v2_contracts"] = True

        if path == "librenms+grafana/prometheus-gen-config.sh":
            flags["v2_prometheus"] = True
            flags["v2_contracts"] = True

        if (
            v2_go_base
            or path.startswith("docs/v2/")
            or path in {"AGENTS.md", "docs/PROJECT_CONTEXT.md", "tools/phase0/check_contract.py"}
            or path in V2_GOLDEN_V1_SOURCES
            or (path.startswith(".github/workflows/") and path.endswith(".yml"))
        ):
            flags["v2_contracts"] = True

        # --- Phase 0 flags (separated: contracts / replay / benchmark / sqlite) ---
        if (
            path.startswith("docs/v2/")
            or path.startswith("fixtures/v1/")
            or path in {"AGENTS.md", "docs/PROJECT_CONTEXT.md", "tools/phase0/check_contract.py", "tools/phase0/test_contract.py"}
        ):
            flags["phase0_contracts"] = True

        if (
            path.startswith("fixtures/v1/")
            or path in {
                "tools/phase0/replay.py",
                "tools/phase0/replay-expected.json",
                "tools/phase0/test_contract.py",
                "tools/phase0/requirements.lock",
            }
            or (path.startswith("librenms+grafana/") and not path.startswith("librenms+grafana/docs/"))
        ):
            flags["phase0_replay"] = True

        if (
            (path.startswith("tools/phase0/") and name.startswith("benchmark") and name.endswith(".py"))
            or path in {
                "tools/phase0/benchmark_browser.mjs",
                "tools/phase0/test_benchmark.py",
                "tools/phase0/requirements.lock",
            }
        ):
            flags["phase0_benchmark"] = True

        if path.startswith("tools/phase0/sqlite/"):
            flags["phase0_sqlite"] = True

    return {
        "flags": flags,
        "changed_files": normalized,
        "changed_count": len(normalized),
        "scope_reason": reason,
    }


def _git_diff_names(args: list[str], cwd: Path | None = None) -> list[str]:
    proc = subprocess.run(
        ["git", "diff", "--no-renames", "--name-only", "-z", *args],
        cwd=str(cwd) if cwd else None,
        capture_output=True,
        check=False,
        timeout=30,
    )
    if proc.returncode != 0:
        stderr = proc.stderr.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"git diff {' '.join(args)} failed ({proc.returncode}): {stderr}")
    raw = proc.stdout.decode("utf-8", errors="replace")
    return [normalize_path(item) for item in raw.split("\0") if item]


def _git_rev_parse(ref: str, cwd: Path | None = None) -> str:
    proc = subprocess.run(
        ["git", "rev-parse", "--verify", ref],
        cwd=str(cwd) if cwd else None,
        capture_output=True,
        check=False,
        timeout=15,
    )
    if proc.returncode != 0:
        stderr = proc.stderr.decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"git rev-parse {ref} failed ({proc.returncode}): {stderr}")
    return proc.stdout.decode("utf-8", errors="replace").strip()


def resolve_from_env(env: dict[str, str] | None = None, cwd: Path | None = None) -> dict[str, object]:
    env_map = env if env is not None else os.environ
    if env_map.get("CALL_FORCE_ALL", "").strip().lower() == "true":
        return _all_true_result("workflow_call(force_all=true)")

    event = env_map.get("GITHUB_EVENT_NAME", "").strip()
    if event == "workflow_dispatch":
        mode = env_map.get("DISPATCH_MODE", "full").strip().lower() or "full"
        if mode != "auto":
            return _all_true_result(f"workflow_dispatch(mode={mode})")
        try:
            head_sha = _git_rev_parse("HEAD", cwd=cwd)
            main_sha = _git_rev_parse("origin/main", cwd=cwd)
            if head_sha == main_sha:
                return _all_true_result("fail-closed(workflow_dispatch auto: HEAD equals origin/main)")
            changed = _git_diff_names(["origin/main...HEAD"], cwd=cwd)
            return classify_paths(changed, reason="workflow_dispatch(mode=auto:origin/main...HEAD)")
        except RuntimeError as exc:
            return _all_true_result(f"fail-closed(workflow_dispatch auto baseline unavailable: {exc})")

    if event == "pull_request":
        base_sha = env_map.get("PR_BASE_SHA", "").strip()
        head_sha = env_map.get("PR_HEAD_SHA", "").strip()
        if not base_sha or not head_sha or base_sha == ZERO_SHA or head_sha == ZERO_SHA:
            return _all_true_result("fail-closed(pull_request missing base/head SHA)")
        try:
            changed = _git_diff_names([f"{base_sha}...{head_sha}"], cwd=cwd)
            return classify_paths(changed, reason=f"pull_request({base_sha[:7]}...{head_sha[:7]})")
        except RuntimeError as exc:
            return _all_true_result(f"fail-closed(pull_request git diff failed: {exc})")

    if event == "push":
        before_sha = env_map.get("PUSH_BEFORE_SHA", "").strip()
        after_sha = env_map.get("PUSH_AFTER_SHA", "").strip()
        if not before_sha or not after_sha or before_sha == ZERO_SHA or after_sha == ZERO_SHA:
            return _all_true_result("fail-closed(push missing or zero before/after SHA)")
        try:
            changed = _git_diff_names([before_sha, after_sha], cwd=cwd)
            return classify_paths(changed, reason=f"push({before_sha[:7]}..{after_sha[:7]})")
        except RuntimeError as exc:
            return _all_true_result(f"fail-closed(push git diff failed: {exc})")

    return _all_true_result(f"fail-closed(unhandled event: {event or 'unset'})")


def write_github_output(result: dict[str, object], output_path: Path) -> None:
    flags: dict[str, bool] = result["flags"]  # type: ignore[assignment]
    lines = [f"{name}={'true' if flags[name] else 'false'}" for name in ALL_FLAGS]
    lines.append(f"changed_count={result['changed_count']}")
    reason = str(result["scope_reason"]).replace("\r", " ").replace("\n", " ")
    lines.append(f"scope_reason={reason}")
    with output_path.open("a", encoding="utf-8") as handle:
        handle.write("\n".join(lines) + "\n")


def render_summary(result: dict[str, object]) -> str:
    flags: dict[str, bool] = result["flags"]  # type: ignore[assignment]
    changed: list[str] = result["changed_files"]  # type: ignore[assignment]
    lines = [
        "### CI Scope Classification",
        "",
        f"- Reason: `{result['scope_reason']}`",
        f"- Changed files: `{result['changed_count']}`",
        "",
        "| Flag | Run |",
        "| --- | --- |",
    ]
    for name in ALL_FLAGS:
        lines.append(f"| `{name}` | `{'true' if flags[name] else 'false'}` |")
    if changed:
        lines.extend(["", "Changed paths (up to 50):", ""])
        for item in changed[:50]:
            lines.append(f"- `{item}`")
        if len(changed) > 50:
            lines.append(f"- ... ({len(changed) - 50} more)")
    lines.append("")
    return "\n".join(lines)


def build_trigger_matrix() -> list[tuple[str, list[str], bool]]:
    return [
        ("仅修改 Go (`internal/ping/runtime.go`)", ["internal/ping/runtime.go"], False),
        ("仅修改 V2 文档 (`docs/v2/RELEASE-GATES.md`, `AGENTS.md`)", ["docs/v2/RELEASE-GATES.md", "AGENTS.md"], False),
        ("仅修改 V1 Python 业务 (`librenms+grafana/platform_api/read_api.py`)", ["librenms+grafana/platform_api/read_api.py"], False),
        ("仅修改 V1 Python Golden 源 (`librenms+grafana/discover-isp-targets.py`)", ["librenms+grafana/discover-isp-targets.py"], False),
        ("仅修改 V2 Golden 间接依赖 (`librenms+grafana/target_utils.py`)", ["librenms+grafana/target_utils.py"], False),
        ("仅修改 V1 JS 业务 (`librenms+grafana/bigscreen/app.js`)", ["librenms+grafana/bigscreen/app.js"], False),
        ("仅修改 V1 JS 测试 (`librenms+grafana/tests/test_bigscreen_ping_monitor.js`)", ["librenms+grafana/tests/test_bigscreen_ping_monitor.js"], False),
        ("修改共享 V2 Golden (`fixtures/v2/b3-players/static-golden.json`)", ["fixtures/v2/b3-players/static-golden.json"], False),
        ("修改共享 V1 Fixture (`fixtures/v1/v1.0.1/stage-layout.json`)", ["fixtures/v1/v1.0.1/stage-layout.json"], False),
        ("修改共享 V1 SNMP Fixture (`librenms+grafana/tests/fixtures/snmp/cisco-2960x.json`)", ["librenms+grafana/tests/fixtures/snmp/cisco-2960x.json"], False),
        ("未来前端目录与包配置 (`web/src/App.tsx`, `package.json`)", ["web/src/App.tsx", "package.json"], False),
        ("新增未知顶层产品目录 (`frontend/src/main.tsx`)", ["frontend/src/main.tsx"], False),
        ("仅修改 V2 Workflow (`.github/workflows/v2.yml`)", [".github/workflows/v2.yml"], False),
        ("仅修改 V1 Workflow (`.github/workflows/ci.yml`)", [".github/workflows/ci.yml"], False),
        ("仅修改完整验收入口 (`.github/workflows/full-qualification.yml`)", [".github/workflows/full-qualification.yml"], False),
        ("仅修改 Phase 0 SQLite (`tools/phase0/sqlite/wal_test.go`)", ["tools/phase0/sqlite/wal_test.go"], False),
        ("仅修改 Phase 0 Benchmark (`tools/phase0/benchmark.py`)", ["tools/phase0/benchmark.py"], False),
        ("手动完整验收 (`workflow_dispatch` / `workflow_call force_all=true`)", [], True),
    ]


def render_matrix_markdown() -> str:
    cols = [
        ("V1 Pytest", "v1_pytest"),
        ("V1 Lint/Smoke", ("v1_python_syntax", "v1_shell", "v1_js", "v1_compose", "v1_smoke", "v1_dashboards")),
        ("V1 Browser", ("v1_browser_ping", "v1_browser_bilingual")),
        ("V2 Go/Race/Vuln/Static", "v2_go"),
        ("V2 Prom/SNMP", ("v2_prometheus", "v2_snmp")),
        ("V2 Contracts/Golden", "v2_contracts"),
        ("P0 Contracts", "phase0_contracts"),
        ("P0 Replay", "phase0_replay"),
        ("P0 Bench", "phase0_benchmark"),
        ("P0 SQLite", "phase0_sqlite"),
    ]
    header = "| 场景 | " + " | ".join(title for title, _ in cols) + " |"
    sep = "| --- | " + " | ".join("---" for _ in cols) + " |"
    lines = [header, sep]
    for label, paths, force_all in build_trigger_matrix():
        res = classify_paths(paths, force_all=force_all, reason="matrix")
        flags: dict[str, bool] = res["flags"]  # type: ignore[assignment]
        cells = []
        for _, spec in cols:
            if isinstance(spec, str):
                cells.append("RUN" if flags[spec] else "skip")
            else:
                active = [k.split("_", 1)[1] for k in spec if flags[k]]
                if len(active) == len(spec):
                    cells.append("RUN (all)")
                elif active:
                    cells.append("RUN (" + ",".join(active) + ")")
                else:
                    cells.append("skip")
        lines.append(f"| {label} | " + " | ".join(cells) + " |")
    return "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--github-output", type=Path, help="Append output variables to GITHUB_OUTPUT")
    parser.add_argument("--summary", type=Path, help="Append markdown summary to GITHUB_STEP_SUMMARY")
    parser.add_argument("--matrix", action="store_true", help="Print the trigger matrix as Markdown")
    parser.add_argument("--files", nargs="*", help="Classify explicit paths instead of reading Git/GitHub env")
    args = parser.parse_args(argv)

    if args.matrix:
        print(render_matrix_markdown())
        return 0

    if args.files is not None:
        result = classify_paths(args.files, reason="cli(--files)")
    else:
        result = resolve_from_env()

    if args.github_output:
        write_github_output(result, args.github_output)
    if args.summary:
        with args.summary.open("a", encoding="utf-8") as handle:
            handle.write(render_summary(result))

    print(render_summary(result), end="")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
