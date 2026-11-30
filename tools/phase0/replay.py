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
FIXTURES = ROOT / "fixtures/v1/v1.0.0"
V1_TESTS = ROOT / "librenms+grafana/tests"
MANIFEST = FIXTURES / "manifest.json"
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
    if doc["schema"] != 1 or doc["baseline"] != BASELINE:
        raise ValueError("unsupported fixture schema or baseline")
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


def run_pytest(python_tests):
    if not python_tests:
        return
    with TemporaryDirectory(prefix="phase0-replay-") as directory:
        report = Path(directory) / "pytest.xml"
        subprocess.run([sys.executable, "-m", "pytest", "-q", "-rs", f"--junitxml={report}", *python_tests],
                       cwd=ROOT, check=True, timeout=180)
        cases = ElementTree.parse(report).findall(".//testcase")
        if not cases or any(case.find("skipped") is not None for case in cases):
            raise ValueError("fixture qualification requires executed tests without skips")


def replay(group_filter):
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
    run_pytest(python_tests)
    for test in node_tests:
        subprocess.run(["node", test], cwd=ROOT, check=True, timeout=30)
    print(f"Replay passed: {len(groups)} groups, {len(node_tests)} Node entry points", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--group", action="append", default=[])
    replay(parser.parse_args().group)
