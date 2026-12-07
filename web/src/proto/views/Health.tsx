import { useTranslation } from "react-i18next";
import { domainView, useLive, useNow } from "@/live/live";
import type { State } from "@/live/state";
import { fmtBytes, fmtMs, fmtPct, fmtTime } from "../format";
import { Panel, StatePill } from "../ui";
import { DataState } from "./Bigscreen";

// D5 System Health on the real system_health domain (B3-9): every value
// is read from the process; a metric V2 does not measure is "N/A" with
// its reason, never filled in. Latency kinds stay separate (never summed).

interface Latency {
  source_lag_ms: number | null;
  compute_ms: number | null;
  publication_age_ms: number | null;
  expired: boolean;
  available: boolean;
}

interface RouteStats {
  requests: number;
  p95_ms: number | null;
}

export interface HealthBody {
  computed_at: string;
  domains: Record<string, Latency>;
  delivery?: { open: number; last_delivery_ms: number | null; max_delivery_ms: number | null } | null;
  components: {
    http_api?: { routes?: Record<string, RouteStats> };
    snmp_collection?: { targets?: number };
    prometheus_query?: Record<string, number>;
    sqlite?: { wal?: { wal_bytes?: number; level?: string }; writes?: { failed?: number } };
  };
  capabilities: Record<string, unknown>;
  component_states: Record<string, { state: string; reason?: string }>;
  process: { rss_bytes: number | null; cpu_percent: number | null };
}

type Unit = "ms" | "s" | "pct" | "count" | "bytes";
export interface HealthMetric {
  id: string;
  value: number | null;
  unit: Unit;
  state: State;
}

const compState = (s?: string): State =>
  s === "ok" ? "normal" : s === "degraded" ? "degraded" : s === "stale" ? "stale" : s === "disabled" ? "unconfigured" : "unknown";

// A missing or non-finite value is "no sample" (unknown), never zero.
function measured(id: string, v: number | null | undefined, unit: Unit, state: State = "normal"): HealthMetric {
  const ok = typeof v === "number" && Number.isFinite(v);
  return { id, value: ok ? v : null, unit, state: ok ? state : "unknown" };
}

export function healthMetrics(b: HealthBody): HealthMetric[] {
  const routes = Object.entries(b.components.http_api?.routes ?? {});
  const isLive = (k: string) => k.startsWith("GET ") && k.endsWith("/live");
  const p95s = routes.filter(([k, r]) => !isLive(k) && !k.endsWith("/stream") && typeof r.p95_ms === "number").map(([, r]) => r.p95_ms as number);
  const liveRoute = routes.find(([k]) => isLive(k))?.[1];
  const ping = b.domains.ping;
  const infra = b.domains.infra;
  const prom = b.components.prometheus_query;
  const rejected = prom ? (prom.capacity_rejected ?? 0) + (prom.admission_rejected ?? 0) : 0;
  const failed = b.components.sqlite?.writes?.failed;
  const sec = (ms: number | null | undefined) => (typeof ms === "number" ? ms / 1000 : null);
  const lagState = (l?: Latency): State => (!l?.available ? "unknown" : l.expired ? "stale" : "normal");
  return [
    measured("apiP95", p95s.length ? Math.max(...p95s) : null, "ms"),
    measured("snapshotP95", liveRoute?.p95_ms, "ms"),
    measured("sampleAge", sec(ping?.source_lag_ms), "s", lagState(ping)),
    measured("collectLag", sec(infra?.source_lag_ms), "s", lagState(infra)),
    measured("snmp", b.components.snmp_collection?.targets, "count"),
    measured("prometheus", prom?.prometheus_requests, "count", rejected > 0 ? "degraded" : "normal"),
    measured("sse", b.delivery?.open, "count"),
    measured("walBytes", b.components.sqlite?.wal?.wal_bytes, "bytes", compState(b.component_states.sqlite?.state)),
    measured("writesFailed", failed, "count", failed ? "degraded" : "normal"),
    measured("cpu", b.process.cpu_percent, "pct"),
    measured("mem", b.process.rss_bytes, "bytes"),
    // Not measured by V2 (disk) or out of scope (AP auto-publish stays off,
    // Syslog is V2.1): N/A with the reason, never a value.
    { id: "disk", value: null, unit: "pct", state: "unconfigured" },
    { id: "apPing", value: null, unit: "count", state: "unconfigured" },
    { id: "syslog", value: null, unit: "count", state: "unconfigured" },
  ];
}

function show(m: HealthMetric): string | null {
  if (m.value === null) return null;
  switch (m.unit) {
    case "ms":
      return fmtMs(m.value);
    case "s":
      return `${m.value.toFixed(1)} s`;
    case "pct":
      return fmtPct(m.value, 0);
    case "bytes":
      return fmtBytes(m.value);
    default:
      return String(m.value);
  }
}

export function HealthView({ ws }: { ws?: string }) {
  const { t, i18n } = useTranslation();
  const now = useNow();
  const live = useLive(ws);
  const view = domainView<HealthBody>(live, "system_health", now);
  const b = view.body;
  if (!b)
    return (
      <div className="grid gap-2" data-testid="view-health">
        <h1 className="text-sm font-semibold text-slate-100">{t("proto.nav.health")}</h1>
        <DataState status={view.status} testId="health-state" />
      </div>
    );
  const metrics = healthMetrics(b);
  const comps = Object.entries(b.component_states).sort(([a], [c]) => a.localeCompare(c));
  const reasons = comps.filter(([, c]) => c.state !== "ok" && c.state !== "disabled");
  return (
    <div className="grid grid-cols-1 gap-2" data-testid="view-health" data-status={view.status}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h1 className="text-sm font-semibold text-slate-100">{t("proto.nav.health")}</h1>
        <span className="flex items-center gap-2 text-xs text-slate-400" data-testid="health-computed">
          {view.status === "stale" ? <StatePill state="stale" /> : null}
          {t("proto.health.computedAt", { time: fmtTime(Date.parse(b.computed_at) / 1000, i18n.language) })}
        </span>
      </div>
      <div className="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-4 2xl:grid-cols-7">
        {metrics.map((m) => {
          const v = show(m);
          return (
            <section key={m.id} className="min-w-0 rounded-md border border-bg-3 bg-bg-1 p-2.5" data-testid={`health-${m.id}`} data-state={m.state}>
              <div className="flex items-start justify-between gap-1">
                <h2 className="min-w-0 text-xs text-slate-400">{t(`proto.health.metric.${m.id}` as "proto.health.metric.apiP95")}</h2>
                <StatePill state={m.state} hideText />
              </div>
              <div className="mt-1 text-lg font-semibold tabular-nums text-slate-100">{v ?? t("proto.common.na")}</div>
              <p className="text-[11px] text-slate-500">
                {v === null && m.state !== "unconfigured" ? t("proto.health.noSample") : t(`proto.health.hint.${m.id}` as "proto.health.hint.apiP95")}
              </p>
            </section>
          );
        })}
      </div>
      <div className="grid grid-cols-1 gap-2 xl:grid-cols-2">
        <Panel title={t("proto.health.components")} testId="health-components">
          <ul className="grid grid-cols-1 gap-1 text-xs sm:grid-cols-2">
            {comps.map(([id, c]) => (
              <li key={id} className="flex items-center justify-between gap-2" data-testid={`health-comp-${id}`} data-state={c.state}>
                <span className="font-mono text-slate-300">{id}</span>
                <span className="flex items-center gap-1">
                  <StatePill state={compState(c.state)} />
                  {c.reason ? <span className="font-mono text-[11px] text-slate-500">{c.reason}</span> : null}
                </span>
              </li>
            ))}
          </ul>
        </Panel>
        <Panel title={t("proto.health.latency")} testId="health-latency">
          <table className="w-full text-xs tabular-nums">
            <thead className="text-slate-400">
              <tr>
                <th className="text-left font-normal">{t("proto.health.domain")}</th>
                <th className="text-right font-normal">{t("proto.health.sourceLag")}</th>
                <th className="text-right font-normal">{t("proto.health.compute")}</th>
                <th className="text-right font-normal">{t("proto.health.pubAge")}</th>
              </tr>
            </thead>
            <tbody className="text-slate-200">
              {Object.entries(b.domains)
                .sort(([a], [c]) => a.localeCompare(c))
                .map(([id, l]) => (
                  <tr key={id} data-testid={`health-domain-${id}`}>
                    <td className="font-mono">{id}</td>
                    <td className="text-right">{fmtMs(l.source_lag_ms)}</td>
                    <td className="text-right">{fmtMs(l.compute_ms)}</td>
                    <td className="text-right">{fmtMs(l.publication_age_ms)}</td>
                  </tr>
                ))}
            </tbody>
          </table>
        </Panel>
      </div>
      <Panel title={t("proto.health.reasons")} testId="health-reasons">
        {reasons.length ? (
          <ul className="space-y-1 text-xs">
            {reasons.map(([id, c]) => {
              const s = compState(c.state);
              return (
                <li key={id} className="flex flex-wrap items-center gap-2">
                  <StatePill state={s} />
                  <span className="font-mono text-slate-200">{id}</span>
                  <span className="text-slate-400">{t(`proto.health.reason.${s === "degraded" || s === "stale" ? s : "unknown"}` as "proto.health.reason.critical")}</span>
                </li>
              );
            })}
          </ul>
        ) : (
          <p className="text-xs text-slate-400">{t("proto.health.allNormal")}</p>
        )}
      </Panel>
    </div>
  );
}
