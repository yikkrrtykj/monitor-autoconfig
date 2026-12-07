import { useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import type { Range } from "@/proto/time";

// D-F01 WAN RX/TX history (GET /infra/wan/history), the V1 Infra WAN
// history panel: at most 4 lines, presets 5m–24h or a custom range within
// the last 7 d. Every point belongs to one line generation (device + port);
// a counter reset, a discontinuity, missing samples or a range without a
// trusted generation is a gap (null), never interpolated or zero.

export const WAN_HISTORY_MAX_LINES = 4;
const PRESETS: Record<number, string> = { 300: "5m", 900: "15m", 1800: "30m", 3600: "1h", 21600: "6h", 86400: "24h" };

export interface WANHistoryPoint {
  t: string;
  in_bps: number | null;
  out_bps: number | null;
}

export interface WANHistoryGeneration {
  generation: number;
  device_id?: string;
  port_id?: string;
  from: string;
  to: string;
  end_reason?: string;
  attribution: string;
  error?: string;
}

export interface WANHistoryLine {
  id: string;
  name: string;
  role: string;
  observation: string;
  state: string;
  generations: WANHistoryGeneration[];
  points: WANHistoryPoint[];
  in_points: number;
  out_points: number;
  gaps: Record<string, number>;
  error?: string;
}

export interface WANHistoryResult {
  start: string;
  end: string;
  step_seconds: number;
  rate_window_seconds: number;
  source: string;
  lines: WANHistoryLine[];
  partial: boolean;
}

const iso = (s: number) => new Date(s * 1000).toISOString().replace(/\.\d{3}Z$/, "Z");

// rangeQuery maps the global time context to the history parameters: a
// LIVE window is a preset when one matches; otherwise an explicit range.
export function rangeQuery(r: Range, now: number): string {
  if (r.mode === "live") {
    const p = PRESETS[r.window];
    if (p) return `range=${p}`;
    return `start=${iso(now - r.window)}&end=${iso(now)}`;
  }
  return `start=${iso(r.from)}&end=${iso(r.to)}`;
}

export function useWANHistory(ws: string | undefined, ids: string[], r: Range, now: number) {
  // LIVE presets re-read every 30 s (the server's step is ≥ 15 s).
  const q = rangeQuery(r, r.mode === "live" ? Math.floor(now / 30) * 30 : now);
  const lines = ids.map((id) => `line=${encodeURIComponent(id)}`).join("&");
  return useQuery<WANHistoryResult>({
    queryKey: ["wan-history", ws, ids.join(","), q],
    enabled: !!ws && ids.length > 0,
    retry: false,
    refetchInterval: r.mode === "live" ? 30_000 : false,
    queryFn: ({ signal }) => api<WANHistoryResult>("GET", `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}/infra/wan/history?${lines}&${q}`, undefined, signal),
  });
}

// pingCSVHref is the Ping history CSV export of keys over the time context
// (the same query parameters as the history read).
export function pingCSVHref(ws: string, keys: string[], r: Range, now: number): string {
  return `/api/v2/workspaces/${encodeURIComponent(ws)}/ping/history.csv?${keys.map((k) => `target=${encodeURIComponent(k)}`).join("&")}&${rangeQuery(r, now)}`;
}
