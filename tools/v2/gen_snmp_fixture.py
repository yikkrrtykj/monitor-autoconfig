#!/usr/bin/env python3
"""Deterministic synthetic SNMP fixtures for V2.0-B1 (snmpsim .snmprec).

The files are synthetic: sysObjectIDs end in .65535 (no real model), MACs
use the IANA documentation block 00-00-5E-00-53-xx (RFC 7042) and addresses
use TEST-NET-1. They exercise the collector's parsers and bounds; they are
not evidence of what any real device model supports.

Usage: python3 tools/v2/gen_snmp_fixture.py fixtures/v2/b1-snmp
"""
import os
import sys

SYS = "1.3.6.1.2.1.1"


def mac(last):
    return "00005e0053%02x" % last


def mac_oid(last):
    return "0.0.94.0.83.%d" % last


def system(rows, oid, name, uptime, if_number):
    rows += [
        (SYS + ".1.0", "4", "synthetic %s" % name),
        (SYS + ".2.0", "6", oid),
        (SYS + ".3.0", "67", str(uptime)),
        (SYS + ".5.0", "4", name),
        ("1.3.6.1.2.1.2.1.0", "2", str(if_number)),
    ]


def interfaces(rows, ifs):
    # ifs: (ifIndex, ifDescr, ifName, ifType, oper, alias)
    for idx, descr, name, typ, oper, alias in ifs:
        rows += [
            ("1.3.6.1.2.1.2.2.1.2.%d" % idx, "4", descr),
            ("1.3.6.1.2.1.2.2.1.3.%d" % idx, "2", str(typ)),
            ("1.3.6.1.2.1.2.2.1.7.%d" % idx, "2", "1"),
            ("1.3.6.1.2.1.2.2.1.8.%d" % idx, "2", str(oper)),
            ("1.3.6.1.2.1.31.1.1.1.1.%d" % idx, "4", name),
            ("1.3.6.1.2.1.31.1.1.1.18.%d" % idx, "4", alias),
            ("1.3.6.1.2.1.31.1.1.1.6.%d" % idx, "70", str(1000 * idx)),
        ]


def write(path, rows):
    def key(r):
        return [int(x) for x in r[0].split(".")]
    rows = sorted(rows, key=key)
    seen = set()
    with open(path, "w", encoding="ascii", newline="\n") as f:
        for oid, tag, val in rows:
            if oid in seen:
                raise SystemExit("duplicate OID %s" % oid)
            seen.add(oid)
            f.write("%s|%s|%s\n" % (oid, tag, val))


def cisco_stack(out):
    rows = []
    ifs = [
        (10101, "GigabitEthernet1/0/1", "Gi1/0/1", 6, 1, "uplink core"),
        (10102, "GigabitEthernet1/0/2", "Gi1/0/2", 6, 1, "po1 member"),
        (10103, "GigabitEthernet1/0/3", "Gi1/0/3", 6, 2, ""),
        (20101, "GigabitEthernet2/0/1", "Gi2/0/1", 6, 1, "po1 member"),
        (20102, "GigabitEthernet2/0/2", "Gi2/0/2", 6, 1, "Team 7-3"),
        (5001, "Port-channel1", "Po1", 53, 1, "po1"),
        (40, "Vlan40", "Vl40", 53, 1, ""),
    ]
    system(rows, "1.3.6.1.4.1.9.1.65535", "synthetic-stack-1", 8640000, len(ifs))
    interfaces(rows, ifs)
    # LAG: LACP for Gi1/0/2, PAgP for Gi2/0/1, ifStack for both.
    rows += [
        ("1.2.840.10006.300.43.1.2.1.1.13.10102", "2", "5001"),
        ("1.2.840.10006.300.43.1.2.1.1.13.10101", "2", "0"),
        ("1.3.6.1.4.1.9.9.98.1.1.1.1.8.20101", "2", "5001"),
        ("1.3.6.1.2.1.31.1.2.1.3.5001.10102", "2", "1"),
        ("1.3.6.1.2.1.31.1.2.1.3.5001.20101", "2", "1"),
    ]
    # ENTITY: stack(1) containing two chassis.
    ent = "1.3.6.1.2.1.47.1.1.1.1"
    rows.append(("1.3.6.1.2.1.47.1.4.1.0", "67", "100"))
    for idx, cls, cont, pos, name, serial, model in [
        (1, 11, 0, -1, "Stack", "", ""),
        (1000, 3, 1, 1, "Switch 1", "SYN0000A001", "SYN-STACK-48"),
        (2000, 3, 1, 2, "Switch 2", "SYN0000A002", "SYN-STACK-48"),
        (1001, 9, 1000, 1, "Switch 1 - Network Module", "SYN0000M001", "SYN-NM-4G"),
        # Ports (class 10): Gi1/0/1-2 on the network module, Gi1/0/3 on
        # switch 1, Gi2/0/1-2 on switch 2.
        (1101, 10, 1001, 1, "GigabitEthernet1/0/1", "", ""),
        (1102, 10, 1001, 2, "GigabitEthernet1/0/2", "", ""),
        (1103, 10, 1000, 3, "GigabitEthernet1/0/3", "", ""),
        (2101, 10, 2000, 1, "GigabitEthernet2/0/1", "", ""),
        (2102, 10, 2000, 2, "GigabitEthernet2/0/2", "", ""),
    ]:
        rows += [
            ("%s.2.%d" % (ent, idx), "4", name),
            ("%s.4.%d" % (ent, idx), "2", str(cont)),
            ("%s.5.%d" % (ent, idx), "2", str(cls)),
            ("%s.6.%d" % (ent, idx), "2", str(pos)),
            ("%s.7.%d" % (ent, idx), "4", name),
            ("%s.11.%d" % (ent, idx), "4", serial),
            ("%s.13.%d" % (ent, idx), "4", model),
        ]
    # entAliasMappingIdentifier: port entity -> ifIndex (B1-R05). The
    # logical interfaces (Po1, Vl40) have no port entity.
    for phys, ifindex in [(1101, 10101), (1102, 10102), (1103, 10103), (2101, 20101), (2102, 20102)]:
        rows.append(("1.3.6.1.2.1.47.1.3.2.1.2.%d.0" % phys, "6", "1.3.6.1.2.1.2.2.1.1.%d" % ifindex))
    # StackWise: indexed by entPhysicalIndex; 1 master, 4 standby.
    csw = "1.3.6.1.4.1.9.9.500"
    rows.append((csw + ".1.1.3.0", "2", "1"))
    for ent_idx, num, role, state in [(1000, 1, 1, 4), (2000, 2, 4, 4)]:
        rows += [
            ("%s.1.2.1.1.1.%d" % (csw, ent_idx), "66", str(num)),
            ("%s.1.2.1.1.3.%d" % (csw, ent_idx), "2", str(role)),
            ("%s.1.2.1.1.6.%d" % (csw, ent_idx), "2", str(state)),
        ]
    lldp(rows, 1, [
        # (localPortNum, locPortId, remote MAC last byte, remote port, remote name)
        (10101, "GigabitEthernet1/0/1", 2, "Gi1/0/24", "synthetic-core-1.example.test"),
    ])
    # CDP on Gi1/0/1 names the same device as LLDP; on Gi2/0/2 a device
    # without LLDP (remote identity unverified).
    cdp = "1.3.6.1.4.1.9.9.23"
    rows.append((cdp + ".1.3.1.0", "2", "1"))
    for local, idx, dev, port, addr in [
        (10101, 1, "synthetic-core-1.example.test", "GigabitEthernet1/0/24", "c0000202"),
        (20102, 1, "synthetic-ap-switch(SYN0000X009)", "GigabitEthernet0/1", "c0000209"),
    ]:
        rows += [
            ("%s.1.2.1.1.4.%d.%d" % (cdp, local, idx), "4x", addr),
            ("%s.1.2.1.1.6.%d.%d" % (cdp, local, idx), "4", dev),
            ("%s.1.2.1.1.7.%d.%d" % (cdp, local, idx), "4", port),
        ]
    fdb(rows, {1: 10101, 2: 10102, 3: 20102}, [
        # (fdbId, mac last byte, bridge port, status)
        (40, 16, 3, 3), (40, 17, 1, 3), (40, 18, 1, 3), (40, 19, 9, 3), (40, 20, 2, 4),
    ])
    write(os.path.join(out, "synthetic-cisco-stack.snmprec"), rows)


def lldp(rows, local_mac, neighbours):
    base = "1.0.8802.1.1.2.1"
    rows += [(base + ".3.1.0", "2", "4"), (base + ".3.2.0", "4x", mac(local_mac))]
    for local, port_id, rmac, rport, rname in neighbours:
        rows += [
            ("%s.3.7.1.2.%d" % (base, local), "2", "5"),
            ("%s.3.7.1.3.%d" % (base, local), "4", port_id),
            ("%s.3.7.1.4.%d" % (base, local), "4", port_id),
            ("%s.4.1.1.4.0.%d.1" % (base, local), "2", "4"),
            ("%s.4.1.1.5.0.%d.1" % (base, local), "4x", mac(rmac)),
            ("%s.4.1.1.6.0.%d.1" % (base, local), "2", "5"),
            ("%s.4.1.1.7.0.%d.1" % (base, local), "4", rport),
            ("%s.4.1.1.8.0.%d.1" % (base, local), "4", rport),
            ("%s.4.1.1.9.0.%d.1" % (base, local), "4", rname),
        ]


def fdb(rows, bridge_ports, entries):
    rows.append(("1.3.6.1.2.1.17.1.2.0", "2", str(len(bridge_ports))))
    for bp, ifindex in bridge_ports.items():
        rows.append(("1.3.6.1.2.1.17.1.4.1.2.%d" % bp, "2", str(ifindex)))
    for fid, last, bp, status in entries:
        rows += [
            ("1.3.6.1.2.1.17.7.1.2.2.1.2.%d.%s" % (fid, mac_oid(last)), "2", str(bp)),
            ("1.3.6.1.2.1.17.7.1.2.2.1.3.%d.%s" % (fid, mac_oid(last)), "2", str(status)),
        ]


def access_switch(out):
    # A single-chassis access switch, LLDP with a BRIDGE-port local number
    # (local port 24 is not ifIndex 10124: resolves by name).
    rows = []
    ifs = [(10100 + i, "GigabitEthernet1/0/%d" % i, "Gi1/0/%d" % i, 6, 1 if i % 3 else 2, "")
           for i in range(1, 25)]
    system(rows, "1.3.6.1.4.1.9.1.65534", "synthetic-access-1", 4320000, len(ifs))
    interfaces(rows, ifs)
    ent = "1.3.6.1.2.1.47.1.1.1.1"
    rows.append(("1.3.6.1.2.1.47.1.4.1.0", "67", "100"))
    rows += [
        (ent + ".2.1", "4", "Chassis"), (ent + ".4.1", "2", "0"), (ent + ".5.1", "2", "3"),
        (ent + ".6.1", "2", "-1"), (ent + ".7.1", "4", "1"), (ent + ".11.1", "4", "SYN0000B001"),
        (ent + ".13.1", "4", "SYN-ACCESS-24"),
    ]
    lldp(rows, 2, [(24, "GigabitEthernet1/0/24", 1, "Gi1/0/1", "synthetic-stack-1")])
    fdb(rows, {i: 10100 + i for i in range(1, 25)}, [(40, 30 + i, i, 3) for i in range(1, 21)])
    write(os.path.join(out, "synthetic-cisco-access.snmprec"), rows)


def hillstone(out):
    rows = []
    ifs = [(1, "ethernet0/0", "ethernet0/0", 6, 1, "ISP-A"), (2, "ethernet0/1", "ethernet0/1", 6, 1, "ISP-B"),
           (3, "ethernet0/2", "ethernet0/2", 6, 2, ""), (10, "aggregate1", "aggregate1", 161, 1, "inside")]
    system(rows, "1.3.6.1.4.1.28557.1.65535", "synthetic-fw-1", 360000, len(ifs))
    interfaces(rows, ifs)
    rows.append(("1.3.6.1.4.1.28557.2.2.1.8.0", "2", "4"))  # sysHAStatus master (V1 hillstone_ha)
    write(os.path.join(out, "synthetic-hillstone.snmprec"), rows)


def main():
    out = sys.argv[1] if len(sys.argv) > 1 else "fixtures/v2/b1-snmp"
    os.makedirs(out, exist_ok=True)
    cisco_stack(out)
    access_switch(out)
    hillstone(out)


if __name__ == "__main__":
    main()
