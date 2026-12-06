#!/usr/bin/env python3
"""Generate the B2-1 ISP discovery golden from V1 itself.

Each case is a set of SNMP walks in V1's own format ({base OID: {full OID:
value}}). The expected output is whatever V1 discover_from_walks returns
for it, so the Go port (internal/infra/wan_discovery.go) is compared with
V1 behaviour, not with a re-statement of it. Cases ported from V1 tests
name their source test; B2 cases are synthetic and say so. Addresses are
documentation / CGNAT ranges or the public examples V1 tests already use.

usage: python3 tools/v2/gen_b2_isp_golden.py [--check]
"""
from __future__ import annotations

import copy
import importlib.util
import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
V1 = ROOT / "librenms+grafana"
OUT = ROOT / "fixtures" / "v2" / "b2-infra" / "isp-discovery-golden.json"

sys.path.insert(0, str(V1))
spec = importlib.util.spec_from_file_location("discover_isp_targets", V1 / "discover-isp-targets.py")
disco = importlib.util.module_from_spec(spec)
assert spec.loader
spec.loader.exec_module(disco)

A, N, D = disco.OID_IF_ALIAS, disco.OID_IF_NAME, disco.OID_IF_DESCR
IFX, MASK = disco.OID_IP_AD_ENT_IFINDEX, disco.OID_IP_AD_ENT_NETMASK
CH, CI = disco.OID_CIDR_DEFAULT_NEXTHOP, disco.OID_CIDR_DEFAULT_IFINDEX
RH, RI = disco.OID_ROUTE_DEFAULT_NEXTHOP, disco.OID_ROUTE_DEFAULT_IFINDEX


def hillstone():
    return {
        A: {f"{A}.1": "电信", f"{A}.2": "联通", f"{A}.3": "lan"},
        N: {f"{N}.1": "ethernet0/0", f"{N}.2": "ethernet0/1", f"{N}.3": "ethernet0/2"},
        IFX: {f"{IFX}.100.64.1.2": "1", f"{IFX}.100.65.1.2": "2", f"{IFX}.192.168.9.1": "3"},
        MASK: {f"{MASK}.100.64.1.2": "255.255.255.0", f"{MASK}.100.65.1.2": "255.255.255.0",
               f"{MASK}.192.168.9.1": "255.255.255.0"},
        CH: {f"{CH}.0.100.64.1.1": "100.64.1.1", f"{CH}.0.100.65.1.1": "100.65.1.1"},
        CI: {f"{CI}.0.100.64.1.1": "1", f"{CI}.0.100.65.1.1": "2"},
    }


def case(name, source, walks, keywords, names=None, ips=None, target="192.0.2.1"):
    # ips keeps V1 dict order as a list of pairs (a later case-folded name
    # replaces an earlier one, as in V1).
    return {"name": name, "source": source, "walks": walks, "keywords": keywords,
            "names": names or [], "ips": [[k, v] for k, v in (ips or {}).items()], "metric_target": target}


def cases():
    out = []
    out.append(case("dual_wan_named_by_alias", "V1 test_discovers_multi_wan_gateways_named_by_interface",
                    hillstone(), "telecom,unicom,电信,联通"))
    w = hillstone(); w.pop(CI)
    out.append(case("route_without_ifindex_uses_subnet", "V1 test_subnet_fallback_when_route_has_no_ifindex", w, "电信,联通"))
    w = hillstone(); w.pop(CH); w.pop(CI)
    w[RH] = {RH: "100.64.1.1"}; w[RI] = {RI: "1"}
    out.append(case("rfc1213_single_default_route_keeps_standby", "V1 test_rfc1213_fallback_single_default_route", w, "电信,联通"))
    w = hillstone()
    w[CH][f"{CH}.0.192.168.9.254"] = "192.168.9.254"; w[CI][f"{CI}.0.192.168.9.254"] = "3"
    w[CH][f"{CH}.1.100.64.1.1"] = "100.64.1.1"; w[CI][f"{CI}.1.100.64.1.1"] = "1"
    out.append(case("lan_default_route_and_repeated_next_hop", "V1 test_lan_default_route_and_duplicates_are_dropped", w, "电信,联通"))
    out.append(case("same_named_lines_use_address_identity", "V1 test_duplicate_carrier_lines_use_stable_address_identity", {
        A: {f"{A}.4": "电信", f"{A}.2": "电信", f"{A}.5": "联通", f"{A}.6": "联通"},
        IFX: {f"{IFX}.100.64.1.2": "2", f"{IFX}.100.64.2.2": "4", f"{IFX}.100.65.1.2": "5", f"{IFX}.100.65.2.2": "6"},
        MASK: {},
        CH: {f"{CH}.0.100.64.1.1": "100.64.1.1", f"{CH}.0.100.64.2.1": "100.64.2.1",
             f"{CH}.0.100.65.1.1": "100.65.1.1", f"{CH}.0.100.65.2.1": "100.65.2.1"},
        CI: {f"{CI}.0.100.64.1.1": "2", f"{CI}.0.100.64.2.1": "4", f"{CI}.0.100.65.1.1": "5", f"{CI}.0.100.65.2.1": "6"},
    }, "电信,联通"))
    out.append(case("foreign_carriers_by_operator_filter", "V1 test_foreign_carrier_names_match_by_keyword", {
        A: {f"{A}.1": "Vodafone-Line", f"{A}.2": "Singtel"},
        IFX: {f"{IFX}.203.0.113.2": "1", f"{IFX}.198.51.100.2": "2"},
        MASK: {},
        CH: {f"{CH}.0.203.0.113.1": "203.0.113.1", f"{CH}.0.198.51.100.1": "198.51.100.1"},
        CI: {f"{CI}.0.203.0.113.1": "1", f"{CI}.0.198.51.100.1": "2"},
    }, "vodafone,singtel"))
    generic = {
        A: {},
        N: {f"{N}.1": "ethernet0/0", f"{N}.3": "ethernet0/2", f"{N}.5": "ethernet0/4", f"{N}.7": "ethernet0/6", f"{N}.9": "ethernet0/8"},
        IFX: {f"{IFX}.101.95.176.198": "1", f"{IFX}.116.238.242.155": "3", f"{IFX}.116.128.201.226": "5",
              f"{IFX}.61.169.238.58": "7", f"{IFX}.192.168.9.1": "9"},
        MASK: {f"{MASK}.101.95.176.198": "255.255.255.252", f"{MASK}.116.238.242.155": "255.255.255.248",
               f"{MASK}.116.128.201.226": "255.255.255.240", f"{MASK}.61.169.238.58": "255.255.255.248",
               f"{MASK}.192.168.9.1": "255.255.255.0"},
        CH: {f"{CH}.0.101.95.176.197": "101.95.176.197", f"{CH}.0.116.238.242.153": "116.238.242.153",
             f"{CH}.0.116.128.201.225": "116.128.201.225", f"{CH}.0.61.169.238.57": "61.169.238.57",
             f"{CH}.0.192.168.9.254": "192.168.9.254"},
        CI: {f"{CI}.0.101.95.176.197": "1", f"{CI}.0.116.238.242.153": "3", f"{CI}.0.116.128.201.225": "5",
             f"{CI}.0.61.169.238.57": "7", f"{CI}.0.192.168.9.254": "9"},
    }
    names = ["telcom-100M-长期", "telcom-1000M", "unicom-1000M", "telcom-100M"]
    ips = {"telcom-100M-长期": "101.95.176.198", "telcom-1000M": "116.238.242.155",
           "unicom-1000M": "116.128.201.226", "telcom-100M": "61.169.238.58"}
    out.append(case("generic_names_bound_by_public_ip", "V1 test_generic_interface_names_bind_console_metadata_by_public_ip",
                    generic, "telecom,unicom,WAN", names, ips))
    w = hillstone(); w[CH] = {}; w[CI] = {}
    out.append(case("hidden_route_table_keeps_public_addresses", "V1 test_public_wan_addresses_survive_when_firewall_hides_route_table",
                    w, "电信,联通", ["电信-100M", "联通-1000M"], {"电信-100M": "100.64.1.2", "联通-1000M": "100.65.1.2"}))
    # ---- B2 synthetic cases (not from V1 tests; V1 output is still the golden) ----
    w = hillstone()
    w[CH][f"{CH}.0.100.64.1.1"] = "100.64.1.1"; w[CI][f"{CI}.0.100.64.1.1"] = "1"
    w[CH][f"{CH}.1.100.64.1.1"] = "100.64.1.1"; w[CI][f"{CI}.1.100.64.1.1"] = "2"
    out.append(case("same_gateway_on_two_interfaces", "B2 synthetic: one next hop routed via two ifIndexes", w, "电信,联通"))
    multi = {A: {}, IFX: {}, MASK: {}, CH: {}, CI: {}}
    for i in range(1, 6):
        multi[A][f"{A}.{i}"] = f"wan-{i}"
        multi[IFX][f"{IFX}.100.70.{i}.2"] = str(i)
        multi[MASK][f"{MASK}.100.70.{i}.2"] = "255.255.255.252"
        multi[CH][f"{CH}.0.100.70.{i}.1"] = f"100.70.{i}.1"
        multi[CI][f"{CI}.0.100.70.{i}.1"] = str(i)
    out.append(case("five_isps", "B2 synthetic: five WAN lines with five default routes", multi, "wan"))
    w = copy.deepcopy(multi)
    for i in (4, 5):
        w[CH].pop(f"{CH}.0.100.70.{i}.1"); w[CI].pop(f"{CI}.0.100.70.{i}.1")
    w[A][f"{A}.9"] = "lan"; w[IFX][f"{IFX}.10.9.0.1"] = "9"; w[MASK][f"{MASK}.10.9.0.1"] = "255.255.255.0"
    w[CH][f"{CH}.0.10.9.0.254"] = "10.9.0.254"; w[CI][f"{CI}.0.10.9.0.254"] = "9"
    out.append(case("route_count_is_not_isp_count", "B2 synthetic: 4 default routes (one LAN), 5 WAN lines", w, "wan"))
    w = hillstone()
    out.append(case("manual_ip_and_label_conflict", "B2 synthetic after V1 test_conflicting_ip_and_label_evidence",
                    w, "电信,联通", ["电信"], {"电信": "100.65.1.2"}))
    out.append(case("duplicate_manual_ip", "B2 synthetic after V1 test_duplicate_manual_wan_ip",
                    w, "电信,联通", ["A", "B"], {"A": "100.65.1.2", "B": "100.65.1.2"}))
    out.append(case("duplicate_manual_name_case", "B2 synthetic: two manual names that differ only by case",
                    w, "电信,联通", ["ISP", "isp"], {"ISP": "100.64.1.2", "isp": "100.65.1.2"}))
    pppoe = {A: {f"{A}.8": "pppoe-telecom", f"{A}.9": "static-31"}, IFX: {f"{IFX}.8.8.8.8": "8", f"{IFX}.9.9.9.9": "9"},
             MASK: {f"{MASK}.8.8.8.8": "255.255.255.255", f"{MASK}.9.9.9.9": "255.255.255.254"}, CH: {}, CI: {}}
    out.append(case("slash31_and_slash32_infer_no_gateway", "B2 synthetic after V1 test_pppoe_slash31_and_slash32", pppoe, "telecom"))
    out.append(case("empty_walks", "B2 synthetic: complete and empty", {A: {}, IFX: {}, MASK: {}, CH: {}, CI: {}}, "wan"))
    w = hillstone(); w[A] = {}; w[N] = {}
    out.append(case("unlabelled_cgnat_routes", "B2 synthetic: CGNAT addresses, no labels, routes with ifIndex", w, "wan"))
    w = hillstone()
    w[IFX][f"{IFX}.192.168.9.2"] = "3"
    w[CH][f"{CH}.0.192.168.9.254"] = "192.168.9.254"
    out.append(case("lan_route_without_ifindex_is_dropped", "B2 synthetic: private next hop with no ifIndex", w, "电信,联通"))
    return out


def oid_key(oid):
    return tuple(int(x) for x in oid.strip(".").split("."))


def agent_order(walks):
    """A real agent returns every walk in OID order; V1 iterates in that order."""
    return {base: dict(sorted(rows.items(), key=lambda kv: oid_key(kv[0]))) for base, rows in walks.items()}


def expected(c):
    rows = disco.discover_from_walks(agent_order(c["walks"]), disco.wan_keywords(c["keywords"]), c["names"] or None,
                                     dict(c["ips"]) or None, metric_target=c["metric_target"])
    return [{"name": r["name"], "metric_name": r["metric_name"], "metric_target": r.get("metric_target", ""),
             "metric_ifindex": int(r["metric_ifindex"]), "gateway": r["gateway"], "wan_ip": r["wan_ip"],
             "source": r["source"], "metadata_conflict": bool(r.get("_metadata_conflict"))} for r in rows]


def main():
    payload = {"generator": "tools/v2/gen_b2_isp_golden.py", "v1": "librenms+grafana/discover-isp-targets.py discover_from_walks",
               "oids": {"if_alias": A, "if_name": N, "if_descr": D, "ip_ifindex": IFX, "ip_netmask": MASK,
                        "cidr_next_hop": CH, "cidr_ifindex": CI, "route_next_hop": RH, "route_ifindex": RI},
               "cases": []}
    for c in cases():
        c = dict(c)
        c["expected"] = expected(c)
        payload["cases"].append(c)
    text = json.dumps(payload, ensure_ascii=False, indent=1, sort_keys=True) + "\n"
    if "--check" in sys.argv:
        if OUT.read_text(encoding="utf-8") != text:
            print("isp discovery golden is out of date", file=sys.stderr)
            return 1
        return 0
    OUT.parent.mkdir(parents=True, exist_ok=True)
    OUT.write_text(text, encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
