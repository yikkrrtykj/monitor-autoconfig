import { useMemo } from "react";
import { useTranslation } from "react-i18next";
import { Chart } from "../Chart";
import { useFixture } from "../data";
import { LAYOUTS, pingSeries, seats, teamName } from "../fixtures";
import { fmtPct, fmtTime } from "../format";
import { setParam, useHashRoute, useTime } from "../time";
import { Panel, SampleBadge } from "../ui";

// Diagnostics: the V1 latency query (team / seat → latency and
// disconnections over the global range) and DHCP pool usage. Tools V2 does
// not implement (iperf) are listed as N/A, not simulated.

const POOLS = [
  { id: "p10", vlan: 10, used: 118, size: 250 },
  { id: "p20", vlan: 20, used: 41, size: 120 },
  { id: "p30", vlan: 30, used: 212, size: 250 },
];

export function DiagnosticsView() {
  const { t, i18n } = useTranslation();
  const f = useFixture();
  const time = useTime();
  // team / seat / layout come from the URL so a big-screen seat links
  // straight here (V1 /latency?team=&seat=), and the view can be shared.
  const { params } = useHashRoute();
  const layout = LAYOUTS.find((l) => l.id === params.get("layout")) ?? LAYOUTS[2] ?? LAYOUTS[0];
  const all = useMemo(() => (layout ? seats(f, layout) : []), [f, layout]);
  const team = Number(params.get("team") ?? 0) || (layout?.groups.flat()[0] ?? 1);
  const seat = Math.min(Number(params.get("seat") ?? 0) || 1, layout?.teamSize ?? 1);
  const setTeam = (n: number) => setParam("team", String(n));
  const setSeat = (n: number) => setParam("seat", String(n));
  const s = all.find((x) => x.team === team && x.seat === seat);
  const ps = useMemo(() => (s ? pingSeries(f, `seat:${s.team}:${s.seat}`, 7 + (s.seat % 3), time.from, time.to, s.bad) : null), [f, s, time.from, time.to]);
  // Disconnections: runs of lost probes (≥ 3 in a row).
  const outages = useMemo(() => {
    if (!ps) return [];
    const out: { from: number; to: number }[] = [];
    let start = -1;
    ps.loss.forEach((l, i) => {
      if (l === 1 && start < 0) start = i;
      if (l !== 1 && start >= 0) {
        if (i - start >= 3) out.push({ from: ps.t[start] ?? 0, to: ps.t[i - 1] ?? 0 });
        start = -1;
      }
    });
    return out.slice(-8);
  }, [ps]);
  const sel = "h-7 rounded border border-bg-3 bg-bg-1 px-1 text-xs text-slate-200";
  return (
    <div className="grid grid-cols-1 gap-2 xl:grid-cols-[minmax(0,2fr)_minmax(0,1fr)]" data-testid="view-diagnostics">
      <Panel
        testId="diag-latency"
        title={t("proto.diag.latency")}
        extra={
          <>
            <label className="flex items-center gap-1">
              {t("proto.diag.team")}
              <select className={sel} value={team} onChange={(e) => setTeam(Number(e.target.value))} data-testid="diag-team">
                {[...(layout?.groups.flat() ?? [])].sort((a, b) => a - b).map((n) => (
                  <option key={n} value={n}>
                    {teamName(n)}
                  </option>
                ))}
              </select>
            </label>
            <label className="flex items-center gap-1">
              {t("proto.diag.seat")}
              <select className={sel} value={seat} onChange={(e) => setSeat(Number(e.target.value))} data-testid="diag-seat">
                {Array.from({ length: layout?.teamSize ?? 4 }, (_, i) => i + 1).map((n) => (
                  <option key={n} value={n}>
                    {n}
                  </option>
                ))}
              </select>
            </label>
            <SampleBadge />
          </>
        }
      >
        {ps && s ? (
          <>
            <p className="mb-1 text-xs text-slate-400">
              {s.player} · <span data-testid="diag-address">{t("proto.diag.address", { ip: s.address })}</span>
            </p>
            <Chart
              testId="diag-chart"
              t={ps.t}
              unit="ms"
              height={220}
              failed={ps.failed}
              series={[
                { label: t("proto.ping.rtt"), color: "#38BDF8", values: ps.rtt },
                { label: t("proto.ping.loss"), color: "#EF4444", values: ps.loss.map((x) => (x === 1 ? 1 : null)), bars: true },
              ]}
            />
            <h3 className="mt-2 text-xs font-semibold text-slate-300">{t("proto.diag.outages")}</h3>
            {outages.length ? (
              <ul className="mt-1 space-y-0.5 text-xs tabular-nums text-slate-300" data-testid="diag-outages">
                {outages.map((o) => (
                  <li key={o.from}>
                    {fmtTime(o.from, i18n.language)} → {fmtTime(o.to, i18n.language)} · {`${(o.to - o.from + 2).toFixed(0)} s`}
                  </li>
                ))}
              </ul>
            ) : (
              <p className="mt-1 text-xs text-slate-400">{t("proto.diag.noOutages")}</p>
            )}
          </>
        ) : null}
      </Panel>
      <div className="grid content-start gap-2">
        <Panel testId="diag-dhcp" title={t("proto.diag.dhcp")}>
          <ul className="space-y-1.5 text-xs">
            {POOLS.map((p) => {
              const pct = (p.used / p.size) * 100;
              return (
                <li key={p.id}>
                  <div className="flex justify-between tabular-nums">
                    <span className="text-slate-200">{t("proto.diag.pool", { vlan: p.vlan })}</span>
                    <span className={pct >= 80 ? "text-state-degraded" : "text-slate-400"}>
                      {p.used}/{p.size} · {fmtPct(pct)}
                    </span>
                  </div>
                  <div className="mt-0.5 h-1.5 rounded bg-bg-3">
                    <div className={pct >= 80 ? "h-1.5 rounded bg-state-degraded" : "h-1.5 rounded bg-sky-500"} style={{ width: `${pct}%` }} />
                  </div>
                </li>
              );
            })}
          </ul>
        </Panel>
        <Panel testId="diag-iperf" title={t("proto.diag.iperf")}>
          <p className="text-xs text-slate-400">{t("proto.diag.iperfNa")}</p>
        </Panel>
      </div>
    </div>
  );
}
