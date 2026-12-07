import { useMemo } from "react";
import { useTranslation } from "react-i18next";
import { Check } from "lucide-react";
import { cn } from "@/lib/utils";
import { findLayout, rowsFor, teamName } from "@/live/layouts";
import { domainView, useLive, useNow } from "@/live/live";
import { seatReadiness, STAGES, type PingFacts, type PlayersView, type Readiness, type SeatReadiness } from "@/live/readiness";
import type { PingView } from "@/live/infra";
import { statusOf, useStage } from "@/live/tournament";
import { DataState } from "./Bigscreen";

// Pre-match check for the referees: is every seat connected to the LAN?
// One answer per seat along the discovery chain (port description "team
// X-Y" → link up → address from ARP + MAC table → Ping). No event history:
// players unplug all the time during a match; this is the before-the-start
// confirmation. V2.0-D: on the published players view (live/readiness.ts
// has the mapping and what is not verifiable); the stage is the applied
// event stage (D-R01).

type Seat = SeatReadiness;

const ORDER: Readiness[] = ["no_port", "link_down", "no_address", "no_ping", "conflict", "unknown"];

const tone: Record<Readiness, string> = {
  ready: "border-state-normal/50 text-state-normal",
  no_ping: "border-state-critical/70 bg-state-critical/10 text-state-critical",
  no_address: "border-state-degraded/70 bg-state-degraded/10 text-state-degraded",
  link_down: "border-state-critical/70 bg-state-critical/10 text-state-critical",
  no_port: "border-slate-500/60 bg-slate-500/10 text-slate-300",
  conflict: "border-state-critical/70 bg-state-critical/10 text-state-critical",
  unknown: "border-state-unknown/60 bg-slate-500/10 text-slate-400",
};

export function ReadinessBoard({ ws }: { ws?: string }) {
  const { t } = useTranslation();
  const now = useNow();
  const stage = useStage(ws);
  const live = useLive(ws);
  const players = domainView<PlayersView>(live, "players", now);
  const pingDomain = domainView<PingView>(live, "ping", now);
  const layout = findLayout(stage.data?.stage_layout);
  const rows = layout ? rowsFor(layout, stage.data?.stage_groups) : [];
  const discovery = players.body?.discovery ?? "";
  const all = useMemo(() => {
    if (!layout) return [] as Seat[];
    const bySeat = new Map<string, PlayersView["teams"][number]["seats"][number]>();
    for (const tm of players.body?.teams ?? []) for (const x of tm.seats) bySeat.set(`${tm.team}-${x.seat}`, x);
    const stale = players.status !== "valid";
    const facts: PingFacts = {
      reasons: new Map((pingDomain.body?.targets ?? []).filter((x) => x.job === "player-ping").map((x) => [x.key, x.reason])),
      jobFault: pingDomain.status !== "valid" || !!pingDomain.body?.source_errors?.["player-ping"],
    };
    const out: Seat[] = [];
    for (const team of layout.groups.flat())
      for (let seat = 1; seat <= layout.teamSize; seat++) {
        const r = seatReadiness(team, seat, bySeat.get(`${team}-${seat}`), discovery, facts, !stale);
        // An expired view never confirms a seat as connected.
        out.push(stale && r.readiness === "ready" ? { ...r, readiness: "unknown" } : r);
      }
    return out;
  }, [layout, players.body, players.status, discovery, pingDomain.body, pingDomain.status]);
  const byTeam = useMemo(() => {
    const m = new Map<number, Seat[]>();
    for (const s of all) m.set(s.team, [...(m.get(s.team) ?? []), s]);
    return m;
  }, [all]);
  const stageStatus = statusOf(stage);
  if (stageStatus !== "valid") return <DataState status={stageStatus} testId="precheck-state" />;
  if (!layout) return <DataState status="unconfigured" testId="precheck-state" />;
  if (players.status === "loading" || players.status === "denied" || players.status === "error") return <DataState status={players.status} testId="precheck-state" />;
  if (players.status === "unavailable")
    return (
      <DataState status="unavailable" testId="precheck-state">
        <span className="text-xs">{t("proto.precheck.noPlayers")}</span>
      </DataState>
    );
  const ready = all.filter((s) => s.readiness === "ready").length;
  const problems = ORDER.flatMap((r) => all.filter((s) => s.readiness === r));
  const allReady = problems.length === 0;
  return (
    <div className="flex h-full min-h-0 flex-col gap-2 overflow-auto p-2" data-testid="precheck" data-ready={ready} data-total={all.length} data-status={players.status} data-discovery={discovery}>
      <header className={cn("flex flex-wrap items-center gap-x-6 gap-y-1 rounded-md border px-3 py-2", allReady ? "border-state-normal/60 bg-state-normal/10" : "border-state-critical/60 bg-state-critical/10")}>
        <span className="text-[clamp(18px,1.6vw,40px)] font-semibold tabular-nums text-slate-100" data-testid="precheck-summary">
          {t("proto.precheck.connected", { n: ready, total: all.length })}
        </span>
        <span className={cn("text-[clamp(13px,1vw,24px)] font-semibold", allReady ? "text-state-normal" : "text-state-critical")} data-testid="precheck-verdict">
          {allReady ? t("proto.precheck.allReady") : t("proto.precheck.notReady", { n: problems.length })}
        </span>
        <span className="flex flex-wrap gap-3 text-[clamp(11px,0.8vw,18px)] text-slate-400">
          {ORDER.map((r) => (
            <span key={r} data-testid={`precheck-count-${r}`}>
              {t(`proto.precheck.reason.${r}`)} {r === "link_down" && discovery.startsWith("arp_fdb") ? `${all.filter((s) => s.readiness === r).length}*` : all.filter((s) => s.readiness === r).length}
            </span>
          ))}
        </span>
      </header>
      <section className="flex flex-wrap items-center gap-x-1 gap-y-1 text-[clamp(11px,0.8vw,18px)]" data-testid="precheck-stages" aria-label={t("proto.precheck.stagesTitle")}>
        {STAGES.map((st, i) => {
          const n = all.filter((s) => s.stage === "complete" || STAGES.indexOf(s.stage as (typeof STAGES)[number]) > i).length;
          return (
            <span key={st} className="inline-flex items-center gap-1">
              {i ? <span className="text-slate-600" aria-hidden>→</span> : null}
              <span className={cn("rounded border px-1.5 py-0.5 tabular-nums", n === all.length ? "border-state-normal/50 text-state-normal" : "border-state-degraded/60 text-state-degraded")} data-testid={`precheck-stage-${st}`} data-n={n}>
                {t(`proto.precheck.stage.${st}`)} {n}/{all.length}
              </span>
            </span>
          );
        })}
        <span className="ml-3 rounded border border-slate-500/60 px-1.5 py-0.5 tabular-nums text-slate-300" data-testid="precheck-flag-unverified_port" data-n={all.filter((s) => s.flags.unverified_port).length}>
          {t("proto.precheck.flag.unverified_port")} {all.filter((s) => s.flags.unverified_port).length}
        </span>
        <span className="rounded border border-state-unknown/60 px-1.5 py-0.5 tabular-nums text-slate-300" data-testid="precheck-flag-source_fault" data-n={all.filter((s) => s.flags.source_fault).length}>
          {t("proto.precheck.flag.source_fault")} {all.filter((s) => s.flags.source_fault).length}
        </span>
      </section>
      <p className="text-xs text-slate-400">{t("proto.precheck.hint")}</p>
      <p className="text-xs text-slate-500" data-testid="precheck-unverified">
        {discovery.startsWith("arp_fdb") ? t("proto.precheck.linkUnverified") : t("proto.precheck.staticDiscovery")}
      </p>
      <div className="grid gap-1.5">
        {rows.map((row, ri) => (
          <div key={ri} className="grid gap-1.5" style={{ gridTemplateColumns: `repeat(auto-fit, minmax(${layout.teamSize > 4 ? 300 : 200}px, 1fr))` }} data-testid={`precheck-row-${ri}`}>
            {row.map((team) => {
              const ss = byTeam.get(team) ?? [];
              const ok = ss.every((s) => s.readiness === "ready");
              return (
                <section key={team} className={cn("rounded-md border bg-bg-1 p-1.5", ok ? "border-bg-3" : "border-state-critical/70")} data-testid={`precheck-team-${team}`} data-ready={ok}>
                  <h3 className="mb-1 flex items-center justify-between text-[clamp(12px,0.9vw,22px)] font-semibold text-slate-100">
                    {teamName(team)}
                    <span className={cn("text-[0.85em] tabular-nums", ok ? "text-state-normal" : "text-state-critical")}>
                      {ss.filter((s) => s.readiness === "ready").length}/{ss.length}
                    </span>
                  </h3>
                  <ul className="grid gap-1" style={{ gridTemplateColumns: `repeat(${Math.min(ss.length, 5)}, minmax(0, 1fr))` }}>
                    {ss.map((s) => (
                      <li
                        key={s.seat}
                        className={cn("flex min-w-0 flex-col items-center rounded border px-1 py-0.5 text-center", tone[s.readiness])}
                        title={`${teamName(s.team)} · ${s.seat}${s.port ? ` · ${s.port} "${s.description}"` : ""}${s.address ? ` · ${s.address}` : ""}`}
                        data-testid={`precheck-seat-${team}-${s.seat}`}
                        data-readiness={s.readiness}
                        data-stage={s.stage}
                        data-unverified={s.flags.unverified_port ? "true" : "false"}
                        data-source-fault={s.flags.source_fault ? "true" : "false"}
                      >
                        <span className="text-[clamp(12px,0.9vw,22px)] font-semibold tabular-nums">{s.seat}</span>
                        <span className="w-full truncate text-[clamp(10px,0.65vw,15px)]">
                          {s.readiness === "ready" ? <Check className="mx-auto h-[1.1em] w-[1.1em]" aria-label={t("proto.precheck.reason.ready")} /> : t(`proto.precheck.short.${s.readiness}`)}
                        </span>
                      </li>
                    ))}
                  </ul>
                </section>
              );
            })}
          </div>
        ))}
      </div>
      {problems.length ? (
        <section className="rounded-md border border-bg-3 bg-bg-1 p-2" data-testid="precheck-problems">
          <h2 className="mb-1 text-sm font-semibold text-slate-100">{t("proto.precheck.problemsTitle")}</h2>
          <div className="overflow-x-auto">
            <table className="w-full text-xs">
              <thead className="text-left text-slate-500">
                <tr>
                  <th className="py-0.5 pr-3 font-normal">{t("proto.precheck.col.seat")}</th>
                  <th className="py-0.5 pr-3 font-normal">{t("proto.precheck.col.reason")}</th>
                  <th className="py-0.5 pr-3 font-normal">{t("proto.precheck.col.stage")}</th>
                  <th className="py-0.5 pr-3 font-normal">{t("proto.precheck.col.port")}</th>
                  <th className="py-0.5 pr-3 font-normal">{t("proto.precheck.col.address")}</th>
                  <th className="py-0.5 font-normal">{t("proto.precheck.col.action")}</th>
                </tr>
              </thead>
              <tbody>
                {problems.map((s) => (
                  <tr key={`${s.team}-${s.seat}`} className="border-t border-bg-3 text-slate-300" data-testid={`precheck-problem-${s.team}-${s.seat}`}>
                    <td className="py-0.5 pr-3 whitespace-nowrap">
                      {teamName(s.team)} · {s.seat}
                    </td>
                    <td className="py-0.5 pr-3 whitespace-nowrap">{t(`proto.precheck.reason.${s.readiness}`)}</td>
                    <td className="py-0.5 pr-3 whitespace-nowrap" data-testid={`precheck-problem-stage-${s.team}-${s.seat}`}>
                      {s.stage === "complete" ? t("proto.precheck.stage.complete") : t("proto.precheck.stageMissing", { stage: t(`proto.precheck.stage.${s.stage}`) })}
                      {s.flags.unverified_port ? ` · ${t("proto.precheck.flag.unverified_port")}` : ""}
                      {s.flags.source_fault ? ` · ${t("proto.precheck.flag.source_fault")}` : ""}
                    </td>
                    <td className="py-0.5 pr-3 whitespace-nowrap">{s.port ? `${s.port} "${s.description}"` : "—"}</td>
                    <td className="py-0.5 pr-3 whitespace-nowrap">{s.address ?? "—"}</td>
                    <td className="py-0.5">{t(`proto.precheck.action.${s.readiness}` as "proto.precheck.action.link_down")}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </section>
      ) : null}
    </div>
  );
}
