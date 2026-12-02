"""Check Phase 0 contract links, requirements and scope against the V1 tree."""
import argparse
import re
from pathlib import Path
import subprocess

ROOT = Path(__file__).resolve().parents[2]
DOCS = ROOT / "docs/v2"
BASE = "3ec8ff1d8a50851431ae84414bbbf87c247c13a7"
LINK = re.compile(r"\]\(([^ )]+)\)")
REQUIRED = {
    "MASTER-ROADMAP.md", "V1-COMPATIBILITY-MATRIX.md", "V1-LEGACY-ACCEPTANCE.md",
    "DATA-MODEL.md", "COLLECTION-CONTRACT.md", "PERFORMANCE-CONTRACT.md",
    "SECURITY-CONTRACT.md", "FIXTURE-CONTRACT.md", "MIGRATION-ROLLBACK.md",
    "RELEASE-GATES.md", "UI-DESIGN-SYSTEM.md", "FRONTEND-CONTRACT.md",
    "adr/001-go-runtime.md", "adr/002-react-typescript.md", "adr/003-sqlite-wal.md",
    "adr/004-modular-monolith.md",
}


class ContractError(SystemExit):
    """Raised for any failed contract check (never stripped by python -O)."""


def require(condition, message):
    if not condition:
        raise ContractError(f"contract check failed: {message}")


def git(*args):
    return subprocess.check_output(["git", *args], cwd=ROOT, text=True, timeout=15)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--phase0-scope', action='store_true')
    args = parser.parse_args()
    for path in REQUIRED:
        require((DOCS / path).is_file(), f"missing {path}")
    for file in DOCS.rglob("*.md"):
        for link in LINK.findall(file.read_text(encoding="utf-8")):
            route = link.partition("#")[0]
            if route and not route.startswith(("http://", "https://")):
                target = (file.parent / route).resolve()
                require(target.is_relative_to(ROOT) and target.exists(), f"broken link {link} in {file.name}")
    road = (DOCS / "MASTER-ROADMAP.md").read_text(encoding="utf-8")
    requirements = road.split("## 七、全量需求", 1)[1].split("## 八、", 1)[0]
    # 30 locked items plus item 31 (zh-CN/en-US frontend), added by the Owner in 2026-12.
    require(re.findall(r"^\| (\d\d) \|", requirements, re.M) == [f"{i:02}" for i in range(1, 32)],
            "the requirement table must list 01-31 in order")
    require("ECharts / uPlot" not in road and "保留 AP 证据模型" not in road, "retired wording reappeared")
    if args.phase0_scope:
        changed = git("diff", "--name-only", BASE, "--").splitlines()
        # Untracked files are invisible to git diff but still part of the tree.
        changed += git("ls-files", "--others", "--exclude-standard").splitlines()
        allowed = ("docs/v2/", "fixtures/v1/", "tools/phase0/")
        outside = [path for path in changed
                   if not path.startswith(allowed) and path not in ("AGENTS.md", ".github/workflows/phase0.yml")]
        require(not outside, f"files outside the Phase 0 scope: {outside}")
        print("Phase 0 candidate scope passed")
    print("Contract references and requirements passed")


if __name__ == "__main__":
    main()
