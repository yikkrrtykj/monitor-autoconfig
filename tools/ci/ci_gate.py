#!/usr/bin/env python3
"""Evaluate stable summary CI gates across scoped jobs and reusable suites."""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import sys
from typing import Any


def evaluate_scoped(
    gate_name: str,
    needs: dict[str, Any],
    spec: list[dict[str, str]],
) -> tuple[int, str]:
    scope = needs.get("scope") or {}
    scope_result = str(scope.get("result", "")).strip().lower()
    scope_outputs = scope.get("outputs") or {}

    if scope_result != "success":
        lines = [
            f"### {gate_name}",
            "",
            f"- Result: **failed** (`scope` job result is `{scope_result or 'missing'}`)",
            "",
        ]
        return 1, "\n".join(lines)

    rows: list[tuple[str, str, str, str, bool]] = []
    failed = False
    passed_count = 0
    na_count = 0
    failed_count = 0

    for item in spec:
        job_id = item["job"]
        label = item.get("label", job_id)
        flag = item["flag"]
        raw_flag = str(scope_outputs.get(flag, "")).strip().lower()
        actual = str((needs.get(job_id) or {}).get("result", "")).strip().lower()

        if raw_flag not in {"true", "false"}:
            status = f"failed (missing scope flag {flag})"
            ok = False
        elif raw_flag == "true":
            if actual == "success":
                status = "passed"
                ok = True
                passed_count += 1
            elif actual == "cancelled":
                status = "cancelled"
                ok = False
            elif actual == "skipped":
                status = "failed (unexpectedly skipped)"
                ok = False
            else:
                status = f"failed ({actual or 'missing'})"
                ok = False
        else:
            if actual == "skipped":
                status = "not applicable"
                ok = True
                na_count += 1
            elif actual == "success":
                status = "passed"
                ok = True
                passed_count += 1
            elif actual == "cancelled":
                status = "cancelled"
                ok = False
            else:
                status = f"failed ({actual or 'missing'})"
                ok = False

        if not ok:
            failed = True
            failed_count += 1
        rows.append((label, flag, actual or "missing", status, ok))

    overall = "failed" if failed else "passed"
    reason = str(scope_outputs.get("scope_reason", "")).strip()
    changed_count = str(scope_outputs.get("changed_count", "")).strip()

    lines = [
        f"### {gate_name}: {overall}",
        "",
        f"- Scope reason: `{reason or 'unknown'}`",
        f"- Changed files: `{changed_count or 'unknown'}`",
        f"- Breakdown: `{passed_count} passed`, `{na_count} not applicable`, `{failed_count} failed`",
        "",
        "| Check | Scope Flag | Job Result | Gate Verdict |",
        "| --- | --- | --- | --- |",
    ]
    for label, flag, actual, status, _ in rows:
        lines.append(f"| {label} | `{flag}={scope_outputs.get(flag, '?')}` | `{actual}` | **{status}** |")
    lines.append("")
    return (1 if failed else 0), "\n".join(lines)


def evaluate_suites(
    gate_name: str,
    needs: dict[str, Any],
    spec: list[dict[str, str]],
    *,
    reason: str = "",
) -> tuple[int, str]:
    rows: list[tuple[str, str, str]] = []
    failed = False
    passed_count = 0
    failed_count = 0

    for item in spec:
        job_id = item["job"]
        label = item.get("label", job_id)
        actual = str((needs.get(job_id) or {}).get("result", "")).strip().lower()
        if actual == "success":
            status = "passed"
            passed_count += 1
        elif actual == "cancelled":
            status = "cancelled"
            failed = True
            failed_count += 1
        else:
            status = f"failed ({actual or 'missing'})"
            failed = True
            failed_count += 1
        rows.append((label, actual or "missing", status))

    overall = "failed" if failed else "passed"
    lines = [
        f"### {gate_name}: {overall}",
        "",
    ]
    if reason:
        lines.append(f"- Reason: `{reason}`")
    lines.extend([
        f"- Breakdown: `{passed_count} passed`, `{failed_count} failed`",
        "",
        "| Suite | Result | Verdict |",
        "| --- | --- | --- |",
    ])
    for label, actual, status in rows:
        lines.append(f"| {label} | `{actual}` | **{status}** |")
    lines.append("")
    return (1 if failed else 0), "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mode", choices=("scoped", "suites"), required=True)
    args = parser.parse_args(argv)

    gate_name = os.environ.get("GATE_NAME", "CI Gate").strip() or "CI Gate"
    try:
        needs = json.loads(os.environ.get("NEEDS_JSON", ""))
        spec = json.loads(os.environ.get("SPEC_JSON", ""))
    except json.JSONDecodeError as exc:
        print(f"{gate_name}: invalid JSON input: {exc}", file=sys.stderr)
        return 1

    if not isinstance(needs, dict) or not isinstance(spec, list):
        print(f"{gate_name}: NEEDS_JSON must be object and SPEC_JSON must be list", file=sys.stderr)
        return 1

    if args.mode == "scoped":
        code, summary = evaluate_scoped(gate_name, needs, spec)
    else:
        qual_reason = os.environ.get("QUALIFICATION_REASON", "").strip()
        code, summary = evaluate_suites(gate_name, needs, spec, reason=qual_reason)

    print(summary, end="")
    summary_file = os.environ.get("GITHUB_STEP_SUMMARY", "").strip()
    if summary_file:
        with Path(summary_file).open("a", encoding="utf-8") as handle:
            handle.write(summary)
    return code


if __name__ == "__main__":
    raise SystemExit(main())
