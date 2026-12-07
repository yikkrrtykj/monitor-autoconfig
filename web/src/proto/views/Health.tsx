import { useTranslation } from "react-i18next";
import { useFixture } from "../data";
import { health, type HealthMetric } from "../fixtures";
import { fmtBytes, fmtMs, fmtPct } from "../format";
import { Panel, SampleBadge, StatePill } from "../ui";

// D-P06 System Health (B3-9 metric set). A metric that is not implemented
// is shown "N/A" with its reason; nothing is filled in.

function value(m: HealthMetric): string | null {
  if (m.value === null) return null;
  switch (m.unit) {
    case "ms":
      return fmtMs(m.value);
    case "s":
      return `${m.value.toFixed(1)} s`;
    case "pct":
      return fmtPct(m.value, m.id === "prometheus" ? 1 : 0);
    case "bytes":
      return fmtBytes(m.value);
    default:
      return String(m.value);
  }
}

export function HealthView() {
  const { t } = useTranslation();
  const f = useFixture();
  const metrics = health(f);
  const reasons = metrics.filter((m) => m.state !== "normal" && m.state !== "unconfigured");
  return (
    <div className="grid grid-cols-1 gap-2" data-testid="view-health">
      <div className="flex items-center justify-between">
        <h1 className="text-sm font-semibold text-slate-100">{t("proto.nav.health")}</h1>
        <SampleBadge />
      </div>
      <div className="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-4 2xl:grid-cols-7">
        {metrics.map((m) => {
          const v = value(m);
          return (
            <section key={m.id} className="min-w-0 rounded-md border border-bg-3 bg-bg-1 p-2.5" data-testid={`health-${m.id}`} data-state={m.state}>
              <div className="flex items-start justify-between gap-1">
                <h2 className="min-w-0 text-xs text-slate-400">{t(`proto.health.metric.${m.id}` as "proto.health.metric.apiP95")}</h2>
                <StatePill state={m.state} hideText />
              </div>
              <div className="mt-1 text-lg font-semibold tabular-nums text-slate-100">{v ?? t("proto.common.na")}</div>
              <p className="text-[11px] text-slate-500">{v === null ? t(m.state === "unconfigured" ? "proto.health.notImplemented" : "proto.health.noSample") : t(`proto.health.hint.${m.id}` as "proto.health.hint.apiP95")}</p>
            </section>
          );
        })}
      </div>
      <Panel title={t("proto.health.reasons")} testId="health-reasons">
        {reasons.length ? (
          <ul className="space-y-1 text-xs">
            {reasons.map((m) => (
              <li key={m.id} className="flex flex-wrap items-center gap-2">
                <StatePill state={m.state} />
                <span className="text-slate-200">{t(`proto.health.metric.${m.id}` as "proto.health.metric.apiP95")}</span>
                <span className="text-slate-400">{t(`proto.health.reason.${m.state}` as "proto.health.reason.critical")}</span>
              </li>
            ))}
          </ul>
        ) : (
          <p className="text-xs text-slate-400">{t("proto.health.allNormal")}</p>
        )}
      </Panel>
    </div>
  );
}
