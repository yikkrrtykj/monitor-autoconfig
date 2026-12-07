import type { State } from "./state";

// V2.0-D D2: the infra and ping domain bodies of the unified snapshot
// (internal/infra View, internal/ping View). Only fields the views read
// are typed; a redacted body (no identity-values right) has empty
// addresses, shown as "—", never guessed.

export interface Reach {
  state: string; // up, down, unknown, stale
  sample_at: string | null;
}

export interface InfraPoint {
  t: string;
  bps: number | null;
}

export interface Direction {
  bps: number | null;
  sample_at: string | null;
  validity: string; // valid, unknown, stale
  reason?: string;
  points: InfraPoint[] | null;
}

export interface WanLine {
  id: string;
  name: string;
  gateway?: string;
  wan_ip?: string;
  role: string;
  state: string;
  device_id?: string;
  port_id?: string;
  capacity: { down_bps: number | null; up_bps: number | null; source?: string };
  in: Direction;
  out: Direction;
  in_utilization: number | null;
  out_utilization: number | null;
  utilization_reason?: string;
  quality: string;
}

export interface HAUnit {
  name: string;
  address: string;
  role: string;
  ha_quality: string;
  reachability: Reach;
}

export interface BCItem {
  id: string;
  name: string;
  interface: string;
  interface_status: string; // up, down, unknown
  traffic_presence: string; // present, zero, unknown
  traffic_validity: string;
  rx: Direction;
  tx: Direction;
  remote_target?: string;
  remote_reachability?: string;
  reason?: string;
}

export interface BCResult {
  state: string; // ready, unconfigured, error
  items: BCItem[] | null;
  error?: string;
}

export interface ResValue {
  value: number | null;
  state: string; // ok, stale, unknown, unsupported
  reason?: string;
}

export interface DeviceResources {
  id: string;
  name: string;
  address: string;
  device_id?: string;
  cpu_percent: ResValue;
  memory_used_fraction: ResValue;
  uptime_seconds: ResValue;
  error_ports: ResValue;
  discard_ports: ResValue;
}

export interface Gateway {
  id: string;
  name: string;
  kind: string;
  address: string;
  state: string;
  reason?: string;
  rtt_ms: number | null;
  loss: number | null;
}

export interface InfraSnapshot {
  built_at: string;
  summary: {
    infra_total: number;
    infra_up: number;
    infra_down: number;
    infra_unknown: number;
    isp_online: number;
    isp_total: number;
    device_anomalies: string[] | null;
  };
  wan: { lines: WanLine[] | null; total: { in_bps: number | null; out_bps: number | null; complete: boolean }; error?: string };
  ha: {
    state: string;
    mode?: string;
    vip?: string;
    vip_reachability: Reach;
    units: HAUnit[] | null;
    status: string;
    redundancy: string;
    role_switched: boolean;
    error?: string;
  };
  remote_ob: BCResult;
  business_vlans: BCResult;
  gateways: Gateway[] | null;
  resources: DeviceResources[] | null;
  wireless: {
    state: string;
    controller: { scrape: string; aps_reported: number; ap_state: string };
    icmp: { total: number; up: number; down: number; lossy: number; unknown: number; stale: number };
    anomalies: string[] | null;
  };
  sources: Record<string, { state: string; error?: string }>;
}

export interface InfraView {
  snapshot: InfraSnapshot;
  addresses_redacted: boolean;
  freshness: string; // fresh, stale
  state: string; // healthy, degraded, down, unknown, unconfigured
  all_good: boolean;
  monitoring_confidence: string;
}

export interface PingResult {
  key: string;
  id: string;
  job: string;
  category: string;
  group: string;
  name: string;
  address: string;
  device_id?: string;
  state: string; // up, degraded, down, unknown, stale, expired
  reason?: string;
  rtt_ms: number | null;
  loss: number | null;
  sample_at: string | null;
}

export interface PingView {
  computed_at: string;
  valid_until: string;
  groups: { group: string; total: number; up: number; degraded: number; down: number; unknown: number; stale: number }[] | null;
  targets: PingResult[] | null;
  custom_enabled: boolean;
  source_errors: Record<string, string> | null;
}

export const verdictState = (s?: string): State =>
  s === "healthy" ? "normal" : s === "degraded" ? "degraded" : s === "down" ? "critical" : s === "stale" ? "stale" : s === "unconfigured" ? "unconfigured" : "unknown";

export const pingState = (s?: string): State =>
  s === "up" ? "normal" : s === "degraded" ? "degraded" : s === "down" ? "critical" : s === "stale" || s === "expired" ? "stale" : "unknown";

export const reachState = (s?: string): State => (s === "up" ? "normal" : s === "down" ? "critical" : s === "stale" ? "stale" : "unknown");

export const ifState = (s?: string): State => (s === "up" ? "normal" : s === "down" ? "critical" : "unknown");

export const resState = (v: ResValue): State => (v.state === "ok" ? "normal" : v.state === "stale" ? "stale" : v.state === "unsupported" ? "unconfigured" : "unknown");

// A value is only shown when it is valid; otherwise null ("—", never 0).
export const okValue = (v?: ResValue): number | null => (v && v.state === "ok" && typeof v.value === "number" ? v.value : null);

const ts = (s: string) => Math.floor(Date.parse(s) / 1000);

// align: several point series on their union of real timestamps (a
// missing point is a gap).
export function align(series: (InfraPoint[] | null | undefined)[]): { t: number[]; values: (number | null)[][] } {
  const at = new Set<number>();
  for (const s of series) for (const p of s ?? []) at.add(ts(p.t));
  const t = [...at].filter(Number.isFinite).sort((a, b) => a - b);
  const index = new Map(t.map((x, i) => [x, i]));
  const values = series.map((s) => {
    const v: (number | null)[] = new Array(t.length).fill(null);
    for (const p of s ?? []) {
      const i = index.get(ts(p.t));
      if (i !== undefined) v[i] = p.bps;
    }
    return v;
  });
  return { t, values };
}

// The V1 overview device Ping groups: network devices and servers.
export const DEVICE_GROUPS = ["core", "distribution", "stage", "firewall_vip", "firewall_unit", "server"];

export const dash = (s?: string | null) => (s ? s : "—");
