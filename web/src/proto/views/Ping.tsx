import { useMemo } from "react";
import { useTranslation } from "react-i18next";
import { cn } from "@/lib/utils";
import { Chart } from "../Chart";
import { useFixture } from "../data";
import { PING_GROUPS, pingSeries, type Fixture, type PingGroup, type PingTarget, type State } from "../fixtures";
import { fmtDateTime, fmtMs, fmtPct } from "../format";
import { setParam, useHashRoute, useTime } from "../time";
import { Panel, SampleBadge, StatePill } from "../ui";

// D-P02 Ping: V1 fixed groups and the V1 responsive wall (5 / 4 / 3 / 2 /
// 1 columns), RTT + loss pulses per target, multi-target compare (at most
// 4, V1 maxCompared), Custom Ping with DNS generations. LIVE / HISTORY
// follow the global time context. Missing, lost, unknown and a true zero
// are distinct readings.

export const MAX_COMPARE = 4;
const COLORS = ["#38BDF8", "#F472B6", "#A3E635", "#FBBF24"];
const BASE: Record<PingGroup, number> = { Core: 0.8, FW: 1.1, "FW Unit": 1.2, ISP: 4.5, Stage: 1.4, Dist: 1.3, Server: 0.9, AP: 3.2, Custom: 18 };

export type Reading = "ok" | "lost" | "missing" | "unknown";

export function series(f: Fixture, p: PingTarget, from: number, to: number) {
  const s = pingSeries(f, p.id, BASE[p.group], from, to, p.group === "AP" && f.scenario === "playerLoss");
  if (f.scenario === "ispFault" && p.group === "ISP" && p.name.startsWith("WAN2")) {
    return { ...s, rtt: s.rtt.map(() => null), v: s.v.map(() => null), loss: s.loss.map(() => 1), jitter: s.jitter.map(() => null) };
  }
  return s;
}

export function stats(s: ReturnType<typeof series>) {
  const r = s.rtt.filter((x): x is number => x !== null);
  const l = s.loss.filter((x): x is number => x !== null);
  const sorted = [...r].sort((a, b) => a - b);
  const p95 = sorted.length ? sorted[Math.min(sorted.length - 1, Math.floor(sorted.length * 0.95))] ?? null : null;
  return {
    avg: r.length ? r.reduce((a, b) => a + b, 0) / r.length : null,
    p95,
    max: sorted.length ? (sorted[sorted.length - 1] ?? null) : null,
    // loss over answered or lost probes; no probes → no value (not 0%).
    loss: l.length ? (l.reduce((a, b) => a + b, 0) / l.length) * 100 : null,
    jitter: (() => {
      const j = s.jitter.filter((x): x is number => x !== null);
      return j.length ? j.reduce((a, b) => a + b, 0) / j.length : null;
    })(),
    samples: l.length,
    missing: s.loss.length - l.length,
  };
}

export function reading(s: ReturnType<typeof series>): Reading {
  if (s.failed) return "unknown";
  const i = s.loss.length - 1;
  if (i < 0) return "missing";
  if (s.loss[i] === null) return "missing";
  if (s.loss[i] === 1) return "lost";
  return "ok";
}

export function readingState(r: Reading, loss: number | null): State {
  if (r === "unknown") return "unknown";
  if (r === "lost") return "critical";
  if (r === "missing") return "stale";
  return loss !== null && loss >= 5 ? "degraded" : "normal";
}

function Card({ p, selected, onToggle, disabled }: { p: PingTarget; selected: boolean; onToggle: () => void; disabled: boolean }) {
  const { t } = useTranslation();
  const f = useFixture();
  const time = useTime();
  const s = useMemo(() => series(f, p, time.from, time.to), [f, p, time.from, time.to]);
  const st = stats(s);
  const r = reading(s);
  const state = readingState(r, st.loss);
  const cur = s.rtt[s.rtt.length - 1] ?? null;
  return (
    <button
      type="button"
      onClick={onToggle}
      disabled={disabled && !selected}
      aria-pressed={selected}
      className={cn(
        "min-w-0 rounded-md border bg-bg-1 p-2 text-left transition-colors hover:bg-bg-2 disabled:cursor-not-allowed disabled:opacity-60",
        selected ? "border-sky-400/80 ring-1 ring-sky-400/50" : state === "critical" ? "border-state-critical/70" : state === "degraded" ? "border-state-degraded/60" : "border-bg-3",
      )}
      data-testid={`ping-card-${p.id}`}
      data-reading={r}
    >
      <div className="flex items-start justify-between gap-1">
        <div className="min-w-0">
          <div className="truncate text-[13px] font-semibold text-slate-100">{p.name}</div>
          <div className="truncate text-[11px] tabular-nums text-slate-500">{p.address}</div>
        </div>
        <StatePill state={state} hideText />
      </div>
      <div className="mt-1 flex flex-wrap items-baseline gap-x-3 text-xs tabular-nums">
        <span className="text-base font-semibold text-slate-100" data-testid={`ping-card-${p.id}-rtt`}>
          {r === "ok" ? fmtMs(cur) : t(`proto.ping.reading.${r}`)}
        </span>
        <span className="text-slate-400">
          {t("proto.ping.loss")} {fmtPct(st.loss, 1)}
        </span>
        <span className="text-slate-400">
          {t("proto.ping.jitter")} {fmtMs(st.jitter)}
        </span>
      </div>
      <Chart
        t={s.t}
        unit="ms"
        compact
        failed={s.failed}
        height={46}
        series={[
          { label: t("proto.ping.rtt"), color: "#38BDF8", values: s.rtt },
          { label: t("proto.ping.loss"), color: "#EF4444", values: s.loss.map((x) => (x === 1 ? 1 : null)), bars: true },
        ]}
      />
    </button>
  );
}

function Compare({ targets }: { targets: PingTarget[] }) {
  const { t } = useTranslation();
  const f = useFixture();
  const time = useTime();
  const all = useMemo(() => targets.map((p) => ({ p, s: series(f, p, time.from, time.to) })), [f, targets, time.from, time.to]);
  if (!all.length) {
    return (
      <Panel title={t("proto.ping.compare")} testId="ping-compare">
        <p className="text-xs text-slate-400">{t("proto.ping.compareHint", { max: MAX_COMPARE })}</p>
      </Panel>
    );
  }
  const tt = all[0]?.s.t ?? [];
  return (
    <Panel
      testId="ping-compare"
      title={t("proto.ping.compare")}
      extra={
        <>
          <span>{t(time.range.mode === "live" ? "proto.ping.modeLive" : "proto.ping.modeHistory")}</span>
          <button type="button" className="rounded border border-bg-3 px-1.5 py-0.5 text-slate-300" onClick={() => setParam("sel", undefined)} data-testid="ping-compare-clear">
            {t("proto.ping.clear")}
          </button>
        </>
      }
    >
      <div className="grid grid-cols-1 gap-2 xl:grid-cols-2">
        <div className="min-w-0">
          <h3 className="mb-1 text-xs text-slate-400">{t("proto.ping.rttTrend")}</h3>
          <Chart testId="ping-compare-rtt" t={tt} unit="ms" height={190} series={all.map(({ p, s }, i) => ({ label: p.name, color: COLORS[i] ?? "#94A3B8", values: s.rtt }))} />
        </div>
        <div className="min-w-0">
          <h3 className="mb-1 text-xs text-slate-400">{t("proto.ping.lossJitter")}</h3>
          <Chart
            testId="ping-compare-loss"
            t={tt}
            unit="ms"
            height={190}
            series={all.flatMap(({ p, s }, i) => [
              { label: `${p.name} ${t("proto.ping.jitter")}`, color: COLORS[i] ?? "#94A3B8", values: s.jitter, dash: true },
              { label: `${p.name} ${t("proto.ping.loss")}`, color: COLORS[i] ?? "#94A3B8", values: s.loss.map((x) => (x === 1 ? 1 : null)), bars: true },
            ])}
          />
        </div>
      </div>
      <div className="mt-2 overflow-x-auto">
        <table className="w-full min-w-[560px] text-xs tabular-nums" data-testid="ping-stats">
          <thead className="text-slate-400">
            <tr>
              <th className="py-1 text-left font-normal">{t("proto.ping.target")}</th>
              <th className="text-right font-normal">{t("proto.ping.avg")}</th>
              <th className="text-right font-normal">{t("proto.ping.p95")}</th>
              <th className="text-right font-normal">{t("proto.ping.max")}</th>
              <th className="text-right font-normal">{t("proto.ping.loss")}</th>
              <th className="text-right font-normal">{t("proto.ping.jitter")}</th>
              <th className="text-right font-normal">{t("proto.ping.samples")}</th>
              <th className="text-right font-normal">{t("proto.ping.missing")}</th>
            </tr>
          </thead>
          <tbody>
            {all.map(({ p, s }, i) => {
              const st = stats(s);
              return (
                <tr key={p.id} className="border-t border-bg-3">
                  <td className="py-1">
                    <span className="mr-1 inline-block h-2 w-2 rounded-full" style={{ background: COLORS[i] }} aria-hidden />
                    {p.name}
                  </td>
                  <td className="text-right">{fmtMs(st.avg)}</td>
                  <td className="text-right">{fmtMs(st.p95)}</td>
                  <td className="text-right">{fmtMs(st.max)}</td>
                  <td className="text-right">{fmtPct(st.loss, 2)}</td>
                  <td className="text-right">{fmtMs(st.jitter)}</td>
                  <td className="text-right">{st.samples}</td>
                  <td className="text-right">{st.missing}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </Panel>
  );
}

function CustomDns() {
  const { t, i18n } = useTranslation();
  const f = useFixture();
  const custom = f.ping.filter((p) => p.group === "Custom");
  return (
    <Panel title={t("proto.ping.custom")} testId="ping-custom" extra={<span>{t("proto.ping.customNote")}</span>}>
      <ul className="space-y-2">
        {custom.map((p) => (
          <li key={p.id} className="rounded bg-bg-2 p-2 text-xs">
            <div className="flex flex-wrap items-center gap-2">
              <span className="font-medium text-slate-100">{p.name}</span>
              <span className="text-slate-400">{p.customGroup}</span>
              <span className="tabular-nums text-slate-400">{p.address}</span>
            </div>
            {p.generations ? (
              <table className="mt-1 w-full tabular-nums" data-testid="dns-generations">
                <thead className="text-slate-500">
                  <tr>
                    <th className="text-left font-normal">{t("proto.ping.generation")}</th>
                    <th className="text-left font-normal">{t("proto.ping.resolved")}</th>
                    <th className="text-left font-normal">{t("proto.ping.since")}</th>
                    <th className="text-left font-normal">{t("proto.ping.until")}</th>
                  </tr>
                </thead>
                <tbody>
                  {p.generations.map((g) => (
                    <tr key={g.generation} className={g.to === null ? "text-slate-100" : "text-slate-400"}>
                      <td>{`#${g.generation}`}</td>
                      <td>{g.ip}</td>
                      <td>{fmtDateTime(g.from, i18n.language)}</td>
                      <td>{g.to === null ? t("proto.ping.current") : fmtDateTime(g.to, i18n.language)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            ) : null}
          </li>
        ))}
      </ul>
      <p className="mt-2 text-[11px] text-slate-500">{t("proto.ping.generationNote")}</p>
    </Panel>
  );
}

export function PingView({ screen }: { screen?: boolean }) {
  const { t } = useTranslation();
  const f = useFixture();
  const { params } = useHashRoute();
  const group = params.get("group") ?? "";
  const selected = (params.get("sel") ?? "").split(",").filter(Boolean);
  const visible = f.ping.filter((p) => !group || p.group === group);
  const groups = PING_GROUPS.filter((g) => f.ping.some((p) => p.group === g));
  const toggle = (id: string) => {
    const next = selected.includes(id) ? selected.filter((x) => x !== id) : [...selected, id].slice(0, MAX_COMPARE);
    setParam("sel", next.join(","));
  };
  return (
    <div className={cn("grid gap-2", screen ? "p-2" : "")} data-testid="view-ping">
      {!screen ? (
        <div className="flex flex-wrap items-center gap-1" role="tablist" aria-label={t("proto.ping.groups")}>
          {["", ...groups].map((g) => (
            <button
              key={g || "all"}
              type="button"
              role="tab"
              aria-selected={group === g}
              className={cn("h-7 rounded px-2 text-xs", group === g ? "bg-bg-3 text-slate-100" : "text-slate-400 hover:bg-bg-2")}
              onClick={() => setParam("group", g || undefined)}
              data-testid={`ping-group-${g || "all"}`}
            >
              {g ? t(`proto.ping.group.${g.replace(" ", "")}` as "proto.ping.group.Core") : t("proto.ping.all")}
            </button>
          ))}
          <span className="ml-auto">
            <SampleBadge />
          </span>
        </div>
      ) : null}
      {(group ? [group as PingGroup] : groups).map((g) => (
        <section key={g} aria-label={t(`proto.ping.group.${g.replace(" ", "")}` as "proto.ping.group.Core")} data-testid={`ping-section-${g.replace(" ", "")}`}>
          <h2 className="mb-1 text-xs font-semibold uppercase tracking-wide text-slate-400">{t(`proto.ping.group.${g.replace(" ", "")}` as "proto.ping.group.Core")}</h2>
          <div className="ping-wall grid gap-2">
            {visible
              .filter((p) => p.group === g)
              .map((p) => (
                <Card key={p.id} p={p} selected={selected.includes(p.id)} disabled={selected.length >= MAX_COMPARE} onToggle={() => toggle(p.id)} />
              ))}
          </div>
        </section>
      ))}
      {!screen ? (
        <div className="grid grid-cols-1 gap-2 2xl:grid-cols-[minmax(0,2fr)_minmax(0,1fr)]">
          <Compare targets={selected.map((id) => f.ping.find((p) => p.id === id)).filter((p): p is PingTarget => !!p)} />
          <CustomDns />
        </div>
      ) : null}
    </div>
  );
}
