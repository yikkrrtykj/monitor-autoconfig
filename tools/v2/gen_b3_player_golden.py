"""Generates fixtures/v2/b3-players/static-golden.json by running the real V1
parse_static_player_targets / dedupe_player_targets
(librenms+grafana/generate-player-targets.py) on sanitised inputs.

usage: python3 -I tools/v2/gen_b3_player_golden.py > fixtures/v2/b3-players/static-golden.json
"""
import contextlib
import importlib.util
import io
import ipaddress
import json
import pathlib

import sys

root = pathlib.Path(__file__).resolve().parents[2]
sys.path.insert(0, str(root / "librenms+grafana"))
spec = importlib.util.spec_from_file_location("v1players", root / "librenms+grafana" / "generate-player-targets.py")
v1 = importlib.util.module_from_spec(spec)
spec.loader.exec_module(v1)

WIRED = [ipaddress.ip_network("10.10.0.0/16")]
WIRELESS = [ipaddress.ip_network("192.168.66.0/24")]
CASES = [
    ("basic", "1-1=10.10.1.11,team2_3=10.10.2.13:wired,Team 03-04@192.168.66.34", "wireless"),
    ("network_inferred", "1-1=10.10.1.11,1-2=192.168.66.12,1-3=172.16.0.13", "wired"),
    ("explicit_network_wins", "1-1=192.168.66.11:wired,1-2=10.10.1.12:wireless", "wireless"),
    ("invalid_entries", "1-1,x-y=10.10.1.1,1-2=10.10.1.300,1-3=10.10.1.13:fiber,,1-4=10.10.1.14: ", "wireless"),
    ("leading_zero", "team 007-02=10.10.7.2,08_1=10.10.8.1", "wireless"),
    ("bad_default_network", "1-1=172.16.0.1", "fiber"),
    ("ipv6_refused", "1-1=2001:db8::1", "wireless"),
    ("duplicates", "1-1=10.10.1.11,1-1=10.10.1.12,1-2=10.10.1.11,1-1=192.168.66.11", "wireless"),
]


def norm(targets):
    return [{"ip": t["targets"][0], "team": int(t["labels"]["team"]), "seat": int(t["labels"]["seat"]),
             "network": t["labels"]["network"]} for t in targets]


out = {"source": "librenms+grafana/generate-player-targets.py", "wired": [str(n) for n in WIRED],
       "wireless": [str(n) for n in WIRELESS], "cases": []}
for name, raw, default in CASES:
    with contextlib.redirect_stderr(io.StringIO()):
        parsed = v1.parse_static_player_targets(raw, WIRED, WIRELESS, default)
    out["cases"].append({"name": name, "raw": raw, "default_network": default, "parsed": norm(parsed),
                         "deduped": norm(v1.dedupe_player_targets(parsed))})
print(json.dumps(out, indent=2))
