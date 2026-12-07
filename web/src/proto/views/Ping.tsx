import { useMemo } from "react";
import { useTranslation } from "react-i18next";
import { cn } from "@/lib/utils";
import { flatten, useHistory, useHistoryMany, windowOf, MAX_TARGETS, type Flat, type HistorySeries } from "@/live/history";
import { dash, pingState, type PingResult, type PingView as PingBody } from "@/live/infra";
import { domainView, useLive, useNow } from "@/live/live";
import { Chart } from "../Chart";
import { fmtDateTime, fmtMs, fmtPct } from "../format";
import { setParam, useHashRoute, useTime } from "../time";
import { Panel, StatePill } from "../ui";
import { DataState } from "./Bigscreen";
import { pingCSVHref } from "@/live/wanHistory";

// D2 Ping on the real ping domain and Ping history: V1 fixed groups and
// the V1 responsive wall (5 / 4 / 3 / 2 / 1 columns), current reading per
// target with its RTT + loss history (real timestamps, LIVE / HISTORY from
// the global time context), multi-target compare (at most 4, V1
// maxCompared and the server bound), Custom Ping DNS generations. Missing,
// lost, unknown and a true zero are distinct readings.

export const MAX_COMPARE = MAX_TARGETS;
const COLORS = ["#38BDF8", "#F472B6", "#A3E635", "#FBBF24"];

// V1 group order and their label keys; players belong to the tournament.
const GROUPS: [string, string][] = [
  ["core", "Core"],
  ["firewall_vip", "FW"],
  ["firewall_unit", "FWUnit"],
  ["isp", "ISP"],
  ["stage", "Stage"],
  ["distribution", "Dist"],
  ["server", "Server"],
  ["ap_icmp", "AP"],
  ["custom", "Custom"],
];
const label = (g: string) => GROUPS.find(([c]) => c === g)?.[1] ?? "Custom";

export type Reading = "ok" | "lost" | "missing" | "unknown";

function reading(p: PingResult): Reading {
  if (p.state === "unknown") return "unknown";
  if (p.state === "stale" || p.state === "expired" || !p.sample_at) return "missing";
  if (p.state === "down") return "lost";
  return "ok";
}

export function flatStats(f: Flat) {
  const r = f.rtt.filter((x): x is number => x !== null);
  const l = f.loss.filter((x): x is number => x !== null);
  const sorted = [...r].sort((a, b) => a - b);
  return {
    avg: r.length ? r.reduce((a, b) => a + b, 0) / r.length : null,
    p95: sorted.length ? (sorted[Math.min(sorted.length - 1, Math.floor(sorted.length * 0.95))] ?? null) : null,
    max: sorted.length ? (sorted[sorted.length - 1] ?? null) : null,
    // loss over answered or lost probes; no probes → no value (not 0%).
    loss: l.length ? (l.reduce((a, b) => a + b, 0) / l.length) * 100 : null,
    samples: l.length,
    missing: f.loss.length - l.length,
  };
}

function Card({ p, hist, range, selected, onToggle, disabled }: { p: PingResult; hist?: HistorySeries; range?: [number, number]; selected: boolean; onToggle: () => void; disabled: boolean }) {
  const { t } = useTranslation();
  const r = reading(p);
  const state = pingState(p.state);
  const f = useMemo(() => flatten(hist), [hist]);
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
      data-state={state}
    >
      <div className="flex items-start justify-between gap-1">
        <div className="min-w-0">
          <div className="truncate text-[13px] font-semibold text-slate-100">{p.name}</div>
          <div className="truncate text-[11px] tabular-nums text-slate-500">{dash(p.address)}</div>
        </div>
        <StatePill state={state} hideText />
      </div>
      <div className="mt-1 flex flex-wrap items-baseline gap-x-3 text-xs tabular-nums">
        <span className="text-base font-semibold text-slate-100" data-testid={`ping-card-${p.id}-rtt`}>
          {r === "ok" ? fmtMs(p.rtt_ms) : t(`proto.ping.reading.${r}`)}
        </span>
        <span className="text-slate-400">
          {t("proto.ping.loss")} {fmtPct(p.loss === null ? null : p.loss * 100, 1)}
        </span>
      </div>
      <Chart
        t={f.t}
        range={range}
        unit="ms"
        compact
        height={46}
        series={[
          { label: t("proto.ping.rtt"), color: "#38BDF8", values: f.rtt },
          { label: t("proto.ping.loss"), color: "#EF4444", values: f.loss.map((x) => (x !== null && x > 0 ? x : null)), bars: true },
        ]}
      />
    </button>
  );
}

function Compare({ ws, targets }: { ws?: string; targets: PingResult[] }) {
  const { t } = useTranslation();
  const time = useTime();
  const keys = targets.map((p) => p.key);
  const hist = useHistory(ws, keys, time.from, time.to, time.range.mode === "live");
  const all = useMemo(() => targets.map((p) => ({ p, f: flatten(hist.data?.series.find((s) => s.key === p.key)) })), [targets, hist.data]);
  if (!targets.length) {
    return (
      <Panel title={t("proto.ping.compare")} testId="ping-compare">
        <p className="text-xs text-slate-400">{t("proto.ping.compareHint", { max: MAX_COMPARE })}</p>
      </Panel>
    );
  }
  // One time axis: the union of every target's real timestamps.
  const tt = [...new Set(all.flatMap(({ f }) => f.t))].sort((a, b) => a - b);
  const on = (f: Flat, v: (number | null)[]) => {
    const m = new Map(f.t.map((x, i) => [x, v[i] ?? null]));
    return tt.map((x) => m.get(x) ?? null);
  };
  return (
    <Panel
      testId="ping-compare"
      title={t("proto.ping.compare")}
      extra={
        <>
          <span>{t(time.range.mode === "live" ? "proto.ping.modeLive" : "proto.ping.modeHistory")}</span>
          {ws ? (
            <a className="rounded border border-bg-3 px-1.5 py-0.5 text-slate-300" href={pingCSVHref(ws, keys, time.range, time.now)} download data-testid="ping-export-csv">
              {t("proto.ping.exportCsv")}
            </a>
          ) : null}
          <button type="button" className="rounded border border-bg-3 px-1.5 py-0.5 text-slate-300" onClick={() => setParam("sel", undefined)} data-testid="ping-compare-clear">
            {t("proto.ping.clear")}
          </button>
        </>
      }
    >
      {!hist.data ? (
        <DataState status={hist.isLoading ? "loading" : hist.error ? "error" : "loading"} testId="ping-compare-state" />
      ) : (
        <>
          <div className="grid grid-cols-1 gap-2 xl:grid-cols-2">
            <div className="min-w-0">
              <h3 className="mb-1 text-xs text-slate-400">{t("proto.ping.rttTrend")}</h3>
              <Chart testId="ping-compare-rtt" t={tt} range={windowOf(hist.data)} unit="ms" height={190} series={all.map(({ p, f }, i) => ({ label: p.name, color: COLORS[i] ?? "#94A3B8", values: on(f, f.rtt) }))} />
            </div>
            <div className="min-w-0">
              <h3 className="mb-1 text-xs text-slate-400">{t("proto.ping.lossPulses")}</h3>
              <Chart
                testId="ping-compare-loss"
                t={tt}
                range={windowOf(hist.data)}
                unit="ratio"
                height={190}
                series={all.map(({ p, f }, i) => ({ label: `${p.name} ${t("proto.ping.loss")}`, color: COLORS[i] ?? "#94A3B8", values: on(f, f.loss), bars: true }))}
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
                  <th className="text-right font-normal">{t("proto.ping.samples")}</th>
                  <th className="text-right font-normal">{t("proto.ping.missing")}</th>
                </tr>
              </thead>
              <tbody>
                {all.map(({ p, f }, i) => {
                  const st = flatStats(f);
                  return (
                    <tr key={p.key} className="border-t border-bg-3">
                      <td className="py-1">
                        <span className="mr-1 inline-block h-2 w-2 rounded-full" style={{ background: COLORS[i] }} aria-hidden />
                        {p.name}
                      </td>
                      <td className="text-right">{fmtMs(st.avg)}</td>
                      <td className="text-right">{fmtMs(st.p95)}</td>
                      <td className="text-right">{fmtMs(st.max)}</td>
                      <td className="text-right">{fmtPct(st.loss, 2)}</td>
                      <td className="text-right">{st.samples}</td>
                      <td className="text-right">{st.missing}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </>
      )}
    </Panel>
  );
}

interface CustomRow {
  id: string;
  name: string;
  group: string;
  kind: string;
  address: string;
  dns_status?: string;
  dns_error?: string;
  resolved_ips?: string[];
  probe_ip?: string;
  generation?: number;
  activated_at?: string | null;
  expires_at?: string | null;
}

function CustomDns({ rows, enabled }: { rows: CustomRow[]; enabled: boolean }) {
  const { t, i18n } = useTranslation();
  const at = (s?: string | null) => (s ? fmtDateTime(Date.parse(s) / 1000, i18n.language) : "—");
  return (
    <Panel title={t("proto.ping.custom")} testId="ping-custom" extra={<span>{t("proto.ping.customNote")}</span>} state={enabled ? undefined : "unconfigured"}>
      {!enabled || !rows.length ? (
        <p className="text-xs text-slate-400" data-testid="ping-custom-empty">
          {t(enabled ? "proto.ping.customNone" : "proto.ping.customOff")}
        </p>
      ) : (
        <ul className="space-y-2">
          {rows.map((c) => (
            <li key={c.id} className="rounded bg-bg-2 p-2 text-xs" data-testid={`custom-${c.id}`}>
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-medium text-slate-100">{c.name}</span>
                <span className="text-slate-400">{c.group}</span>
                <span className="tabular-nums text-slate-400">{dash(c.address)}</span>
                {c.dns_status ? <span className="font-mono text-[11px] text-slate-500">{c.dns_status}</span> : null}
              </div>
              {c.kind === "dns" ? (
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
                    <tr className="text-slate-100">
                      <td>{c.generation ? `#${c.generation}` : "—"}</td>
                      <td>{dash(c.probe_ip ?? c.resolved_ips?.join(", "))}</td>
                      <td>{at(c.activated_at)}</td>
                      <td>{c.expires_at ? at(c.expires_at) : t("proto.ping.current")}</td>
                    </tr>
                  </tbody>
                </table>
              ) : null}
              {c.dns_error ? <p className="mt-1 font-mono text-[11px] text-state-degraded">{c.dns_error}</p> : null}
            </li>
          ))}
        </ul>
      )}
      <p className="mt-2 text-[11px] text-slate-500">{t("proto.ping.generationNote")}</p>
    </Panel>
  );
}

export function PingView({ ws, screen }: { ws?: string; screen?: boolean }) {
  const { t } = useTranslation();
  const now = useNow();
  const time = useTime();
  const live = useLive(ws);
  const view = domainView<PingBody & { custom?: CustomRow[] | null }>(live, "ping", now);
  const { params } = useHashRoute();
  const group = params.get("group") ?? "";
  const selected = (params.get("sel") ?? "").split(",").filter(Boolean);
  const targets = (view.body?.targets ?? []).filter((p) => p.group !== "player");
  const groups = GROUPS.map(([g]) => g).filter((g) => targets.some((p) => p.group === g));
  const visible = targets.filter((p) => !group || p.group === group);
  const hist = useHistoryMany(ws, visible.map((p) => p.key), time.from, time.to, time.range.mode === "live");
  const toggle = (key: string) => {
    const next = selected.includes(key) ? selected.filter((x) => x !== key) : [...selected, key].slice(0, MAX_COMPARE);
    setParam("sel", next.join(","));
  };
  if (!view.body)
    return (
      <div className={cn("grid gap-2", screen ? "p-2" : "")} data-testid="view-ping">
        <DataState status={view.status} testId="ping-state" />
      </div>
    );
  return (
    <div className={cn("grid gap-2", screen ? "p-2" : "")} data-testid="view-ping" data-status={view.status}>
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
              data-testid={`ping-group-${g ? label(g) : "all"}`}
            >
              {g ? t(`proto.ping.group.${label(g)}` as "proto.ping.group.Core") : t("proto.ping.all")}
            </button>
          ))}
          {view.status === "stale" ? (
            <span className="ml-auto">
              <StatePill state="stale" />
            </span>
          ) : null}
        </div>
      ) : null}
      {targets.length === 0 ? (
        <p className="text-xs text-slate-400" data-testid="ping-empty">
          {t("proto.ping.noTargets")}
        </p>
      ) : null}
      {hist.failed ? (
        <p className="text-[11px] text-slate-500" data-testid="ping-history-unavailable">
          {t("proto.ping.historyUnavailable")}
        </p>
      ) : null}
      {(group ? [group] : groups).map((g) => (
        <section key={g} aria-label={t(`proto.ping.group.${label(g)}` as "proto.ping.group.Core")} data-testid={`ping-section-${label(g)}`}>
          <h2 className="mb-1 text-xs font-semibold uppercase tracking-wide text-slate-400">{t(`proto.ping.group.${label(g)}` as "proto.ping.group.Core")}</h2>
          <div className="ping-wall grid gap-2">
            {visible
              .filter((p) => p.group === g)
              .map((p) => (
                <Card key={p.key} p={p} hist={hist.byKey.get(p.key)} range={hist.window} selected={selected.includes(p.key)} disabled={selected.length >= MAX_COMPARE} onToggle={() => toggle(p.key)} />
              ))}
          </div>
        </section>
      ))}
      {!screen ? (
        <div className="grid grid-cols-1 gap-2 2xl:grid-cols-[minmax(0,2fr)_minmax(0,1fr)]">
          <Compare ws={ws} targets={selected.map((k) => targets.find((p) => p.key === k)).filter((p): p is PingResult => !!p)} />
          <CustomDns rows={view.body.custom ?? []} enabled={view.body.custom_enabled} />
        </div>
      ) : null}
    </div>
  );
}
