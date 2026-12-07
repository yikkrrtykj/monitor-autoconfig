import { type ReactNode, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { cn } from "@/lib/utils";
import { Chart } from "../Chart";
import { useFixture } from "../data";
import { LAYOUTS, pingSeries, seats, teamName, wanSeries, type Layout, type Line, type Seat, type State } from "../fixtures";
import { fmtBps, fmtMs, fmtPct, last } from "../format";
import { useTime } from "../time";
import { SampleBadge, StatePill, stateText } from "../ui";
import { infraStates } from "./Infra";

// D-P03 tournament big screen: V1 layout ids, team order and seat mapping;
// every seat keeps its Ping trend; anomalies are highlighted in place (the
// order never changes); infrastructure and player health are counted
// separately. The screen fills the viewport height: chart heights follow
// the space available instead of shrinking fonts. Read only, LIVE only.
// Like V1, every seat shows its address and (outside Kiosk) opens the
// latency analysis for that team/seat. WAN traffic is shown; switch Ping
// and uptime are not (Owner: they belong to the Infra overview).

const SEAT_COLORS = ["#38BDF8", "#F472B6", "#A3E635", "#FBBF24", "#C084FC"];

export function layoutById(id: string | null): Layout {
  return LAYOUTS.find((l) => l.id === id) ?? (LAYOUTS[2] as Layout);
}

// The configured team order (bigscreen.stage_groups) is used only when it
// is this layout's rows with the teams permuted; otherwise the physical
// default order (the backend pre-flight refuses anything else).
export function rowsFor(layout: Layout, groups?: number[][] | null): number[][] {
  if (!groups || groups.length !== layout.groups.length) return layout.groups;
  const want = new Set(layout.groups.flat());
  for (const [i, r] of groups.entries()) {
    if (r.length !== layout.groups[i]?.length) return layout.groups;
    for (const t of r) {
      if (!want.delete(t)) return layout.groups;
    }
  }
  return groups;
}

function seatState(loss: number | null, rtt: number | null, failed?: boolean): State {
  if (failed) return "unknown";
  if (loss === null) return "stale";
  if (loss >= 10 || (rtt !== null && rtt >= 80)) return "critical";
  if (loss >= 2 || (rtt !== null && rtt >= 40)) return "degraded";
  return "normal";
}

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

interface SeatData {
  seat: Seat;
  t: number[];
  rtt: (number | null)[];
  loss: number | null;
  cur: number | null;
  state: State;
  failed?: boolean;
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

function latencyHref(seat: Seat, layoutId: string, scenario: string): string {
  const q = new URLSearchParams({ team: String(seat.team), seat: String(seat.seat), layout: layoutId, ip: seat.address });
  if (scenario !== "normal") q.set("scenario", scenario);
  return `#/diag?${q.toString()}`;
}

function Team({ team, data, perSeat, narrow, layoutId, kiosk }: { team: number; data: SeatData[]; perSeat: boolean; narrow?: boolean; layoutId: string; kiosk?: boolean }) {
  const { t } = useTranslation();
  const f = useFixture();
  const [chartBox, h] = useHeight<HTMLDivElement>();
  const worst = data.some((d) => d.state === "critical") ? "critical" : data.some((d) => d.state === "degraded") ? "degraded" : "normal";
  const chartH = Math.max(48, h - 4);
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
          const label = t("proto.screen.openLatency", { player: d.seat.player, ip: d.seat.address });
          const cells = (
            <>
              <span className="h-2 w-2 rounded-full" style={{ background: SEAT_COLORS[i] }} aria-hidden />
              <span className="text-slate-500" aria-label={t("proto.screen.seat", { seat: d.seat.seat })}>
                {d.seat.seat}
              </span>
              <span className="truncate leading-tight text-slate-200">{d.seat.player}</span>
              <span className={cn("text-right font-semibold", stateText[d.state])}>{d.seat.bound ? (d.cur === null ? t("proto.ping.reading.lost") : fmtMs(d.cur)) : t("proto.screen.unbound")}</span>
              <span className="w-[3.6em] text-right text-slate-400">{fmtPct(d.loss, 0)}</span>
              {/* Address on its own row across name, RTT and loss: never squeezed by a wide RTT. */}
              <span className="col-span-3 col-start-3 truncate text-[0.82em] leading-tight text-slate-500" data-testid={`seat-${team}-${d.seat.seat}-ip`}>
                {d.seat.address}
              </span>
            </>
          );
          const cls = cn(
            "grid grid-cols-[auto_auto_minmax(0,1fr)_auto_auto] items-center gap-x-1.5 gap-y-0 rounded px-1 text-[clamp(11px,0.72vw,18px)] tabular-nums",
            d.state === "critical" ? "bg-state-critical/15" : d.state === "degraded" ? "bg-state-degraded/10" : "",
          );
          // Kiosk is read only: no navigation into the operator console.
          return (
            <li key={d.seat.seat} data-testid={`seat-${team}-${d.seat.seat}`} data-state={d.state}>
              {kiosk ? (
                <div className={cls} title={`${d.seat.player} ${d.seat.address}`}>
                  {cells}
                </div>
              ) : (
                <a className={cn(cls, "hover:bg-bg-2 focus-visible:outline focus-visible:outline-1 focus-visible:outline-sky-500")} href={latencyHref(d.seat, layoutId, f.scenario)} title={label} aria-label={label} data-testid={`seat-${team}-${d.seat.seat}-link`}>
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
              <Chart key={d.seat.seat} t={d.t} unit="ms" compact failed={d.failed} height={Math.max(24, Math.floor(chartH / data.length) - 4)} yMax={120} series={[{ label: d.seat.player, color: SEAT_COLORS[i] ?? "#94A3B8", values: d.rtt }]} />
            ))
          ) : (
            <Chart
              testId={`team-${team}-chart`}
              t={data[0]?.t ?? []}
              unit="ms"
              compact
              failed={data[0]?.failed}
              height={chartH}
              yMax={120}
              series={data.map((d, i) => ({ label: d.seat.player, color: SEAT_COLORS[i] ?? "#94A3B8", values: d.rtt }))}
            />
          )
        ) : null}
      </div>
    </section>
  );
}

function WanStrip({ line }: { line: Line }) {
  const { t } = useTranslation();
  const f = useFixture();
  const time = useTime();
  const rx = useMemo(() => wanSeries(f, line, "rx", time.from, time.to), [f, line, time.from, time.to]);
  const tx = useMemo(() => wanSeries(f, line, "tx", time.from, time.to), [f, line, time.from, time.to]);
  return (
    <div className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)] items-center gap-x-2 rounded-md border border-bg-3 bg-bg-1 px-2 py-0.5" data-testid={`screen-wan-${line.id}`}>
      <div className="text-[clamp(11px,0.72vw,18px)] tabular-nums">
        <div className="font-semibold text-slate-100">
          {line.name} <span className="font-normal text-slate-400">{line.isp}</span>
        </div>
        <div className="text-slate-300">
          <span className="text-sky-400">{t("proto.infra.rx")}</span> {fmtBps(last(rx.v))} <span className="text-pink-400">{t("proto.infra.tx")}</span> {fmtBps(last(tx.v))}
        </div>
      </div>
      <Chart t={rx.t} unit="bps" compact failed={rx.failed} height={34} series={[{ label: t("proto.infra.rx"), color: "#38BDF8", values: rx.v }, { label: t("proto.infra.tx"), color: "#F472B6", values: tx.v }]} />
    </div>
  );
}

export function TournamentScreen({ layoutId, groups, kiosk, actions }: { layoutId: string | null; groups?: number[][] | null; kiosk?: boolean; actions?: ReactNode }) {
  const { t, i18n } = useTranslation();
  const f = useFixture();
  const time = useTime();
  const layout = layoutById(layoutId);
  const rows = rowsFor(layout, groups);
  const all = useMemo(() => seats(f, layout), [f, layout]);
  const data = useMemo(() => {
    const map = new Map<number, SeatData[]>();
    for (const s of all) {
      const ps = pingSeries(f, `seat:${s.team}:${s.seat}`, 7 + (s.seat % 3), time.from, time.to, s.bad);
      const l = ps.loss.slice(-60).filter((x): x is number => x !== null);
      const loss = l.length ? (l.reduce((a, b) => a + b, 0) / l.length) * 100 : null;
      const cur = ps.rtt[ps.rtt.length - 1] ?? null;
      const d: SeatData = { seat: s, t: ps.t, rtt: ps.rtt, loss, cur, state: s.bound ? seatState(loss, cur, ps.failed) : "unconfigured", failed: ps.failed };
      map.set(s.team, [...(map.get(s.team) ?? []), d]);
    }
    return map;
  }, [all, f, time.from, time.to]);
  const seatStates = [...data.values()].flat().map((d) => d.state);
  const infra = infraStates(f);
  const count = (xs: State[], s: State) => xs.filter((x) => x === s).length;
  const narrow = useNarrow();
  const clock = new Date(time.now * 1000).toLocaleTimeString(i18n.language, { hour12: false });
  return (
    <div className="flex h-full min-h-0 flex-col gap-1 p-1.5" data-testid="tournament-screen" data-layout={layout.id} data-kiosk={kiosk ? "true" : "false"}>
      <header className="flex flex-wrap items-center gap-x-4 gap-y-1 rounded-md border border-bg-3 bg-bg-1 px-3 py-1">
        <h1 className="text-[clamp(14px,1.1vw,30px)] font-semibold text-slate-100" data-testid="screen-title">
          {t(`proto.layouts.${layout.id}` as "proto.layouts.match-5v5")}
        </h1>
        <span className="text-[clamp(11px,0.75vw,18px)] text-slate-400" data-testid="screen-infra-health">
          {t("proto.screen.infraHealth")}{" "}
          <span className="text-state-normal">{count(infra, "normal")}</span>
          {" / "}
          <span className="text-state-degraded">{count(infra, "degraded") + count(infra, "stale")}</span>
          {" / "}
          <span className="text-state-critical">{count(infra, "critical")}</span>
        </span>
        <span className="text-[clamp(11px,0.75vw,18px)] text-slate-400" data-testid="screen-player-health">
          {t("proto.screen.playerHealth")}{" "}
          <span className="text-state-normal">{count(seatStates, "normal")}</span>
          {" / "}
          <span className="text-state-degraded">{count(seatStates, "degraded")}</span>
          {" / "}
          <span className="text-state-critical">{count(seatStates, "critical")}</span>
        </span>
        <span className="ml-auto inline-flex items-center gap-2">
          <SampleBadge />
          <span className="rounded border border-state-normal/50 px-1.5 text-[clamp(11px,0.7vw,16px)] text-state-normal">{t("proto.time.live")}</span>
          <span className="text-[clamp(13px,1vw,26px)] font-semibold tabular-nums text-slate-100" data-testid="screen-clock">
            {clock}
          </span>
          {actions}
        </span>
      </header>
      <div className="grid gap-1" style={{ gridTemplateColumns: `repeat(${narrow ? 1 : f.lines.length}, minmax(0, 1fr))` }} data-testid="screen-traffic" aria-label={t("proto.screen.traffic")}>
        {f.lines.map((l) => (
          <WanStrip key={l.id} line={l} />
        ))}
      </div>
      <div className="grid min-h-0 flex-1 gap-1" style={narrow ? undefined : { gridTemplateRows: `repeat(${rows.length}, minmax(0, 1fr))` }}>
        {rows.map((row, ri) => (
          <div key={ri} className={cn("grid min-h-0 gap-1", narrow && "grid-cols-2")} style={narrow ? undefined : { gridTemplateColumns: `repeat(${row.length}, minmax(0, 1fr))` }} data-testid={`screen-row-${ri}`}>
            {row.map((team) => (
              <Team key={team} team={team} data={data.get(team) ?? []} perSeat={layout.kind === "match"} narrow={narrow} layoutId={layout.id} kiosk={kiosk} />
            ))}
          </div>
        ))}
      </div>
    </div>
  );
}
