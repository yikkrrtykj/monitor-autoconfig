#!/usr/bin/env python3
"""Generate fixtures/v2/b2-infra/metrics.om: SYNTHETIC OpenMetrics data for
the B2 isolated Prometheus test (tools/v2/infra_prometheus_isolated.sh).

Job and label positions follow the V1 jobs (prometheus-gen-config.sh):
firewall-snmp (address in instance), infra-switch-ifmib / infra-fw-ha-snmp /
Blackbox ICMP jobs (address in target_ip). No value comes from a real device.
Window: 2026-11-20 10:00:00Z .. 11:00:00Z (the test evaluates at 11:00:00Z).

Workspace A (192.0.2.0/24):
  WAN  VIP 192.0.2.1 ifIndex 1  50/10 Mbit/s, Counter64 near 2^52
       VIP 192.0.2.1 ifIndex 2  30/5 Mbit/s, counter reset at 10:55
       VIP 192.0.2.1 ifIndex 3  duplicate series (two module label values)
       VIP 192.0.2.1 ifIndex 4  missing samples 10:50..10:56
       VIP 192.0.2.1 ifIndex 6  values above 2^53 (not exact in float64)
       unit 192.0.2.11 ifIndex 5 member view of ifIndex 1 (same traffic)
  HA   192.0.2.11 master (4), 192.0.2.12 backup (3), every 60 s
  OB   192.0.2.1 tunnel1 ifIndex 12, 8 Mbit/s, discontinuity change at
       10:57 with the counter restarting above its previous value
       (rebuild; without the epoch break it would read as a spike)
  SVI  192.0.2.5 Vl20 ifIndex 120, 100 Mbit/s, every 30 s
  ICMP infra-core-ping 192.0.2.50 (every 2 s, last 3 min, 1 in 10 lost)
       infra-isp-ping 100.64.1.1 (every 1 s, last 2 min)
  WAN evidence (B2-R02): ifCounterDiscontinuityTime 0 for ifIndex 1/2/4/6,
       up every 10 s, sysUpTime (infra-fw-snmp, target_ip) every 600 s
       with a boot one day before the window.
  WAN  192.0.2.7 ifIndex 1  20 Mbit/s; fast reboot at 10:57 (no failed
       scrape, discontinuity time stays 0) and the counter restarts ABOVE
       its previous value: only sysUpTime (11:00 sample) shows the boot.
Workspace B (198.51.100.0/24):
  WAN  198.51.100.1 ifIndex 1  999 Mbit/s (must never appear in A)
Both Workspaces (B2-R01 overlap):
  WAN  192.0.2.8 ifIndex 1  70 Mbit/s; both Workspaces' devices hold the
       address for the whole window: attributed to neither.
Switch ports (C-R01 Inspector live metrics, infra-switch-ifmib every 30 s,
sysUpTime in infra-switch-snmp every 600 s, boot one day before):
  192.0.2.30 ifIndex 3  200/20 Mbit/s, 3 errors/s in, ifHighSpeed 1000
  192.0.2.31 ifIndex 1  address reuse: Workspace B's device until
       10:58:05, Workspace A's since; one continuous counter (900 Mbit/s
       before, 10 Mbit/s after)
  192.0.2.32 ifIndex 7  re-assigned from port X to port Y at 10:58:05
       (counter continues, 500 Mbit/s before, 10 after); X moves to
       ifIndex 8 (300 Mbit/s from 10:58:05)
  192.0.2.33 ifIndex 1  fast reboot at 10:58:05, discontinuity time stays
       0, the counter restarts ABOVE its previous value, no failed scrape;
       only sysUpTime (11:00 sample) shows the boot; 20 Mbit/s
  192.0.2.34 ifIndex 1  no sysUpTime at all, 50 Mbit/s
"""
import argparse
import os
import sys

T0 = 1795168800  # 2026-11-20T10:00:00Z
END = T0 + 3600
OUT = os.path.join(os.path.dirname(__file__), "..", "..", "fixtures", "v2", "b2-infra", "metrics.om")

families = {}


def add(name, labels, samples):
    key = ",".join(f'{k}="{v}"' for k, v in sorted(labels.items()))
    families.setdefault(name, {})[key] = samples


def counter(mbps, step, start=T0, stop=END, base=1e9, skip=lambda t: False):
    return [(t, int(base + (t - T0) * mbps * 125000)) for t in range(start, stop + 1, step) if not skip(t)]


def gen():
    fw = {"job": "firewall-snmp", "instance": "192.0.2.1"}
    for idx, (i, o) in {1: (50, 10)}.items():
        add("ifHCInOctets", {**fw, "ifIndex": str(idx)}, counter(i, 10, base=4.5e15))
        add("ifHCOutOctets", {**fw, "ifIndex": str(idx)}, counter(o, 10, base=4.5e15))
    reset = T0 + 3300
    def resetting(mbps):
        return [(t, int(9e12 + (t - T0) * mbps * 125000) if t < reset else int((t - reset) * mbps * 125000))
                for t in range(T0, END + 1, 10)]
    add("ifHCInOctets", {**fw, "ifIndex": "2"}, resetting(30))
    add("ifHCOutOctets", {**fw, "ifIndex": "2"}, resetting(5))
    for module in ("if_mib", "if_mib_dup"):
        add("ifHCInOctets", {**fw, "ifIndex": "3", "module": module}, counter(20, 10))
        add("ifHCOutOctets", {**fw, "ifIndex": "3", "module": module}, counter(2, 10))
    gap = lambda t: T0 + 3000 <= t <= T0 + 3360
    add("ifHCInOctets", {**fw, "ifIndex": "4"}, counter(40, 10, skip=gap))
    add("ifHCOutOctets", {**fw, "ifIndex": "4"}, counter(4, 10, skip=gap))
    add("ifHCInOctets", {**fw, "ifIndex": "6"}, counter(10, 10, base=2.0 ** 53 + 1e6))
    add("ifHCOutOctets", {**fw, "ifIndex": "6"}, counter(10, 10, base=2.0 ** 53 + 1e6))
    unit = {"job": "firewall-snmp", "instance": "192.0.2.11", "ifIndex": "5"}
    add("ifHCInOctets", unit, counter(50, 10, base=4.5e15))
    add("ifHCOutOctets", unit, counter(10, 10, base=4.5e15))
    for idx in (1, 2, 4, 6):
        add("ifCounterDiscontinuityTime", {**fw, "ifIndex": str(idx)}, [(t, 0) for t in range(T0, END + 1, 10)])
    boot = T0 - 86400
    add("sysUpTime", {"job": "infra-fw-snmp", "target_ip": "192.0.2.1"}, [(t, (t - boot) * 100) for t in range(T0, END + 1, 600)])
    # Fast reboot with the counter restarting higher (B2-R02).
    rb = T0 + 3420
    r7 = {"job": "firewall-snmp", "instance": "192.0.2.7", "ifIndex": "1"}
    def r7_counter(mbps):
        return [(t, int(1e12 + (t - T0) * mbps * 125000) if t < rb else int(2e12 + (t - rb) * mbps * 125000))
                for t in range(T0, END + 1, 10)]
    add("ifHCInOctets", r7, r7_counter(20))
    add("ifHCOutOctets", r7, r7_counter(2))
    add("ifCounterDiscontinuityTime", r7, [(t, 0) for t in range(T0, END + 1, 10)])
    add("up", {"job": "firewall-snmp", "instance": "192.0.2.7"}, [(t, 1) for t in range(T0, END + 1, 10)])
    add("sysUpTime", {"job": "infra-fw-snmp", "target_ip": "192.0.2.7"},
        [(t, (t - (boot if t < rb else rb)) * 100) for t in range(T0, END + 1, 600)])
    # One address held by both Workspaces (B2-R01).
    both = {"job": "firewall-snmp", "instance": "192.0.2.8", "ifIndex": "1"}
    add("ifHCInOctets", both, counter(70, 10))
    add("ifHCOutOctets", both, counter(7, 10))
    # Workspace B.
    b = {"job": "firewall-snmp", "instance": "198.51.100.1", "ifIndex": "1"}
    add("ifHCInOctets", b, counter(999, 10))
    add("ifHCOutOctets", b, counter(999, 10))
    # HA.
    for addr, code in (("192.0.2.11", 4), ("192.0.2.12", 3)):
        add("sysHAStatus", {"job": "infra-fw-ha-snmp", "target_ip": addr}, [(t, code) for t in range(T0, END + 1, 60)])
    # Remote OB tunnel with a rebuild at 10:57.
    rebuild = T0 + 3420
    ob = {**fw, "ifIndex": "12", "ifName": "tunnel1", "ifDescr": "tunnel1"}
    def ob_counter(mbps):
        # After the rebuild the counter restarts ABOVE its previous value:
        # only the discontinuity time tells it apart from traffic.
        return [(t, int(7e12 + (t - T0) * mbps * 125000) if t < rebuild else int(8e12 + (t - rebuild) * mbps * 125000))
                for t in range(T0, END + 1, 10)]
    add("ifHCInOctets", ob, ob_counter(8))
    add("ifHCOutOctets", ob, ob_counter(4))
    add("ifOperStatus", ob, [(t, 1) for t in range(T0, END + 1, 10)])
    add("ifCounterDiscontinuityTime", ob, [(t, 100 if t < rebuild else 5000) for t in range(T0, END + 1, 10)])
    add("up", fw, [(t, 1) for t in range(T0, END + 1, 10)])
    # Business VLAN SVI.
    sw = {"job": "infra-switch-ifmib", "target_ip": "192.0.2.5"}
    svi = {**sw, "ifIndex": "120", "ifName": "Vl20", "ifDescr": "Vlan20"}
    add("ifHCInOctets", svi, counter(100, 30))
    add("ifHCOutOctets", svi, counter(60, 30))
    add("ifOperStatus", svi, [(t, 1) for t in range(T0, END + 1, 30)])
    add("ifCounterDiscontinuityTime", svi, [(t, 0) for t in range(T0, END + 1, 30)])
    add("up", sw, [(t, 1) for t in range(T0, END + 1, 30)])
    # Switch ports (C-R01).
    ev = T0 + 3485
    swboot = T0 - 86400
    def port(addr, idx, samples_in, samples_out=None, extra=None):
        lb = {"job": "infra-switch-ifmib", "target_ip": addr, "ifIndex": str(idx)}
        add("ifHCInOctets", lb, samples_in)
        if samples_out is not None:
            add("ifHCOutOctets", lb, samples_out)
        add("ifCounterDiscontinuityTime", lb, [(t, 0) for t, _ in samples_in])
        add("ifOperStatus", lb, [(t, 1) for t, _ in samples_in])
        for name, vals in (extra or {}).items():
            add(name, lb, vals)
    def two(before, after, start=T0, jump=0):
        # One counter: before Mbit/s until ev, after Mbit/s since (plus
        # jump at ev: a restart above the previous value).
        out = []
        for t in range(start, END + 1, 30):
            v = 1e9 + (min(t, ev) - T0) * before * 125000
            if t >= ev:
                v += jump + (t - ev) * after * 125000
            out.append((t, int(v)))
        return out
    every30 = list(range(T0, END + 1, 30))
    port("192.0.2.30", 3, counter(200, 30), counter(20, 30),
         {"ifInErrors": [(t, 1000 + (t - T0) * 3) for t in every30],
          "ifOutErrors": [(t, 0) for t in every30],
          "ifInDiscards": [(t, 5) for t in every30],
          "ifOutDiscards": [(t, 5) for t in every30],
          "ifHighSpeed": [(t, 1000) for t in every30]})
    port("192.0.2.31", 1, two(900, 10))
    port("192.0.2.32", 7, two(500, 10))
    port("192.0.2.32", 8, [(t, int(5e9 + (t - ev) * 300 * 125000)) for t in every30 if t >= ev])
    port("192.0.2.33", 1, two(20, 20, jump=5e12))
    port("192.0.2.34", 1, counter(50, 30))
    for addr in ("192.0.2.30", "192.0.2.31", "192.0.2.32", "192.0.2.33", "192.0.2.34"):
        add("up", {"job": "infra-switch-ifmib", "target_ip": addr}, [(t, 1) for t in every30])
    for addr in ("192.0.2.30", "192.0.2.31", "192.0.2.32"):
        add("sysUpTime", {"job": "infra-switch-snmp", "target_ip": addr}, [(t, (t - swboot) * 100) for t in range(T0, END + 1, 600)])
    add("sysUpTime", {"job": "infra-switch-snmp", "target_ip": "192.0.2.33"},
        [(t, (t - (swboot if t < ev else ev)) * 100) for t in range(T0, END + 1, 600)])
    # ICMP.
    core = {"job": "infra-core-ping", "target_ip": "192.0.2.50"}
    ts = list(range(END - 180, END + 1, 2))
    add("probe_success", core, [(t, 0 if (t // 2) % 10 == 3 else 1) for t in ts])
    add("probe_icmp_duration_seconds", {**core, "phase": "rtt"}, [(t, 0.002 + ((t // 2) % 3) * 0.001) for t in ts if (t // 2) % 10 != 3])
    add("up", core, [(t, 1) for t in ts])
    isp = {"job": "infra-isp-ping", "target_ip": "100.64.1.1"}
    ts = list(range(END - 120, END + 1, 1))
    add("probe_success", isp, [(t, 1) for t in ts])
    add("probe_icmp_duration_seconds", {**isp, "phase": "rtt"}, [(t, 0.005) for t in ts])
    add("up", isp, [(t, 1) for t in ts])


def render():
    lines = []
    for name in sorted(families):
        lines.append(f"# TYPE {name} gauge")
        for key in sorted(families[name]):
            for t, v in families[name][key]:
                lines.append(f"{name}{{{key}}} {v} {t}")
    lines.append("# EOF")
    return "\n".join(lines) + "\n"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--check", action="store_true")
    args = ap.parse_args()
    gen()
    body = render()
    if args.check:
        with open(OUT) as f:
            if f.read() != body:
                print("fixtures/v2/b2-infra/metrics.om is out of date", file=sys.stderr)
                return 1
        return 0
    with open(OUT, "w") as f:
        f.write(body)
    return 0


if __name__ == "__main__":
    sys.exit(main())
