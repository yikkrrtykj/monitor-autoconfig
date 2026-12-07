import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { ErrorText } from "@/components/ErrorText";
import { teamName } from "../fixtures";
import { layoutById } from "./Bigscreen";

// Team order on the stage, set on site (Owner 2026-12): the rows keep the
// layout's physical shape; only which team stands where changes. Saving
// creates a configuration draft (bigscreen.layout + stage_groups, and the
// seat runtime's players.layout / team_order when present) that goes
// through the normal diff → pre-flight → apply transaction; nothing here
// changes the running screens directly.

interface Active {
  revision: { revision: number };
  config: Record<string, unknown> & { bigscreen?: Record<string, unknown>; monitor?: Record<string, unknown> & { players?: Record<string, unknown> } };
}

export function TeamOrderEditor({ ws, layoutId, initial, onCancel }: { ws: string; layoutId: string; initial: number[][]; onCancel: () => void }) {
  const { t } = useTranslation();
  const layout = layoutById(layoutId);
  const [rows, setRows] = useState<number[][]>(() => initial.map((r) => [...r]));
  const teams = layout.groups.flat().sort((a, b) => a - b);
  const base = `/api/v2/workspaces/${encodeURIComponent(ws)}/config`;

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
      window.location.hash = `#/admin?tab=config&draft=${encodeURIComponent(d.id)}`;
    },
  });

  return (
    <section className="rounded-md border border-sky-500/40 bg-bg-1 p-2 text-xs" data-testid="team-order-editor" data-layout={layout.id}>
      <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-[13px] font-semibold text-slate-100">{t("proto.event.orderTitle", { name: t(`proto.layouts.${layout.id}` as "proto.layouts.match-5v5") })}</h2>
        <p className="text-slate-400">{t("proto.event.orderHint")}</p>
      </div>
      <div className="grid gap-1">
        {rows.map((row, ri) => (
          <div key={ri} className="flex flex-wrap items-center gap-1" data-testid={`order-row-${ri}`}>
            <span className="w-14 shrink-0 text-slate-500">{t("proto.event.stageRow", { n: ri + 1 })}</span>
            {row.map((team, i) => (
              <select
                key={i}
                className="h-7 rounded border border-bg-3 bg-bg-0 px-1 text-slate-200"
                value={team}
                onChange={(e) => place(ri, i, Number(e.target.value))}
                aria-label={t("proto.event.slot", { row: ri + 1, slot: i + 1 })}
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
        <Button size="sm" onClick={() => save.mutate()} data-testid="order-save" aria-busy={save.isPending}>
          {t("proto.event.orderSave")}
        </Button>
        <Button size="sm" variant="outline" onClick={() => setRows(layout.groups.map((r) => [...r]))} data-testid="order-reset">
          {t("proto.event.orderReset")}
        </Button>
        <Button size="sm" variant="ghost" onClick={onCancel} data-testid="order-cancel">
          {t("common.cancel")}
        </Button>
        <ErrorText error={save.error} />
      </div>
    </section>
  );
}
