"""Verify every third-party GitHub Action is pinned to a full commit SHA that
is the commit of a released tag matching its "# vN" comment.

Runs in CI (network to github.com) for the workflow files given on the
command line (the Phase 0 and V2 workflows). Exits non-zero on any unpinned
action, missing comment, or SHA that no matching tag points to. V1 ci.yml
still uses version tags; re-pinning it is tracked separately (#162).
"""
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[2]
USES = re.compile(r"uses:\s*([\w.-]+/[\w.-]+)(?:/[\w./-]+)?@([0-9a-f]{40})\s*#\s*(v[\w.]+)\s*$")


def tag_commits(repo):
    out = subprocess.run(["git", "ls-remote", "--tags", f"https://github.com/{repo}.git"],
                         check=True, capture_output=True, text=True, timeout=60).stdout
    commits = {}
    for line in out.splitlines():
        sha, ref = line.split("\t")
        name = ref.removeprefix("refs/tags/")
        if name.endswith("^{}"):
            commits[name[:-3]] = sha  # peeled annotated tag wins
        else:
            commits.setdefault(name, sha)
    return commits


def main():
    problems, checked = [], 0
    cache = {}
    files = [ROOT / arg for arg in sys.argv[1:]]
    if not files:
        print("usage: check_action_pins.py <workflow.yml>...", file=sys.stderr)
        return 2
    for workflow in files:
        for number, line in enumerate(workflow.read_text(encoding="utf-8").splitlines(), 1):
            if "uses:" not in line or line.strip().startswith("#"):
                continue
            where = f"{workflow.name}:{number}"
            match = USES.search(line)
            if not match:
                problems.append(f"{where}: action not pinned to a full SHA with a '# vN' comment")
                continue
            repo, sha, version = match.groups()
            tags = cache.setdefault(repo, tag_commits(repo))
            matching = sorted(tag for tag, commit in tags.items()
                              if commit == sha and (tag == version or tag.startswith(version + ".")))
            if not matching:
                problems.append(f"{where}: {repo}@{sha} is not the commit of any {version}.x tag")
            else:
                print(f"{where}: {repo}@{sha[:12]} = {matching[-1]}")
            checked += 1
    if problems:
        print("\n".join(problems), file=sys.stderr)
        return 1
    print(f"{checked} action references verified")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
