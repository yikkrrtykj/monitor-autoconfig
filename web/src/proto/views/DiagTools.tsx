import { useState } from "react";
import { useTranslation } from "react-i18next";
import { Play, RefreshCw, Square } from "lucide-react";
import { ErrorText } from "@/components/ErrorText";
import { ApiError } from "@/lib/api";
import { roleFor, useSession } from "@/lib/session";
import { cn } from "@/lib/utils";
import { iperfActive, useDHCP, useDHCPActions, useIPerf, useIPerfActions, type DHCPPool, type IPerfTask } from "@/live/diagnostics";
import { fmtBytes, fmtDateTime, fmtPct } from "../format";
import { Panel } from "../ui";

// V2.0-D F01: the V1 /dhcp pool view and iPerf3, on the Go runtimes (never
// simulated data). Pools are a metrics read; leases (addresses and MAC),
// the login test, a forced refresh and iPerf need Admin / Operator.

const btn = "inline-flex h-7 items-center gap-1 rounded border border-bg-3 bg-bg-2 px-2 text-xs text-slate-200 hover:bg-bg-3 disabled:opacity-50";
const levelText: Record<string, string> = { good: "text-state-normal", warn: "text-state-degraded", bad: "text-state-critical" };

function useCanRun(ws: string | undefined): boolean {
  const s = useSession();
  const r = roleFor(s.data, ws);
  return r === "admin" || r === "operator";
}

function useCode() {
  const { t, i18n } = useTranslation();
  return (code: string | undefined | null) => {
    if (!code) return "";
    const k = `live.code.${code}`;
    return i18n.exists(k) ? t(k as "live.code.dhcp_timeout") : code;
  };
}

function PoolRow({ p }: { p: DHCPPool }) {
  const { t } = useTranslation();
  const conflicts = p.conflicts ?? [];
  return (
    <tr className="border-t border-bg-3" data-testid={`dhcp-pool-${p.name}`} data-level={p.level}>
      <td className="py-0.5 pr-2 font-medium text-slate-200">{p.name}</td>
      <td className="pr-2 font-mono text-[11px] text-slate-400">{p.subnet ?? "—"}</td>
      <td className="pr-2 font-mono text-[11px] text-slate-400">{p.range}</td>
      <td className="pr-2 text-right tabular-nums">{p.total}</td>
      <td className="pr-2 text-right tabular-nums">{p.leased}</td>
      <td className="pr-2 text-right tabular-nums">{p.excluded}</td>
      <td className="pr-2 text-right tabular-nums">{p.available}</td>
      <td className={cn("pr-2 text-right font-semibold tabular-nums", levelText[p.level])}>
        {fmtPct(p.utilization, 1)} <span className="sr-only">{t(`live.dhcp.level.${p.level}`)}</span>
      </td>
      <td className="text-[11px] text-state-degraded">{conflicts.length ? t("live.dhcp.conflictsN", { n: conflicts.length }) : ""}</td>
    </tr>
  );
}

export function DHCPPanel({ ws }: { ws?: string }) {
  const { t, i18n } = useTranslation();
  const code = useCode();
  const can = useCanRun(ws);
  const q = useDHCP(ws);
  const act = useDHCPActions(ws);
  const v = q.data;
  const d = v?.dashboard;
  const state = q.error ? "error" : (v?.state ?? "unknown");
  const busy = act.refresh.isPending || act.leases.isPending || act.test.isPending || act.probeHostKey.isPending;
  const rateLimitSec = v?.rate_limited ? v.retry_after_seconds : act.leases.data?.rate_limited ? act.leases.data.retry_after_seconds : undefined;
  const hostKeyStatus = v?.ssh_host_key_status;
  const hostKeyTone = hostKeyStatus === "trusted" ? "text-state-normal" : hostKeyStatus === "mismatch" ? "text-state-critical" : "text-state-degraded";
  return (
    <Panel
      testId="diag-dhcp"
      title={t("proto.diag.dhcp")}
      state={state === "valid" ? "normal" : state === "stale" ? "stale" : state === "unconfigured" ? "unconfigured" : state === "error" ? "critical" : "unknown"}
      extra={
        <>
          <span data-testid="dhcp-state" data-state={state}>
            {t(`live.dhcp.state.${state}` as "live.dhcp.state.valid")}
          </span>
          {can && v?.configured ? (
            <>
              <button type="button" className={btn} disabled={busy} onClick={() => act.refresh.mutate()} data-testid="dhcp-refresh">
                <RefreshCw className="h-3.5 w-3.5" aria-hidden />
                {t("live.dhcp.refresh")}
              </button>
              <button type="button" className={btn} disabled={busy} onClick={() => act.leases.mutate()} data-testid="dhcp-leases">
                {t("live.dhcp.leases")}
              </button>
              <button type="button" className={btn} disabled={busy} onClick={() => act.test.mutate()} data-testid="dhcp-test">
                {t("live.dhcp.test")}
              </button>
              {v.kind === "cisco_ssh" ? (
                <button type="button" className={btn} disabled={busy} onClick={() => act.probeHostKey.mutate(undefined)} data-testid="dhcp-probe-hostkey">
                  {t("live.dhcp.probeHostKey")}
                </button>
              ) : null}
            </>
          ) : null}
        </>
      }
    >
      {q.error ? (
        <ErrorText error={q.error} />
      ) : !v ? (
        <p className="text-xs text-slate-400">{t("live.status.loading")}</p>
      ) : !v.configured ? (
        <p className="text-xs text-slate-400" data-testid="dhcp-unconfigured">
          {t("live.dhcp.unconfigured")}
        </p>
      ) : (
        <div className="space-y-1.5 text-xs">
          <p className="flex flex-wrap items-center gap-x-3 text-slate-400" data-testid="dhcp-freshness">
            <span data-testid="dhcp-kind">{t(`live.dhcp.kind.${v.kind ?? "kea"}` as "live.dhcp.kind.kea")}</span>
            {hostKeyStatus ? (
              <span className={hostKeyTone} data-testid="dhcp-ssh-hostkey-status" data-status={hostKeyStatus}>
                {t(`live.dhcp.hostKeyStatus.${hostKeyStatus}` as "live.dhcp.hostKeyStatus.trusted")}
                {v.ssh_host_key_fingerprint ? ` · ${v.ssh_host_key_fingerprint}` : ""}
              </span>
            ) : null}
            {v.captured_at ? <span>{t("live.dhcp.captured", { time: fmtDateTime(Math.floor(Date.parse(v.captured_at) / 1000), i18n.language), age: Math.round(v.cache_age_seconds) })}</span> : null}
            <span>{t("live.dhcp.every", { s: v.refresh_seconds })}</span>
            {v.refreshing ? <span className="text-sky-300">{t("live.dhcp.refreshing")}</span> : null}
          </p>
          {rateLimitSec ? (
            <p className="text-state-degraded" data-testid="dhcp-rate-limited">
              {t("live.dhcp.rateLimitedNotice", { s: rateLimitSec })}
            </p>
          ) : null}
          {v.error ? (
            <p className="text-state-critical" data-testid="dhcp-error" data-code={v.error}>
              {code(v.error)}
              {v.dashboard ? ` · ${t("live.dhcp.lastGood")}` : ""}
            </p>
          ) : null}
          {d ? (
            <>
              <p className="tabular-nums text-slate-300" data-testid="dhcp-summary">
                {t("live.dhcp.summary", {
                  pools: d.summary.pool_count,
                  leased: d.summary.leased,
                  total: d.summary.total,
                  available: d.summary.available,
                  util: fmtPct(d.summary.utilization, 1),
                  conflicts: d.summary.conflict_count,
                  attention: d.summary.attention,
                })}
              </p>
              {(d.pools ?? []).length ? (
                <div className="overflow-x-auto">
                  <table className="w-full min-w-[34rem] text-left" data-testid="dhcp-pools">
                    <thead className="text-[11px] text-slate-500">
                      <tr>
                        <th className="pr-2 font-normal">{t("live.dhcp.pool")}</th>
                        <th className="pr-2 font-normal">{t("live.dhcp.subnet")}</th>
                        <th className="pr-2 font-normal">{t("live.dhcp.range")}</th>
                        <th className="pr-2 text-right font-normal">{t("live.dhcp.total")}</th>
                        <th className="pr-2 text-right font-normal">{t("live.dhcp.leased")}</th>
                        <th className="pr-2 text-right font-normal">{t("live.dhcp.excluded")}</th>
                        <th className="pr-2 text-right font-normal">{t("live.dhcp.available")}</th>
                        <th className="pr-2 text-right font-normal">{t("live.dhcp.utilization")}</th>
                        <th className="font-normal">{t("live.dhcp.conflicts")}</th>
                      </tr>
                    </thead>
                    <tbody>
                      {(d.pools ?? []).map((p) => (
                        <PoolRow key={p.name} p={p} />
                      ))}
                    </tbody>
                  </table>
                </div>
              ) : (
                <p className="text-slate-400">{t("live.dhcp.noPools")}</p>
              )}
              {(d.warnings ?? []).map((w) => (
                <p key={w} className="text-state-degraded">
                  {t("live.dhcp.warning", { what: w.replace(/^unsupported:/, "") })}
                </p>
              ))}
            </>
          ) : null}
          {act.refresh.error || act.leases.error || act.test.error || act.probeHostKey.error ? (
            <ErrorText error={act.refresh.error ?? act.leases.error ?? act.test.error ?? act.probeHostKey.error} />
          ) : null}
          {act.probeHostKey.data ? (
            <p className="font-mono text-[11px] text-sky-300" data-testid="dhcp-probe-result">
              {t("live.dhcp.probeResult", {
                keyType: act.probeHostKey.data.key_type,
                fingerprint: act.probeHostKey.data.fingerprint_sha256,
                status: t(`live.dhcp.probeStatus.${act.probeHostKey.data.status}` as "live.dhcp.probeStatus.untrusted"),
              })}
            </p>
          ) : null}
          {act.test.data ? (
            <p className="text-state-normal" data-testid="dhcp-test-result">
              {act.test.data.host_key_fingerprint
                ? t("live.dhcp.testOkSsh", { level: act.test.data.privilege_level ?? "—", ms: act.test.data.latency_ms, fingerprint: act.test.data.host_key_fingerprint })
                : t("live.dhcp.testOk", { level: act.test.data.privilege_level ?? "—", ms: act.test.data.latency_ms })}
            </p>
          ) : null}
          {act.leases.data ? (
            <div data-testid="dhcp-lease-table">
              <h3 className="mt-1 font-semibold text-slate-300">{t("live.dhcp.bindingsN", { n: (act.leases.data.bindings ?? []).length })}</h3>
              <ul className="max-h-48 overflow-auto font-mono text-[11px] text-slate-300">
                {(act.leases.data.bindings ?? []).slice(0, 500).map((b) => (
                  <li key={b.ip}>
                    {b.ip} · {b.detail}
                  </li>
                ))}
              </ul>
              {act.leases.data.arp_warning ? <p className="text-state-degraded">{code(act.leases.data.arp_warning)}</p> : null}
            </div>
          ) : null}
          {!can ? <p className="text-[11px] text-slate-500">{t("live.dhcp.operatorOnly")}</p> : null}
        </div>
      )}
    </Panel>
  );
}

function TaskView({ task }: { task: IPerfTask }) {
  const { t } = useTranslation();
  const code = useCode();
  return (
    <div className="space-y-1" data-testid="iperf-task" data-state={task.state}>
      <p className="flex flex-wrap gap-x-3 text-slate-300">
        <span className="font-medium">{task.label || task.server}</span>
        <span>{t(`live.iperf.state.${task.state}` as "live.iperf.state.running")}</span>
        {iperfActive(task) ? (
          <span className="tabular-nums" data-testid="iperf-progress">
            {t("live.iperf.progress", { phase: t(`live.iperf.phase.${task.phase}` as "live.iperf.phase.upload"), port: task.current_port ?? "—", pct: Math.round(task.percent) })}
          </span>
        ) : null}
        {task.message && task.state !== "complete" ? <span className="text-state-degraded">{code(task.message)}</span> : null}
      </p>
      {iperfActive(task) ? (
        <div className="h-1.5 w-full overflow-hidden rounded bg-bg-3" aria-hidden>
          <div className="h-full bg-sky-500 transition-[width]" style={{ width: `${Math.min(100, Math.max(0, task.percent))}%` }} />
        </div>
      ) : null}
      {(task.results ?? []).length ? (
        <table className="w-full text-left tabular-nums" data-testid="iperf-results">
          <thead className="text-[11px] text-slate-500">
            <tr>
              <th className="pr-2 font-normal">{t("live.iperf.direction")}</th>
              <th className="pr-2 font-normal">{t("live.iperf.port")}</th>
              <th className="pr-2 text-right font-normal">{t("live.iperf.mbps")}</th>
              <th className="pr-2 text-right font-normal">{t("live.iperf.retransmits")}</th>
              <th className="text-right font-normal">{t("live.iperf.bytes")}</th>
            </tr>
          </thead>
          <tbody>
            {(task.results ?? []).map((r) => (
              <tr key={r.direction} className="border-t border-bg-3" data-testid={`iperf-result-${r.direction}`}>
                <td className="pr-2">{t(`live.iperf.dir.${r.direction}` as "live.iperf.dir.upload")}</td>
                <td className="pr-2">{r.port}</td>
                <td className="pr-2 text-right font-semibold text-slate-100">{r.mbps.toFixed(2)}</td>
                <td className="pr-2 text-right">{r.retransmits}</td>
                <td className="text-right">{fmtBytes(r.bytes)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ) : null}
    </div>
  );
}

export function IPerfPanel({ ws }: { ws?: string }) {
  const { t } = useTranslation();
  const can = useCanRun(ws);
  const q = useIPerf(can ? ws : undefined);
  const act = useIPerfActions(ws);
  const st = q.data;
  const [server, setServer] = useState("");
  const [custom, setCustom] = useState("");
  const [ports, setPorts] = useState("");
  const [duration, setDuration] = useState(10);
  const [parallel, setParallel] = useState(10);
  const [direction, setDirection] = useState<"both" | "upload" | "download">("both");
  const sel = "h-7 rounded border border-bg-3 bg-bg-1 px-1 text-xs text-slate-200";
  const current = st?.current ?? null;
  const running = iperfActive(current);
  const target = server === "__custom" ? custom.trim() : server || st?.servers[0]?.server || "";
  const lim = st?.limits ?? {};

  let body: React.ReactNode;
  if (!can) body = <p className="text-xs text-slate-400" data-testid="iperf-denied">{t("live.iperf.operatorOnly")}</p>;
  else if (q.error) body = q.error instanceof ApiError && q.error.status === 503 ? <p className="text-xs text-slate-400" data-testid="iperf-unavailable">{t("live.iperf.unavailable")}</p> : <ErrorText error={q.error} />;
  else if (!st) body = <p className="text-xs text-slate-400">{t("live.status.loading")}</p>;
  else if (!st.enabled) body = <p className="text-xs text-slate-400" data-testid="iperf-disabled">{t("live.iperf.disabled")}</p>;
  else
    body = (
      <div className="space-y-2 text-xs">
        <div className="flex flex-wrap items-end gap-2">
          <label className="flex flex-col gap-0.5 text-slate-400">
            {t("live.iperf.server")}
            <select className={sel} value={server || st.servers[0]?.server || ""} onChange={(e) => setServer(e.target.value)} data-testid="iperf-server" disabled={running}>
              {st.servers.map((s) => (
                <option key={s.server} value={s.server}>
                  {s.label || s.server}
                </option>
              ))}
              {st.allow_custom ? <option value="__custom">{t("live.iperf.custom")}</option> : null}
            </select>
          </label>
          {server === "__custom" ? (
            <label className="flex flex-col gap-0.5 text-slate-400">
              {t("live.iperf.host")}
              <input className={cn(sel, "w-44")} value={custom} onChange={(e) => setCustom(e.target.value)} data-testid="iperf-host" disabled={running} />
            </label>
          ) : null}
          <label className="flex flex-col gap-0.5 text-slate-400">
            {t("live.iperf.ports")}
            <input className={cn(sel, "w-24")} placeholder={st.servers.find((s) => s.server === target)?.ports ?? "5201-5210"} value={ports} onChange={(e) => setPorts(e.target.value)} data-testid="iperf-ports" disabled={running} />
          </label>
          <label className="flex flex-col gap-0.5 text-slate-400">
            {t("live.iperf.duration", { min: lim.min_duration ?? 3, max: lim.max_duration ?? 30 })}
            <input type="number" className={cn(sel, "w-16")} min={lim.min_duration ?? 3} max={lim.max_duration ?? 30} value={duration} onChange={(e) => setDuration(Number(e.target.value))} data-testid="iperf-duration" disabled={running} />
          </label>
          <label className="flex flex-col gap-0.5 text-slate-400">
            {t("live.iperf.parallel", { min: lim.min_parallel ?? 1, max: lim.max_parallel ?? 20 })}
            <input type="number" className={cn(sel, "w-16")} min={lim.min_parallel ?? 1} max={lim.max_parallel ?? 20} value={parallel} onChange={(e) => setParallel(Number(e.target.value))} data-testid="iperf-parallel" disabled={running} />
          </label>
          <label className="flex flex-col gap-0.5 text-slate-400">
            {t("live.iperf.direction")}
            <select className={sel} value={direction} onChange={(e) => setDirection(e.target.value as "both")} data-testid="iperf-direction" disabled={running}>
              {(["both", "upload", "download"] as const).map((d) => (
                <option key={d} value={d}>
                  {t(`live.iperf.dir.${d}`)}
                </option>
              ))}
            </select>
          </label>
          {running && current ? (
            <button type="button" className={btn} onClick={() => act.stop.mutate(current.task_id)} disabled={act.stop.isPending} data-testid="iperf-stop">
              <Square className="h-3.5 w-3.5" aria-hidden />
              {t("live.iperf.stop")}
            </button>
          ) : (
            <button
              type="button"
              className={btn}
              disabled={!target || st.busy || act.start.isPending}
              onClick={() => act.start.mutate({ server: target, ports: ports || undefined, duration, parallel, direction })}
              data-testid="iperf-start"
            >
              <Play className="h-3.5 w-3.5" aria-hidden />
              {t("live.iperf.start")}
            </button>
          )}
        </div>
        <p className="text-[11px] text-slate-500">{t("live.iperf.note", { max: lim.max_seconds ?? 90 })}</p>
        {st.busy_elsewhere ? <p className="text-state-degraded" data-testid="iperf-busy-elsewhere">{t("live.iperf.busyElsewhere")}</p> : null}
        {act.start.error || act.stop.error ? <ErrorText error={act.start.error ?? act.stop.error} /> : null}
        {current ? <TaskView task={current} /> : null}
        {(st.history ?? []).filter((h) => h.task_id !== current?.task_id).length ? (
          <details>
            <summary className="cursor-pointer text-slate-400">{t("live.iperf.history")}</summary>
            <div className="mt-1 space-y-2">
              {(st.history ?? [])
                .filter((h) => h.task_id !== current?.task_id)
                .map((h) => (
                  <TaskView key={h.task_id} task={h} />
                ))}
            </div>
          </details>
        ) : null}
      </div>
    );
  return (
    <Panel testId="diag-iperf" title={t("proto.diag.iperf")} state={running ? "normal" : undefined}>
      {body}
    </Panel>
  );
}
