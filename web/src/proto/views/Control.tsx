import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { FileUp, Settings2, ShieldCheck, SlidersHorizontal, Building2, LayoutGrid } from "lucide-react";
import { api, type Workspace } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { ErrorText } from "@/components/ErrorText";
import { ConfigPage } from "@/pages/Config";
import { IdentityPage } from "@/pages/Identity";
import { SettingsPage } from "@/pages/Settings";
import { cn } from "@/lib/utils";
import { setParam, useHashRoute } from "../time";
import { Panel } from "../ui";
import { StageSetup } from "./TeamOrder";

// D-P05 Control: the V2.0-C configuration UI inside the new shell. The
// backend is unchanged; ConfigPage keeps every C-R05 protection (unsaved
// guard, pre-flight binding, request_key reuse, scope reset). Workspace
// lifecycle and V1 import call the real API.

export type ControlTab = "stage" | "workspaces" | "config" | "identity" | "import" | "settings";

interface Lifecycle {
  state: string;
  generation: number;
}

function Workspaces({ canManage }: { canManage: boolean }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const list = useQuery({ queryKey: ["workspaces"], queryFn: ({ signal }) => api<Workspace[]>("GET", "/api/v2/workspaces", undefined, signal) });
  const transition = useMutation({
    mutationFn: async ({ ws, to }: { ws: string; to: string }) => {
      const lc = await api<Lifecycle>("GET", `/api/v2/workspaces/${encodeURIComponent(ws)}/lifecycle`);
      return api("POST", `/api/v2/workspaces/${encodeURIComponent(ws)}/lifecycle/transitions`, { to, expected_generation: lc.generation });
    },
    onSettled: () => void qc.invalidateQueries({ queryKey: ["workspaces"] }),
  });
  return (
    <Panel title={t("proto.control.workspaces")} testId="control-workspaces">
      <ErrorText error={list.error ?? transition.error} />
      <table className="w-full text-xs">
        <thead className="text-slate-400">
          <tr>
            <th className="py-1 text-left font-normal">{t("common.workspace")}</th>
            <th className="text-left font-normal">{t("proto.control.lifecycle")}</th>
            <th className="text-right font-normal">{t("proto.control.actions")}</th>
          </tr>
        </thead>
        <tbody>
          {(list.data ?? []).map((w) => (
            <tr key={w.id} className="border-t border-bg-3" data-testid={`ws-row-${w.id}`}>
              <td className="py-1 text-slate-200">
                {w.name || w.id} <span className="text-slate-500">{w.id}</span>
              </td>
              <td className="text-slate-300">{w.lifecycle ? t(`workspaceState.${w.lifecycle}` as "workspaceState.active") : "—"}</td>
              <td className="text-right">
                {canManage && w.lifecycle === "disabled" ? (
                  <Button size="sm" variant="outline" onClick={() => transition.mutate({ ws: w.id, to: "active" })} data-testid={`ws-enable-${w.id}`}>
                    {t("proto.control.enable")}
                  </Button>
                ) : null}
                {canManage && w.lifecycle === "active" ? (
                  <Button size="sm" variant="ghost" onClick={() => transition.mutate({ ws: w.id, to: "disabled" })} data-testid={`ws-disable-${w.id}`}>
                    {t("proto.control.disable")}
                  </Button>
                ) : null}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {!canManage ? <p className="mt-2 text-[11px] text-slate-500">{t("proto.control.manageRestricted")}</p> : null}
    </Panel>
  );
}

function V1Import() {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [id, setId] = useState("");
  const [name, setName] = useState("");
  const [eventConfig, setEventConfig] = useState("");
  const plan = useMutation({ mutationFn: () => api<{ conversion?: { blocking?: number } }>("POST", "/api/v2/imports/v1/plan", { event_config: eventConfig }) });
  const create = useMutation({
    mutationFn: () => api<{ workspace: Workspace; draft?: { id: string }; draft_error?: string; conversion?: { blocking?: number } }>("POST", "/api/v2/imports/v1", { workspace_id: id, name, event_config: eventConfig }),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["workspaces"] }),
  });
  const recreate = useMutation({ mutationFn: (ws: string) => api<{ id: string }>("POST", `/api/v2/workspaces/${encodeURIComponent(ws)}/imports/v1/draft`) });
  const created = create.data;
  return (
    <Panel title={t("proto.control.import")} testId="control-import">
      <p className="mb-2 text-xs text-slate-400">{t("proto.control.importHint")}</p>
      <div className="grid gap-2 sm:grid-cols-2">
        <label className="grid gap-1 text-xs text-slate-400">
          {t("proto.control.candidateId")}
          <input className="h-8 rounded border border-bg-3 bg-bg-0 px-2 text-sm text-slate-200" value={id} onChange={(e) => setId(e.target.value)} data-testid="import-id" />
        </label>
        <label className="grid gap-1 text-xs text-slate-400">
          {t("proto.control.candidateName")}
          <input className="h-8 rounded border border-bg-3 bg-bg-0 px-2 text-sm text-slate-200" value={name} onChange={(e) => setName(e.target.value)} />
        </label>
      </div>
      <label className="mt-2 grid gap-1 text-xs text-slate-400">
        {t("proto.control.eventConfig")}
        <textarea className="h-40 rounded border border-bg-3 bg-bg-0 p-2 font-mono text-xs text-slate-200" value={eventConfig} onChange={(e) => setEventConfig(e.target.value)} data-testid="import-event-config" />
      </label>
      <div className="mt-2 flex flex-wrap gap-2">
        <Button size="sm" variant="outline" disabled={!eventConfig || plan.isPending} onClick={() => plan.mutate()} data-testid="import-plan">
          {t("proto.control.plan")}
        </Button>
        <Button size="sm" disabled={!eventConfig || !id || create.isPending} onClick={() => create.mutate()} data-testid="import-create">
          {t("proto.control.createCandidate")}
        </Button>
      </div>
      <ErrorText error={plan.error ?? create.error ?? recreate.error} />
      {plan.data ? <p className="mt-2 text-xs text-slate-300">{t("proto.control.blocking", { count: plan.data.conversion?.blocking ?? 0 })}</p> : null}
      {created ? (
        <div className="mt-2 rounded bg-bg-2 p-2 text-xs" data-testid="import-result">
          <p className="text-slate-200">{t("proto.control.candidateCreated", { id: created.workspace.id })}</p>
          <p className="text-slate-400">{created.draft ? t("proto.control.draftReady") : t("proto.control.draftMissing")}</p>
          <p className="text-slate-400">{t("proto.control.gateNote")}</p>
          <Button size="sm" variant="outline" className="mt-1" onClick={() => recreate.mutate(created.workspace.id)} data-testid="import-recreate">
            {t("proto.control.recreateDraft")}
          </Button>
          {recreate.data ? <p className="mt-1 text-slate-300">{t("proto.control.draftRecreated")}</p> : null}
        </div>
      ) : null}
    </Panel>
  );
}

export function ControlView({ ws, scope, role, onDirty, guarded }: { ws?: string; scope: string; role?: string | null; onDirty: (d: boolean) => void; guarded: (fn: () => void) => () => void }) {
  const { t } = useTranslation();
  const { params } = useHashRoute();
  const canConfig = role === "admin" || role === "operator";
  const isAdmin = role === "admin";
  const tabs: { id: ControlTab; icon: typeof Settings2; show: boolean }[] = [
    // The event layout and team positions, set on site by an operator.
    { id: "stage", icon: LayoutGrid, show: canConfig },
    { id: "config", icon: SlidersHorizontal, show: canConfig },
    { id: "identity", icon: ShieldCheck, show: canConfig },
    { id: "workspaces", icon: Building2, show: true },
    { id: "import", icon: FileUp, show: isAdmin },
    { id: "settings", icon: Settings2, show: true },
  ];
  const visible = tabs.filter((x) => x.show);
  const wanted = (params.get("tab") as ControlTab | null) ?? (canConfig ? "config" : "settings");
  const current = visible.some((x) => x.id === wanted) ? wanted : "settings";
  return (
    <div className="grid grid-cols-1 gap-2" data-testid="view-admin">
      <nav className="flex flex-wrap gap-1" aria-label={t("proto.nav.admin")}>
        {visible.map(({ id, icon: Icon }) => (
          <Button
            key={id}
            data-testid={`nav-${id}`}
            size="sm"
            variant={current === id ? "outline" : "ghost"}
            onClick={guarded(() => setParam("tab", id))}
            aria-current={current === id ? "page" : undefined}
            className={cn(current === id && "border-sky-500/60")}
          >
            <Icon className="h-3.5 w-3.5" aria-hidden />
            {t(`proto.control.tabs.${id}`)}
          </Button>
        ))}
      </nav>
      {ws && current === "stage" ? <StageSetup key={scope} ws={ws} onDirty={onDirty} /> : null}
      {ws && current === "config" ? <ConfigPage key={scope} ws={ws} onDirty={onDirty} initialDraft={params.get("draft") ?? undefined} /> : null}
      {ws && current === "identity" ? <IdentityPage key={scope} ws={ws} canDecide={canConfig} /> : null}
      {current === "workspaces" ? <Workspaces canManage={isAdmin} /> : null}
      {current === "import" ? <V1Import /> : null}
      {current === "settings" ? <SettingsPage /> : null}
    </div>
  );
}
