// V2.0-D Prototype Gate: fixed, redacted replay fixtures. Every value here
// is SAMPLE DATA generated deterministically from a seed (documentation
// addresses 192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24 only); the UI
// labels it as sample data and never presents it as a real measurement.
// The same (key, time) always yields the same value, so history, zoom and
// LIVE replay agree with each other.

export const FIXTURE_EPOCH = Date.UTC(2026, 11, 6, 12, 0, 0) / 1000;

export type ScenarioId =
  | "normal"
  | "singleIsp"
  | "singleFw"
  | "remoteObOff"
  | "zeroTraffic"
  | "highUtil"
  | "playerLoss"
  | "preMatch"
  | "ispFault"
  | "tunnelFault"
  | "sourceDown"
  | "stale"
  | "unconfigured"
  | "configApplying"
  | "configFailed"
  | "configRecovered"
  | "identityConflict"
  | "restricted";

export const SCENARIOS: ScenarioId[] = [
  "normal",
  "singleIsp",
  "singleFw",
  "remoteObOff",
  "zeroTraffic",
  "highUtil",
  "playerLoss",
  "preMatch",
  "ispFault",
  "tunnelFault",
  "sourceDown",
  "stale",
  "unconfigured",
  "configApplying",
  "configFailed",
  "configRecovered",
  "identityConflict",
  "restricted",
];

// Six-state model (UI-DESIGN-SYSTEM 3.1).
export type State = "normal" | "degraded" | "critical" | "stale" | "unknown" | "unconfigured";

// A series: unix seconds and values; null is "no sample" (missing or
// collection failure), never zero. `failed` marks a collection failure of
// the whole window (source disconnected) as opposed to a true zero.
export interface Series {
  t: number[];
  v: (number | null)[];
  failed?: boolean;
}

function hash(s: string): number {
  let h = 2166136261;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h >>> 0;
}

// rand(key, i) in [0, 1): stable per key and bucket.
function rand(key: string, i: number): number {
  let x = (hash(key) ^ Math.imul(i | 0, 2654435761)) >>> 0;
  x = Math.imul(x ^ (x >>> 15), x | 1);
  x ^= x + Math.imul(x ^ (x >>> 7), x | 61);
  return ((x ^ (x >>> 14)) >>> 0) / 4294967296;
}

export function stepFor(from: number, to: number, base: number): number {
  return Math.max(base, Math.ceil((to - from) / 600 / base) * base);
}

function grid(from: number, to: number, step: number): number[] {
  const out: number[] = [];
  for (let t = Math.ceil(from / step) * step; t <= to; t += step) out.push(t);
  return out;
}

export interface Line {
  id: string;
  name: string;
  isp: string;
  capacityBps: number;
  gateway: string;
  wanIp: string;
}

export interface Firewall {
  vip: string;
  mode: "single" | "active_standby";
  units: { id: string; name: string; role: "active" | "standby" | "single"; address: string; sync: State }[];
}

export interface Tunnel {
  id: string;
  name: string;
  peer: string;
  state: State;
  rxBps: number;
  txBps: number;
}

export interface Vlan {
  id: string;
  name: string;
  vlan: number;
  gateway: string;
  state: State;
}

export interface CoreSwitch {
  id: string;
  name: string;
  address: string;
  state: State;
  cpu: number | null;
  mem: number | null;
  ports: number;
  portsUp: number;
}

export interface WirelessIssue {
  id: string;
  ssid: string;
  ap: string;
  kind: "weakSignal" | "highRetry" | "disconnects" | "channelBusy";
  clients: number;
}

export interface PingTarget {
  id: string;
  name: string;
  group: PingGroup;
  address: string;
  // generation: Custom DNS targets resolve to a new address per generation.
  generations?: { generation: number; ip: string; from: number; to: number | null }[];
  customGroup?: string;
}

// V1 fixed wall groups (librenms+grafana/bigscreen/ping/model.js wallGroups).
export const PING_GROUPS = ["Core", "FW", "FW Unit", "ISP", "Stage", "Dist", "Server", "AP", "Custom"] as const;
export type PingGroup = (typeof PING_GROUPS)[number];

export interface Fixture {
  scenario: ScenarioId;
  workspace: string;
  lines: Line[];
  firewall: Firewall;
  tunnels: Tunnel[];
  remoteOb: boolean;
  vlans: Vlan[];
  cores: CoreSwitch[];
  wireless: WirelessIssue[];
  ping: PingTarget[];
}

export function fixture(scenario: ScenarioId, workspace = "demo"): Fixture {
  const lines: Line[] = [
    { id: "wan1", name: "WAN1", isp: "ISP-A", capacityBps: 1e9, gateway: "203.0.113.1", wanIp: "203.0.113.10" },
    { id: "wan2", name: "WAN2", isp: "ISP-B", capacityBps: 5e8, gateway: "198.51.100.1", wanIp: "198.51.100.10" },
    { id: "wan3", name: "WAN3", isp: "ISP-C", capacityBps: 2e8, gateway: "203.0.113.129", wanIp: "203.0.113.130" },
  ].slice(0, scenario === "singleIsp" ? 1 : 3);
  const firewall: Firewall =
    scenario === "singleFw"
      ? { vip: "192.0.2.1", mode: "single", units: [{ id: "fw1", name: "FW-1", role: "single", address: "192.0.2.2", sync: "unconfigured" }] }
      : {
          vip: "192.0.2.1",
          mode: "active_standby",
          units: [
            { id: "fw1", name: "FW-1", role: "active", address: "192.0.2.2", sync: "normal" },
            { id: "fw2", name: "FW-2", role: "standby", address: "192.0.2.3", sync: scenario === "stale" ? "stale" : "normal" },
          ],
        };
  const remoteOb = scenario !== "remoteObOff";
  const tunnels: Tunnel[] = remoteOb
    ? [
        { id: "t1", name: "OB-Studio-A", peer: "198.51.100.200", state: scenario === "tunnelFault" ? "critical" : "normal", rxBps: 4.2e7, txBps: 1.1e8 },
        { id: "t2", name: "OB-Studio-B", peer: "198.51.100.201", state: "normal", rxBps: 1.8e7, txBps: 6.4e7 },
      ]
    : [];
  const vlans: Vlan[] = [
    { id: "v10", name: "Players", vlan: 10, gateway: "192.0.2.129", state: "normal" },
    { id: "v20", name: "Broadcast", vlan: 20, gateway: "192.0.2.161", state: "normal" },
    { id: "v30", name: "Staff", vlan: 30, gateway: "192.0.2.193", state: scenario === "unconfigured" ? "unconfigured" : "normal" },
  ];
  const down = scenario === "sourceDown";
  const cores: CoreSwitch[] = [
    { id: "core1", name: "CORE-1", address: "192.0.2.11", state: down ? "unknown" : "normal", cpu: down ? null : 23, mem: down ? null : 41, ports: 48, portsUp: 44 },
    { id: "core2", name: "CORE-2", address: "192.0.2.12", state: down ? "unknown" : scenario === "stale" ? "stale" : "normal", cpu: down ? null : 19, mem: down ? null : 38, ports: 48, portsUp: 43 },
  ];
  const wireless: WirelessIssue[] = [
    { id: "w1", ssid: "STAFF", ap: "AP-Stage-L", kind: "highRetry", clients: 14 },
    { id: "w2", ssid: "MEDIA", ap: "AP-Hall-3", kind: "weakSignal", clients: 6 },
    { id: "w3", ssid: "STAFF", ap: "AP-Ops", kind: "channelBusy", clients: 21 },
  ];
  const ping: PingTarget[] = [];
  const add = (group: PingGroup, name: string, address: string, extra: Partial<PingTarget> = {}) =>
    ping.push({ id: `${group}:${name}`.toLowerCase().replace(/[^a-z0-9:]+/g, "-"), name, group, address, ...extra });
  cores.forEach((c) => add("Core", c.name, c.address));
  add("FW", "FW VIP", firewall.vip);
  firewall.units.forEach((u) => add("FW Unit", u.name, u.address));
  lines.forEach((l) => add("ISP", `${l.name} GW`, l.gateway));
  ["Stage-L", "Stage-R"].forEach((n, i) => add("Stage", n, `192.0.2.${21 + i}`));
  for (let i = 1; i <= 6; i++) add("Dist", `DIST-${i}`, `192.0.2.${30 + i}`);
  ["Server-1", "Server-2"].forEach((n, i) => add("Server", n, `192.0.2.${50 + i}`));
  for (let i = 1; i <= 4; i++) add("AP", `AP-${i}`, `192.0.2.${60 + i}`);
  add("Custom", "dns.example", "dns.example", {
    customGroup: "DNS",
    generations: [
      { generation: 7, ip: "198.51.100.53", from: FIXTURE_EPOCH - 86400, to: FIXTURE_EPOCH - 5400 },
      { generation: 8, ip: "198.51.100.54", from: FIXTURE_EPOCH - 5400, to: null },
    ],
  });
  add("Custom", "game-auth", "203.0.113.200", { customGroup: "Game" });
  return { scenario, workspace, lines, firewall, tunnels, remoteOb, vlans, cores, wireless, ping };
}

// Traffic in bits/s of a WAN line direction.
export function wanSeries(f: Fixture, line: Line, dir: "rx" | "tx", from: number, to: number): Series {
  const step = stepFor(from, to, 15);
  const t = grid(from, to, step);
  if (f.scenario === "sourceDown") return { t, v: t.map(() => null), failed: true };
  const base = f.scenario === "highUtil" ? 0.86 : dir === "rx" ? 0.42 : 0.18;
  const v = t.map((ts, i) => {
    if (f.scenario === "zeroTraffic") return 0;
    if (f.scenario === "ispFault" && line.id === "wan2" && ts > FIXTURE_EPOCH - 900) return 0;
    // A short collection gap (missing samples, not zero) in every history.
    if (rand(`${line.id}:gap`, Math.floor(ts / 600)) < 0.03) return null;
    const day = Math.sin(((ts % 86400) / 86400) * Math.PI * 2) * 0.08;
    const n = (rand(`${line.id}:${dir}`, Math.floor(ts / step)) - 0.5) * 0.1;
    void i;
    return Math.max(0, Math.min(0.99, base + day + n)) * line.capacityBps;
  });
  return { t, v };
}

export function gatewayState(f: Fixture, line: Line): State {
  if (f.scenario === "sourceDown") return "unknown";
  if (f.scenario === "ispFault" && line.id === "wan2") return "critical";
  if (f.scenario === "stale") return "stale";
  return "normal";
}

export interface PingPoint {
  rtt: (number | null)[];
  loss: (number | null)[];
  jitter: (number | null)[];
}

// Ping: RTT (ms), loss ratio (0..1) and jitter (ms) per bucket. `null` RTT
// with loss 1 is "lost"; null both is "missing" (no probe result).
export function pingSeries(f: Fixture, key: string, baseMs: number, from: number, to: number, bad = false): Series & PingPoint {
  const step = stepFor(from, to, 2);
  const t = grid(from, to, step);
  if (f.scenario === "sourceDown") return { t, v: t.map(() => null), failed: true, rtt: t.map(() => null), loss: t.map(() => null), jitter: t.map(() => null) };
  const rtt: (number | null)[] = [];
  const loss: (number | null)[] = [];
  const jitter: (number | null)[] = [];
  for (const ts of t) {
    const b = Math.floor(ts / step);
    if (rand(`${key}:miss`, Math.floor(ts / 300)) < 0.02) {
      rtt.push(null);
      loss.push(null);
      jitter.push(null);
      continue;
    }
    // A bad target has one contiguous incident at the end of the window
    // (elevated RTT, some loss), so the trend reads as an event rather
    // than as random noise.
    const incident = bad && ts > to - 70 * step;
    const lossy = incident ? rand(`${key}:loss`, b) < 0.15 : rand(`${key}:loss`, b) < 0.004;
    const j = (incident ? 5 : 0.6) * rand(`${key}:j`, b);
    const spike = incident ? 25 + 15 * rand(`${key}:sv`, b) : 0;
    loss.push(lossy ? 1 : 0);
    rtt.push(lossy ? null : baseMs + j + spike);
    jitter.push(j);
  }
  return { t, v: rtt, rtt, loss, jitter };
}

// Tournament / match layouts with V1 ids, team order and seat mapping
// (librenms+grafana/bigscreen/pages.js BIGSCREEN_PAGES).
export interface Layout {
  id: string;
  kind: "match" | "tournament";
  teamSize: number;
  groups: number[][];
}

export const LAYOUTS: Layout[] = [
  { id: "match-5v5", kind: "match", teamSize: 5, groups: [[1, 2]] },
  // tournament-6: V1 used 4 per team; the Owner uses it for 3-player squads
  // (Delta Force / Arena Breakout), so the V2 layout is 6 teams × 3.
  { id: "tournament-6", kind: "tournament", teamSize: 3, groups: [[1, 2, 3], [4, 5, 6]] },
  { id: "tournament-64-2layer", kind: "tournament", teamSize: 4, groups: [[9, 10, 11, 12, 13, 14, 15, 16], [1, 2, 3, 4, 5, 6, 7, 8]] },
  { id: "tournament-64-233", kind: "tournament", teamSize: 4, groups: [[11, 12, 13, 14, 15, 16], [5, 6, 7, 8, 9, 10], [1, 2, 3, 4]] },
  { id: "tournament-64-332", kind: "tournament", teamSize: 4, groups: [[13, 14, 15, 16], [7, 8, 9, 10, 11, 12], [1, 2, 3, 4, 5, 6]] },
];

// Pre-match connection check, along V1's (and the V2 backend's) chain:
// the stage switch port whose description reads "team X-Y" is the seat;
// its link must be up; ARP + the switch MAC table must give it an address;
// that address must answer Ping.
export type Readiness = "ready" | "no_port" | "link_down" | "no_address" | "no_ping";

export interface Seat {
  team: number;
  seat: number;
  player: string;
  address: string;
  // bad: high latency / loss in the playerLoss scenario.
  bad: boolean;
  bound: boolean;
  // The seat's stage switch port and its description (ifAlias).
  switchName: string;
  port: string;
  description: string;
  readiness: Readiness;
}

function readinessFor(f: Fixture, n: number, bound: boolean): Readiness {
  if (!bound) return "no_port";
  if (f.scenario !== "preMatch") return "ready";
  if (n === 50) return "no_port";
  if (n % 13 === 1) return "link_down";
  if (n % 23 === 4) return "no_address";
  if (n === 37) return "no_ping";
  return "ready";
}

export function seats(f: Fixture, layout: Layout): Seat[] {
  const out: Seat[] = [];
  for (const team of layout.groups.flat()) {
    for (let s = 1; s <= layout.teamSize; s++) {
      const n = (team - 1) * layout.teamSize + s;
      const bound = !(f.scenario === "unconfigured" && n % 9 === 0);
      out.push({
        team,
        seat: s,
        player: `P${String(team).padStart(2, "0")}-${s}`,
        address: `192.0.2.${100 + (n % 150)}`,
        bad: f.scenario === "playerLoss" && (n % 11 === 3 || n % 17 === 5),
        bound,
        switchName: `STAGE-SW${Math.ceil(team / 4)}`,
        port: `Gi1/0/${((team - 1) % 4) * layout.teamSize + s}`,
        description: `team ${team}-${s}`,
        readiness: readinessFor(f, n, bound),
      });
    }
  }
  return out;
}

// Device uptime (V1 overview "运行时长"): seconds since the last restart at
// the fixture's "now"; DIST-4 restarted recently. null when the source is
// down (unknown, not zero).
export function uptimeFor(f: Fixture, p: PingTarget, now: number): number | null {
  if (f.scenario === "sourceDown") return null;
  if (p.name === "DIST-4") return 1800 + (now - FIXTURE_EPOCH);
  return Math.floor(3 * 86400 + rand(`${p.id}:up`, 0) * 37 * 86400) + (now - FIXTURE_EPOCH);
}

export function teamName(team: number): string {
  return `TEAM ${String(team).padStart(2, "0")}`;
}

// Topology (B3-6 backbone): ISP → FW → Core → Dist / Stage; ports carry
// the C-R01 attribution evidence (Workspace, DeviceID, PortID, ifIndex,
// boot epoch, binding window) — never joined by IP or ifIndex alone.
export interface TopoNode {
  id: string;
  kind: "isp" | "gateway" | "firewall" | "switch" | "pingTarget" | "tunnel";
  label: string;
  address?: string;
  state: State;
}
export interface TopoEdge {
  id: string;
  source: string;
  target: string;
  port?: PortInfo;
}
export interface PortInfo {
  deviceId: string;
  portId: string;
  name: string;
  ifIndex: number;
  status: "up" | "down";
  capacityBps: number;
  rxBps: number | null;
  txBps: number | null;
  errors: number | null;
  discards: number | null;
  sampleAt: number | null;
  bootEpoch: number;
  bindingFrom: number;
  fingerprint: string;
}

export function topology(f: Fixture): { nodes: TopoNode[]; edges: TopoEdge[] } {
  const nodes: TopoNode[] = [];
  const edges: TopoEdge[] = [];
  const port = (dev: string, idx: number, name: string, cap: number, util: number, st: "up" | "down" = "up"): PortInfo => ({
    deviceId: `dev_${dev}`,
    portId: `prt_${dev}_${idx}`,
    name,
    ifIndex: idx,
    status: st,
    capacityBps: cap,
    rxBps: f.scenario === "sourceDown" ? null : f.scenario === "zeroTraffic" || st === "down" ? 0 : cap * util,
    txBps: f.scenario === "sourceDown" ? null : f.scenario === "zeroTraffic" || st === "down" ? 0 : cap * util * 0.4,
    errors: f.scenario === "sourceDown" ? null : idx % 5 === 0 ? 3 : 0,
    discards: f.scenario === "sourceDown" ? null : 0,
    sampleAt: f.scenario === "sourceDown" ? null : FIXTURE_EPOCH - (f.scenario === "stale" ? 600 : 10),
    bootEpoch: FIXTURE_EPOCH - 86400 * 3,
    bindingFrom: FIXTURE_EPOCH - 86400 * 2,
    fingerprint: hash(`${f.workspace}:${dev}:${idx}`).toString(16).padStart(8, "0"),
  });
  nodes.push({ id: "fw", kind: "firewall", label: `FW VIP ${f.firewall.vip}`, address: f.firewall.vip, state: "normal" });
  for (const l of f.lines) {
    nodes.push({ id: `isp-${l.id}`, kind: "isp", label: `${l.isp} · ${l.name}`, state: gatewayState(f, l) });
    nodes.push({ id: `gw-${l.id}`, kind: "gateway", label: `GW ${l.gateway}`, address: l.gateway, state: gatewayState(f, l) });
    edges.push({ id: `e-isp-${l.id}`, source: `isp-${l.id}`, target: `gw-${l.id}` });
    edges.push({ id: `e-gw-${l.id}`, source: `gw-${l.id}`, target: "fw", port: port("fw", 10 + f.lines.indexOf(l), `port${1 + f.lines.indexOf(l)}`, l.capacityBps, 0.4, gatewayState(f, l) === "critical" ? "down" : "up") });
  }
  for (const t of f.tunnels) {
    nodes.push({ id: `tun-${t.id}`, kind: "tunnel", label: t.name, address: t.peer, state: t.state });
    edges.push({ id: `e-tun-${t.id}`, source: "fw", target: `tun-${t.id}` });
  }
  f.cores.forEach((c, i) => {
    nodes.push({ id: c.id, kind: "switch", label: c.name, address: c.address, state: c.state });
    edges.push({ id: `e-fw-${c.id}`, source: "fw", target: c.id, port: port(c.id, 49 + i, `Te1/0/${49 + i}`, 1e10, 0.12) });
  });
  for (let i = 1; i <= 6; i++) {
    const id = `dist${i}`;
    nodes.push({ id, kind: "switch", label: `DIST-${i}`, address: `192.0.2.${30 + i}`, state: f.scenario === "stale" && i === 4 ? "stale" : "normal" });
    edges.push({ id: `e-${id}`, source: i % 2 ? "core1" : "core2", target: id, port: port(i % 2 ? "core1" : "core2", i, `Gi1/0/${i}`, 1e9, 0.08 + i * 0.05) });
  }
  ["Stage-L", "Stage-R"].forEach((n, i) => {
    const id = `stage${i}`;
    nodes.push({ id, kind: "switch", label: n, address: `192.0.2.${21 + i}`, state: f.scenario === "playerLoss" && i === 1 ? "degraded" : "normal" });
    edges.push({ id: `e-${id}`, source: i ? "core2" : "core1", target: id, port: port(i ? "core2" : "core1", 40 + i, `Gi1/0/${40 + i}`, 1e9, 0.22) });
  });
  nodes.push({ id: "pt-dns", kind: "pingTarget", label: "dns.example", address: "198.51.100.54", state: "normal" });
  edges.push({ id: "e-pt-dns", source: "fw", target: "pt-dns" });
  return { nodes, edges };
}

// System Health (B3-9 metric set). null = not implemented (shown N/A).
export interface HealthMetric {
  id: string;
  value: number | null;
  unit: "ms" | "s" | "pct" | "count" | "bytes";
  state: State;
}

export function health(f: Fixture): HealthMetric[] {
  const down = f.scenario === "sourceDown";
  const stale = f.scenario === "stale";
  return [
    { id: "apiP95", value: 12.4, unit: "ms", state: "normal" },
    { id: "snapshotP95", value: 38.1, unit: "ms", state: "normal" },
    { id: "sampleAge", value: down ? null : stale ? 640 : 4, unit: "s", state: down ? "critical" : stale ? "stale" : "normal" },
    { id: "snmp", value: down ? 0 : 54, unit: "count", state: down ? "critical" : "normal" },
    { id: "prometheus", value: down ? null : 99.9, unit: "pct", state: down ? "critical" : "normal" },
    { id: "sse", value: 3, unit: "count", state: "normal" },
    { id: "walBytes", value: 4.2e6, unit: "bytes", state: "normal" },
    { id: "cpu", value: 17, unit: "pct", state: "normal" },
    { id: "mem", value: 34, unit: "pct", state: "normal" },
    { id: "disk", value: 61, unit: "pct", state: "normal" },
    { id: "collectLag", value: down ? null : 1.8, unit: "s", state: down ? "critical" : "normal" },
    { id: "targetPublish", value: down ? null : 8, unit: "s", state: down ? "unknown" : "normal" },
    { id: "apPing", value: null, unit: "count", state: "unconfigured" },
    { id: "syslog", value: null, unit: "count", state: "unconfigured" },
  ];
}
