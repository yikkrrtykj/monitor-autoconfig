import { useMemo } from "react";
import { useTranslation } from "react-i18next";
import { Chart } from "../Chart";
import { fmtMs, fmtPct, fmtTime } from "../format";
import { setParam, useHashRoute, useTime } from "../time";
import { Panel } from "../ui";
import { findLayout, teamName } from "@/live/layouts";
import { domainView, useLive, useNow } from "@/live/live";
import { flatten, outages as findOutages, useHistory, windowOf } from "@/live/history";
import type { PlayersView } from "@/live/readiness";
import { useStage } from "@/live/tournament";
import { DataState } from "./Bigscreen";

// Diagnostics: the V1 latency query (team / seat → latency and
// disconnections over the global range) on the real Ping history of the
// seat's deciding target (B3-3: raw probes up to 1 h, buckets beyond, real
// timestamps; unattributed ranges are not data). DHCP and iPerf have no V2
// runtime: shown as N/A, never simulated.

export function DiagnosticsView({ ws }: { ws?: string }) {
  const { t, i18n } = useTranslation();
  const time = useTime();
  const now = useNow();
  // team / seat come from the URL so a tournament seat links straight here
  // (V1 /latency?team=&seat=) and the view can be shared.
  const { params } = useHashRoute();
  const stage = useStage(ws);
  const live = useLive(ws);
  const players = domainView<PlayersView>(live, "players", now);
  const layout = findLayout(stage.data?.stage_layout ?? players.body?.layout.id);
  const teams = layout ? [...layout.groups.flat()].sort((a, b) => a - b) : [];
  const team = Number(params.get("team") ?? 0) || (teams[0] ?? 1);
  const seat = Math.min(Number(params.get("seat") ?? 0) || 1, layout?.teamSize ?? 5);
  const setTeam = (n: number) => setParam("team", String(n));
  const setSeat = (n: number) => setParam("seat", String(n));
  const ps = players.body?.teams.find((x) => x.team === team)?.seats.find((x) => x.seat === seat);
  const entry = ps?.entries.find((e) => e.status === ps.status && e.ping_key) ?? ps?.entries.find((e) => e.ping_key);
  const key = entry?.ping_key;
  const hist = useHistory(ws, key ? [key] : [], time.from, time.to, time.range.mode === "live");
  const series = hist.data?.series[0];
  const flat = useMemo(() => flatten(series), [series]);
  const outs = useMemo(() => findOutages(flat).slice(-20), [flat]);
  // Statistics are per binding segment (a P95 cannot be merged); with
  // several segments (the seat was rebound in the range) the latest one is
  // shown, labelled with its start.
  const segs = series?.segments ?? [];
  const lastSeg = segs[segs.length - 1];
  const stats = lastSeg?.stats;
  const sel = "h-7 rounded border border-bg-3 bg-bg-1 px-1 text-xs text-slate-200";
  const histStatus = hist.data ? "valid" : hist.isLoading ? "loading" : hist.error ? "error" : "loading";

  let body: React.ReactNode;
  if (players.status !== "valid" && players.status !== "stale") body = <DataState status={players.status} testId="diag-state" />;
  else if (!ps || !key)
    body = (
      <DataState status="unconfigured" testId="diag-state">
        <span className="text-xs">{t("live.diag.noTarget")}</span>
      </DataState>
    );
  else if (histStatus !== "valid") body = <DataState status={histStatus} testId="diag-state" />;
  else
    body = (
      <>
        <p className="mb-1 flex flex-wrap gap-x-3 text-xs text-slate-400">
          <span>
            {teamName(team)} · {t("proto.screen.seat", { seat })}
          </span>
          {entry?.address ? <span data-testid="diag-address">{t("proto.diag.address", { ip: entry.address })}</span> : null}
          {stats ? (
            <span data-testid="diag-stats" data-segments={segs.length}>
              {segs.length > 1 && lastSeg ? `${t("live.diag.statsSince", { time: fmtTime(Math.floor(Date.parse(lastSeg.from) / 1000), i18n.language) })} ` : ""}
              {t("live.diag.stats", { loss: fmtPct(stats.loss === null ? null : stats.loss * 100, 1), avg: fmtMs(stats.rtt_avg_ms), p95: fmtMs(stats.rtt_p95_ms), max: fmtMs(stats.rtt_max_ms) })}
            </span>
          ) : null}
        </p>
        {series?.unattributed?.length ? (
          <p className="mb-1 text-xs text-state-stale" data-testid="diag-unattributed">
            {t("live.diag.unattributed", { n: series.unattributed.length })}
          </p>
        ) : null}
        <Chart
          testId="diag-chart"
          t={flat.t}
          range={windowOf(hist.data)}
          unit="ms"
          height={220}
          yFloor={50}
          series={[
            { label: t("proto.ping.rtt"), color: "#38BDF8", values: flat.rtt },
            { label: t("proto.ping.loss"), color: "#EF4444", values: flat.loss.map((x) => (x !== null && x > 0 ? x : null)), bars: true },
          ]}
        />
        <h3 className="mt-2 text-xs font-semibold text-slate-300">{t("proto.diag.outages")}</h3>
        {outs.length ? (
          <ul className="mt-1 space-y-0.5 text-xs tabular-nums text-slate-300" data-testid="diag-outages">
            {outs.map((o) => (
              <li key={o.from}>
                {fmtTime(o.from, i18n.language)} → {fmtTime(o.to, i18n.language)} · {t("live.diag.lostProbes", { n: o.n })}
              </li>
            ))}
          </ul>
        ) : (
          <p className="mt-1 text-xs text-slate-400" data-testid="diag-no-outages">
            {t("proto.diag.noOutages")}
          </p>
        )}
      </>
    );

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
                {teams.map((n) => (
                  <option key={n} value={n}>
                    {teamName(n)}
                  </option>
                ))}
              </select>
            </label>
            <label className="flex items-center gap-1">
              {t("proto.diag.seat")}
              <select className={sel} value={seat} onChange={(e) => setSeat(Number(e.target.value))} data-testid="diag-seat">
                {Array.from({ length: layout?.teamSize ?? 5 }, (_, i) => i + 1).map((n) => (
                  <option key={n} value={n}>
                    {n}
                  </option>
                ))}
              </select>
            </label>
          </>
        }
      >
        {body}
      </Panel>
      <div className="grid content-start gap-2">
        <Panel testId="diag-dhcp" title={t("proto.diag.dhcp")}>
          <p className="text-xs text-slate-400" data-testid="diag-dhcp-na">
            {t("live.diag.dhcpNa")}
          </p>
        </Panel>
        <Panel testId="diag-iperf" title={t("proto.diag.iperf")}>
          <p className="text-xs text-slate-400">{t("proto.diag.iperfNa")}</p>
        </Panel>
      </div>
    </div>
  );
}
