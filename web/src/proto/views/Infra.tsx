import { useMemo } from "react";
import { useTranslation } from "react-i18next";
import { ArrowDownLeft, ArrowUpRight, Wifi } from "lucide-react";
import { cn } from "@/lib/utils";
import { Chart } from "../Chart";
import { useFixture } from "../data";
import { gatewayState, uptimeFor, wanSeries, type Fixture, type Line, type PingTarget, type State } from "../fixtures";
import { fmtBps, fmtDuration, fmtMs, fmtPct, last } from "../format";
import { reading, readingState, series as pingSeriesFor, stats } from "./Ping";
import { useTime } from "../time";
import { Metric, Panel, SampleBadge, StatePill } from "../ui";

// D-P01 Infra: core network at a glance, including the V1 overview's
// device Ping and uptime (network devices and servers) as compact tiles
// instead of dials. Only the tournament screen omits switch Ping and
// uptime. WAN charts: RX/TX on one axis, real time scale, cursor and box
// zoom; zero traffic and collection failure are distinct.

function worst(states: State[]): State {
  const order: State[] = ["critical", "degraded", "stale", "unknown", "unconfigured", "normal"];
  for (const s of order) if (states.includes(s)) return s;
  return "normal";
}

export function infraStates(f: Fixture): State[] {
  return [
    ...f.cores.map((c) => c.state),
    ...f.firewall.units.map((u) => (u.sync === "unconfigured" ? "normal" : u.sync)),
    ...f.lines.map((l) => gatewayState(f, l)),
    ...f.tunnels.map((t) => t.state),
    ...f.vlans.map((v) => v.state),
  ];
}

// Device groups of the V1 overview Ping panel: network devices and servers.
const DEVICE_GROUPS = new Set(["Core", "Stage", "Dist", "Server"]);

export function deviceTargets(f: Fixture): PingTarget[] {
  return f.ping.filter((p) => DEVICE_GROUPS.has(p.group));
}

function DevicePing({ screen }: { screen?: boolean }) {
  const { t, i18n } = useTranslation();
  const f = useFixture();
  const time = useTime();
  const rows = useMemo(
    () =>
      deviceTargets(f).map((p) => {
        const s = pingSeriesFor(f, p, time.from, time.to);
        const st = stats(s);
        const r = reading(s);
        return { p, s, st, r, state: readingState(r, st.loss), up: uptimeFor(f, p, time.now) };
      }),
    [f, time.from, time.to, time.now],
  );
  return (
    <Panel testId="infra-device-ping" title={t("proto.infra.devicePing")} extra={<span>{t("proto.infra.devicePingNote")}</span>}>
      <div className={cn("grid grid-cols-1 gap-1.5 sm:grid-cols-2 lg:grid-cols-3", screen ? "2xl:grid-cols-7" : "2xl:grid-cols-6")}>
        {rows.map(({ p, s, st, state, up }) => {
          const recent = up !== null && up < 3600;
          return (
            <div key={p.id} className="min-w-0 rounded bg-bg-2 px-2 py-1" data-testid={`device-${p.id}`} data-state={state}>
              <div className="flex items-center justify-between gap-2 text-xs">
                <span className="truncate font-medium text-slate-100">{p.name}</span>
                <StatePill state={state} />
              </div>
              <div className="flex flex-wrap items-baseline gap-x-2 text-[11px] tabular-nums text-slate-400">
                <span>{p.address}</span>
                <span className="font-semibold text-slate-200" data-testid={`device-${p.id}-rtt`}>
                  {fmtMs(last(s.rtt))}
                </span>
                <span>{fmtPct(st.loss, 1)}</span>
                <span className={cn(recent && "text-state-degraded")} data-testid={`device-${p.id}-uptime`} title={recent ? t("proto.infra.recentRestart") : undefined}>
                  {t("proto.infra.uptime", { value: fmtDuration(up, i18n.language) })}
                </span>
              </div>
              <Chart t={s.t} unit="ms" failed={s.failed} height={28} compact series={[{ label: p.name, color: "#38BDF8", values: s.rtt }]} />
            </div>
          );
        })}
      </div>
    </Panel>
  );
}

function Wan({ line, screen }: { line: Line; screen?: boolean }) {
  const { t } = useTranslation();
  const f = useFixture();
  const time = useTime();
  const rx = useMemo(() => wanSeries(f, line, "rx", time.from, time.to), [f, line, time.from, time.to]);
  const tx = useMemo(() => wanSeries(f, line, "tx", time.from, time.to), [f, line, time.from, time.to]);
  const gw = gatewayState(f, line);
  const curRx = last(rx.v);
  const curTx = last(tx.v);
  const util = curRx === null ? null : (Math.max(curRx, curTx ?? 0) / line.capacityBps) * 100;
  const zero = !rx.failed && curRx === 0 && curTx === 0;
  const utilState: State = util === null ? "unknown" : util >= 85 ? "critical" : util >= 70 ? "degraded" : "normal";
  return (
    <Panel
      testId={`wan-${line.id}`}
      state={gw === "critical" ? "critical" : rx.failed ? "unknown" : utilState === "normal" ? "normal" : utilState}
      title={
        <span className="inline-flex flex-wrap items-center gap-2">
          {line.name}
          <span className="text-xs font-normal text-slate-400">{line.isp}</span>
        </span>
      }
      extra={
        <>
          <span>
            {t("proto.infra.gateway")} {line.gateway}
          </span>
          <StatePill state={gw} testId={`wan-${line.id}-gateway`} />
        </>
      }
    >
      <div className="mb-2 grid grid-cols-2 gap-2 sm:grid-cols-4">
        <Metric label={<span className="inline-flex items-center gap-1"><ArrowDownLeft className="h-3 w-3" aria-hidden />{t("proto.infra.rx")}</span>} value={fmtBps(curRx)} testId={`wan-${line.id}-rx`} />
        <Metric label={<span className="inline-flex items-center gap-1"><ArrowUpRight className="h-3 w-3" aria-hidden />{t("proto.infra.tx")}</span>} value={fmtBps(curTx)} />
        <Metric label={t("proto.infra.capacity")} value={fmtBps(line.capacityBps)} sub={t("proto.infra.capacityConfigured")} />
        <Metric label={t("proto.infra.utilization")} value={fmtPct(util)} state={utilState} sub={line.wanIp} />
      </div>
      {zero ? (
        <p className="mb-1 text-[11px] text-slate-400" data-testid={`wan-${line.id}-zero`}>
          {t("proto.infra.zeroTraffic")}
        </p>
      ) : null}
      <Chart
        testId={`wan-${line.id}-chart`}
        t={rx.t}
        unit="bps"
        failed={rx.failed}
        height={screen ? 170 : 140}
        series={[
          { label: t("proto.infra.rx"), color: "#38BDF8", values: rx.v },
          { label: t("proto.infra.tx"), color: "#F472B6", values: tx.v },
        ]}
      />
    </Panel>
  );
}

export function InfraView({ screen }: { screen?: boolean }) {
  const { t } = useTranslation();
  const f = useFixture();
  const time = useTime();
  const states = infraStates(f);
  const overall = f.scenario === "sourceDown" ? "unknown" : worst(states);
  const counts = (s: State) => states.filter((x) => x === s).length;
  const vlanSeries = useMemo(
    () => f.vlans.map((v, i) => ({ v, s: wanSeries(f, { id: v.id, name: v.name, isp: "", capacityBps: 1e9 * (0.4 + i * 0.2), gateway: v.gateway, wanIp: "" }, "rx", time.from, time.to) })),
    [f, time.from, time.to],
  );
  return (
    <div className={cn("grid gap-2", screen ? "p-2" : "")} data-testid="view-infra" data-scenario={f.scenario}>
      <section className="flex flex-wrap items-center gap-x-6 gap-y-2 rounded-md border border-bg-3 bg-bg-1 px-3 py-2" data-testid="infra-summary">
        <Metric label={t("proto.infra.infraHealth")} value={<StatePill state={overall} testId="infra-health" />} />
        <Metric label={t("proto.infra.devicesNormal")} value={counts("normal")} state="normal" />
        <Metric label={t("proto.infra.devicesDegraded")} value={counts("degraded") + counts("stale")} state={counts("degraded") + counts("stale") ? "degraded" : undefined} />
        <Metric label={t("proto.infra.devicesCritical")} value={counts("critical")} state={counts("critical") ? "critical" : undefined} />
        <Metric label={t("proto.infra.sources")} value={f.scenario === "sourceDown" ? t("proto.infra.sourceDisconnected") : t("proto.infra.sourcesOk")} state={f.scenario === "sourceDown" ? "critical" : "normal"} />
        <div className="ml-auto flex items-center gap-2">
          <span className="text-[11px] text-slate-500">{t("proto.infra.playersSeparate")}</span>
          <SampleBadge />
        </div>
      </section>

      <div className={cn("grid gap-2", f.lines.length === 1 ? "grid-cols-1" : f.lines.length === 2 ? "grid-cols-1 lg:grid-cols-2" : "grid-cols-1 lg:grid-cols-2 2xl:grid-cols-3")}>
        {f.lines.map((l) => (
          <Wan key={l.id} line={l} screen={screen} />
        ))}
      </div>

      <DevicePing screen={screen} />
      <div className="grid grid-cols-1 gap-2 md:grid-cols-2 2xl:grid-cols-4">
        <Panel testId="infra-firewall" title={t("proto.infra.firewall")} extra={<span>{t(f.firewall.mode === "single" ? "proto.infra.fwSingle" : "proto.infra.fwHa")}</span>}>
          <div className="mb-2 flex items-center justify-between gap-2 text-xs">
            <span className="text-slate-400">{t("proto.infra.vip")}</span>
            <span className="tabular-nums text-slate-200">{f.firewall.vip}</span>
            <StatePill state={f.scenario === "sourceDown" ? "unknown" : "normal"} testId="fw-vip-state" />
          </div>
          <ul className="space-y-1">
            {f.firewall.units.map((u) => (
              <li key={u.id} className="flex flex-wrap items-center justify-between gap-2 rounded bg-bg-2 px-2 py-1 text-xs" data-testid={`fw-unit-${u.id}`}>
                <span className="font-medium text-slate-100">{u.name}</span>
                <span className="text-slate-400">{t(`proto.infra.role.${u.role}`)}</span>
                <span className="tabular-nums text-slate-400">{u.address}</span>
                {u.sync !== "unconfigured" ? (
                  <span className="inline-flex items-center gap-1 text-slate-400">
                    {t("proto.infra.haSync")}
                    <StatePill state={u.sync} />
                  </span>
                ) : null}
              </li>
            ))}
          </ul>
        </Panel>

        <Panel testId="infra-core" title={t("proto.infra.coreSwitches")}>
          <ul className="space-y-1">
            {f.cores.map((c) => (
              <li key={c.id} className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-2 rounded bg-bg-2 px-2 py-1 text-xs" data-testid={`core-${c.id}`}>
                <span className="truncate font-medium text-slate-100">{c.name}</span>
                <StatePill state={c.state} />
                <span className="col-span-2 flex flex-wrap gap-x-3 tabular-nums text-slate-400">
                  <span>{c.address}</span>
                  <span>
                    {t("proto.infra.cpu")} {fmtPct(c.cpu)}
                  </span>
                  <span>
                    {t("proto.infra.mem")} {fmtPct(c.mem)}
                  </span>
                  <span>{t("proto.infra.portsUp", { up: c.portsUp, total: c.ports })}</span>
                </span>
              </li>
            ))}
          </ul>
        </Panel>

        <Panel testId="infra-tunnels" title={t("proto.infra.remoteOb")} extra={<span>{t("proto.infra.tunnelNote")}</span>} state={f.remoteOb ? undefined : "unconfigured"}>
          {f.remoteOb ? (
            <ul className="space-y-1">
              {f.tunnels.map((tu) => (
                <li key={tu.id} className="grid grid-cols-[minmax(0,1fr)_auto] gap-x-2 rounded bg-bg-2 px-2 py-1 text-xs" data-testid={`tunnel-${tu.id}`}>
                  <span className="truncate font-medium text-slate-100">{tu.name}</span>
                  <StatePill state={tu.state} />
                  <span className="col-span-2 flex flex-wrap gap-x-3 tabular-nums text-slate-400">
                    <span>{tu.peer}</span>
                    <span>
                      {t("proto.infra.rx")} {tu.state === "critical" ? fmtBps(0) : fmtBps(tu.rxBps)}
                    </span>
                    <span>
                      {t("proto.infra.tx")} {tu.state === "critical" ? fmtBps(0) : fmtBps(tu.txBps)}
                    </span>
                  </span>
                </li>
              ))}
            </ul>
          ) : (
            <p className="text-xs text-slate-400" data-testid="remote-ob-off">
              {t("proto.infra.remoteObOff")}
            </p>
          )}
        </Panel>

        <Panel testId="infra-wireless" title={<span className="inline-flex items-center gap-1"><Wifi className="h-3.5 w-3.5" aria-hidden />{t("proto.infra.wireless")}</span>} extra={<span>{t("proto.infra.wirelessCount", { count: f.wireless.length })}</span>}>
          <ul className="space-y-1">
            {f.wireless.map((w) => (
              <li key={w.id} className="flex flex-wrap items-center justify-between gap-x-2 rounded bg-bg-2 px-2 py-1 text-xs">
                <span className="font-medium text-slate-100">{w.ap}</span>
                <span className="text-slate-400">{w.ssid}</span>
                <span className="text-state-degraded">{t(`proto.infra.wirelessKind.${w.kind}`)}</span>
                <span className="tabular-nums text-slate-400">{t("proto.infra.clients", { count: w.clients })}</span>
              </li>
            ))}
          </ul>
        </Panel>
      </div>

      <Panel testId="infra-vlans" title={t("proto.infra.businessVlan")} extra={<span>{t("proto.infra.sviNote")}</span>}>
        <div className="grid grid-cols-1 gap-2 md:grid-cols-3">
          {vlanSeries.map(({ v, s }) => (
            <div key={v.id} className="min-w-0 rounded bg-bg-2 p-2" data-testid={`vlan-${v.id}`}>
              <div className="mb-1 flex flex-wrap items-center justify-between gap-2 text-xs">
                <span className="font-medium text-slate-100">
                  {t("proto.infra.vlanName", { vlan: v.vlan, name: v.name })}
                </span>
                <span className="tabular-nums text-slate-400">{v.gateway}</span>
                <StatePill state={v.state} />
              </div>
              {v.state === "unconfigured" ? (
                <p className="text-xs text-slate-400">{t("proto.infra.unconfiguredHint")}</p>
              ) : (
                <Chart t={s.t} unit="bps" failed={s.failed} height={screen ? 90 : 72} compact series={[{ label: t("proto.infra.rx"), color: "#38BDF8", values: s.v }]} />
              )}
            </div>
          ))}
        </div>
      </Panel>
    </div>
  );
}
