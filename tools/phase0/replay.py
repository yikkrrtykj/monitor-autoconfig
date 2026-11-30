"""Run the frozen V1 behavior suite using synthetic and sanitized fixtures."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
FIXTURES = ROOT / "fixtures/v1/v1.0.0"
V1_TESTS = ROOT / "librenms+grafana/tests"
MANIFEST = FIXTURES / "manifest.json"
SELECTOR = re.compile(r"test_[a-z0-9_]+\.(?:py|js)(?:::[a-z0-9_]+)?\Z")


def first_path(directory, selector, extension):
    name = selector.split("::", 1)[0]
    if not SELECTOR.fullmatch(selector) or not name.endswith(extension):
        raise ValueError("invalid test selector")
    path = (directory / name).resolve()
    if path.parent != directory.resolve() or not path.is_file():
        raise ValueError(f"missing or invalid test {name}")
    return str(directory / selector)


def verify_fixtures():
    for line in (FIXTURES / "SHA256SUMS").read_text(encoding="utf-8").splitlines():
        digest, relative = line.split("  ", 1)
        path = (ROOT / relative).resolve()
        if not path.is_relative_to(ROOT) or not path.is_file():
            raise ValueError("invalid fixture path")
        if hashlib.sha256(path.read_bytes()).hexdigest() != digest:
            raise ValueError(f"fixture drift: {relative}")


def replay(group_filter):
    verify_fixtures()
    doc = json.loads(MANIFEST.read_text(encoding="utf-8"))
    if doc["schema"] != 1:
        raise ValueError("unsupported fixture schema")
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
    if python_tests:
        subprocess.run([sys.executable, "-m", "pytest", "-q", "-rs", *python_tests],
                       cwd=ROOT, check=True, timeout=180)
    for test in node_tests:
        subprocess.run(["node", test], cwd=ROOT, check=True, timeout=30)
    print(f"Replay passed: {len(groups)} groups, {len(node_tests)} Node entry points", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--group", action="append", default=[])
    replay(parser.parse_args().group)
