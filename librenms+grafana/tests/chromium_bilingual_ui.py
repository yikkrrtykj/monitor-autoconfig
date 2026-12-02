#!/usr/bin/env python3
"""End-to-end real Chromium Playwright regression & bilingual screenshot suite for V1 bigscreen.

Verifies:
- Default zh-CN (even under browser locale=en-US)
- Live zh-CN / EN switch + localStorage refresh persistence
- Independent browser context isolation
- Deep link ?lang=en + persistence across reload and SPA navigation
- Dynamic polling tick retains English without reverting to Chinese
- Zero extra monitoring/API HTTP requests & zero timer rebuilds on language toggle
- Zero external CDN / off-origin network requests
- Zero horizontal overflow on desktop (1920x1080, 1366x768) and mobile (390x844)
- Raw device/interface/IP/MAC/VLAN/model preservation
- Zero stray CJK UI chrome in English mode across all P0 & P1 pages
- Captures real zh-CN and en PNG screenshots for all P0 & P1 views
"""
from __future__ import annotations

import argparse
import hashlib
import http.server
import json
import mimetypes
import os
import re
import socketserver
import subprocess
import sys
import threading
import time
import urllib.parse
from pathlib import Path
from typing import Any

from playwright.sync_api import sync_playwright

ROOT = Path(__file__).resolve().parents[1]
BIGSCREEN_DIR = ROOT / "bigscreen"

SPA_ROUTES = {
    "/",
    "/infra",
    "/ping",
    "/match-5v5",
    "/tournament-6",
    "/tournament-64-2layer",
    "/tournament-64-233",
    "/tournament-64-332",
    "/topology",
    "/wireless",
    "/latency",
    "/dhcp",
    "/control",
}

CJK_RE = re.compile(r"[\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff]")


def _vector(metric: dict[str, str], value: float, at: int) -> dict[str, Any]:
    return {"metric": metric, "value": [at, str(value)]}


def _matrix(metric: dict[str, str], values: list[tuple[int, float]]) -> dict[str, Any]:
    return {"metric": metric, "values": [[t, str(v)] for t, v in values]}


class FixtureData:
    def __init__(self) -> None:
        self.now = int(time.time())
        self.fw_vip = "192.0.2.2"
        self.inventory = [
            {
                "targets": ["198.51.100.1"],
                "labels": {"display_name": "ISP-1", "metric_target": self.fw_vip, "metric_ifindex": "1"},
            },
            {
                "targets": ["198.51.100.2"],
                "labels": {"display_name": "ISP-2", "metric_target": self.fw_vip, "metric_ifindex": "2"},
            },
        ]
        self.inventory_body = json.dumps(self.inventory)
        self.config = {
            "eventName": "Global Masters 2026",
            "title": "",
            "subtitle": "",
            "logoText": "ESPORTS NET",
            "defaultLayout": "tournament-64-2layer",
            "teamOrders": "{}",
            "grafanaAnonymous": "true",
            "prometheusBaseUrl": "",
            "ispNames": "ISP-1,ISP-2",
            "ispIps": "",
            "ispAutoDiscovery": "true",
            "ispMaxBandwidthMbps": "ISP-1:1000/500,ISP-2:1000/500",
            "firewallPing": f"FW-VIP:{self.fw_vip}",
            "serverTargets": "",
            "stageDeviceFilter": "STAGE,stage,wutai",
            "wanIfFilter": "ISP,WAN",
            "apPlacementEnabled": "true",
        }
        self.devices = [
            {"job": "infra-core-ping", "instance": "CORE-SW-01", "target_ip": "192.0.2.1", "display_name": "CORE-SW-01", "state": "UP", "rtt": 0.0012},
            {"job": "infra-fw-ping", "instance": "FW-VIP", "target_ip": self.fw_vip, "display_name": "FW-VIP", "state": "UP", "rtt": 0.0018},
            {"job": "infra-fw-unit-ping", "instance": "FW-A", "target_ip": "192.0.2.3", "display_name": "FW-A", "state": "UP", "rtt": 0.0019},
            {"job": "infra-fw-unit-ping", "instance": "FW-B", "target_ip": "192.0.2.4", "display_name": "FW-B", "state": "UP", "rtt": 0.0021},
            {"job": "infra-dist-ping", "instance": "STAGE-SW-01", "target_ip": "192.0.2.5", "display_name": "STAGE-SW-01", "state": "UP", "rtt": 0.0024},
            {"job": "infra-dist-ping", "instance": "STAGE-SW-02", "target_ip": "192.0.2.6", "display_name": "STAGE-SW-02", "state": "DEGRADED", "rtt": 0.0285},
            {"job": "infra-dist-ping", "instance": "ACCESS-SW-03", "target_ip": "192.0.2.7", "display_name": "ACCESS-SW-03", "state": "DOWN", "rtt": None},
            {"job": "infra-isp-ping", "instance": "ISP-1", "target_ip": "198.51.100.1", "display_name": "ISP-1", "metric_target": self.fw_vip, "metric_ifindex": "1", "state": "UP", "rtt": 0.0094},
            {"job": "infra-isp-ping", "instance": "ISP-2", "target_ip": "198.51.100.2", "display_name": "ISP-2", "metric_target": self.fw_vip, "metric_ifindex": "2", "state": "UP", "rtt": 0.0142},
        ]
        self.players_64 = [
            {
                "job": "player-ping",
                "instance": f"10.70.{(i // 4) + 1}.{11 + (i % 4)}",
                "target_ip": f"10.70.{(i // 4) + 1}.{11 + (i % 4)}",
                "team": str((i // 4) + 1),
                "seat": str((i % 4) + 1),
                "network": "wired",
                "role": "player",
                "state": "DOWN" if i == 13 else ("HIGH" if i in (6, 29) else "UP"),
                "rtt": 0.0018 + (i % 7) * 0.0006 if i not in (6, 29) else 0.088,
            }
            for i in range(64)
        ]
        self.players_5v5 = [
            {
                "job": "player-ping",
                "instance": f"10.71.{(i // 5) + 1}.{11 + (i % 5)}",
                "target_ip": f"10.71.{(i // 5) + 1}.{11 + (i % 5)}",
                "team": str((i // 5) + 1),
                "seat": str((i % 5) + 1),
                "network": "wired",
                "role": "player",
                "state": "HIGH" if i == 7 else "UP",
                "rtt": 0.065 if i == 7 else 0.0021 + (i % 5) * 0.0005,
            }
            for i in range(10)
        ]
        self.wireless_players = [
            {
                "job": "player-ping",
                "instance": f"10.72.{(i // 2) + 1}.{21 + (i % 2)}",
                "target_ip": f"10.72.{(i // 2) + 1}.{21 + (i % 2)}",
                "team": str((i // 2) + 1),
                "seat": str((i % 2) + 1),
                "network": "wireless",
                "role": "player",
                "state": "DOWN" if i == 5 else ("HIGH" if i == 2 else "UP"),
                "rtt": 0.095 if i == 2 else 0.0052 + i * 0.0011,
            }
            for i in range(6)
        ]
        self.aps = [
            {"name": "AP-Stage-01", "ip": "10.20.0.1", "model": "U6-Pro", "mac": "02:00:00:00:01:01", "site": "MainHall", "online": 1, "clients": 14, "rtt": 0.0023},
            {"name": "AP-Stage-02", "ip": "10.20.0.2", "model": "U6-Pro", "mac": "02:00:00:00:01:02", "site": "MainHall", "online": 1, "clients": 9, "rtt": 0.0028},
            {"name": "AP-Warmup-03", "ip": "10.20.0.3", "model": "U6-LR", "mac": "02:00:00:00:01:03", "site": "Warmup", "online": 0, "clients": 0, "rtt": None},
        ]

    def _current_at(self) -> int:
        return int(time.time())

    def prometheus(self, pathname: str, qs: dict[str, list[str]], referer_path: str) -> dict[str, Any]:
        query = (qs.get("query") or [""])[0]
        at = int(float((qs.get("time") or qs.get("end") or [str(self._current_at())])[0]))
        is_range = pathname.endswith("/query_range")

        if '"overview_field"' in query:
            times = [at - (60 - i) * 15 for i in range(61)]
            out = [
                _matrix({"overview_field": "up", "instance": self.fw_vip}, [(t, 1) for t in times]),
                _matrix({"overview_field": "up_at", "instance": self.fw_vip}, [(t, t - 1) for t in times]),
            ]
            for idx, item in enumerate(self.inventory):
                if_idx = item["labels"]["metric_ifindex"]
                base_in = (240e6 if idx == 0 else 160e6)
                base_out = (85e6 if idx == 0 else 52e6)
                fields = {
                    "in": [(t, base_in + (k % 9) * 18e6) for k, t in enumerate(times)],
                    "out": [(t, base_out + (k % 7) * 9e6) for k, t in enumerate(times)],
                    "in_at": [(t, t - 1) for t in times],
                    "out_at": [(t, t - 1) for t in times],
                    "in_resets": [(t, 0) for t in times],
                    "out_resets": [(t, 0) for t in times],
                    "speed": [(t, 1000) for t in times],
                }
                for field, pts in fields.items():
                    out.append(_matrix({"overview_field": field, "instance": self.fw_vip, "ifIndex": if_idx}, pts))
            return {"status": "success", "data": {"resultType": "matrix", "result": out}}

        if query.startswith("{__name__"):
            m = re.search(r"\[(\d+)s\]$", query)
            duration = int(m.group(1)) if m else 300
            out = []
            for dev in self.devices:
                metric = {k: v for k, v in dev.items() if k not in ("state", "rtt")}
                interval = 1 if dev["job"] == "infra-isp-ping" else 2
                count = min(max(10, duration // interval), 180)
                pts = [at - interval * (count - i) for i in range(count)]
                for name in ("up", "probe_success", "probe_icmp_duration_seconds"):
                    labels = {**metric, "__name__": name}
                    if name == "probe_icmp_duration_seconds":
                        labels["phase"] = "rtt"
                    vals = []
                    for k, t in enumerate(pts):
                        if name == "up":
                            v = 1.0
                        elif name == "probe_success":
                            if dev["state"] == "DOWN":
                                v = 0.0
                            elif dev["state"] == "DEGRADED" and k % 6 == 0:
                                v = 0.0
                            else:
                                v = 1.0
                        else:
                            if dev["state"] == "DOWN":
                                continue
                            base_rtt = dev["rtt"] or 0.005
                            v = base_rtt + (0.0012 if k % 2 else -0.0004)
                        vals.append((t, max(0.0003, v)))
                    if vals:
                        out.append(_matrix(labels, vals))
            return {"status": "success", "data": {"resultType": "matrix", "result": out}}

        if '"ping_field"' in query:
            if is_range or 'job="custom-ping"' in query:
                return {"status": "success", "data": {"resultType": "matrix" if is_range else "vector", "result": []}}
            out = []
            for dev in self.devices:
                metric = {k: v for k, v in dev.items() if k not in ("state", "rtt")}
                samples = 60 if dev["job"] == "infra-isp-ping" else 30
                fields: dict[str, float] = {
                    "source": 1,
                    "source_at": at - 1,
                    "probe": 0 if dev["state"] == "DOWN" else 1,
                    "probe_at": at - 1,
                    "count": samples,
                    "ok": 0 if dev["state"] == "DOWN" else (samples * 5 / 6 if dev["state"] == "DEGRADED" else samples),
                }
                if '"target"' in query:
                    fields["target"] = 1
                if dev["rtt"] is not None:
                    fields["rtt"] = dev["rtt"]
                    fields["rtt_at"] = at - 1
                for ping_field, val in fields.items():
                    out.append(_vector({**metric, "ping_field": ping_field}, val, at))
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        # UniFi AP queries for /wireless
        if "unpoller_device_info" in query:
            out = [
                _vector(
                    {"name": ap["name"], "ip": ap["ip"], "model": ap["model"], "mac": ap["mac"], "site": ap["site"], "type": "uap", "state": "1" if ap["online"] else "0"},
                    1,
                    at,
                )
                for ap in self.aps
            ]
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        if "unpoller_device_stations" in query:
            out = [_vector({"name": ap["name"], "type": "uap"}, ap["clients"], at) for ap in self.aps]
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        if "unpoller_device_" in query:
            out = [_vector({"name": ap["name"], "type": "uap"}, ap["online"], at) for ap in self.aps]
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        if 'job="infra-ap-ping"' in query:
            out = []
            for ap in self.aps:
                metric = {"job": "infra-ap-ping", "instance": ap["name"], "target_ip": ap["ip"], "display_name": ap["name"]}
                if "probe_icmp_duration_seconds" in query:
                    if ap["rtt"] is not None:
                        out.append(_vector(metric, ap["rtt"], at))
                else:
                    out.append(_vector(metric, ap["online"], at))
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        # Port history Prometheus rate(ifHC*Octets)
        if "ifHCInOctets" in query or "ifHCOutOctets" in query:
            if is_range:
                start = int(float((qs.get("start") or [str(at - 900)])[0]))
                end = int(float((qs.get("end") or [str(at)])[0]))
                step = max(1, int(float((qs.get("step") or ["30"])[0])))
                pts = list(range(start, end + 1, step))
                is_in = "ifHCInOctets" in query
                if 'ifIndex="' in query:
                    idx_m = re.search(r'ifIndex="(\d+)"', query)
                    ip_m = re.search(r'(?:target_ip|instance)="([^"]+)"', query)
                    job_m = re.search(r'job="([^"]+)"', query)
                    metric = {
                        "job": job_m.group(1) if job_m else "infra-switch-ifmib",
                        "target_ip": ip_m.group(1) if ip_m else "192.0.2.1",
                        "instance": ip_m.group(1) if ip_m else "192.0.2.1",
                        "ifIndex": idx_m.group(1) if idx_m else "1",
                    }
                    vals = [(t, (125e6 if is_in else 42e6) + (k % 8) * 12e6) for k, t in enumerate(pts)]
                    return {"status": "success", "data": {"resultType": "matrix", "result": [_matrix(metric, vals)]}}
                out = []
                for idx, item in enumerate(self.inventory):
                    metric = {"instance": self.fw_vip, "ifName": item["labels"]["display_name"], "ifDescr": item["labels"]["display_name"], "ifIndex": item["labels"]["metric_ifindex"]}
                    vals = [(t, (180e6 if is_in else 60e6) + ((k + idx) % 6) * 15e6) for k, t in enumerate(pts)]
                    out.append(_matrix(metric, vals))
                return {"status": "success", "data": {"resultType": "matrix", "result": out}}
            return {"status": "success", "data": {"resultType": "vector", "result": [_vector({"instance": self.fw_vip, "ifName": "ISP-1"}, 180e6, at)]}}

        # Evidence / Latency page or Player queries
        if 'role="player"' in query or "10.70." in query or "10.71." in query or "10.72." in query:
            if 'network="wireless"' in query:
                rows = self.wireless_players
            elif "match-5v5" in referer_path:
                rows = self.players_5v5
            else:
                rows = self.players_64
            # Filter by team / seat / ip if present
            team_m = re.search(r'team="([^"]+)"', query)
            seat_m = re.search(r'seat="([^"]+)"', query)
            ip_m = re.search(r'instance="([^"]+)"', query)
            if ip_m:
                all_p = self.players_64 + self.players_5v5 + self.wireless_players
                rows = [p for p in all_p if p["instance"] == ip_m.group(1)] or [self.players_64[0]]
            else:
                if team_m:
                    rows = [p for p in rows if p["team"] == team_m.group(1)]
                if seat_m:
                    rows = [p for p in rows if p["seat"] == seat_m.group(1)]
            if is_range:
                start = int(float((qs.get("start") or [str(at - 600)])[0]))
                end = int(float((qs.get("end") or [str(at)])[0]))
                step = max(1, int(float((qs.get("step") or ["10"])[0])))
                pts = list(range(start, end + 1, max(step, 5)))
                out = []
                for p in rows:
                    metric = {k: v for k, v in p.items() if k not in ("state", "rtt")}
                    if "probe_icmp_duration_seconds" in query:
                        vals = [(t, p["rtt"] + (0.0005 if k % 3 == 0 else 0.0002)) for k, t in enumerate(pts)]
                    else:
                        vals = [(t, 0.0 if p["state"] == "DOWN" else 1.0) for t in pts]
                    out.append(_matrix(metric, vals))
                return {"status": "success", "data": {"resultType": "matrix", "result": out}}
            out = []
            for p in rows:
                metric = {k: v for k, v in p.items() if k not in ("state", "rtt")}
                if "probe_icmp_duration_seconds" in query:
                    if p["state"] != "DOWN":
                        out.append(_vector(metric, p["rtt"], at))
                else:
                    out.append(_vector(metric, 0.0 if p["state"] == "DOWN" else 1.0, at))
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        # Firewall HA unit SNMP status for /topology
        if "infra-fw-unit-snmp" in query:
            out = [
                _vector({"job": "infra-fw-unit-snmp", "instance": "192.0.2.3", "target_ip": "192.0.2.3", "display_name": "FW-A"}, 1, at),
                _vector({"job": "infra-fw-unit-snmp", "instance": "192.0.2.4", "target_ip": "192.0.2.4", "display_name": "FW-B"}, 1, at),
            ]
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        # sysName / sysUpTime
        if "sysName" in query:
            out = [_vector({"instance": d["target_ip"], "target_ip": d["target_ip"], "sysName": d["display_name"]}, 1, at) for d in self.devices]
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        if "sysUpTime" in query:
            out = [_vector({"instance": d["display_name"], "target_ip": d["target_ip"]}, 86400 * 12 + 3600, at) for d in self.devices if d["job"] in ("infra-core-ping", "infra-dist-ping")]
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        # Generic infra probe_success / probe_icmp_duration_seconds
        if "probe_icmp_duration_seconds" in query:
            if is_range:
                start = int(float((qs.get("start") or [str(at - 900)])[0]))
                end = int(float((qs.get("end") or [str(at)])[0]))
                step = max(10, int(float((qs.get("step") or ["10"])[0])))
                pts = list(range(start, end + 1, step))
                out = []
                for d in self.devices:
                    if d["rtt"] is None:
                        continue
                    metric = {k: v for k, v in d.items() if k not in ("state", "rtt")}
                    out.append(_matrix(metric, [(t, d["rtt"] + (k % 3) * 0.0005) for k, t in enumerate(pts)]))
                return {"status": "success", "data": {"resultType": "matrix", "result": out}}
            out = [_vector({k: v for k, v in d.items() if k not in ("state", "rtt")}, d["rtt"], at) for d in self.devices if d["rtt"] is not None]
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        if "probe_success" in query or query == "up":
            if is_range:
                start = int(float((qs.get("start") or [str(at - 900)])[0]))
                end = int(float((qs.get("end") or [str(at)])[0]))
                step = max(10, int(float((qs.get("step") or ["10"])[0])))
                pts = list(range(start, end + 1, step))
                out = []
                for d in self.devices:
                    metric = {k: v for k, v in d.items() if k not in ("state", "rtt")}
                    out.append(_matrix(metric, [(t, 0.0 if d["state"] == "DOWN" else 1.0) for t in pts]))
                return {"status": "success", "data": {"resultType": "matrix", "result": out}}
            out = [_vector({k: v for k, v in d.items() if k not in ("state", "rtt")}, 0.0 if d["state"] == "DOWN" else 1.0, at) for d in self.devices]
            return {"status": "success", "data": {"resultType": "vector", "result": out}}

        return {"status": "success", "data": {"resultType": "matrix" if is_range else "vector", "result": []}}

    def api_response(self, pathname: str, qs: dict[str, list[str]]) -> tuple[int, Any]:
        now = self._current_at()
        if pathname == "/platform-api/auth/status":
            return 200, {"ok": True, "enabled": True, "authenticated": True, "username": "lops"}
        if pathname == "/platform-api/ping/targets/csrf":
            return 200, {"ok": True, "csrfToken": "a" * 64}
        if pathname == "/platform-api/ping/targets/discovery":
            return 200, {"ok": True, "revision": 1, "publishedRevision": 1, "discoveredRevision": 1, "activeTargets": [], "dnsTargets": []}
        if pathname == "/platform-api/ping/targets":
            return 200, {"ok": True, "revision": 1, "manifestRevision": 1, "publication": "published", "publishedRevision": 1, "targets": []}
        if pathname == "/platform-api/network/traffic-bc":
            points = [{"t": now - (3 - i) * 30, "bps": 4500000 + i * 900000} for i in range(4)]
            tx_pts = [{"t": p["t"], "bps": int(p["bps"] * 0.35)} for p in points]
            return 200, {
                "ok": True,
                "generated_at": now,
                "interval_seconds": 30,
                "domains": {
                    "remote_ob": {
                        "state": "ready",
                        "items": [
                            {
                                "name": "OB-Tunnel-01",
                                "interface": "tunnel1",
                                "interface_status": "UP",
                                "sa_status": "UNKNOWN",
                                "egress_isp": "ISP-1",
                                "configured_isp": "ISP-1",
                                "traffic_validity": "VALID",
                                "rx": {"bps": 8200000, "sample_at": now, "points": points},
                                "tx": {"bps": 2800000, "sample_at": now, "points": tx_pts},
                            }
                        ],
                    },
                    "business_vlan": {
                        "state": "ready",
                        "items": [
                            {
                                "name": "VLAN20-Players",
                                "interface": "Vlan20",
                                "interface_status": "UP",
                                "traffic_validity": "VALID",
                                "rx": {"bps": 54660000, "sample_at": now, "points": points},
                                "tx": {"bps": 21400000, "sample_at": now, "points": tx_pts},
                            },
                            {
                                "name": "VLAN30-Broadcast",
                                "interface": "Vlan30",
                                "interface_status": "UP",
                                "traffic_validity": "VALID",
                                "rx": {"bps": 41200000, "sample_at": now, "points": points},
                                "tx": {"bps": 18900000, "sample_at": now, "points": tx_pts},
                            },
                        ],
                    },
                },
            }
        if pathname == "/platform-api/network/overview":
            return 200, {
                "ok": True,
                "devices": {"ok": True, "state": "normal", "stale": False, "degraded": False, "updated_at": now, "devices": []},
                "topology": {"ok": True, "state": "normal", "stale": False, "degraded": False, "updated_at": now, "edges": []},
                "isp": {"ok": True, "state": "normal", "stale": False, "degraded": False, "updated_at": now, "isps": []},
            }
        if pathname == "/platform-api/network/devices":
            return 200, {
                "ok": True,
                "stale": False,
                "degraded": False,
                "updated_at": now,
                "devices": [
                    {"ip": d["target_ip"], "hostname": d["display_name"], "name": d["display_name"], "status": "down" if d["state"] == "DOWN" else "up"}
                    for d in self.devices
                    if d["job"] != "infra-isp-ping"
                ],
            }
        if pathname == "/platform-api/network/topology":
            return 200, {
                "ok": True,
                "stale": False,
                "degraded": False,
                "updated_at": now,
                "edges": self.topology_edges(),
            }
        if pathname == "/platform-api/network/isp":
            return 200, {
                "ok": True,
                "stale": False,
                "degraded": False,
                "updated_at": now,
                "isps": [
                    {"name": "ISP-1", "target": "198.51.100.1", "status": "up", "metricTarget": self.fw_vip, "metricIfindex": "1"},
                    {"name": "ISP-2", "target": "198.51.100.2", "status": "up", "metricTarget": self.fw_vip, "metricIfindex": "2"},
                ],
            }
        if pathname.startswith("/platform-api/network/nodes/") and pathname.endswith("/inspector"):
            ip = urllib.parse.unquote(pathname.split("/")[4])
            if ip.startswith("10.20.0."):
                ap = next((a for a in self.aps if a["ip"] == ip), self.aps[0])
                return 200, {
                    "ok": True,
                    "kind": "unifi-ap",
                    "name": ap["name"],
                    "hostname": ap["name"],
                    "ip": ap["ip"],
                    "model": ap["model"],
                    "online": "up" if ap["online"] else "down",
                    "clients": ap["clients"],
                    "uplink": "STAGE-SW-01 Gi1/0/24",
                    "radio": "5GHz Ch36 / 6GHz Ch5",
                    "warnings": [],
                }
            return 200, {
                "ok": True,
                "kind": "cisco",
                "name": "CORE-SW-01" if ip == "192.0.2.1" else "STAGE-SW-01",
                "hostname": "CORE-SW-01" if ip == "192.0.2.1" else "STAGE-SW-01",
                "ip": ip,
                "model": "C9300-48P",
                "online": "up",
                "latencySeconds": 0.0012,
                "ports": {"up": 28, "down": 18, "unknown": 2},
                "connections": {"peers": 4, "aggregates": 2},
                "warnings": [],
            }
        if pathname.startswith("/platform-api/network/nodes/") and pathname.endswith("/ports"):
            ip = urllib.parse.unquote(pathname.split("/")[4])
            ports = []
            for idx in range(1, 25):
                is_up = idx <= 16
                ports.append({
                    "ifIndex": idx,
                    "ifName": f"Gi1/0/{idx}",
                    "stackMember": 1,
                    "portNumber": idx,
                    "adminState": "down" if idx in (23, 24) else "up",
                    "operState": "up" if is_up else "down",
                    "speedBps": 1_000_000_000,
                    "rxBps": 120_000_000 if is_up else 0,
                    "txBps": 48_000_000 if is_up else 0,
                    "rxUtilization": 0.12 if is_up else 0.0,
                    "txUtilization": 0.048 if is_up else 0.0,
                    "vlanEvidence": {"authority": "observed", "memberships": [{"vlanId": 20, "untagged": True}]},
                    "neighbors": [{"name": "STAGE-SW-01", "port": "Te1/0/1"}] if idx == 1 else [],
                    "inputErrorsTotal": 0,
                })
            ports.append({
                "ifIndex": 49,
                "ifName": "Te1/0/1",
                "stackMember": 1,
                "portNumber": 1,
                "adminState": "up",
                "operState": "up",
                "speedBps": 10_000_000_000,
                "rxBps": 1_450_000_000,
                "txBps": 620_000_000,
                "rxUtilization": 0.145,
                "txUtilization": 0.062,
                "vlanEvidence": {"authority": "observed", "memberships": [{"vlanId": 20, "untagged": False}, {"vlanId": 30, "untagged": False}]},
                "neighbors": [{"name": "FW-VIP", "port": "eth0/1"}],
                "inputErrorsTotal": 0,
            })
            ports.append({
                "ifIndex": 100,
                "ifName": "Port-channel1",
                "stackMember": None,
                "portNumber": None,
                "adminState": "up",
                "operState": "up",
                "speedBps": 20_000_000_000,
                "rxBps": 2_100_000_000,
                "txBps": 910_000_000,
                "neighbors": [],
            })
            return 200, {
                "ok": True,
                "ip": ip,
                "name": "CORE-SW-01" if ip == "192.0.2.1" else "STAGE-SW-01",
                "kind": "cisco",
                "model": "C9300-48P",
                "degraded": False,
                "warnings": [],
                "ports": ports,
            }
        if pathname == "/platform-api/network/ap-placement":
            placements = [
                {
                    "ap_name": "AP-Stage-01",
                    "ap_ip": "10.20.0.1",
                    "ap_mac": "02:00:00:00:01:01",
                    "site": "MainHall",
                    "level": "confirmed-direct",
                    "online": "online",
                    "switch_ip": "192.0.2.5",
                    "switch_ifindex": 10124,
                    "switch_port": "Gi1/0/24",
                    "vlan": 40,
                    "evidence_age_seconds": 25,
                    "last_observed": None,
                    "coverage_status": "full",
                    "reason": "operator_confirmed_core_port",
                    "evidence": {
                        "fdb": {"status": "matched", "raw_candidates": 1, "candidate_age_seconds": 300},
                        "exact_snmp": {"status": "matched", "gets": 1, "validated_at": now - 25, "validation_age_seconds": 25},
                        "manual_confirmation": {"status": "confirmed"},
                        "direct_neighbor": {"status": "operator-attested", "source": "manual-allowlist"},
                        "online": {"status": "online", "source": "unifi", "reason": "connected"},
                        "coverage": {"status": "full", "reasons": []},
                        "port": {"verified": True},
                    },
                },
                {
                    "ap_name": "AP-Stage-02",
                    "ap_ip": "10.20.0.2",
                    "ap_mac": "02:00:00:00:01:02",
                    "site": "MainHall",
                    "level": "observed-attachment",
                    "online": "online",
                    "switch_ip": "192.0.2.6",
                    "switch_ifindex": 10112,
                    "switch_port": "Gi1/0/12",
                    "vlan": 40,
                    "evidence_age_seconds": 40,
                    "last_observed": None,
                    "coverage_status": "full",
                    "reason": "verified_fdb_egress",
                    "evidence": {
                        "fdb": {"status": "matched", "raw_candidates": 1, "candidate_age_seconds": 180},
                        "exact_snmp": {"status": "matched", "gets": 1, "validated_at": now - 40, "validation_age_seconds": 40},
                        "manual_confirmation": {"status": "none"},
                        "direct_neighbor": {"status": "unknown", "source": "none"},
                        "online": {"status": "online", "source": "unifi", "reason": "connected"},
                        "coverage": {"status": "full", "reasons": []},
                        "port": {"verified": True},
                    },
                },
            ]
            return 200, {
                "ok": True,
                "schema_version": 1,
                "generated_at": float(now - 5),
                "max_age_seconds": 7200,
                "valid": True,
                "file_age_seconds": 5,
                "counts": {
                    "confirmed_direct": 1,
                    "observed_attachment": 1,
                    "ambiguous": 0,
                    "unresolved": 0,
                    "online": 2,
                    "offline": 0,
                    "unknown": 0,
                    "total": 2,
                },
                "coverage": {
                    "status": "full",
                    "expected_switches": 2,
                    "polled_switches": 2,
                    "missing_switches": 0,
                    "poll_failed_switches": 0,
                    "fdb_switches_usable": 2,
                    "fdb_switches_failed": 0,
                    "reasons": [],
                },
                "placements": placements,
                "warnings": [],
                "degraded": False,
            }
        if pathname == "/platform-api/network/dhcp":
            pools = [
                {
                    "name": "VLAN20-Players",
                    "range": "192.168.40.1-192.168.40.32",
                    "total": 32,
                    "leased": 20,
                    "available": 10,
                    "excluded": 2,
                    "utilization": 66.7,
                    "level": "good",
                    "excludedAddresses": ["192.168.40.1", "192.168.40.2"],
                },
                {
                    "name": "VLAN30-Broadcast",
                    "range": "192.168.41.1-192.168.41.16",
                    "total": 16,
                    "leased": 13,
                    "available": 2,
                    "excluded": 1,
                    "utilization": 86.7,
                    "level": "warn",
                    "excludedAddresses": ["192.168.41.1"],
                },
            ]
            return 200, {
                "host": "192.0.2.1",
                "capturedAt": now - 10,
                "refreshSeconds": 75,
                "collectionSeconds": 1.15,
                "cached": False,
                "refreshing": False,
                "warnings": [],
                "conflicts": ["192.168.40.15"],
                "summary": {
                    "poolCount": 2,
                    "total": 48,
                    "leased": 33,
                    "available": 12,
                    "excluded": 3,
                    "utilization": 73.3,
                    "conflictCount": 1,
                },
                "pools": pools,
            }
        if pathname == "/platform-api/network/dhcp/bindings":
            return 200, {
                "capturedAt": now - 5,
                "bindings": [
                    {"ip": "192.168.40.10", "detail": "0011.2233.4455 · Stage-PC-01"},
                    {"ip": "192.168.40.11", "detail": "0011.2233.4456 · Stage-PC-02"},
                ],
                "arpEntries": [{"ip": "192.168.40.12", "detail": "0011.2233.4457 · ARP Observed"}],
                "usedAddresses": ["192.168.40.10", "192.168.40.11"],
                "observedAddresses": ["192.168.40.12"],
            }
        if pathname == "/platform-api/network/dhcp/settings":
            return 200, {"ok": True, "host": "192.0.2.1", "port": 23, "username": "netops", "hasPassword": True, "hasEnablePassword": True}
        return 404, {"ok": False, "error": "not found"}

    def topology_edges(self) -> list[dict[str, Any]]:
        return [
            {"from_ip": "198.51.100.1", "to_ip": self.fw_vip, "from_port": "WAN1", "to_port": "eth0/1", "speed": 1000},
            {"from_ip": "198.51.100.2", "to_ip": self.fw_vip, "from_port": "WAN2", "to_port": "eth0/2", "speed": 1000},
            {"from_ip": self.fw_vip, "to_ip": "192.0.2.1", "from_port": "eth0/3", "to_port": "Te1/0/1", "speed": 10000},
            {"from_ip": "192.0.2.1", "to_ip": "192.0.2.5", "from_port": "Te1/0/2", "to_port": "Te1/0/1", "speed": 10000},
            {"from_ip": "192.0.2.1", "to_ip": "192.0.2.6", "from_port": "Te1/0/3", "to_port": "Te1/0/1", "speed": 10000},
            {"from_ip": "192.0.2.1", "to_ip": "192.0.2.7", "from_port": "Gi1/0/48", "to_port": "Gi1/0/1", "speed": 1000},
        ]


def start_fixture_server(fixture: FixtureData) -> tuple[socketserver.ThreadingTCPServer, str]:
    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            return

        def _send_bytes(self, status: int, content_type: str, body: bytes) -> None:
            self.send_response(status)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            self.wfile.write(body)

        def _send_json(self, status: int, data: Any) -> None:
            self._send_bytes(status, "application/json; charset=utf-8", json.dumps(data).encode("utf-8"))

        def do_GET(self) -> None:  # noqa: N802
            parsed = urllib.parse.urlparse(self.path)
            pathname = parsed.path
            qs = urllib.parse.parse_qs(parsed.query)
            referer = self.headers.get("Referer", "")
            referer_path = urllib.parse.urlparse(referer).path if referer else ""

            if pathname == "/config.js":
                body = f"window.BIGSCREEN_CONFIG = {json.dumps(fixture.config)};\n".encode("utf-8")
                self._send_bytes(200, "application/javascript; charset=utf-8", body)
                return
            if pathname == "/topology/isp_targets.json":
                self._send_bytes(200, "application/json; charset=utf-8", fixture.inventory_body.encode("utf-8"))
                return
            if pathname == "/topology/isp-discovery-state.json":
                self._send_json(
                    200,
                    {
                        "status": "ok",
                        "last_success_at": fixture._current_at() - 1,
                        "inventory_count": len(fixture.inventory),
                        "inventory_sha256": hashlib.sha256(fixture.inventory_body.encode("utf-8")).hexdigest(),
                    },
                )
                return
            if pathname == "/topology/edges.json":
                self._send_json(200, fixture.topology_edges())
                return
            if pathname == "/topology/ap-attachments.json":
                self._send_json(200, {"ok": True, "attachments": []})
                return
            if pathname.startswith("/prometheus/api/v1/query"):
                self._send_json(200, fixture.prometheus(pathname, qs, referer_path))
                return
            if pathname.startswith("/platform-api/"):
                status, payload = fixture.api_response(pathname, qs)
                self._send_json(status, payload)
                return

            rel = "index.html" if pathname in SPA_ROUTES else pathname.lstrip("/")
            target = (BIGSCREEN_DIR / rel).resolve()
            if not str(target).startswith(str(BIGSCREEN_DIR.resolve())) or not target.is_file():
                self._send_bytes(404, "text/plain; charset=utf-8", b"Not Found")
                return
            ctype, _ = mimetypes.guess_type(str(target))
            if target.suffix == ".js":
                ctype = "application/javascript; charset=utf-8"
            elif target.suffix == ".css":
                ctype = "text/css; charset=utf-8"
            elif target.suffix == ".html":
                ctype = "text/html; charset=utf-8"
            elif not ctype:
                ctype = "application/octet-stream"
            self._send_bytes(200, ctype, target.read_bytes())

    server = socketserver.ThreadingTCPServer(("127.0.0.1", 0), Handler)
    server.daemon_threads = True
    port = server.server_address[1]
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server, f"http://127.0.0.1:{port}"


def visible_text_without_lang_switch(page: Any) -> str:
    return page.evaluate(
        """() => {
          const clone = document.body.cloneNode(true);
          clone.querySelectorAll('#langSwitch, script, style, [hidden]').forEach((el) => el.remove());
          return (clone.innerText || clone.textContent || '').trim();
        }"""
    )


def find_cjk_leaks(page: Any) -> list[str]:
    text = page.evaluate(
        """() => {
          const leaks = [];
          const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
          while (walker.nextNode()) {
            const node = walker.currentNode;
            const val = (node.nodeValue || '').trim();
            if (!val) continue;
            const el = node.parentElement;
            if (!el) continue;
            if (el.closest('#langSwitch') || el.closest('script') || el.closest('style')) continue;
            const style = window.getComputedStyle(el);
            if (style.display === 'none' || style.visibility === 'hidden') continue;
            let hidden = false;
            let cur = el;
            while (cur && cur !== document.body) {
              if (cur.hasAttribute && cur.hasAttribute('hidden')) { hidden = true; break; }
              const st = window.getComputedStyle(cur);
              if (st.display === 'none' || st.visibility === 'hidden') { hidden = true; break; }
              cur = cur.parentElement;
            }
            if (hidden) continue;
            if (/[\\u3400-\\u4dbf\\u4e00-\\u9fff\\uf900-\\ufaff]/.test(val)) {
              leaks.push(`${el.tagName}.${el.className || ''}: ${val}`);
            }
          }
          // Also check visible placeholders and SVG text
          document.querySelectorAll('input[placeholder], textarea[placeholder]').forEach((el) => {
            const rect = el.getBoundingClientRect();
            if (rect.width <= 0 || rect.height <= 0) return;
            const ph = el.getAttribute('placeholder') || '';
            if (/[\\u3400-\\u4dbf\\u4e00-\\u9fff\\uf900-\\ufaff]/.test(ph)) {
              leaks.push(`placeholder[${el.id}]: ${ph}`);
            }
          });
          return leaks;
        }"""
    )
    return text


def check_layout(page: Any, label: str) -> dict[str, Any]:
    return page.evaluate(
        """(label) => {
          const docEl = document.documentElement;
          const overflowX = docEl.scrollWidth - docEl.clientWidth;
          const sw = document.getElementById('langSwitch')?.getBoundingClientRect();
          const clock = document.querySelector('.clock')?.getBoundingClientRect();
          const overlap = sw && clock
            ? !(sw.right <= clock.left + 1 || clock.right <= sw.left + 1 || sw.bottom <= clock.top + 1 || clock.bottom <= sw.top + 1)
            : false;
          return { label, overflowX, overlap, lang: document.documentElement.lang };
        }""",
        label,
    )


def install_timer_spy(context: Any) -> None:
    context.add_init_script(
        r"""(() => {
          window.__intervalCalls = 0;
          window.__monitorFetchCalls = 0;
          const fetch = window.fetch.bind(window);
          window.fetch = function(input, ...args) {
            const url = new URL(typeof input === "string" ? input : input.url || input, location.href);
            if (/^\/(prometheus|platform-api|topology|player-targets)\//.test(url.pathname)) {
              window.__monitorFetchCalls += 1;
            }
            return fetch(input, ...args);
          };
          const origSetInterval = window.setInterval.bind(window);
          window.setInterval = function(...args) {
            window.__intervalCalls += 1;
            return origSetInterval(...args);
          };
        })();"""
    )


def switch_lang(page: Any, lang: str) -> None:
    page.locator(f'#langSwitch [data-lang="{lang}"]').click()
    page.wait_for_function(f'document.documentElement.lang === "{lang}"')
    page.wait_for_timeout(150)


def capture(page: Any, directory: Path | None, report: dict[str, Any], name: str) -> None:
    if directory:
        path = directory / name
        page.screenshot(path=str(path))
        report["screenshots"].append(str(path))


def verify_trend_errors(new_ctx, attach_watchers, base_url, directory, report):
    results = []
    for status, zh, en in [(504, "查询超时", "Query timed out"), (502, "查询失败", "Query failed")]:
        for initial in ["zh-CN", "en"]:
            ctx = new_ctx()
            try:
                page = ctx.new_page()
                attach_watchers(page)
                trends = []

                def fail_trend(route):
                    query = urllib.parse.parse_qs(urllib.parse.urlsplit(route.request.url).query).get("query", [""])[0]
                    if query.startswith('{__name__=~"up|probe_success|probe_icmp_duration_seconds",') and query.endswith("[300s]"):
                        trends.append(query)
                        route.fulfill(status=status, body="synthetic trend failure")
                    else:
                        route.fallback()

                page.route("**/prometheus/api/v1/query?*", fail_trend)
                page.goto(f"{base_url}/ping" + ("?lang=en" if initial == "en" else ""), wait_until="networkidle")
                expected = en if initial == "en" else zh
                card = page.locator("#pingWall .ping-card").filter(has=page.get_by_text(expected, exact=True)).first
                card.wait_for()
                ip = card.locator(".ping-card-ip").inner_text()
                page.locator("#pingSearch").fill(ip)
                card.wait_for()
                assert trends, "the real Ping controller must request a trend"
                key = card.get_attribute("data-key")
                labels = [["en", en], ["zh-CN", zh], ["en", en]] if initial == "en" else [["zh-CN", zh], ["en", en], ["zh-CN", zh]]
                samples = page.evaluate("""([key, labels]) => {
                    const find = () => [...document.querySelectorAll("#pingWall .ping-card")].find(card => card.dataset.key === key);
                    const before = find();
                    const filters = () => ["pingSearch", "pingCategory", "pingStatus"].map(id => document.getElementById(id).value);
                    const filterState = filters().join("|");
                    const count = window.__monitorFetchCalls;
                    const timers = window.__intervalCalls;
                    const renders = labels.map(([lang]) => {
                        document.querySelector('#langSwitch [data-lang="' + lang + '"]').click();
                        const card = find();
                        return [document.documentElement.lang, card?.querySelector(".ping-card-note")?.textContent,
                                card === before, filters().join("|") === filterState];
                    });
                    return {renders, extra_fetches: window.__monitorFetchCalls - count,
                            extra_timers: window.__intervalCalls - timers};
                }""", [key, labels])
                assert samples == {
                    "renders": [[lang, text, True, True] for lang, text in labels],
                    "extra_fetches": 0, "extra_timers": 0,
                }, (status, initial, samples)
                capture(page, directory, report, f"hotfix-trend-{status}-{initial}.png")
                results.append({"status": status, "initial": initial, "key": key, **samples})
            finally:
                ctx.close()
    return results


def verify_shareable_locale(new_ctx, attach_watchers, base_url, directory, report):
    results = []
    for storage in ["available", "methods-blocked", "getter-blocked"]:
        ctx = new_ctx()
        try:
            if storage == "getter-blocked":
                ctx.add_init_script("""Object.defineProperty(window, 'localStorage', {
                  get() { throw new DOMException('Blocked storage', 'SecurityError'); }
                })""")
            elif storage == "methods-blocked":
                ctx.add_init_script("""for (const name of ['getItem', 'setItem']) {
                  Storage.prototype[name] = () => { throw new DOMException('Blocked storage', 'SecurityError'); };
                }""")
            page = ctx.new_page()
            attach_watchers(page)
            page.goto(f"{base_url}/infra", wait_until="networkidle")
            assert page.locator("html").get_attribute("lang") == "zh-CN"
            switched = page.evaluate("""() => {
              window.__fixtureSameDocument = true;
              const before = window.__monitorFetchCalls;
              const timers = window.__intervalCalls;
              document.querySelector('#langSwitch [data-lang="en"]').click();
              return [location.search, document.documentElement.lang,
                      window.__monitorFetchCalls - before, window.__intervalCalls - timers];
            }""")
            assert switched == ["?lang=en", "en", 0, 0], switched
            assert page.evaluate("window.__fixtureSameDocument") is True
            page.locator("#screenHomeLink").click()
            assert urllib.parse.urlsplit(page.url).path == "/"
            page.locator('#modeGrid a[href="/ping?lang=en"]').click()
            assert page.url == f"{base_url}/ping?lang=en"
            assert page.locator("html").get_attribute("lang") == "en"
            copied = page.url
            page.reload(wait_until="networkidle")
            assert page.locator("html").get_attribute("lang") == "en"
            fresh = new_ctx()
            try:
                shared = fresh.new_page()
                attach_watchers(shared)
                shared.goto(copied, wait_until="networkidle")
                assert shared.locator("html").get_attribute("lang") == "en"
                capture(shared, directory, report, f"hotfix-url-{storage}.png")
            finally:
                fresh.close()
            page.goto(f"{copied}&tab=wall#review", wait_until="networkidle")
            history = page.evaluate("""async () => {
              const search = document.getElementById("pingSearch");
              search.value = "fixture draft";
              const go = (method) => new Promise(resolve => {
                addEventListener("popstate", resolve, {once: true});
                window.history[method]();
              });
              const click = (lang) => document.querySelector('#langSwitch [data-lang="' + lang + '"]').click();
              const before = window.__monitorFetchCalls;
              const timers = window.__intervalCalls;
              window.history.replaceState(window.history.state, "", "/ping?tab=wall&lang=EN&lang=zh#review");
              click("en");
              const en = location.search + location.hash;
              window.history.pushState(window.history.state, "", "/ping?tab=wall&lang=en#review");
              click("zh-CN");
              const zh = location.search + location.hash;
              await go("back");
              const back = [document.documentElement.lang, location.search];
              await go("forward");
              const forward = [document.documentElement.lang, location.search];
              return {en, zh, back, forward, form: search.value,
                      extra_fetches: window.__monitorFetchCalls - before,
                      extra_timers: window.__intervalCalls - timers};
            }""")
            assert history == {
                "en": "?tab=wall&lang=en#review", "zh": "?tab=wall#review",
                "back": ["en", "?tab=wall&lang=en"], "forward": ["zh-CN", "?tab=wall"],
                "form": "fixture draft", "extra_fetches": 0, "extra_timers": 0,
            }, history
            results.append({"storage": storage, "copied": urllib.parse.urlsplit(copied).path + "?lang=en", **history})
        finally:
            ctx.close()
    return results


def run_suite(screenshots_dir: Path | None, focus: str = "all") -> dict[str, Any]:
    if screenshots_dir:
        screenshots_dir.mkdir(parents=True, exist_ok=True)
    fixture = FixtureData()
    server, base_url = start_fixture_server(fixture)
    report: dict[str, Any] = {
        "base_url": base_url,
        "checks": {},
        "pages": {},
        "external_requests": [],
        "page_errors": [],
        "screenshots": [],
    }

    try:
        with sync_playwright() as p:
            browser = p.chromium.launch(
                executable_path=os.environ.get("PLAYWRIGHT_CHROMIUM_EXECUTABLE"),
                headless=True,
                args=["--no-sandbox", "--disable-gpu"],
            )

            def new_ctx(width: int = 1920, height: int = 1080, locale: str = "en-US"):
                ctx = browser.new_context(viewport={"width": width, "height": height}, locale=locale)
                install_timer_spy(ctx)

                def only_fixture(route):
                    if urllib.parse.urlsplit(route.request.url).netloc == urllib.parse.urlsplit(base_url).netloc:
                        route.continue_()
                    else:
                        report["external_requests"].append(route.request.url)
                        route.abort()

                ctx.route("**/*", only_fixture)
                return ctx

            def attach_watchers(page: Any) -> list[str]:
                api_reqs: list[str] = []

                def on_req(req: Any) -> None:
                    url = req.url
                    if not url.startswith(base_url) and not url.startswith("data:") and not url.startswith("blob:"):
                        report["external_requests"].append(url)
                    parsed = urllib.parse.urlparse(url)
                    if parsed.path.startswith(("/prometheus/", "/platform-api/", "/topology/", "/player-targets/")):
                        api_reqs.append(f"{req.method} {parsed.path}")

                page.on("request", on_req)
                page.on("pageerror", lambda err: report["page_errors"].append(str(err)))
                return api_reqs

            if focus in {"all", "trend"}:
                report["checks"]["trend_errors"] = verify_trend_errors(new_ctx, attach_watchers, base_url, screenshots_dir, report)
            if focus in {"all", "url"}:
                report["checks"]["shareable_locale"] = verify_shareable_locale(new_ctx, attach_watchers, base_url, screenshots_dir, report)
            if focus in {"trend", "url"}:
                assert not report["external_requests"] and not report["page_errors"], report
                return report

            # 1. Default zh-CN (even with browser locale=en-US), toggle persistence, and context isolation
            ctx_a = new_ctx(1920, 1080, locale="en-US")
            page_a = ctx_a.new_page()
            attach_watchers(page_a)
            page_a.goto(f"{base_url}/infra", wait_until="networkidle")
            page_a.wait_for_selector('[data-overview="health"]:not(:empty)')
            assert page_a.evaluate("document.documentElement.lang") == "zh-CN", "Default locale must stay zh-CN even under en-US browser"
            assert page_a.locator("#overviewTitle").inner_text().strip() == "网络总览"
            switch_lang(page_a, "en")
            assert page_a.locator("#overviewTitle").inner_text().strip() == "Network Overview"
            assert page_a.evaluate("localStorage.getItem('bigscreen.lang.v1')") == "en"
            page_a.reload(wait_until="networkidle")
            page_a.wait_for_selector('[data-overview="health"]:not(:empty)')
            assert page_a.evaluate("document.documentElement.lang") == "en", "Reload must keep English from localStorage"
            assert page_a.locator("#overviewTitle").inner_text().strip() == "Network Overview"

            # Separate context must stay zh-CN
            ctx_b = new_ctx(1920, 1080, locale="en-US")
            page_b = ctx_b.new_page()
            attach_watchers(page_b)
            page_b.goto(f"{base_url}/infra", wait_until="networkidle")
            page_b.wait_for_selector('[data-overview="health"]:not(:empty)')
            assert page_b.evaluate("document.documentElement.lang") == "zh-CN", "Independent context must stay zh-CN"
            assert page_b.locator("#overviewTitle").inner_text().strip() == "网络总览"
            ctx_b.close()
            ctx_a.close()
            report["checks"]["default_and_persistence_and_isolation"] = "PASS"

            # 2. Deep link ?lang=en + SPA link preservation + dynamic tick retention
            ctx_dl = new_ctx(1920, 1080, locale="zh-CN")
            page_dl = ctx_dl.new_page()
            reqs_dl = attach_watchers(page_dl)
            page_dl.goto(f"{base_url}/?lang=en", wait_until="networkidle")
            page_dl.wait_for_selector('.mode-card[href="/infra?lang=en"]')
            assert page_dl.evaluate("document.documentElement.lang") == "en"
            page_dl.locator('.mode-card[href="/infra?lang=en"]').click()
            page_dl.wait_for_selector('[data-overview="health"]:not(:empty)')
            assert page_dl.evaluate("window.location.search") == "?lang=en", "SPA card nav from ?lang=en must keep shareable ?lang=en"
            assert page_dl.locator("#overviewTitle").inner_text().strip() == "Network Overview"
            # Wait for a real live polling tick (> 5s on /match-5v5)
            page_dl.goto(f"{base_url}/match-5v5", wait_until="networkidle")
            page_dl.wait_for_selector(".team-card")
            assert page_dl.evaluate("document.documentElement.lang") == "en", "SPA navigation must preserve English"
            reqs_before_tick = len(reqs_dl)
            page_dl.wait_for_timeout(5600)
            assert len(reqs_dl) > reqs_before_tick, "Expected a dynamic polling tick on /match-5v5"
            assert page_dl.evaluate("document.documentElement.lang") == "en", "Dynamic polling tick must keep English"
            leaks_after_tick = find_cjk_leaks(page_dl)
            assert not leaks_after_tick, f"CJK appeared after dynamic polling tick on /match-5v5: {leaks_after_tick[:5]}"
            ctx_dl.close()
            report["checks"]["deeplink_and_dynamic_tick"] = "PASS"

            # 3. Full P0 & P1 page matrix: zero extra requests/timers on toggle, zero overflow, zero CJK leaks, raw data intact, screenshots!
            ctx_main = new_ctx(1920, 1080, locale="zh-CN")
            page = ctx_main.new_page()
            page.clock.install()
            attach_watchers(page)

            scenarios = [
                ("01_home", "/", ".mode-card", ["Global Masters 2026", "Network Overview"], None),
                ("02_infra", "/infra", '[data-overview="health"]:not(:empty)', ["CORE-SW-01", "ISP-1", "tunnel1", "Vlan20", "Network Overview", "Business VLAN", "Remote OB Tunnel", "Gateway Status"], None),
                ("03_ping_wall", "/ping", ".ping-card-open", ["CORE-SW-01", "192.0.2.1", "ISP-1", "Packet Loss"], None),
                ("04_ping_history", "/ping", ".ping-card-open", ["CORE-SW-01", "192.0.2.1"], "open_ping_detail"),
                ("05_match_5v5", "/match-5v5", ".team-card", ["STAGE-SW-01", "Stage Left", "Stage Right", "S1", ".11", "Online", "Player Latency Trend"], None),
                ("06_tournament_64_2layer", "/tournament-64-2layer", ".team-card", ["STAGE-SW-01", "Team 1", "S1", ".11", "Online"], None),
                ("07_tournament_64_233", "/tournament-64-233", ".team-card", ["STAGE-SW-01", "Team 1", "S1", ".11", "Online"], None),
                ("08_tournament_64_332", "/tournament-64-332", ".team-card", ["STAGE-SW-01", "Team 1", "S1", ".11", "Online"], None),
                ("09_topology_detail_ports", "/topology", ".topology-node", ["CORE-SW-01", "192.0.2.1", "C9300-48P", "Gi1/0/1", "Te1/0/1", "Port-channel1", "Interface Status"], "open_topo_ports"),
                ("10_wireless", "/wireless", ".wireless-table-row", ["AP-Stage-01", "U6-Pro", "10.20.0.1", "Gi1/0/24"], "wait_ap_placement"),
                ("11_latency", "/latency?team=1&seat=1&network=wired", "#evidenceSummary:not(:empty)", ["10.70.1.11", "Avg Latency"], None),
                ("12_dhcp", "/dhcp", ".dhcp-pool-card", ["VLAN20-Players", "192.168.40.1", "192.0.2.1"], "load_dhcp_bindings"),
            ]

            for slug, route_path, ready_selector, must_contain_en, action in scenarios:
                errors_before = len(report["page_errors"])
                # Reset to zh-CN before loading each page so zh screenshot is pure default
                page.goto(f"{base_url}{route_path}", wait_until="networkidle")
                page.evaluate("localStorage.removeItem('bigscreen.lang.v1')")
                page.goto(f"{base_url}{route_path}", wait_until="networkidle")
                page.wait_for_selector(ready_selector, timeout=10000)
                page.wait_for_timeout(450)

                if action == "open_ping_detail":
                    page.locator(".ping-card-open").first.click()
                    page.wait_for_selector("#pingDetail:not([hidden])", timeout=8000)
                    page.wait_for_timeout(500)
                elif action == "open_topo_ports":
                    page.locator('.topology-node:has-text("CORE-SW-01")').first.click()
                    page.wait_for_selector("#topologyDetail:not([hidden]) .topology-view-ports", timeout=8000)
                    page.locator("#topologyDetail .topology-view-ports").click()
                    page.wait_for_selector("#topologyPortPanel:not([hidden]) .port-face", timeout=8000)
                    page.locator("#topologyPortPanel .port-face").first.click()
                    page.wait_for_selector("#topologyPortPanel .port-pinned-detail:not([hidden])", timeout=8000)
                    page.wait_for_timeout(350)
                elif action == "wait_ap_placement":
                    page.wait_for_selector("#apPlacementList .ap-placement-row", timeout=8000)
                    page.locator(".ap-chip[data-ip]").first.click()
                    page.wait_for_selector("#wirelessInspector:not([hidden])", timeout=8000)
                    page.wait_for_timeout(350)
                elif action == "load_dhcp_bindings":
                    page.locator("#dhcpBindings").click()
                    page.wait_for_timeout(400)

                # Capture zh-CN layout & screenshot
                zh_layout = check_layout(page, f"{slug}:zh")
                assert zh_layout["lang"] == "zh-CN", f"{slug}: expected zh-CN"
                assert zh_layout["overflowX"] <= 1, f"{slug} zh-CN overflow: {zh_layout}"
                assert not zh_layout["overlap"], f"{slug} zh-CN topbar overlap: {zh_layout}"
                if screenshots_dir:
                    zh_shot = screenshots_dir / f"{slug}_zh.png"
                    page.screenshot(path=str(zh_shot), full_page=(slug in ("01_home", "02_infra", "03_ping_wall", "04_ping_history", "10_wireless", "11_latency", "12_dhcp")))
                    report["screenshots"].append(str(zh_shot))

                # Dispatch the real UI events in one task. A scheduled poll cannot run
                # between start and end of measurement, so no retries can hide a request.
                toggle = page.evaluate("""() => {
                  const before = window.__monitorFetchCalls;
                  const timers = window.__intervalCalls;
                  const states = ["en", "zh-CN", "en"].map(lang => {
                    document.querySelector('#langSwitch [data-lang="' + lang + '"]').click();
                    return document.documentElement.lang;
                  });
                  return { states, requests: window.__monitorFetchCalls - before,
                           timers: window.__intervalCalls - timers };
                }""")
                assert toggle == {"states": ["en", "zh-CN", "en"], "requests": 0, "timers": 0}, (slug, toggle)

                # English layout, zero CJK leaks, raw data & mandatory terminology verification
                en_layout = check_layout(page, f"{slug}:en")
                assert en_layout["lang"] == "en", f"{slug}: expected en"
                assert en_layout["overflowX"] <= 1, f"{slug} en overflow: {en_layout}"
                assert not en_layout["overlap"], f"{slug} en topbar overlap: {en_layout}"

                leaks = find_cjk_leaks(page)
                en_text = visible_text_without_lang_switch(page)
                missing_tokens = [tok for tok in must_contain_en if tok not in en_text]
                if slug == "01_home":
                    missing_tokens = [tok for tok in ["Select View", "Network Overview", "Ping Monitor", "Network Topology"] if tok not in en_text]

                if screenshots_dir:
                    en_shot = screenshots_dir / f"{slug}_en.png"
                    page.screenshot(path=str(en_shot), full_page=(slug in ("01_home", "02_infra", "03_ping_wall", "04_ping_history", "10_wireless", "11_latency", "12_dhcp")))
                    report["screenshots"].append(str(en_shot))

                requests_before_refresh = page.evaluate("window.__monitorFetchCalls")
                page.clock.fast_forward(61_000)
                page.wait_for_timeout(250)
                refresh_requests = page.evaluate("window.__monitorFetchCalls") - requests_before_refresh
                assert page.locator("html").get_attribute("lang") == "en", f"{slug}: locale regressed during refresh"
                page_errors = report["page_errors"][errors_before:]
                assert not page_errors, (slug, page_errors)
                report["pages"][slug] = {
                    "zh": "PASS",
                    "en": "PASS",
                    "dynamic_refresh": "PASS" if refresh_requests else "NO_PERIODIC_REQUEST_OBSERVED",
                    "refresh_requests": refresh_requests,
                    "page_errors": page_errors,
                    "extra_requests": toggle["requests"],
                    "route": route_path,
                    "zh_overflow": zh_layout["overflowX"],
                    "en_overflow": en_layout["overflowX"],
                    "extra_timers": toggle["timers"],
                    "cjk_leaks": leaks,
                    "missing_en_tokens": missing_tokens,
                }
                assert not leaks, f"{slug} ({route_path}) has stray CJK in EN mode:\n" + "\n".join(leaks[:15])
                assert not missing_tokens, f"{slug} ({route_path}) missing expected EN/raw tokens: {missing_tokens}"
                print(f"BILINGUAL_PAGE {slug} {json.dumps(report['pages'][slug], ensure_ascii=False)}", flush=True)

            ctx_main.close()

            # 4. Responsive overflow checks at 1366x768 & 390x844 in EN mode
            for (vw, vh, routes_to_check) in [
                (1366, 768, ["/infra", "/match-5v5", "/tournament-64-2layer", "/topology"]),
                (390, 844, ["/infra", "/ping", "/dhcp"]),
            ]:
                ctx_r = new_ctx(vw, vh, locale="en-US")
                page_r = ctx_r.new_page()
                attach_watchers(page_r)
                for rp in routes_to_check:
                    page_r.goto(f"{base_url}{rp}?lang=en", wait_until="networkidle")
                    page_r.wait_for_timeout(450)
                    lay = check_layout(page_r, f"{vw}x{vh}:{rp}:en")
                    assert lay["lang"] == "en"
                    assert lay["overflowX"] <= 1, f"Responsive overflow at {vw}x{vh} {rp}: {lay}"
                    assert not lay["overlap"], f"Responsive overlap at {vw}x{vh} {rp}: {lay}"
                    if vw == 390:
                        capture(page_r, screenshots_dir, report, f"mobile-{rp.strip('/')}-en.png")
                ctx_r.close()
            report["checks"]["responsive_1366_and_390"] = "PASS"

            # 5. Modal & form draft preservation across ZH -> EN -> ZH switch
            ctx_m = new_ctx(1920, 1080, locale="zh-CN")
            page_m = ctx_m.new_page()
            attach_watchers(page_m)
            page_m.goto(f"{base_url}/ping", wait_until="networkidle")
            page_m.wait_for_selector("#pingCustomAdd")
            page_m.locator("#pingCustomAdd").click()
            page_m.wait_for_selector("#pingCustomDialog[open] #pingCustomForm:not([hidden])", timeout=8000)
            page_m.fill("#pingCustomName", "Stage-OB-Peer")
            page_m.fill("#pingCustomIP", "198.51.100.99")
            assert page_m.locator("#pingCustomEditorTitle").inner_text().strip() == "添加目标"
            page_m.evaluate("window.BSI18n.setLocale('en')")
            page_m.wait_for_timeout(150)
            assert page_m.evaluate("document.getElementById('pingCustomDialog').open") is True, "modal must stay open on locale switch"
            assert page_m.input_value("#pingCustomName") == "Stage-OB-Peer", "draft name input must be preserved"
            assert page_m.input_value("#pingCustomIP") == "198.51.100.99", "draft IP input must be preserved"
            assert page_m.locator("#pingCustomEditorTitle").inner_text().strip() == "Add Target"
            assert not find_cjk_leaks(page_m), f"CJK leak in custom target modal EN mode: {find_cjk_leaks(page_m)[:10]}"
            page_m.evaluate("window.BSI18n.setLocale('zh-CN')")
            page_m.wait_for_timeout(150)
            assert page_m.input_value("#pingCustomName") == "Stage-OB-Peer"
            assert page_m.locator("#pingCustomEditorTitle").inner_text().strip() == "添加目标"
            capture(page_m, screenshots_dir, report, "hotfix-draft-preserved.png")
            ctx_m.close()
            report["checks"]["modal_draft_preservation"] = "PASS"

            browser.close()

        assert not report["external_requests"], f"External network requests detected: {report['external_requests']}"
        assert not report["page_errors"], f"Unhandled browser pageerrors detected: {report['page_errors']}"
        report["checks"]["zero_external_requests"] = "PASS"
        report["checks"]["zero_page_errors"] = "PASS"
        return report
    finally:
        server.shutdown()
        server.server_close()


def main() -> int:
    parser = argparse.ArgumentParser(description="Real Chromium bilingual regression & screenshot suite")
    parser.add_argument("--screenshots", type=Path, default=None, help="Directory to write zh/en PNG screenshots")
    parser.add_argument("--report", type=Path, help="Write the structured test report")
    parser.add_argument("--focus", choices=["all", "trend", "url", "matrix"], default="all")
    args = parser.parse_args()
    report = run_suite(args.screenshots, args.focus)
    repo = ROOT.parent
    report["head"] = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=repo, text=True).strip()
    report["tree"] = subprocess.check_output(["git", "rev-parse", "HEAD^{tree}"], cwd=repo, text=True).strip()
    report["worktree_dirty"] = bool(subprocess.check_output(
        ["git", "status", "--porcelain", "--untracked-files=no"], cwd=repo, text=True
    ).strip())
    if args.report:
        args.report.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(report, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
