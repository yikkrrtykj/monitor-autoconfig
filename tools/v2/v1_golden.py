"""Generate or check V1-parser golden outputs used by the Go V1 importer tests.

The Go port of parse_simple_yaml is validated against the V1 implementation
itself. Run with --check in CI; --write regenerates after a reviewed change.
"""
import argparse
import json
from pathlib import Path
import sys

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "librenms+grafana"))
import platform_config  # noqa: E402

GOLDEN = ROOT / "fixtures/v2/v1-import/golden.json"
SOURCES = [
    "librenms+grafana/event-config.example.yml",
    "librenms+grafana/tests/fixtures/config/event-config-v0.yml",
    "librenms+grafana/tests/fixtures/config/event-config-v1.yml",
    "librenms+grafana/tests/fixtures/config/event-config-extra-fields.yml",
    "librenms+grafana/tests/fixtures/config/event-config-future-v2.yml",
    "fixtures/v2/v1-import/event-config-bc.yml",
    "fixtures/v2/v1-import/event-config-edge.yml",
]


def render():
    return {path: platform_config.parse_simple_yaml((ROOT / path).read_bytes().decode("utf-8")) for path in SOURCES}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--check", action="store_true")
    mode.add_argument("--write", action="store_true")
    args = parser.parse_args()
    text = json.dumps(render(), indent=2, sort_keys=True, ensure_ascii=False) + "\n"
    if args.write:
        GOLDEN.write_text(text, encoding="utf-8")
        print(f"wrote {GOLDEN.relative_to(ROOT)}")
        return 0
    if GOLDEN.read_text(encoding="utf-8") != text:
        print("V1 parser output differs from fixtures/v2/v1-import/golden.json", file=sys.stderr)
        return 1
    print(f"V1 parser golden matches for {len(SOURCES)} inputs")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
