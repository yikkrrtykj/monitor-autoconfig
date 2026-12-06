#!/usr/bin/env python3
"""Unit and workflow structural consistency tests for tools/ci."""
from __future__ import annotations

import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest

CI_DIR = Path(__file__).resolve().parent
ROOT = CI_DIR.parents[1]
if str(CI_DIR) not in sys.path:
    sys.path.insert(0, str(CI_DIR))

import ci_gate  # noqa: E402
import ci_scope  # noqa: E402


def active_flags(result: dict[str, object]) -> set[str]:
    flags: dict[str, bool] = result["flags"]  # type: ignore[assignment]
    return {name for name, value in flags.items() if value}


class TestScopeClassification(unittest.TestCase):
    def test_go_only(self) -> None:
        res = ci_scope.classify_paths(
            ["internal/ping/runtime.go", "cmd/monitor/main.go", "go.mod"]
        )
        self.assertEqual(
            active_flags(res),
            {"v2_go", "v2_prometheus", "v2_snmp", "v2_contracts"},
        )

    def test_v2_docs_only(self) -> None:
        res = ci_scope.classify_paths(["docs/v2/RELEASE-GATES.md", "AGENTS.md"])
        self.assertEqual(active_flags(res), {"v2_contracts", "phase0_contracts"})

    def test_v1_python_platform_api(self) -> None:
        res = ci_scope.classify_paths(["librenms+grafana/platform_api/read_api.py"])
        self.assertEqual(
            active_flags(res),
            {"v1_pytest", "v1_python_syntax", "v1_browser_ping", "phase0_replay"},
        )

    def test_v1_python_top_level_bridge(self) -> None:
        res = ci_scope.classify_paths(["librenms+grafana/alertmanager-feishu-bridge.py"])
        self.assertEqual(
            active_flags(res),
            {"v1_pytest", "v1_python_syntax", "v1_compose", "v1_smoke", "phase0_replay"},
        )

    def test_v1_python_golden_source(self) -> None:
        res = ci_scope.classify_paths(["librenms+grafana/discover-isp-targets.py"])
        self.assertEqual(
            active_flags(res),
            {
                "v1_pytest",
                "v1_python_syntax",
                "v1_compose",
                "v1_smoke",
                "phase0_replay",
                "v2_contracts",
            },
        )

    def test_v1_js_bigscreen_app(self) -> None:
        res = ci_scope.classify_paths(["librenms+grafana/bigscreen/app.js"])
        self.assertEqual(
            active_flags(res),
            {
                "v1_js",
                "v1_browser_ping",
                "v1_browser_bilingual",
                "v1_pytest",
                "phase0_replay",
            },
        )

    def test_v1_js_bigscreen_pages_golden_source(self) -> None:
        res = ci_scope.classify_paths(["librenms+grafana/bigscreen/pages.js"])
        self.assertEqual(
            active_flags(res),
            {
                "v1_js",
                "v1_browser_ping",
                "v1_browser_bilingual",
                "v1_pytest",
                "phase0_replay",
                "v2_contracts",
            },
        )

    def test_v1_js_unit_test_only(self) -> None:
        res = ci_scope.classify_paths(["librenms+grafana/tests/test_bigscreen_ping_monitor.js"])
        self.assertEqual(active_flags(res), {"v1_js", "phase0_replay"})

    def test_shared_v2_golden(self) -> None:
        res = ci_scope.classify_paths(["fixtures/v2/b3-players/static-golden.json"])
        self.assertEqual(
            active_flags(res),
            {"v2_go", "v2_prometheus", "v2_snmp", "v2_contracts"},
        )

    def test_shared_v1_fixture(self) -> None:
        res = ci_scope.classify_paths(["fixtures/v1/v1.0.1/stage-layout.json"])
        self.assertEqual(
            active_flags(res),
            {
                "phase0_contracts",
                "phase0_replay",
                "v2_go",
                "v2_prometheus",
                "v2_snmp",
                "v2_contracts",
            },
        )

    def test_shared_v1_snmp_fixture(self) -> None:
        res = ci_scope.classify_paths(["librenms+grafana/tests/fixtures/snmp/cisco-2960x.json"])
        self.assertEqual(
            active_flags(res),
            {
                "v1_pytest",
                "phase0_replay",
                "v2_go",
                "v2_prometheus",
                "v2_snmp",
                "v2_contracts",
            },
        )

    def test_shared_prometheus_generator(self) -> None:
        res = ci_scope.classify_paths(["librenms+grafana/prometheus-gen-config.sh"])
        self.assertEqual(
            active_flags(res),
            {
                "v1_pytest",
                "v1_shell",
                "v1_browser_ping",
                "phase0_replay",
                "v2_prometheus",
                "v2_contracts",
            },
        )

    def test_workflow_v2_only(self) -> None:
        res = ci_scope.classify_paths([".github/workflows/v2.yml"])
        self.assertEqual(
            active_flags(res),
            {"v2_go", "v2_prometheus", "v2_snmp", "v2_contracts"},
        )

    def test_workflow_ci_only(self) -> None:
        res = ci_scope.classify_paths([".github/workflows/ci.yml"])
        expected = {f for f in ci_scope.ALL_FLAGS if f.startswith("v1_")} | {"v2_contracts"}
        self.assertEqual(active_flags(res), expected)

    def test_workflow_phase0_only(self) -> None:
        res = ci_scope.classify_paths([".github/workflows/phase0.yml"])
        expected = {f for f in ci_scope.ALL_FLAGS if f.startswith("phase0_")} | {"v2_contracts"}
        self.assertEqual(active_flags(res), expected)

    def test_workflow_full_qualification_only(self) -> None:
        res = ci_scope.classify_paths([".github/workflows/full-qualification.yml"])
        self.assertEqual(active_flags(res), set(ci_scope.ALL_FLAGS))

    def test_v2_golden_indirect_v1_dependencies(self) -> None:
        for path in (
            "librenms+grafana/target_utils.py",
            "librenms+grafana/librenms_client.py",
            "librenms+grafana/version_info.py",
            "librenms+grafana/platform_api/__init__.py",
            "librenms+grafana/platform_api/traffic_bc.py",
        ):
            res = ci_scope.classify_paths([path])
            self.assertIn("v2_contracts", active_flags(res), f"missing v2_contracts for {path}")
            self.assertIn("v1_pytest", active_flags(res), f"missing v1_pytest for {path}")

    def test_v2_golden_v1_sources_cover_actual_transitive_imports(self) -> None:
        import ast

        v1_root = ROOT / "librenms+grafana"
        v2_tools_dir = ROOT / "tools" / "v2"

        def resolve_module(mod_name: str, base_dir: Path) -> set[Path]:
            found: set[Path] = set()
            parts = [p for p in mod_name.split(".") if p]
            if not parts:
                return found
            for i in range(1, len(parts) + 1):
                init_file = base_dir.joinpath(*parts[:i], "__init__.py")
                if init_file.is_file():
                    found.add(init_file)
            mod_file = base_dir.joinpath(*parts[:-1], f"{parts[-1]}.py")
            if mod_file.is_file():
                found.add(mod_file)
            return found

        def direct_v1_refs(py_file: Path, *, allow_string_filenames: bool) -> set[Path]:
            tree = ast.parse(py_file.read_text(encoding="utf-8"), filename=str(py_file))
            refs: set[Path] = set()
            in_v1 = v1_root in py_file.parents
            for node in ast.walk(tree):
                if isinstance(node, ast.Import):
                    for alias in node.names:
                        refs.update(resolve_module(alias.name, v1_root))
                elif isinstance(node, ast.ImportFrom):
                    if node.level > 0 and in_v1:
                        base_dir = py_file.parent
                        for _ in range(node.level - 1):
                            base_dir = base_dir.parent
                        if base_dir != v1_root and v1_root not in base_dir.parents:
                            continue
                    else:
                        base_dir = v1_root
                    if node.module:
                        refs.update(resolve_module(node.module, base_dir))
                    for alias in node.names:
                        if alias.name == "*":
                            continue
                        sub_mod = f"{node.module}.{alias.name}" if node.module else alias.name
                        refs.update(resolve_module(sub_mod, base_dir))
                elif allow_string_filenames and isinstance(node, ast.Constant) and isinstance(node.value, str):
                    val = node.value.replace("\\", "/")
                    if val.endswith(".py"):
                        candidate = (v1_root / Path(val).name)
                        if candidate.is_file():
                            refs.add(candidate)
                        rel_candidate = ROOT / val.lstrip("./")
                        if rel_candidate.is_file() and v1_root in rel_candidate.parents:
                            refs.add(rel_candidate)
            return refs

        queue = []
        for tool_py in sorted(v2_tools_dir.glob("*.py")):
            queue.extend(sorted(direct_v1_refs(tool_py, allow_string_filenames=True)))

        discovered: set[str] = set()
        seen_files: set[Path] = set()
        while queue:
            current = queue.pop(0)
            if current in seen_files:
                continue
            seen_files.add(current)
            discovered.add(current.relative_to(ROOT).as_posix())
            for nxt in sorted(direct_v1_refs(current, allow_string_filenames=False)):
                if nxt not in seen_files:
                    queue.append(nxt)

        expected_core = {
            "librenms+grafana/platform_config.py",
            "librenms+grafana/version_info.py",
            "librenms+grafana/discover-isp-targets.py",
            "librenms+grafana/generate-player-targets.py",
            "librenms+grafana/target_utils.py",
            "librenms+grafana/librenms_client.py",
            "librenms+grafana/platform_api/__init__.py",
            "librenms+grafana/platform_api/traffic_bc.py",
        }
        self.assertTrue(expected_core <= discovered, f"unexpectedly missed {expected_core - discovered}")
        missing_in_scope = discovered - set(ci_scope.V2_GOLDEN_V1_SOURCES)
        self.assertEqual(missing_in_scope, set(), f"V2_GOLDEN_V1_SOURCES missing transitive deps: {missing_in_scope}")
        for dep in sorted(discovered):
            self.assertIn("v2_contracts", active_flags(ci_scope.classify_paths([dep])), dep)

    def test_future_frontend_and_package_configs_trigger_v2(self) -> None:
        expected_v2 = {"v2_go", "v2_prometheus", "v2_snmp", "v2_contracts"}
        for path in (
            "web/src/App.tsx",
            "web/package.json",
            "package.json",
            "pnpm-lock.yaml",
            "vite.config.ts",
            "playwright.config.ts",
        ):
            res = ci_scope.classify_paths([path])
            self.assertEqual(active_flags(res), expected_v2, f"unexpected flags for {path}")

    def test_unknown_top_level_product_directory_fails_closed(self) -> None:
        for path in ("frontend/src/main.tsx", "pkg/collector/x.go"):
            res = ci_scope.classify_paths([path])
            self.assertEqual(active_flags(res), set(ci_scope.ALL_FLAGS), f"expected ALL_FLAGS for {path}")

    def test_tools_ci_triggers_all(self) -> None:
        res = ci_scope.classify_paths(["tools/ci/ci_scope.py"])
        self.assertEqual(active_flags(res), set(ci_scope.ALL_FLAGS))

    def test_phase0_sqlite_only(self) -> None:
        res = ci_scope.classify_paths(["tools/phase0/sqlite/wal_test.go"])
        self.assertEqual(active_flags(res), {"phase0_sqlite"})

    def test_phase0_benchmark_only(self) -> None:
        res = ci_scope.classify_paths(["tools/phase0/benchmark.py"])
        self.assertEqual(active_flags(res), {"phase0_benchmark"})

    def test_root_v1_deps(self) -> None:
        self.assertEqual(active_flags(ci_scope.classify_paths(["VERSION"])), {"v1_pytest", "v1_compose"})
        self.assertEqual(active_flags(ci_scope.classify_paths([".gitignore"])), {"v1_pytest"})
        self.assertEqual(
            active_flags(ci_scope.classify_paths(["docs/runbooks/company-deployment.md"])),
            {"v1_pytest"},
        )

    def test_v1_docs_excluded(self) -> None:
        self.assertEqual(active_flags(ci_scope.classify_paths(["librenms+grafana/docs/notes.md"])), set())

    def test_leading_dot_slash_normalized_without_corrupting_dotfiles(self) -> None:
        res = ci_scope.classify_paths(["./.github/workflows/v2.yml", "./.gitignore"])
        self.assertIn("v2_go", active_flags(res))
        self.assertIn("v1_pytest", active_flags(res))

    def test_manual_full_qualification(self) -> None:
        res1 = ci_scope.resolve_from_env({"CALL_FORCE_ALL": "true"})
        self.assertEqual(active_flags(res1), set(ci_scope.ALL_FLAGS))
        res2 = ci_scope.resolve_from_env({"GITHUB_EVENT_NAME": "workflow_dispatch", "DISPATCH_MODE": "full"})
        self.assertEqual(active_flags(res2), set(ci_scope.ALL_FLAGS))


class TestFailClosedAndGitResolution(unittest.TestCase):
    def _init_repo(self, tmp: Path) -> tuple[str, str, str]:
        def git(*args: str) -> str:
            return subprocess.check_output(["git", *args], cwd=tmp, text=True).strip()

        git("init")
        git("config", "user.name", "CI Test")
        git("config", "user.email", "ci@example.invalid")
        (tmp / "librenms+grafana").mkdir()
        (tmp / "internal").mkdir()
        (tmp / "librenms+grafana" / "old.py").write_text("print('v1')\n", encoding="utf-8")
        git("add", ".")
        git("commit", "-m", "base")
        base_sha = git("rev-parse", "HEAD")

        # Empty commit -> 0 changed files
        git("commit", "--allow-empty", "-m", "empty")
        empty_sha = git("rev-parse", "HEAD")

        # Rename file out of V1 into internal/ -> --no-renames must emit both paths
        git("mv", "librenms+grafana/old.py", "internal/moved.go")
        git("commit", "-m", "rename")
        rename_sha = git("rev-parse", "HEAD")
        return base_sha, empty_sha, rename_sha

    def test_git_empty_and_rename_diff(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            base_sha, empty_sha, rename_sha = self._init_repo(tmp)

            empty_res = ci_scope.resolve_from_env(
                {
                    "GITHUB_EVENT_NAME": "pull_request",
                    "PR_BASE_SHA": base_sha,
                    "PR_HEAD_SHA": empty_sha,
                },
                cwd=tmp,
            )
            self.assertEqual(empty_res["changed_count"], 0)
            self.assertEqual(active_flags(empty_res), set())

            rename_res = ci_scope.resolve_from_env(
                {
                    "GITHUB_EVENT_NAME": "pull_request",
                    "PR_BASE_SHA": empty_sha,
                    "PR_HEAD_SHA": rename_sha,
                },
                cwd=tmp,
            )
            flags = active_flags(rename_res)
            self.assertIn("v1_pytest", flags)
            self.assertIn("v2_go", flags)

            push_res = ci_scope.resolve_from_env(
                {
                    "GITHUB_EVENT_NAME": "push",
                    "PUSH_BEFORE_SHA": empty_sha,
                    "PUSH_AFTER_SHA": rename_sha,
                },
                cwd=tmp,
            )
            self.assertEqual(active_flags(push_res), flags)

    def test_workflow_dispatch_auto_branch_aggregates_all_commits_since_origin_main(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            base_sha, _, _ = self._init_repo(tmp)
            subprocess.check_call(["git", "update-ref", "refs/remotes/origin/main", base_sha], cwd=tmp)
            doc_path = tmp / "docs" / "v2" / "NOTE.md"
            doc_path.parent.mkdir(parents=True, exist_ok=True)
            doc_path.write_text("# note\n", encoding="utf-8")
            subprocess.check_call(["git", "add", "docs/v2/NOTE.md"], cwd=tmp)
            subprocess.check_call(["git", "commit", "-m", "v2 doc"], cwd=tmp)
            res = ci_scope.resolve_from_env(
                {"GITHUB_EVENT_NAME": "workflow_dispatch", "DISPATCH_MODE": "auto"},
                cwd=tmp,
            )
            self.assertEqual(res["scope_reason"], "workflow_dispatch(mode=auto:origin/main...HEAD)")
            flags = active_flags(res)
            self.assertIn("v1_pytest", flags)
            self.assertIn("v2_go", flags)
            self.assertIn("v2_contracts", flags)
            self.assertIn("phase0_contracts", flags)

    def test_workflow_dispatch_auto_on_main_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            _, _, rename_sha = self._init_repo(tmp)
            subprocess.check_call(["git", "update-ref", "refs/remotes/origin/main", rename_sha], cwd=tmp)
            res = ci_scope.resolve_from_env(
                {"GITHUB_EVENT_NAME": "workflow_dispatch", "DISPATCH_MODE": "auto"},
                cwd=tmp,
            )
            self.assertEqual(res["scope_reason"], "fail-closed(workflow_dispatch auto: HEAD equals origin/main)")
            self.assertEqual(active_flags(res), set(ci_scope.ALL_FLAGS))

    def test_workflow_dispatch_auto_missing_origin_main_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            self._init_repo(tmp)
            res = ci_scope.resolve_from_env(
                {"GITHUB_EVENT_NAME": "workflow_dispatch", "DISPATCH_MODE": "auto"},
                cwd=tmp,
            )
            self.assertTrue(str(res["scope_reason"]).startswith("fail-closed(workflow_dispatch auto baseline unavailable:"))
            self.assertEqual(active_flags(res), set(ci_scope.ALL_FLAGS))

    def test_fail_closed_cases(self) -> None:
        all_set = set(ci_scope.ALL_FLAGS)
        cases = [
            {"GITHUB_EVENT_NAME": "pull_request", "PR_BASE_SHA": "", "PR_HEAD_SHA": ""},
            {"GITHUB_EVENT_NAME": "pull_request", "PR_BASE_SHA": "deadbeef", "PR_HEAD_SHA": "cafebabe"},
            {"GITHUB_EVENT_NAME": "push", "PUSH_BEFORE_SHA": ci_scope.ZERO_SHA, "PUSH_AFTER_SHA": "abc"},
            {"GITHUB_EVENT_NAME": "schedule"},
            {},
        ]
        for env in cases:
            res = ci_scope.resolve_from_env(env, cwd=ROOT)
            self.assertEqual(active_flags(res), all_set, env)
            self.assertIn("fail-closed", str(res["scope_reason"]))


class TestGateEvaluator(unittest.TestCase):
    def _spec(self) -> list[dict[str, str]]:
        return [
            {"job": "a", "label": "Job A", "flag": "flag_a"},
            {"job": "b", "label": "Job B", "flag": "flag_b"},
        ]

    def test_mixed_passed_and_not_applicable(self) -> None:
        needs = {
            "scope": {
                "result": "success",
                "outputs": {"flag_a": "true", "flag_b": "false", "scope_reason": "pr", "changed_count": "1"},
            },
            "a": {"result": "success"},
            "b": {"result": "skipped"},
        }
        code, summary = ci_gate.evaluate_scoped("Test Gate", needs, self._spec())
        self.assertEqual(code, 0)
        self.assertIn("**passed**", summary)
        self.assertIn("**not applicable**", summary)

    def test_unexpectedly_skipped_when_expected_fails(self) -> None:
        needs = {
            "scope": {"result": "success", "outputs": {"flag_a": "true", "flag_b": "false"}},
            "a": {"result": "skipped"},
            "b": {"result": "skipped"},
        }
        code, summary = ci_gate.evaluate_scoped("Test Gate", needs, self._spec())
        self.assertEqual(code, 1)
        self.assertIn("unexpectedly skipped", summary)

    def test_cancelled_or_failed_job_fails(self) -> None:
        for bad in ("failure", "cancelled", ""):
            needs = {
                "scope": {"result": "success", "outputs": {"flag_a": "true", "flag_b": "false"}},
                "a": {"result": bad},
                "b": {"result": "skipped"},
            }
            code, _ = ci_gate.evaluate_scoped("Test Gate", needs, self._spec())
            self.assertEqual(code, 1, bad)

    def test_scope_failure_or_missing_flag_fails(self) -> None:
        code1, _ = ci_gate.evaluate_scoped("Test Gate", {"scope": {"result": "failure"}}, self._spec())
        self.assertEqual(code1, 1)
        code2, _ = ci_gate.evaluate_scoped(
            "Test Gate",
            {"scope": {"result": "success", "outputs": {"flag_a": "true"}}, "a": {"result": "success"}, "b": {"result": "skipped"}},
            self._spec(),
        )
        self.assertEqual(code2, 1)

    def test_suites_mode(self) -> None:
        spec = [{"job": "v1", "label": "V1"}, {"job": "v2", "label": "V2"}]
        code_ok, summary_ok = ci_gate.evaluate_suites(
            "Full Gate",
            {"v1": {"result": "success"}, "v2": {"result": "success"}},
            spec,
            reason="milestone V2.0-C exit",
        )
        self.assertEqual(code_ok, 0)
        self.assertIn("- Reason: `milestone V2.0-C exit`", summary_ok)
        code_bad, _ = ci_gate.evaluate_suites("Full Gate", {"v1": {"result": "success"}, "v2": {"result": "skipped"}}, spec)
        self.assertEqual(code_bad, 1)

    def test_python_optimize_mode(self) -> None:
        proc = subprocess.run(
            [sys.executable, "-O", str(CI_DIR / "ci_scope.py"), "--files", "internal/ping/runtime.go"],
            capture_output=True,
            text=True,
            check=True,
            timeout=15,
        )
        self.assertIn("| `v2_go` | `true` |", proc.stdout)
        self.assertIn("| `v1_pytest` | `false` |", proc.stdout)


class TestWorkflowStructure(unittest.TestCase):
    def _parse_workflow_jobs(self, path: Path) -> tuple[str, str, dict[str, dict[str, object]], str]:
        text = path.read_text(encoding="utf-8")
        # Extract concurrency block
        conc_match = re.search(r"^concurrency:\n((?:  .+\n)+)", text, re.M)
        self.assertIsNotNone(conc_match, f"missing concurrency in {path.name}")
        conc_block = conc_match.group(1)
        group_match = re.search(r"^\s+group:\s*(.+)$", conc_block, re.M)
        cancel_match = re.search(r"^\s+cancel-in-progress:\s*(.+)$", conc_block, re.M)
        self.assertIsNotNone(group_match, f"missing concurrency.group in {path.name}")
        self.assertIsNotNone(cancel_match, f"missing cancel-in-progress in {path.name}")

        jobs_section = text.split("\njobs:\n", 1)[1]
        lines = jobs_section.splitlines()
        jobs: dict[str, dict[str, object]] = {}
        cur_job: str | None = None
        cur_lines: list[str] = []
        for line in lines:
            if re.match(r"^  ([a-zA-Z0-9_-]+):\s*$", line):
                if cur_job is not None:
                    jobs[cur_job] = {"text": "\n".join(cur_lines)}
                cur_job = line.strip().rstrip(":")
                cur_lines = []
            elif cur_job is not None:
                cur_lines.append(line)
        if cur_job is not None:
            jobs[cur_job] = {"text": "\n".join(cur_lines)}
        return group_match.group(1).strip(), cancel_match.group(1).strip(), jobs, text

    def test_scoped_workflows_consistent_with_ci_scope_and_gates(self) -> None:
        workflows = {
            "ci.yml": "ci-gate",
            "v2.yml": "v2-gate",
            "phase0.yml": "phase0-gate",
        }
        seen_prefixes: set[str] = set()
        for wf_name, gate_job in workflows.items():
            wf_path = ROOT / ".github/workflows" / wf_name
            group, cancel, jobs, full_text = self._parse_workflow_jobs(wf_path)
            self.assertNotIn("github.workflow", group, wf_name)
            self.assertNotIn("workflow_call", group, wf_name)
            self.assertIn("github.run_id", group, wf_name)
            prefix = group.split("${{", 1)[0]
            self.assertTrue(prefix, wf_name)
            self.assertNotIn(prefix, seen_prefixes, f"duplicate concurrency prefix {prefix}")
            seen_prefixes.add(prefix)
            self.assertEqual(cancel, "${{ github.event_name == 'pull_request' }}", wf_name)

            self.assertIn("scope", jobs, wf_name)
            self.assertIn(gate_job, jobs, wf_name)
            scope_text = str(jobs["scope"]["text"])
            self.assertIn("PUSH_AFTER_SHA: ${{ github.event.after || github.sha }}", scope_text, wf_name)
            scope_outputs = set(re.findall(r"^      ([a-z0-9_]+):", scope_text, re.M))
            for flag in re.findall(r"needs\.scope\.outputs\.([a-z0-9_]+)", full_text):
                self.assertIn(flag, ci_scope.ALL_FLAGS, (wf_name, flag))
                self.assertIn(flag, scope_outputs, (wf_name, flag))

            gate_text = str(jobs[gate_job]["text"])
            self.assertIn("if: always()", gate_text, wf_name)
            needs_match = re.search(r"^\s+needs:\s*\[([^\]]+)\]", gate_text, re.M)
            self.assertIsNotNone(needs_match, (wf_name, gate_job))
            gate_needs = {item.strip() for item in needs_match.group(1).split(",")}

            spec_match = re.search(r"SPEC_JSON:\s*'([^']+)'", gate_text)
            self.assertIsNotNone(spec_match, (wf_name, gate_job))
            spec = json.loads(spec_match.group(1))
            spec_map = {item["job"]: item["flag"] for item in spec}
            self.assertEqual(gate_needs, {"scope", *spec_map.keys()}, wf_name)

            conditional_jobs: dict[str, str] = {}
            for job_id, meta in jobs.items():
                if job_id in {"scope", gate_job}:
                    continue
                jtext = str(meta["text"])
                cond = re.search(r"needs\.scope\.outputs\.([a-z0-9_]+)\s*==\s*'true'", jtext)
                self.assertIsNotNone(cond, f"{wf_name}:{job_id} missing scope condition")
                conditional_jobs[job_id] = cond.group(1)

            self.assertEqual(conditional_jobs, spec_map, wf_name)

    def test_full_qualification_workflow(self) -> None:
        fq_path = ROOT / ".github/workflows/full-qualification.yml"
        group, cancel, jobs, _ = self._parse_workflow_jobs(fq_path)
        self.assertTrue(group.startswith("full-qualification-"))
        self.assertIn("github.run_id", group)
        self.assertEqual(cancel, "false")
        self.assertIn("qualification-gate", jobs)
        self.assertIn("QUALIFICATION_REASON: ${{ inputs.reason }}", str(jobs["qualification-gate"]["text"]))
        for job_id, expected_wf in (("v1", "ci.yml"), ("v2", "v2.yml"), ("phase0", "phase0.yml")):
            jtext = str(jobs[job_id]["text"])
            self.assertIn(f"uses: ./.github/workflows/{expected_wf}", jtext)
            self.assertIn("force_all: true", jtext)


if __name__ == "__main__":
    unittest.main()
