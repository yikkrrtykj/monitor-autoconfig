"""Run the frozen V1 behavior suite using versioned fixtures."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys
from tempfile import TemporaryDirectory
from xml.etree import ElementTree

ROOT = Path(__file__).resolve().parents[2]
FIXTURES = ROOT / "fixtures/v1/v1.0.1"
V1_TESTS = ROOT / "librenms+grafana/tests"
MANIFEST = FIXTURES / "manifest.json"
EXPECTED = Path(__file__).resolve().parent / "replay-expected.json"
BASELINE = "3ec8ff1d8a50851431ae84414bbbf87c247c13a7"
SELECTOR = re.compile(r"test_[a-z0-9_]+\.(?:py|js)(?:::[a-z0-9_]+)?\Z")
ORIGINS = {"sanitized-real", "legacy-test", "synthetic"}


def first_path(directory, selector, extension):
    name = selector.split("::", 1)[0]
    if not SELECTOR.fullmatch(selector) or not name.endswith(extension):
        raise ValueError("invalid test selector")
    path = (directory / name).resolve()
    if path.parent != directory.resolve() or not path.is_file():
        raise ValueError(f"missing or invalid test {name}")
    return str(directory / selector)


def verify_fixtures(doc):
    if doc["schema"] != 1 or doc["baseline"] != BASELINE or doc.get("version") != FIXTURES.name:
        raise ValueError("unsupported fixture schema, baseline or version")
    groups = doc["groups"]
    ids = [row["id"] for row in groups]
    if not groups or len(ids) != len(set(ids)):
        raise ValueError("fixture groups must be nonempty and unique")
    for row in groups:
        if row["kind"] not in ORIGINS or not any(row.get(key) for key in ("pytest", "local", "node")):
            raise ValueError(f"invalid or empty fixture group: {row['id']}")
    expected = {MANIFEST.relative_to(ROOT).as_posix()}
    expected.update(relative for row in groups for relative in row.get("files", []))
    actual = set()
    for line in (FIXTURES / "SHA256SUMS").read_text(encoding="utf-8").splitlines():
        digest, relative = line.split("  ", 1)
        path = (ROOT / relative).resolve()
        if (relative in actual or relative not in expected or not path.is_file()
                or not (path.is_relative_to(FIXTURES) or path.is_relative_to(V1_TESTS / "fixtures"))):
            raise ValueError("invalid, duplicate or unlisted fixture path")
        if hashlib.sha256(path.read_bytes()).hexdigest() != digest:
            raise ValueError(f"fixture drift: {relative}")
        actual.add(relative)
    if actual != expected:
        raise ValueError("fixture SHA-256 coverage is incomplete")


def module_of(case):
    """Return the test module name (test_x) of a junit testcase."""
    for part in reversed(case.get("classname", "").split(".")):
        if part.startswith("test_"):
            return part
    raise ValueError("cannot attribute test case to a module")


def check_counts(executed, expected):
    """Executed cases per module must equal the reviewed expectation exactly.

    A drop is a coverage regression; a legitimate test change must update
    replay-expected.json in the same reviewed change.
    """
    if executed != expected:
        diff = {name: (expected.get(name), executed.get(name))
                for name in sorted(set(expected) | set(executed)) if expected.get(name) != executed.get(name)}
        raise ValueError(f"replayed test count differs from replay-expected.json (expected, executed): {diff}")


def run_pytest(python_tests, expected):
    if not python_tests:
        return
    with TemporaryDirectory(prefix="phase0-replay-") as directory:
        report = Path(directory) / "pytest.xml"
        subprocess.run([sys.executable, "-m", "pytest", "-q", "-rs", f"--junitxml={report}", *python_tests],
                       cwd=ROOT, check=True, timeout=180)
        cases = ElementTree.parse(report).findall(".//testcase")
        if not cases or any(case.find("skipped") is not None for case in cases):
            raise ValueError("fixture qualification requires executed tests without skips")
        executed = {}
        for case in cases:
            executed[module_of(case)] = executed.get(module_of(case), 0) + 1
        if expected is not None:
            check_counts(executed, expected)
        return executed


def replay(group_filter):
    expected = json.loads(EXPECTED.read_text(encoding="utf-8"))
    doc = json.loads(MANIFEST.read_text(encoding="utf-8"))
    verify_fixtures(doc)
    groups = [row for row in doc["groups"] if not group_filter or row["id"] in group_filter]
    if group_filter and {row["id"] for row in groups} != set(group_filter):
        raise ValueError("unknown fixture group")
    python_tests, node_tests = [], []
    for row in groups:
        for selector in row.get("pytest", []):
            python_tests.append(first_path(V1_TESTS, selector, ".py"))
        for selector in row.get("local", []):
            python_tests.append(first_path(Path(__file__).resolve().parent, selector, ".py"))
        for selector in row.get("node", []):
            node_tests.append(first_path(V1_TESTS, selector, ".js"))
        print(f"{row['id']}: {row['kind']}", flush=True)
    # Counts are only comparable for a full replay.
    executed = run_pytest(python_tests, None if group_filter else expected["python"])
    if not group_filter and len(node_tests) != expected["node_entries"]:
        raise ValueError(f"expected {expected['node_entries']} Node entry points, found {len(node_tests)}")
    for test in node_tests:
        subprocess.run(["node", test], cwd=ROOT, check=True, timeout=30)
    total = sum((executed or {}).values())
    print(f"Replay passed: {len(groups)} groups, {total} Python cases, {len(node_tests)} Node entry points", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--group", action="append", default=[])
    replay(parser.parse_args().group)
