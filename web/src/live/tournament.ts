import { useQuery } from "@tanstack/react-query";
import { ApiError, api } from "@/lib/api";
import type { DataStatus } from "./live";

// V2.0-D tournament data. D-R01: the event view, its fullscreen and the
// Kiosk take the stage (layout + team order) from one source, the big
// screen projection (bigscreen.layout / stage_groups of the applied
// configuration); seats come from the tournament projection (Kiosk-safe:
// no address, MAC or port) and their trend from the trend projection.

export interface StageProjection {
  workspace_name: string;
  stage_layout: string;
  stage_groups?: number[][] | null;
  language: string;
  network_health: string;
  freshness: string;
  infra_total: number;
  infra_up: number;
  infra_down: number;
  infra_unknown: number;
  players_online: number;
}

export interface ProjectionSeat {
  seat: number;
  status: string;
  network?: string;
  latency_level: string;
  rtt_ms: number | null;
}

export interface TournamentProjection {
  version: number;
  computed_at: string;
  valid_until: string;
  layout: string;
  team_size: number;
  rows: number[][];
  teams: { team: number; seats: ProjectionSeat[] }[];
  counts: Record<string, number>;
}

// [unix seconds, rtt ms | null, loss 0..1 | null]
export type TrendPoint = [number, number | null, number | null];

export interface TrendSeat {
  team: number;
  seat: number;
  status: "ok" | "no_target" | "unattributed" | "unavailable";
  points: TrendPoint[];
}

export interface TrendProjection {
  start: string;
  end: string;
  range: string;
  players_version: number;
  mode: string;
  step_seconds?: number;
  seats: TrendSeat[];
  unavailable: number;
}

const wsPath = (ws: string) => `/api/v2/workspaces/${encodeURIComponent(ws)}`;

export function statusOf(q: { isLoading: boolean; error: unknown; data?: unknown }): DataStatus {
  if (q.data !== undefined) return "valid";
  if (q.isLoading) return "loading";
  const e = q.error;
  if (e instanceof ApiError) {
    if (e.status === 401 || e.status === 403 || e.status === 404) return "denied";
    if (e.status === 503) return "unavailable";
  }
  return e ? "error" : "loading";
}

// The stage every tournament screen draws (D-R01). Refetched so an applied
// change reaches open screens and Kiosks without a reload (D-R04).
export function useStage(ws?: string) {
  return useQuery({
    queryKey: ["stage", ws],
    enabled: !!ws,
    refetchInterval: 10_000,
    queryFn: ({ signal }) => api<StageProjection>("GET", `${wsPath(ws ?? "")}/projections/bigscreen`, undefined, signal),
  });
}

export function useTrend(ws: string | undefined, range: "5m" | "15m" | "30m", enabled = true) {
  return useQuery({
    queryKey: ["trend", ws, range],
    enabled: !!ws && enabled,
    refetchInterval: 15_000,
    retry: false,
    queryFn: async ({ signal }) => {
      const r = await fetch(`${wsPath(ws ?? "")}/projections/tournament/trend?range=${range}`, { credentials: "same-origin", signal, headers: { Accept: "application/json" } });
      const j = (await r.json().catch(() => null)) as { data?: TrendProjection; expired?: boolean; error?: { code?: string; reason?: string } } | null;
      if (!r.ok || !j?.data) throw new ApiError(r.status, j?.error?.code ?? "internal", j?.error?.reason, null);
      return { ...j.data, expired: !!j.expired };
    },
  });
}

// Seat health for the counts and colours (D-R02). Only an online seat with
// a measured good RTT is healthy: unknown, stale, unbound, unconfirmed and
// not configured seats are never counted as healthy.
export type SeatHealth = "normal" | "degraded" | "critical" | "unknown" | "unconfigured";

export function seatHealth(status: string | undefined, latency: string | undefined): SeatHealth {
  switch (status) {
    case "online":
      return latency === "good" ? "normal" : latency === "warn" ? "degraded" : latency === "bad" ? "critical" : "unknown";
    case "loss":
      return "degraded";
    case "latency":
    case "offline":
    case "duplicate_ip":
    case "duplicate_mac":
    case "position_conflict":
      return "critical";
    case "not_configured":
      return "unconfigured";
    default:
      // stale, discovered_unconfirmed, not_discovered, unknown statuses
      return "unknown";
  }
}

export interface HealthCounts {
  normal: number;
  degraded: number;
  critical: number;
  unknown: number;
  unconfigured: number;
}

export function countHealth(xs: SeatHealth[]): HealthCounts {
  const c: HealthCounts = { normal: 0, degraded: 0, critical: 0, unknown: 0, unconfigured: 0 };
  for (const x of xs) c[x]++;
  return c;
}
