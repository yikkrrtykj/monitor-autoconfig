import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { ErrorText } from "@/components/ErrorText";
import { cn } from "@/lib/utils";
import { LAYOUTS, teamName } from "@/live/layouts";
import { TimeProvider } from "../time";
import { TournamentScreen, layoutById, rowsFor } from "./Bigscreen";

// The event's stage (layout + team positions) is decided on site (Owner
// 2026-12) and set by an operator in 管理 → 本场布局 — never on the event
// view, which referees watch. Saving creates a configuration draft
// (bigscreen.layout + stage_groups, and the seat runtime's players.layout /
// team_order when present) that goes through diff → pre-flight → apply;
// nothing here changes the running screens directly.

export function useEventLayout(ws?: string) {
  const q = useQuery({
    queryKey: ["workspace-detail", ws],
    enabled: !!ws,
    queryFn: ({ signal }) => api<{ stage_layout?: string; stage_groups?: number[][] }>("GET", `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}`, undefined, signal),
  });
  const id = q.data?.stage_layout;
  return { configured: id && LAYOUTS.some((l) => l.id === id) ? id : null, groups: q.data?.stage_groups ?? null, loading: q.isLoading };
}

interface Active {
  revision: { revision: number };
  config: Record<string, unknown> & { bigscreen?: Record<string, unknown>; monitor?: Record<string, unknown> & { players?: Record<string, unknown> } };
}

const same = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

export function StageSetup({ ws, onDirty }: { ws: string; onDirty?: (dirty: boolean) => void }) {
  const { t } = useTranslation();
  const { configured, groups, loading } = useEventLayout(ws);
  const [picked, setPicked] = useState<string | null>(null);
  const layout = layoutById(picked ?? configured);
  // The starting point: the applied order for the event layout, the
  // physical order for any other layout.
  const initial = rowsFor(layout, layout.id === configured ? groups : null);
  const [rows, setRows] = useState<number[][]>(initial);
  const initialKey = JSON.stringify(initial);
  useEffect(() => setRows(JSON.parse(initialKey) as number[][]), [initialKey]);
  // Unsaved: another layout picked or the order changed.
  const dirty = (configured !== null && layout.id !== configured) || !same(rows, initial);
  // A Workspace without an event layout can save the default as one.
  const canSave = dirty || configured === null;
  useEffect(() => onDirty?.(dirty), [dirty, onDirty]);
  useEffect(() => () => onDirty?.(false), [onDirty]);
  const teams = layout.groups.flat().sort((a, b) => a - b);
  const base = `/api/v2/workspaces/${encodeURIComponent(ws)}/config`;
  const name = (id: string) => t(`proto.layouts.${id}` as "proto.layouts.match-5v5");

  // Choosing a team for a slot swaps it with the slot that held it, so the
  // order stays a permutation of the layout's teams.
  const place = (ri: number, i: number, team: number) => {
    setRows((prev) => {
      const next = prev.map((r) => [...r]);
      const from = next.flatMap((r, rj) => r.map((x, j) => [rj, j, x] as const)).find(([, , x]) => x === team);
      const cur = next[ri]?.[i];
      if (!from || cur === undefined) return prev;
      const [rj, j] = from;
      (next[rj] as number[])[j] = cur;
      (next[ri] as number[])[i] = team;
      return next;
    });
  };

  const save = useMutation({
    mutationFn: async () => {
      const active = await api<Active>("GET", base);
      const body = structuredClone(active.config);
      body.bigscreen = { ...(body.bigscreen ?? {}), layout: layout.id, stage_groups: rows };
      // Keep the seat runtime on the same stage (pre-flight warns otherwise).
      if (body.monitor?.players) body.monitor = { ...body.monitor, players: { ...body.monitor.players, layout: layout.id, team_order: rows.flat() } };
      return api<{ id: string }>("POST", `${base}/drafts`, { expected_version: 0, base_revision: active.revision.revision, body });
    },
    onSuccess: (d) => {
      onDirty?.(false);
      window.location.hash = `#/admin?tab=config&draft=${encodeURIComponent(d.id)}`;
    },
  });

  if (loading) return null;
  return (
    <div className="grid grid-cols-1 gap-2" data-testid="stage-setup">
      <section className="rounded-md border border-bg-3 bg-bg-1 p-2 text-xs" data-testid="team-order-editor" data-layout={layout.id}>
        <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
          <h2 className="text-[13px] font-semibold text-slate-100">{t("proto.stage.title")}</h2>
          <span className="text-slate-400" data-testid="stage-applied">
            {configured ? t("proto.stage.applied", { name: name(configured) }) : t("proto.stage.notApplied")}
          </span>
        </div>
        <div className="mb-2 flex flex-wrap items-center gap-1" role="radiogroup" aria-label={t("proto.stage.layout")}>
          <span className="w-14 shrink-0 text-slate-500">{t("proto.stage.layout")}</span>
          {LAYOUTS.map((l) => (
            <button
              key={l.id}
              type="button"
              role="radio"
              aria-checked={layout.id === l.id}
              className={cn("inline-flex h-7 items-center gap-1 rounded border px-2", layout.id === l.id ? "border-sky-500/60 bg-bg-3 text-slate-100" : "border-bg-3 text-slate-400 hover:bg-bg-2")}
              onClick={() => setPicked(l.id)}
              data-testid={`stage-layout-${l.id}`}
              data-configured={l.id === configured ? "true" : "false"}
            >
              {l.id === configured ? <span className="h-1.5 w-1.5 rounded-full bg-sky-400" aria-hidden /> : null}
              {name(l.id)}
            </button>
          ))}
        </div>
        <p className="mb-2 text-slate-400">{t("proto.stage.hint")}</p>
        <div className="grid gap-1">
          {rows.map((row, ri) => (
            <div key={ri} className="flex flex-wrap items-center gap-1" data-testid={`order-row-${ri}`}>
              <span className="w-14 shrink-0 text-slate-500">{t("proto.stage.row", { n: ri + 1 })}</span>
              {row.map((team, i) => (
                <select
                  key={i}
                  className="h-7 rounded border border-bg-3 bg-bg-0 px-1 text-slate-200"
                  value={team}
                  onChange={(e) => place(ri, i, Number(e.target.value))}
                  aria-label={t("proto.stage.slot", { row: ri + 1, slot: i + 1 })}
                  data-testid={`order-slot-${ri}-${i}`}
                >
                  {teams.map((n) => (
                    <option key={n} value={n}>
                      {teamName(n)}
                    </option>
                  ))}
                </select>
              ))}
            </div>
          ))}
        </div>
        <div className="mt-2 flex flex-wrap items-center gap-2">
          <Button size="sm" disabled={!canSave || save.isPending} onClick={() => save.mutate()} data-testid="order-save" aria-busy={save.isPending}>
            {t("proto.stage.save")}
          </Button>
          <Button size="sm" variant="outline" onClick={() => setRows(layout.groups.map((r) => [...r]))} data-testid="order-reset">
            {t("proto.stage.reset")}
          </Button>
          <Button
            size="sm"
            variant="ghost"
            disabled={!dirty}
            onClick={() => {
              setPicked(null);
              setRows(rowsFor(layoutById(configured), groups));
            }}
            data-testid="order-discard"
          >
            {t("proto.stage.discard")}
          </Button>
          <ErrorText error={save.error} />
        </div>
      </section>
      {/* What the referees' screen will show once this draft is applied. */}
      <section className="flex min-h-0 flex-col rounded-md border border-bg-3" data-testid="stage-preview">
        <p className="border-b border-bg-3 px-2 py-1 text-xs text-slate-400">{t("proto.stage.preview")}</p>
        {/* The screen's own 16:9 proportions, so the preview is what the
            referees' screen shows (stacked on a phone). */}
        <div className="min-h-0 sm:aspect-[16/9] sm:overflow-hidden">
          <TimeProvider locked>
            <TournamentScreen preview={{ layoutId: layout.id, groups: rows }} />
          </TimeProvider>
        </div>
      </section>
    </div>
  );
}
