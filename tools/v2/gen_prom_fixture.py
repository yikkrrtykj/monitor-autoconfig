#!/usr/bin/env python3
"""Generate the synthetic OpenMetrics fixture for the B0-4 Prometheus
integration test (fixtures/v2/b0-prometheus/metrics.om).

Deterministic, no inputs. Reserved addresses only. Scenarios:
  - 192.0.2.80 ifIndex 5 is used by an earlier event until 10:00 and by a
    later event from 10:00 (same label set: the counter drops at 10:00);
  - later event: in 3000 B/s with a 20-minute gap (11:00-11:20) and a
    counter reset at 11:40; out flat (real zero traffic);
  - up{job="snmp"} with a real outage (0) 09:00-09:30, ending at 11:50;
  - decoys: up{job="blackbox"} for the same instance (must not be read),
    another instance, and an instance scraped by two SNMP jobs (ambiguous);
  - gauge lookback (B0-R01): up{instance="192.0.2.88"} is 0 for the earlier
    holder until 09:59 and 1 for the later holder only from 10:03, so an
    instant selector at 10:00-10:02 would return the earlier holder's value;
  - B1-R01 mixed template (V1 infra-switch-ifmib, address in target_ip):
    192.0.2.84 ifIndex 7 is the earlier holder's until 09:59 (counter near
    9e9), the later holder's from 10:03 (no sample 10:00-10:02), which
    reboots at 11:00 (counter and sysUpTime restart) and misses polls
    11:20-11:29.
"""
import datetime

T0 = int(datetime.datetime(2026, 11, 20, 8, 0, tzinfo=datetime.timezone.utc).timestamp())
STEP = 60
END = T0 + 4 * 3600
REUSE = T0 + 2 * 3600

lines = []
def series(name, labels, points):
    lab = ",".join(f'{k}="{v}"' for k, v in sorted(labels.items()))
    for t, v in points:
        lines.append((name, f"{name}{{{lab}}} {v} {t}"))

def counter(rate, start, stop, gap=None, reset=None, base=0):
    out, value, t = [], base, start
    while t < stop:
        if reset and t == reset:
            value = 0
        if not (gap and gap[0] <= t < gap[1]):
            out.append((t, value))
        value += rate * STEP
        t += STEP
    return out

old_in = counter(1000, T0, REUSE, base=5_000_000)
old_out = counter(500, T0, REUSE, base=1_000_000)
new_in = counter(3000, REUSE, END, gap=(T0 + 3 * 3600, T0 + 3 * 3600 + 1200), reset=T0 + 3 * 3600 + 2400)
new_out = counter(0, REUSE, END, base=42)
lab = {"instance": "192.0.2.80", "ifIndex": "5", "job": "snmp"}
series("ifHCInOctets", lab, old_in + new_in)
series("ifHCOutOctets", lab, old_out + new_out)
series("up", {"instance": "192.0.2.80", "job": "snmp"},
       [(t, 0 if T0 + 3600 <= t < T0 + 5400 else 1) for t in range(T0, T0 + 3 * 3600 + 3000, STEP)])
series("up", {"instance": "192.0.2.80", "job": "blackbox"}, [(t, 0) for t in range(T0, END, STEP)])
series("ifHCInOctets", {"instance": "192.0.2.81", "ifIndex": "5", "job": "snmp"}, counter(9999, T0, END))
for job in ("snmp", "snmp_dup"):
    series("ifHCInOctets", {"instance": "192.0.2.90", "ifIndex": "1", "job": job}, counter(100, T0, END))
    series("ifHCOutOctets", {"instance": "192.0.2.90", "ifIndex": "1", "job": job}, counter(100, T0, END))

series("up", {"instance": "192.0.2.88", "job": "snmp"},
       [(t, 0) for t in range(T0, REUSE, STEP)] + [(t, 1) for t in range(REUSE + 180, END, STEP)])

# B1-R01: V1 job names and label positions (prometheus-gen-config.sh).
sw = {"target_ip": "192.0.2.84", "ifIndex": "7", "job": "infra-switch-ifmib", "instance": "sw-84"}
reboot, gap = T0 + 3 * 3600, (T0 + 3 * 3600 + 1200, T0 + 3 * 3600 + 1800)
def rebooting(rate, start, stop, base):
    first = [p for p in counter(rate, start, reboot, base=base)]
    return first + counter(rate, reboot, stop, gap=gap)
series("ifHCInOctets", sw, counter(1000, T0, REUSE, base=9_000_000_000) + rebooting(2000, REUSE + 180, END, 0))
series("ifHCOutOctets", sw, counter(250, T0, REUSE, base=8_000_000_000) + rebooting(500, REUSE + 180, END, 0))
up = {"target_ip": "192.0.2.84", "job": "infra-switch-snmp", "instance": "sw-84"}
series("sysUpTime", up, [(t, (t - T0) * 100 + 5_000_000) for t in range(T0, REUSE, STEP)]
       + [(t, (t - REUSE) * 100) for t in range(REUSE + 180, reboot, STEP)]
       + [(t, (t - reboot) * 100) for t in range(reboot, END, STEP) if not gap[0] <= t < gap[1]])

out = []
for name in sorted({n for n, _ in lines}):
    out.append(f"# TYPE {name} gauge")
    out.extend(l for n, l in lines if n == name)
out.append("# EOF")
print("\n".join(out))
