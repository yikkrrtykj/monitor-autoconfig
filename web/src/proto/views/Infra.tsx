import { useTranslation } from "react-i18next";
import { ArrowDownLeft, ArrowUpRight, Wifi } from "lucide-react";
import { cn } from "@/lib/utils";
import { DEVICE_GROUPS, align, dash, ifState, okValue, pingState, reachState, resState, verdictState, type BCResult, type InfraView as InfraBody, type PingView, type WanLine } from "@/live/infra";
import { domainView, useLive, useNow } from "@/live/live";
import type { State } from "@/live/state";
import { Chart } from "../Chart";
import { fmtBps, fmtDuration, fmtMs, fmtPct } from "../format";
import { setParam, useHashRoute, useTime } from "../time";
import { Metric, Panel, StatePill } from "../ui";
import { DataState } from "./Bigscreen";
import { useWANHistory, WAN_HISTORY_MAX_LINES } from "@/live/wanHistory";
import { useExternalLinks } from "@/live/links";

// E5: Grafana / UniFi out-links for engineers (never on the big screen).
function ExternalLinksRow({ ws }: { ws?: string }) {
  const { t } = useTranslation();
  const q = useExternalLinks(ws);
  const links = q.data;
  if (!links || (!links.grafana && !links.unifi)) return null;
  return (
    <p className="flex gap-3 pt-1" data-testid="external-links">
      {links.unifi ? (
        <a data-testid="link-unifi" className="text-sky-400 hover:underline" href={links.unifi} target="_blank" rel="noopener noreferrer">
          {t("proto.infra.openUnifi")}
        </a>
      ) : null}
      {links.grafana ? (
        <a data-testid="link-grafana" className="text-sky-400 hover:underline" href={links.grafana} target="_blank" rel="noopener noreferrer">
          {t("proto.infra.openGrafana")}
        </a>
      ) : null}
    </p>
  );
}

// D2 Infra on the real infra and ping domains: core network at a glance,
// the V1 overview's device Ping and uptime (network devices and servers)
// as compact tiles. WAN charts: RX/TX on one axis over the snapshot's own
// rate points (real timestamps). Zero traffic and an invalid sample are
// distinct; a value that is not valid is "—", never 0.

function WanPanel({ line, screen }: { line: WanLine; screen?: boolean }) {
  const { t } = useTranslation();
  const time = useTime();
  const chart = align([line.in.points, line.out.points]);
  const rx = line.in.validity === "valid" ? line.in.bps : null;
  const tx = line.out.validity === "valid" ? line.out.bps : null;
  const cap = line.capacity.down_bps;
  const utilFrac = line.in_utilization === null && line.out_utilization === null ? null : Math.max(line.in_utilization ?? 0, line.out_utilization ?? 0);
  const util = utilFrac === null ? null : utilFrac * 100;
  const failed = line.in.validity !== "valid" && line.out.validity !== "valid";
  const zero = !failed && rx === 0 && tx === 0;
  const utilState: State = util === null ? "unknown" : util >= 85 ? "critical" : util >= 70 ? "degraded" : "normal";
  return (
    <Panel
      testId={`wan-${line.id}`}
      state={failed ? "unknown" : utilState}
      title={
        <span className="inline-flex flex-wrap items-center gap-2">
          {line.name}
          <span className="text-xs font-normal text-slate-400">{line.role}</span>
        </span>
      }
      extra={
        <span>
          {t("proto.infra.gateway")} {dash(line.gateway)}
        </span>
      }
    >
      <div className="mb-2 grid grid-cols-2 gap-2 sm:grid-cols-4">
        <Metric label={<span className="inline-flex items-center gap-1"><ArrowDownLeft className="h-3 w-3" aria-hidden />{t("proto.infra.rx")}</span>} value={fmtBps(rx)} testId={`wan-${line.id}-rx`} />
        <Metric label={<span className="inline-flex items-center gap-1"><ArrowUpRight className="h-3 w-3" aria-hidden />{t("proto.infra.tx")}</span>} value={fmtBps(tx)} />
        <Metric label={t("proto.infra.capacity")} value={fmtBps(cap)} sub={cap === null ? t("proto.infra.capacityUnknown") : t("proto.infra.capacityConfigured")} />
        <Metric label={t("proto.infra.utilization")} value={fmtPct(util)} state={utilState} sub={util === null ? line.utilization_reason : dash(line.wan_ip)} />
      </div>
      {zero ? (
        <p className="mb-1 text-[11px] text-slate-400" data-testid={`wan-${line.id}-zero`}>
          {t("proto.infra.zeroTraffic")}
        </p>
      ) : null}
      {failed && line.in.reason ? <p className="mb-1 font-mono text-[11px] text-slate-500">{line.in.reason}</p> : null}
      <Chart
        testId={`wan-${line.id}-chart`}
        t={chart.t}
        unit="bps"
        failed={failed}
        failedText={line.state === "unbound" ? t("proto.infra.unbound") : undefined}
        height={screen ? 170 : 140}
        series={[
          { label: t("proto.infra.rx"), color: "#38BDF8", values: chart.values[0] ?? [] },
          { label: t("proto.infra.tx"), color: "#F472B6", values: chart.values[1] ?? [] },
        ]}
      />
      {time.range.mode !== "live" ? <p className="mt-1 text-[11px] text-slate-500">{t("proto.infra.liveWindowOnly")}</p> : null}
    </Panel>
  );
}

function DevicePing({ ping, infra, screen }: { ping?: PingView; infra?: InfraBody; screen?: boolean }) {
  const { t, i18n } = useTranslation();
  const resources = infra?.snapshot.resources ?? [];
  const rows = (ping?.targets ?? []).filter((p) => DEVICE_GROUPS.includes(p.group));
  rows.sort((a, b) => DEVICE_GROUPS.indexOf(a.group) - DEVICE_GROUPS.indexOf(b.group) || a.name.localeCompare(b.name));
  return (
    <Panel testId="infra-device-ping" title={t("proto.infra.devicePing")} extra={<span>{t("proto.infra.devicePingNote")}</span>}>
      {!ping ? (
        <DataState status="unavailable" testId="device-ping-state" />
      ) : rows.length === 0 ? (
        <p className="text-xs text-slate-400" data-testid="device-ping-empty">
          {t("proto.infra.noDevicePing")}
        </p>
      ) : (
        <div className={cn("grid grid-cols-1 gap-1.5 sm:grid-cols-2 lg:grid-cols-3", screen ? "2xl:grid-cols-7" : "2xl:grid-cols-6")}>
          {rows.map((p) => {
            const state = pingState(p.state);
            const res = resources.find((r) => (p.device_id && r.device_id === p.device_id) || (p.address && r.address === p.address));
            const up = okValue(res?.uptime_seconds);
            const recent = up !== null && up < 3600;
            return (
              <div key={p.key} className="min-w-0 rounded bg-bg-2 px-2 py-1" data-testid={`device-${p.id}`} data-state={state}>
                <div className="flex items-center justify-between gap-2 text-xs">
                  <span className="truncate font-medium text-slate-100">{p.name}</span>
                  <StatePill state={state} />
                </div>
                <div className="flex flex-wrap items-baseline gap-x-2 text-[11px] tabular-nums text-slate-400">
                  <span>{dash(p.address)}</span>
                  <span className="font-semibold text-slate-200" data-testid={`device-${p.id}-rtt`}>
                    {fmtMs(p.rtt_ms)}
                  </span>
                  <span>{fmtPct(p.loss === null ? null : p.loss * 100, 1)}</span>
                  <span className={cn(recent && "text-state-degraded")} data-testid={`device-${p.id}-uptime`} title={recent ? t("proto.infra.recentRestart") : undefined}>
                    {t("proto.infra.uptime", { value: up === null ? "—" : fmtDuration(up, i18n.language) })}
                  </span>
                </div>
              </div>
            );
          })}
        </div>
      )}
    </Panel>
  );
}

function BCList({ r, testId, kind }: { r: BCResult; testId: string; kind: "tunnel" | "vlan" }) {
  const { t } = useTranslation();
  if (r.state === "unconfigured")
    return (
      <p className="text-xs text-slate-400" data-testid={kind === "tunnel" ? "remote-ob-off" : "vlans-off"}>
        {t(kind === "tunnel" ? "proto.infra.remoteObOff" : "proto.infra.unconfiguredHint")}
      </p>
    );
  if (r.state === "error")
    return (
      <p className="text-xs text-state-critical" data-testid={`${testId}-error`}>
        {t("proto.infra.sourceError")} <span className="font-mono">{r.error}</span>
      </p>
    );
  return (
    <ul className={cn("grid gap-1", kind === "vlan" ? "grid-cols-1 md:grid-cols-3" : "grid-cols-1")}>
      {(r.items ?? []).map((it) => {
        const st = ifState(it.interface_status);
        const valid = it.traffic_validity === "valid";
        const chart = kind === "vlan" ? align([it.rx.points, it.tx.points]) : null;
        return (
          <li key={it.id} className="min-w-0 rounded bg-bg-2 px-2 py-1 text-xs" data-testid={`${kind}-${it.id}`} data-state={st}>
            <div className="flex flex-wrap items-center justify-between gap-x-2">
              <span className="truncate font-medium text-slate-100">{it.name}</span>
              <StatePill state={st} />
            </div>
            <div className="flex flex-wrap gap-x-3 tabular-nums text-slate-400">
              <span className="font-mono">{dash(it.interface)}</span>
              <span>
                {t("proto.infra.rx")} {valid ? fmtBps(it.rx.bps) : "—"}
              </span>
              <span>
                {t("proto.infra.tx")} {valid ? fmtBps(it.tx.bps) : "—"}
              </span>
              {it.remote_target ? (
                <span>
                  {it.remote_target} · {t(`status.${reachState(it.remote_reachability)}`)}
                </span>
              ) : null}
            </div>
            {chart && chart.t.length ? (
              <Chart t={chart.t} unit="bps" failed={!valid} height={72} compact series={[{ label: t("proto.infra.rx"), color: "#38BDF8", values: chart.values[0] ?? [] }, { label: t("proto.infra.tx"), color: "#F472B6", values: chart.values[1] ?? [] }]} />
            ) : null}
          </li>
        );
      })}
    </ul>
  );
}

const HIST_COLORS = ["#38BDF8", "#F472B6", "#A3E635", "#FBBF24"];

// D-F01 WAN history (V1 Infra history panel): RX and TX of up to four
// lines over the global time context. Points come from one line
// generation each; resets, discontinuities and missing samples are gaps.
function WANHistoryPanel({ ws, lines }: { ws?: string; lines: WanLine[] }) {
  const { t } = useTranslation();
  const time = useTime();
  const { params } = useHashRoute();
  const known = new Set(lines.map((l) => l.id));
  const raw = params.get("wanh");
  const picked = (raw === null ? lines.map((l) => l.id) : raw.split(",")).filter((id) => known.has(id)).slice(0, WAN_HISTORY_MAX_LINES);
  const q = useWANHistory(ws, picked, time.range, time.now);
  const toggle = (id: string) => {
    const next = picked.includes(id) ? picked.filter((x) => x !== id) : [...picked, id];
    setParam("wanh", next.join(",") || "none");
  };
  const r = q.data;
  const tt = r?.lines[0]?.points.map((p) => Math.floor(Date.parse(p.t) / 1000)) ?? [];
  const range: [number, number] | undefined = r ? [Date.parse(r.start) / 1000, Date.parse(r.end) / 1000] : undefined;
  const series = (dir: "in_bps" | "out_bps") => (r?.lines ?? []).map((l, i) => ({ label: l.name, color: HIST_COLORS[i] ?? "#94A3B8", values: l.points.map((p) => p[dir]) }));
  return (
    <Panel
      testId="wan-history"
      title={t("proto.infra.wanHistory")}
      state={q.error ? "critical" : r?.partial ? "degraded" : undefined}
      extra={<span>{t("proto.infra.wanHistoryNote", { max: WAN_HISTORY_MAX_LINES })}</span>}
    >
      <div className="mb-2 flex flex-wrap gap-1.5" data-testid="wan-history-lines">
        {lines.map((l) => {
          const on = picked.includes(l.id);
          return (
            <button
              key={l.id}
              type="button"
              aria-pressed={on}
              disabled={!on && picked.length >= WAN_HISTORY_MAX_LINES}
              onClick={() => toggle(l.id)}
              className={cn("rounded border px-1.5 py-0.5 text-xs", on ? "border-sky-500/70 text-slate-100" : "border-bg-3 text-slate-400", "disabled:opacity-40")}
              data-testid={`wan-history-pick-${l.id}`}
            >
              {l.name}
            </button>
          );
        })}
      </div>
      {!picked.length ? (
        <p className="text-xs text-slate-400">{t("proto.infra.wanHistoryPick")}</p>
      ) : q.error ? (
        <p className="text-xs text-state-critical" data-testid="wan-history-error">{q.error instanceof Error ? q.error.message : String(q.error)}</p>
      ) : !r ? (
        <DataState status="loading" testId="wan-history-state" />
      ) : (
        <>
          <div className="grid grid-cols-1 gap-2 xl:grid-cols-2" data-testid="wan-history-charts" data-step={r.step_seconds} data-partial={r.partial ? "true" : "false"}>
            <div className="min-w-0">
              <h3 className="mb-1 text-xs text-slate-400">{t("proto.infra.rx")}</h3>
              <Chart testId="wan-history-rx" t={tt} range={range} unit="bps" height={170} series={series("in_bps")} />
            </div>
            <div className="min-w-0">
              <h3 className="mb-1 text-xs text-slate-400">{t("proto.infra.tx")}</h3>
              <Chart testId="wan-history-tx" t={tt} range={range} unit="bps" height={170} series={series("out_bps")} />
            </div>
          </div>
          <ul className="mt-2 space-y-0.5 text-[11px] text-slate-400" data-testid="wan-history-coverage">
            {r.lines.map((l, i) => {
              const gaps = Object.entries(l.gaps ?? {}).filter(([, n]) => n > 0);
              return (
                <li key={l.id} data-testid={`wan-history-line-${l.id}`} data-generations={l.generations.length} data-gaps={gaps.reduce((a, [, n]) => a + n, 0)}>
                  <span className="mr-1 inline-block h-2 w-2 rounded-full" style={{ background: HIST_COLORS[i] }} aria-hidden />
                  {t("proto.infra.wanHistoryCoverage", { name: l.name, rx: l.in_points, tx: l.out_points, total: l.points.length, gens: l.generations.length })}
                  {gaps.length ? <span className="ml-1">{t("proto.infra.wanHistoryGaps", { list: gaps.map(([k, n]) => `${t(`proto.infra.gap.${k}` as "proto.infra.gap.no_rate")} ${n}`).join(" · ") })}</span> : null}
                  {l.error ? <span className="ml-1 font-mono text-state-critical">{l.error}</span> : null}
                </li>
              );
            })}
          </ul>
          <p className="mt-1 text-[11px] text-slate-500">{t("proto.infra.wanHistoryStep", { step: r.step_seconds, window: r.rate_window_seconds })}</p>
        </>
      )}
    </Panel>
  );
}

export function InfraView({ ws, screen }: { ws?: string; screen?: boolean }) {
  const { t } = useTranslation();
  const now = useNow();
  const live = useLive(ws);
  const iv = domainView<InfraBody>(live, "infra", now);
  const pv = domainView<PingView>(live, "ping", now);
  const v = iv.body;
  if (!v)
    return (
      <div className={cn("grid gap-2", screen ? "p-2" : "")} data-testid="view-infra">
        <DataState status={iv.status} testId="infra-state" />
      </div>
    );
  const s = v.snapshot;
  const overall = iv.status === "stale" ? "stale" : verdictState(v.state);
  const sources = Object.values(s.sources ?? {});
  const srcErr = sources.filter((x) => x.state === "error").length;
  const srcPartial = sources.filter((x) => x.state === "partial").length;
  const lines = s.wan.lines ?? [];
  const units = s.ha.units ?? [];
  const cores = s.resources ?? [];
  return (
    <div className={cn("grid gap-2", screen ? "p-2" : "")} data-testid="view-infra" data-status={iv.status}>
      <section className="flex flex-wrap items-center gap-x-6 gap-y-2 rounded-md border border-bg-3 bg-bg-1 px-3 py-2" data-testid="infra-summary">
        <Metric label={t("proto.infra.infraHealth")} value={<StatePill state={overall} testId="infra-health" />} sub={t(`proto.infra.confidence.${v.monitoring_confidence}` as "proto.infra.confidence.complete")} />
        <Metric label={t("proto.infra.devicesNormal")} value={s.summary.infra_up} state="normal" testId="infra-up" />
        <Metric label={t("proto.infra.devicesCritical")} value={s.summary.infra_down} state={s.summary.infra_down ? "critical" : undefined} testId="infra-down" />
        <Metric label={t("proto.infra.devicesUnknown")} value={s.summary.infra_unknown} state={s.summary.infra_unknown ? "unknown" : undefined} testId="infra-unknown" />
        <Metric label={t("proto.infra.ispOnline")} value={`${s.summary.isp_online}/${s.summary.isp_total}`} />
        <Metric
          label={t("proto.infra.sources")}
          value={srcErr ? t("proto.infra.sourceDisconnected") : srcPartial ? t("proto.infra.sourcePartial") : t("proto.infra.sourcesOk")}
          state={srcErr ? "critical" : srcPartial ? "degraded" : "normal"}
          testId="infra-sources"
        />
        <div className="ml-auto flex items-center gap-2 text-[11px] text-slate-500">
          {v.addresses_redacted ? <span data-testid="infra-redacted">{t("proto.infra.redacted")}</span> : null}
          <span>{t("proto.infra.playersSeparate")}</span>
        </div>
      </section>

      {lines.length ? (
        <div className={cn("grid gap-2", lines.length === 1 ? "grid-cols-1" : lines.length === 2 ? "grid-cols-1 lg:grid-cols-2" : "grid-cols-1 lg:grid-cols-2 2xl:grid-cols-3")}>
          {lines.map((l) => (
            <WanPanel key={l.id} line={l} screen={screen} />
          ))}
        </div>
      ) : (
        <Panel testId="infra-wan" title={t("proto.infra.wan")} state="unconfigured">
          <p className="text-xs text-slate-400">{s.wan.error ? <span className="font-mono">{s.wan.error}</span> : t("proto.infra.noLines")}</p>
        </Panel>
      )}

      {!screen && lines.length ? <WANHistoryPanel ws={ws} lines={lines} /> : null}

      <DevicePing ping={pv.body} infra={v} screen={screen} />

      <div className="grid grid-cols-1 gap-2 md:grid-cols-2 2xl:grid-cols-4">
        <Panel testId="infra-firewall" title={t("proto.infra.firewall")} state={s.ha.state === "unconfigured" ? "unconfigured" : undefined} extra={s.ha.mode ? <span>{s.ha.mode}</span> : null}>
          {s.ha.state === "unconfigured" ? (
            <p className="text-xs text-slate-400">{t("proto.infra.unconfiguredHint")}</p>
          ) : (
            <>
              <div className="mb-2 flex items-center justify-between gap-2 text-xs">
                <span className="text-slate-400">{t("proto.infra.vip")}</span>
                <span className="tabular-nums text-slate-200">{dash(s.ha.vip)}</span>
                <StatePill state={reachState(s.ha.vip_reachability.state)} testId="fw-vip-state" />
              </div>
              <p className="mb-1 text-[11px] text-slate-400" data-testid="fw-redundancy">
                {s.ha.status} · {s.ha.redundancy}
                {s.ha.role_switched ? ` · ${t("proto.infra.roleSwitched")}` : ""}
              </p>
              <ul className="space-y-1">
                {units.map((u) => (
                  <li key={u.name} className="flex flex-wrap items-center justify-between gap-2 rounded bg-bg-2 px-2 py-1 text-xs" data-testid={`fw-unit-${u.name}`}>
                    <span className="font-medium text-slate-100">{u.name}</span>
                    <span className="text-slate-400">{u.role}</span>
                    <span className="tabular-nums text-slate-400">{dash(u.address)}</span>
                    <StatePill state={reachState(u.reachability.state)} />
                  </li>
                ))}
              </ul>
            </>
          )}
        </Panel>

        <Panel testId="infra-core" title={t("proto.infra.coreSwitches")}>
          {cores.length ? (
            <ul className="space-y-1">
              {cores.map((c) => {
                const cpu = okValue(c.cpu_percent);
                const mem = okValue(c.memory_used_fraction);
                const errs = okValue(c.error_ports);
                return (
                  <li key={c.id} className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-2 rounded bg-bg-2 px-2 py-1 text-xs" data-testid={`core-${c.id}`}>
                    <span className="truncate font-medium text-slate-100">{c.name}</span>
                    <StatePill state={resState(c.cpu_percent)} />
                    <span className="col-span-2 flex flex-wrap gap-x-3 tabular-nums text-slate-400">
                      <span>{dash(c.address)}</span>
                      <span>
                        {t("proto.infra.cpu")} {fmtPct(cpu)}
                      </span>
                      <span>
                        {t("proto.infra.mem")} {fmtPct(mem === null ? null : mem * 100)}
                      </span>
                      <span className={cn(errs ? "text-state-degraded" : undefined)}>{t("proto.infra.errorPorts", { n: errs ?? "—" })}</span>
                    </span>
                  </li>
                );
              })}
            </ul>
          ) : (
            <p className="text-xs text-slate-400">{t("proto.infra.noResources")}</p>
          )}
        </Panel>

        <Panel testId="infra-tunnels" title={t("proto.infra.remoteOb")} extra={<span>{t("proto.infra.tunnelNote")}</span>} state={s.remote_ob.state === "unconfigured" ? "unconfigured" : undefined}>
          <BCList r={s.remote_ob} testId="infra-tunnels" kind="tunnel" />
        </Panel>

        <Panel testId="infra-wireless" title={<span className="inline-flex items-center gap-1"><Wifi className="h-3.5 w-3.5" aria-hidden />{t("proto.infra.wireless")}</span>} state={s.wireless.state === "unconfigured" ? "unconfigured" : undefined}>
          {s.wireless.state === "unconfigured" ? (
            <p className="text-xs text-slate-400">{t("proto.infra.unconfiguredHint")}</p>
          ) : (
            <div className="space-y-1 text-xs text-slate-300">
              <p data-testid="wireless-icmp">{t("proto.infra.apIcmp", s.wireless.icmp)}</p>
              <p className="text-slate-400">{t("proto.infra.apsReported", { n: s.wireless.controller.aps_reported, scrape: s.wireless.controller.scrape })}</p>
              {(s.wireless.anomalies ?? []).slice(0, 8).map((a) => (
                <p key={a} className="font-mono text-[11px] text-state-degraded">
                  {a}
                </p>
              ))}
            </div>
          )}
          {!screen ? <ExternalLinksRow ws={ws} /> : null}
        </Panel>
      </div>

      <Panel testId="infra-gateways" title={t("proto.infra.gateways")}>
        {(s.gateways ?? []).length ? (
          <ul className="grid grid-cols-1 gap-1 sm:grid-cols-2 xl:grid-cols-4">
            {(s.gateways ?? []).map((g) => (
              <li key={g.id} className="flex flex-wrap items-center justify-between gap-x-2 rounded bg-bg-2 px-2 py-1 text-xs" data-testid={`gw-${g.id}`}>
                <span className="truncate font-medium text-slate-100">{g.name}</span>
                <StatePill state={pingState(g.state)} />
                <span className="w-full tabular-nums text-slate-400">
                  {dash(g.address)} · {fmtMs(g.rtt_ms)} · {fmtPct(g.loss === null ? null : g.loss * 100, 1)}
                </span>
              </li>
            ))}
          </ul>
        ) : (
          <p className="text-xs text-slate-400">{t("proto.infra.noGateways")}</p>
        )}
      </Panel>

      <Panel testId="infra-vlans" title={t("proto.infra.businessVlan")} extra={<span>{t("proto.infra.sviNote")}</span>} state={s.business_vlans.state === "unconfigured" ? "unconfigured" : undefined}>
        <BCList r={s.business_vlans} testId="infra-vlans" kind="vlan" />
      </Panel>
    </div>
  );
}
