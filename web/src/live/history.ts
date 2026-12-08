import { useQueries, useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";

// B3-3 Ping history (GET /ping/history): raw probes up to 1 h, buckets
// beyond; one series per target and segment (a custom DNS generation is
// never merged with another). Unattributed ranges are not data (B3-R2-3).

export interface RawPoint {
  at: string;
  valid: boolean;
  ok: boolean;
  rtt_ms: number | null;
}

export interface Bucket {
  from: string;
  to: string;
  probes: number;
  failures: number;
  scrape_failures: number;
  rtt_samples: number;
  rtt_min_ms: number | null;
  rtt_max_ms: number | null;
  rtt_avg_ms: number | null;
}

export interface Stats {
  probes: number;
  failures: number;
  loss: number | null;
  rtt_avg_ms: number | null;
  rtt_p95_ms: number | null;
  rtt_max_ms: number | null;
  percentile_source: string;
}

export interface Segment {
  generation: number;
  address: string;
  from: string;
  to: string;
  mode: "raw" | "aggregate";
  step_seconds?: number;
  stats: Stats;
  points?: RawPoint[];
  buckets?: Bucket[];
}

export interface HistorySeries {
  key: string;
  name: string;
  job: string;
  group: string;
  segments: Segment[];
  unattributed?: { from: string; to: string }[];
}

export interface HistoryResult {
  start: string;
  end: string;
  series: HistorySeries[];
}

// windowOf is the [start, end] (Unix seconds) a history result was read for.
export function windowOf(r: HistoryResult | undefined): [number, number] | undefined {
  if (!r) return undefined;
  const a = Date.parse(r.start) / 1000;
  const b = Date.parse(r.end) / 1000;
  return Number.isFinite(a) && Number.isFinite(b) && b > a ? [a, b] : undefined;
}

const iso = (s: number) => new Date(s * 1000).toISOString().replace(/\.\d{3}Z$/, "Z");

export function useHistory(ws: string | undefined, keys: string[], from: number, to: number, live: boolean) {
  // LIVE windows move: round to 10 s so concurrent views share the read.
  const end = live ? Math.floor(to / 10) * 10 : to;
  const start = live ? end - (to - from) : from;
  return useQuery<HistoryResult>({
    queryKey: ["ping-history", ws, keys.join(","), start, end],
    enabled: !!ws && keys.length > 0 && end > start,
    refetchInterval: live ? 15_000 : false,
    placeholderData: (prev) => prev,
    retry: false,
    queryFn: ({ signal }) => {
      const q = new URLSearchParams();
      for (const k of keys) q.append("target", k);
      q.set("start", iso(start));
      q.set("end", iso(end));
      return api<HistoryResult>("GET", `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}/ping/history?${q.toString()}`, undefined, signal);
    },
  });
}

// MAX_TARGETS is the per-request target bound of GET /ping/history.
export const MAX_TARGETS = 4;

// useHistoryMany reads the history of many targets in requests of at most
// MAX_TARGETS keys (the server bound), sharing the 10 s LIVE rounding so
// every card of a wall reads one consistent window.
export function useHistoryMany(ws: string | undefined, keys: string[], from: number, to: number, live: boolean) {
  const end = live ? Math.floor(to / 10) * 10 : to;
  const start = live ? end - (to - from) : from;
  const chunks: string[][] = [];
  for (let i = 0; i < keys.length; i += MAX_TARGETS) chunks.push(keys.slice(i, i + MAX_TARGETS));
  const results = useQueries({
    queries: chunks.map((c) => ({
      queryKey: ["ping-history", ws, c.join(","), start, end],
      enabled: !!ws && end > start,
      refetchInterval: live ? 15_000 : (false as const),
      placeholderData: (prev: HistoryResult | undefined) => prev,
      retry: false,
      queryFn: ({ signal }: { signal: AbortSignal }) => {
        const q = new URLSearchParams();
        for (const k of c) q.append("target", k);
        q.set("start", iso(start));
        q.set("end", iso(end));
        return api<HistoryResult>("GET", `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}/ping/history?${q.toString()}`, undefined, signal);
      },
    })),
  });
  const byKey = new Map<string, HistorySeries>();
  let loading = false;
  let failed = 0;
  for (const r of results) {
    if (r.data) for (const s of r.data.series) byKey.set(s.key, s);
    else if (r.isLoading) loading = true;
    else if (r.error) failed++;
  }
  return { byKey, loading, failed, window: end > start ? ([start, end] as [number, number]) : undefined };
}

export interface Flat {
  t: number[];
  rtt: (number | null)[];
  // loss per point: 1 lost, 0 answered, null no valid probe / no data
  loss: (number | null)[];
}

// flatten: every segment's points (raw) or buckets (aggregate) on their
// own real timestamps, in time order; a gap between segments stays a gap.
export function flatten(s: HistorySeries | undefined): Flat {
  const rows: [number, number | null, number | null][] = [];
  for (const seg of s?.segments ?? []) {
    if (seg.mode === "raw") {
      for (const p of seg.points ?? []) {
        const t = Math.floor(Date.parse(p.at) / 1000);
        rows.push([t, p.valid && p.ok ? p.rtt_ms : null, p.valid ? (p.ok ? 0 : 1) : null]);
      }
    } else {
      for (const b of seg.buckets ?? []) {
        const t = Math.floor(Date.parse(b.from) / 1000);
        rows.push([t, b.rtt_avg_ms, b.probes > 0 ? b.failures / b.probes : null]);
      }
    }
  }
  rows.sort((a, b) => a[0] - b[0]);
  return { t: rows.map((r) => r[0]), rtt: rows.map((r) => r[1]), loss: rows.map((r) => r[2]) };
}

// outages: runs of at least `min` lost probes in a row (a fully lost
// bucket counts as lost), with their real start and end.
export function outages(f: Flat, min = 3): { from: number; to: number; n: number }[] {
  const out: { from: number; to: number; n: number }[] = [];
  let start = -1;
  const close = (i: number) => {
    if (start >= 0 && i - start >= min) out.push({ from: f.t[start] ?? 0, to: f.t[i - 1] ?? 0, n: i - start });
    start = -1;
  };
  f.loss.forEach((l, i) => {
    if (l === 1) {
      if (start < 0) start = i;
    } else close(i);
  });
  close(f.loss.length);
  return out;
}
