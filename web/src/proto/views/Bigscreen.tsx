import { type ReactNode, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { cn } from "@/lib/utils";
import { Chart } from "../Chart";
import { fmtBps, fmtMs, fmtPct } from "../format";
import { useTime } from "../time";
import { StatePill, stateText } from "../ui";
import type { State } from "@/live/state";
import { LAYOUTS, findLayout, rowsFor as rowsForLayout, teamName, type Layout } from "@/live/layouts";
import { domainView, useLive, useNow, type DataStatus } from "@/live/live";
import { countHealth, seatHealth, statusOf, useStage, useTrend, type HealthCounts, type SeatHealth, type TournamentProjection, type TrendSeat } from "@/live/tournament";

// V2.0-D tournament screen on real data. D-R01: the stage (layout + team
// order) comes from one source, the big screen projection of the applied
// configuration, for the event view, its fullscreen and the Kiosk alike;
// there is no URL override (only the admin stage preview draws another
// stage, without data). Seats come from the tournament projection, their
// trend from the trend projection (real timestamps; the axis grows with
// the data, never capped). D-R02: only measured healthy seats count as
// healthy. D-R04: the Kiosk shows no address and links nowhere.

export { rowsForLayout as rowsFor };

export function layoutById(id: string | null | undefined): Layout {
  return findLayout(id) ?? (LAYOUTS[2] as Layout);
}

const SEAT_COLORS = ["#38BDF8", "#F472B6", "#A3E635", "#FBBF24", "#C084FC"];

const healthState: Record<SeatHealth, State> = { normal: "normal", degraded: "degraded", critical: "critical", unknown: "unknown", unconfigured: "unconfigured" };

function useHeight<T extends HTMLElement>(): [React.RefObject<T>, number] {
  const ref = useRef<T>(null);
  const [h, setH] = useState(0);
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setH(el.clientHeight));
    ro.observe(el);
    setH(el.clientHeight);
    return () => ro.disconnect();
  }, []);
  return [ref, h];
}

export function useNarrow(): boolean {
  const q = "(max-width: 767px)";
  const [narrow, setNarrow] = useState(() => window.matchMedia(q).matches);
  useEffect(() => {
    const m = window.matchMedia(q);
    const on = () => setNarrow(m.matches);
    m.addEventListener("change", on);
    return () => m.removeEventListener("change", on);
  }, []);
  return narrow;
}

interface SeatData {
  team: number;
  seat: number;
  status?: string; // projection status; undefined: no projection seat
  health: SeatHealth;
  rtt: number | null;
  loss: number | null; // % over the last minute of the trend
  values: (number | null)[];
  trend: TrendSeat["status"] | "none";
  address?: string; // operators only (identity values)
}

// The trend of every seat on one time grid (uPlot needs aligned x values):
// points are bucketed by the probe interval.
function grid(seats: TrendSeat[], step: number): { t: number[]; at: Map<string, (number | null)[]> } {
  let min = Infinity;
  let max = -Infinity;
  for (const s of seats)
    for (const p of s.points) {
      min = Math.min(min, p[0]);
      max = Math.max(max, p[0]);
    }
  const at = new Map<string, (number | null)[]>();
  if (!Number.isFinite(min)) return { t: [], at };
  const start = Math.floor(min / step) * step;
  const n = Math.min(2000, Math.floor((max - start) / step) + 1);
  const t = Array.from({ length: n }, (_, i) => start + i * step);
  for (const s of seats) {
    const v: (number | null)[] = new Array(n).fill(null);
    for (const [ts, rtt] of s.points) {
      const i = Math.floor((ts - start) / step);
      if (i >= 0 && i < n && rtt !== null) v[i] = rtt;
    }
    at.set(`${s.team}-${s.seat}`, v);
  }
  return { t, at };
}

function lossLastMinute(s: TrendSeat | undefined, end: number): number | null {
  if (!s) return null;
  const xs = s.points.filter((p) => p[0] > end - 60 && p[2] !== null).map((p) => p[2] as number);
  return xs.length ? (xs.reduce((a, b) => a + b, 0) / xs.length) * 100 : null;
}

function latencyHref(ws: string | undefined, d: SeatData): string {
  const q = new URLSearchParams({ team: String(d.team), seat: String(d.seat) });
  if (ws) q.set("ws", ws);
  return `#/diag?${q.toString()}`;
}

function Team({ team, data, t: times, perSeat, narrow, kiosk, ws }: { team: number; data: SeatData[]; t: number[]; perSeat: boolean; narrow?: boolean; kiosk?: boolean; ws?: string }) {
  const { t } = useTranslation();
  const [chartBox, h] = useHeight<HTMLDivElement>();
  const worst: State = data.some((d) => d.health === "critical") ? "critical" : data.some((d) => d.health === "degraded") ? "degraded" : data.every((d) => d.health === "normal") ? "normal" : "unknown";
  const chartH = Math.max(48, h - 4);
  const label = (d: SeatData) => t("proto.screen.seat", { seat: d.seat });
  return (
    <section
      className={cn("flex min-h-0 min-w-0 flex-col rounded-md border bg-bg-1", narrow && "h-64", worst === "critical" ? "border-state-critical" : worst === "degraded" ? "border-state-degraded/80" : "border-bg-3")}
      data-testid={`team-${team}`}
      data-state={worst}
    >
      <header className="flex items-center justify-between gap-1 border-b border-bg-3 px-2 py-0.5">
        <h3 className="truncate text-[clamp(12px,0.9vw,22px)] font-semibold text-slate-100">{teamName(team)}</h3>
        <StatePill state={worst} hideText={worst === "normal"} />
      </header>
      <ul className="grid gap-px px-1 py-0.5">
        {data.map((d, i) => {
          const state = healthState[d.health];
          const reading = d.status === undefined || d.health === "unconfigured" ? t("proto.screen.unbound") : d.status === "offline" ? t("proto.ping.reading.lost") : fmtMs(d.rtt);
          const cells = (
            <>
              <span className="h-2 w-2 rounded-full" style={{ background: SEAT_COLORS[i] }} aria-hidden />
              <span className="text-slate-500">{d.seat}</span>
              <span className="truncate leading-tight text-slate-200">{label(d)}</span>
              <span className={cn("text-right font-semibold", stateText[state])}>{reading}</span>
              <span className="w-[3.6em] text-right text-slate-400">{fmtPct(d.loss, 0)}</span>
              {!kiosk && d.address ? (
                <span className="col-span-3 col-start-3 truncate text-[0.82em] leading-tight text-slate-500" data-testid={`seat-${team}-${d.seat}-ip`}>
                  {d.address}
                </span>
              ) : null}
            </>
          );
          const cls = cn(
            "grid grid-cols-[auto_auto_minmax(0,1fr)_auto_auto] items-center gap-x-1.5 gap-y-0 rounded px-1 text-[clamp(11px,0.72vw,18px)] tabular-nums",
            d.health === "critical" ? "bg-state-critical/15" : d.health === "degraded" ? "bg-state-degraded/10" : "",
          );
          const title = t("proto.screen.openLatency", { player: label(d), ip: d.address ?? "" });
          return (
            <li key={d.seat} data-testid={`seat-${team}-${d.seat}`} data-state={state} data-status={d.status ?? "none"} data-trend={d.trend}>
              {kiosk ? (
                <div className={cls}>{cells}</div>
              ) : (
                <a className={cn(cls, "hover:bg-bg-2 focus-visible:outline focus-visible:outline-1 focus-visible:outline-sky-500")} href={latencyHref(ws, d)} title={title} aria-label={title} data-testid={`seat-${team}-${d.seat}-link`}>
                  {cells}
                </a>
              )}
            </li>
          );
        })}
      </ul>
      <div ref={chartBox} className={cn("min-h-0 flex-1 px-1 pb-1", perSeat ? "grid gap-1" : "")} style={perSeat ? { gridTemplateRows: `repeat(${data.length}, minmax(0,1fr))` } : undefined}>
        {h > 0 ? (
          perSeat ? (
            data.map((d, i) => (
              <Chart key={d.seat} t={times} unit="ms" compact height={Math.max(24, Math.floor(chartH / data.length) - 4)} yFloor={50} series={[{ label: label(d), color: SEAT_COLORS[i] ?? "#94A3B8", values: d.values }]} />
            ))
          ) : (
            <Chart testId={`team-${team}-chart`} t={times} unit="ms" compact height={chartH} yFloor={50} series={data.map((d, i) => ({ label: label(d), color: SEAT_COLORS[i] ?? "#94A3B8", values: d.values }))} />
          )
        ) : null}
      </div>
    </section>
  );
}

// D-F01: the event screen's WAN panel reads the event_wan projection, the
// only WAN data a Kiosk token receives (name, role, RX/TX, state, trend;
// no line key, address, device or port). Logged-in screens use the same
// projection so both show one thing.
export interface EventWANLine {
  name: string;
  role?: string;
  state: "ok" | "stale" | "unknown";
  rx_bps: number | null;
  tx_bps: number | null;
  rx_trend: { t: string; bps: number | null }[];
  tx_trend: { t: string; bps: number | null }[];
}

export interface EventWAN {
  lines: EventWANLine[];
  total_rx_bps: number | null;
  total_tx_bps: number | null;
  complete: boolean;
  built_at: string;
}

function WanStrip({ line, index }: { line: EventWANLine; index: number }) {
  const { t } = useTranslation();
  const rx = line.rx_trend;
  const tx = new Map(line.tx_trend.map((p) => [p.t, p.bps]));
  const times = rx.map((p) => Math.floor(Date.parse(p.t) / 1000));
  return (
    <div className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)] items-center gap-x-2 rounded-md border border-bg-3 bg-bg-1 px-2 py-0.5" data-testid={`screen-wan-${index}`} data-state={line.state}>
      <div className="text-[clamp(11px,0.72vw,18px)] tabular-nums">
        <div className="font-semibold text-slate-100">{line.name}</div>
        <div className={line.state === "ok" ? "text-slate-300" : "text-state-stale"}>
          <span className="text-sky-400">{t("proto.infra.rx")}</span> {fmtBps(line.rx_bps)} <span className="text-pink-400">{t("proto.infra.tx")}</span> {fmtBps(line.tx_bps)}
          {line.state !== "ok" ? <span className="ml-1">{line.state === "stale" ? t("live.status.stale") : t("status.unknown")}</span> : null}
        </div>
      </div>
      <Chart t={times} unit="bps" compact height={34} series={[{ label: t("proto.infra.rx"), color: "#38BDF8", values: rx.map((p) => p.bps) }, { label: t("proto.infra.tx"), color: "#F472B6", values: rx.map((p) => tx.get(p.t) ?? null) }]} />
    </div>
  );
}

// A data state as one explicit, translated panel (never sample data).
export function DataState({ status, testId, children }: { status: DataStatus | "unconfigured"; testId?: string; children?: ReactNode }) {
  const { t } = useTranslation();
  return (
    <div className="flex h-full min-h-[12rem] flex-col items-center justify-center gap-2 p-6 text-center text-sm text-slate-400" data-testid={testId ?? "data-state"} data-status={status}>
      <span className={cn("font-medium", status === "error" || status === "unavailable" ? "text-state-critical" : status === "stale" ? "text-state-stale" : "text-slate-300")}>{t(`live.status.${status}`)}</span>
      {children}
    </div>
  );
}

function Counts({ label, c, testId }: { label: string; c: HealthCounts; testId: string }) {
  const { t } = useTranslation();
  return (
    <span className="text-[clamp(11px,0.75vw,18px)] text-slate-400" data-testid={testId} data-normal={c.normal} data-degraded={c.degraded} data-critical={c.critical} data-unknown={c.unknown}>
      {label} <span className="text-state-normal" title={t("status.normal")}>{c.normal}</span>
      {" / "}
      <span className="text-state-degraded" title={t("status.degraded")}>{c.degraded}</span>
      {" / "}
      <span className="text-state-critical" title={t("status.critical")}>{c.critical}</span>
      {" / "}
      <span className="text-slate-400" title={t("status.unknown")}>{c.unknown}</span>
    </span>
  );
}

export interface PreviewStage {
  layoutId: string;
  groups: number[][];
}

export function TournamentScreen({ ws, kiosk, actions, preview }: { ws?: string; kiosk?: boolean; actions?: ReactNode; preview?: PreviewStage }) {
  const { t, i18n } = useTranslation();
  const time = useTime();
  const now = useNow();
  const stage = useStage(preview ? undefined : ws);
  const live = useLive(preview ? undefined : ws);
  const trend = useTrend(preview ? undefined : ws, "15m");
  const narrow = useNarrow();

  const layoutId = preview ? preview.layoutId : (stage.data?.stage_layout ?? null);
  const layout = findLayout(layoutId);
  const rows = layout ? rowsForLayout(layout, preview ? preview.groups : stage.data?.stage_groups) : [];
  const tour = domainView<TournamentProjection>(live, "tournament", now);
  const players = kiosk ? undefined : domainView<{ teams?: { team: number; seats: { seat: number; status: string; entries: { address?: string; status: string }[] }[] }[] }>(live, "players", now);
  const eventWAN = domainView<EventWAN>(live, "event_wan", now);

  const data = useMemo(() => {
    const map = new Map<number, SeatData[]>();
    if (!layout) return { map, t: [] as number[] };
    const proj = new Map<string, { status: string; latency_level: string; rtt_ms: number | null }>();
    for (const tm of tour.body?.teams ?? []) for (const s of tm.seats) proj.set(`${tm.team}-${s.seat}`, s);
    const addr = new Map<string, string>();
    for (const tm of players?.body?.teams ?? [])
      for (const s of tm.seats) {
        const e = s.entries.find((x) => x.status === s.status && x.address) ?? s.entries.find((x) => x.address);
        if (e?.address) addr.set(`${tm.team}-${s.seat}`, e.address);
      }
    const ts = trend.data?.seats ?? [];
    const byKey = new Map(ts.map((s) => [`${s.team}-${s.seat}`, s]));
    const step = Math.max(1, trend.data?.step_seconds ?? 5);
    const g = grid(ts, step);
    const end = trend.data ? Date.parse(trend.data.end) / 1000 : 0;
    // Stale projection: shown as last known, but no seat counts as healthy.
    const stale = tour.status !== "valid";
    for (const team of layout.groups.flat()) {
      const list: SeatData[] = [];
      for (let seat = 1; seat <= layout.teamSize; seat++) {
        const k = `${team}-${seat}`;
        const p = proj.get(k);
        const tr = byKey.get(k);
        const h = seatHealth(p?.status, p?.latency_level);
        list.push({
          team,
          seat,
          status: p?.status,
          health: !p ? "unknown" : stale && h === "normal" ? "unknown" : h,
          rtt: p?.rtt_ms ?? null,
          loss: lossLastMinute(tr, end),
          values: g.at.get(k) ?? new Array(g.t.length).fill(null),
          trend: tr?.status ?? "none",
          address: addr.get(k),
        });
      }
      map.set(team, list);
    }
    return { map, t: g.t };
  }, [layout, tour.body, tour.status, players?.body, trend.data]);

  const seatCounts = countHealth([...data.map.values()].flat().map((d) => d.health));
  const infraCounts: HealthCounts = { normal: stage.data?.infra_up ?? 0, degraded: 0, critical: stage.data?.infra_down ?? 0, unknown: stage.data?.infra_unknown ?? 0, unconfigured: 0 };
  const clock = new Date(time.now * 1000).toLocaleTimeString(i18n.language, { hour12: false });

  const stageStatus = preview ? "valid" : statusOf(stage);
  if (!preview && stageStatus !== "valid") return <DataState status={stageStatus} testId="tournament-state" />;
  if (!layout) {
    return (
      <div className="flex h-full min-h-0 flex-col" data-testid="tournament-screen" data-layout="" data-kiosk={kiosk ? "true" : "false"}>
        {actions ? <div className="flex justify-end p-1.5">{actions}</div> : null}
        <DataState status="unconfigured" testId="tournament-unconfigured">
          <span className="text-xs">{t("live.stage.unconfiguredHint")}</span>
        </DataState>
      </div>
    );
  }
  // The seat runtime has another stage than the event (D-R03 blocks this at
  // Apply; seen only while a change is being applied).
  const mismatch = !preview && tour.body && tour.body.layout !== layout.id;
  return (
    <div className="flex h-full min-h-0 flex-col gap-1 p-1.5" data-testid="tournament-screen" data-layout={layout.id} data-kiosk={kiosk ? "true" : "false"} data-seats={tour.status} data-trend={statusOf(trend)}>
      <header className="flex flex-wrap items-center gap-x-4 gap-y-1 rounded-md border border-bg-3 bg-bg-1 px-3 py-1">
        <h1 className="text-[clamp(14px,1.1vw,30px)] font-semibold text-slate-100" data-testid="screen-title">
          {t(`proto.layouts.${layout.id}` as "proto.layouts.match-5v5")}
        </h1>
        {preview ? (
          <span className="rounded border border-sky-500/50 px-1.5 text-xs text-sky-300" data-testid="screen-preview">
            {t("live.stage.preview")}
          </span>
        ) : (
          <>
            <Counts label={t("proto.screen.infraHealth")} c={infraCounts} testId="screen-infra-health" />
            <Counts label={t("proto.screen.playerHealth")} c={seatCounts} testId="screen-player-health" />
          </>
        )}
        <span className="ml-auto inline-flex items-center gap-2">
          {!preview && tour.status !== "valid" ? (
            <span className="rounded border border-state-stale/60 px-1.5 text-[clamp(11px,0.7vw,16px)] text-state-stale" data-testid="screen-seats-status" data-status={tour.status}>
              {t(`live.status.${tour.status}`)}
            </span>
          ) : null}
          {!preview ? <span className="rounded border border-state-normal/50 px-1.5 text-[clamp(11px,0.7vw,16px)] text-state-normal">{t("proto.time.live")}</span> : null}
          <span className="text-[clamp(13px,1vw,26px)] font-semibold tabular-nums text-slate-100" data-testid="screen-clock">
            {clock}
          </span>
          {actions}
        </span>
      </header>
      {mismatch ? (
        <p className="rounded border border-state-degraded/60 px-2 py-0.5 text-xs text-state-degraded" data-testid="screen-stage-mismatch">
          {t("live.stage.mismatch")}
        </p>
      ) : null}
      {!preview && eventWAN.body?.lines?.length ? (
        <div className="grid gap-1" style={{ gridTemplateColumns: `repeat(${narrow ? 1 : eventWAN.body.lines.length}, minmax(0, 1fr))` }} data-testid="screen-traffic" data-status={eventWAN.status} aria-label={t("proto.screen.traffic")}>
          {eventWAN.body.lines.map((l, i) => (
            <WanStrip key={`${i}-${l.name}`} line={l} index={i} />
          ))}
        </div>
      ) : null}
      <div className="grid min-h-0 flex-1 gap-1" style={narrow ? undefined : { gridTemplateRows: `repeat(${rows.length}, minmax(0, 1fr))` }}>
        {rows.map((row, ri) => (
          <div key={ri} className={cn("grid min-h-0 gap-1", narrow && "grid-cols-2")} style={narrow ? undefined : { gridTemplateColumns: `repeat(${row.length}, minmax(0, 1fr))` }} data-testid={`screen-row-${ri}`}>
            {row.map((team) => (
              <Team key={team} team={team} data={data.map.get(team) ?? []} t={data.t} perSeat={layout.kind === "match"} narrow={narrow} kiosk={kiosk || !!preview} ws={ws} />
            ))}
          </div>
        ))}
      </div>
    </div>
  );
}
