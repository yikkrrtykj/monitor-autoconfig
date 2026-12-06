"""Generates fixtures/v2/b3-players/dynamic-golden.json by running the real V1
parse_ifalias / join_gateway_arp_to_teams (librenms+grafana/generate-player-targets.py)
on sanitised inputs (documentation addresses, locally administered MACs).

usage: python3 -I tools/v2/gen_b3_player_dynamic_golden.py > fixtures/v2/b3-players/dynamic-golden.json
"""
import ipaddress
import importlib.util
import json
import pathlib
import sys

root = pathlib.Path(__file__).resolve().parents[2]
sys.path.insert(0, str(root / "librenms+grafana"))
spec = importlib.util.spec_from_file_location("v1players", root / "librenms+grafana" / "generate-player-targets.py")
v1 = importlib.util.module_from_spec(spec)
spec.loader.exec_module(v1)

ALIASES = [
    "team 1-1", "Team 01_02", "TEAM 007 - 02", "team1-3", "PC team 3-4", "team 2-5 uplink",
    "steam 5-1", "uplink to core", "team 0-1", "team 1-100", "team 1000-1", "team 4-", "",
]
walk = "\n".join(f'IF-MIB::ifAlias.{100 + i} = STRING: "{a}"' for i, a in enumerate(ALIASES))
parsed = v1.parse_ifalias(walk)
alias_cases = []
for i, a in enumerate(ALIASES):
    hit = parsed.get(100 + i)
    alias_cases.append({"alias": a, "team": hit["team"] if hit else None, "seat": hit["seat"] if hit else None})

SWITCH = "192.0.2.10"
STAGE_ALIAS = {101: "team 1-1", 102: "team 1-2", 103: "team 1-3", 104: "PC team 2-1", 199: "uplink"}
stage_walk = "\n".join(f'IF-MIB::ifAlias.{k} = STRING: "{v}"' for k, v in STAGE_ALIAS.items())
stage_index = {SWITCH: {
    "ifalias": v1.parse_ifalias(stage_walk),
    "mac_to_ifindex": {
        "02:00:00:00:03:01": 101,  # seat 1-1 up
        "02:00:00:00:03:02": 102,  # seat 1-2 link down
        "02:00:00:00:03:03": 103,  # seat 1-3 oper not reported
        "02:00:00:00:03:04": 104,  # seat 2-1 via unanchored alias
        "02:00:00:00:03:99": 199,  # not a seat port
    },
    "oper_status": {101: 1, 102: 2, 104: 1, 199: 1},
}}
gateway_arp = {
    "10.10.1.11": "02:00:00:00:03:01",
    "10.10.1.12": "02:00:00:00:03:02",
    "10.10.1.13": "02:00:00:00:03:03",
    "10.10.2.1": "02:00:00:00:03:04",
    "10.10.9.9": "02:00:00:00:03:99",
    "10.10.9.8": "02:00:00:00:03:88",  # MAC on no stage switch
    "10.20.1.11": "02:00:00:00:03:01",  # wireless address of the seat 1-1 MAC
}
WIRELESS = [ipaddress.ip_network("10.20.0.0/16")]
targets, stats = v1.join_gateway_arp_to_teams(gateway_arp, stage_index, WIRELESS)
out = {
    "source": "librenms+grafana/generate-player-targets.py",
    "alias_cases": alias_cases,
    "join": {
        "switch": SWITCH,
        "wired": "10.10.0.0/16",
        "wireless": [str(n) for n in WIRELESS],
        "stage_alias": {str(k): v for k, v in STAGE_ALIAS.items()},
        "mac_to_ifindex": stage_index[SWITCH]["mac_to_ifindex"],
        "oper_status": {str(k): v for k, v in stage_index[SWITCH]["oper_status"].items()},
        "gateway_arp": gateway_arp,
        "targets": sorted(({"ip": t["targets"][0], "team": int(t["labels"]["team"]), "seat": int(t["labels"]["seat"]),
                            "network": t["labels"]["network"]} for t in targets), key=lambda t: t["ip"]),
        "stats": stats,
    },
}
print(json.dumps(out, indent=2))
