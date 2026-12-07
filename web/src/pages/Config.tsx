import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { FilePlus2, Play, RefreshCw, ShieldCheck, Undo2 } from "lucide-react";
import { api, requestKey } from "@/lib/api";
import { Card, CardBody, CardHeader, CardTitle } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Textarea } from "@/components/ui/input";
import { Badge, type Tone } from "@/components/ui/badge";
import { ErrorText } from "@/components/ErrorText";

interface Revision { revision: number; source: string; actor: string; created_at: string }
interface Runtime { module: string; applied_revision: number; verified_at?: string }
interface Active { revision: Revision; config: unknown; runtime: Runtime[] }
interface Draft { id: string; base_revision: number; version: number; body: unknown; updated_at: string }
interface Change { path: string; section: string; op: "added" | "removed" | "changed"; before?: unknown; after?: unknown; secret?: boolean; before_set?: boolean; after_set?: boolean }
interface Diff { changes: Change[]; total: number; truncated: boolean }
interface DraftDiff { base_revision: number; active_revision: number; diff?: Diff | null; changed_since_base?: Diff | null }
interface Check { id: string; status: "pass" | "warn" | "fail" | "not_applicable"; reason?: string }
interface Preflight { id: string; ok: boolean; checks: Check[]; impact: { modules: string[]; reasons: string[]; risk: "low" | "medium" | "high" } }
interface Step { persisted: boolean; runtime_loaded: string; published: string; sampled: string; verified: boolean; error?: string }
interface Operation { id: string; kind: string; state: string; from_revision: number; to_revision: number; steps: Record<string, Step>; error_reason?: string; created_at: string }

const TERMINAL = new Set(["applied", "failed", "recovered", "recovery_failed"]);
const opTone = (s: string): Tone => (s === "applied" || s === "recovered" ? "normal" : s === "failed" || s === "recovery_failed" ? "critical" : s === "recovering" ? "degraded" : "unknown");
const stepTone = (s: string): Tone => (s === "done" ? "normal" : s === "failed" ? "critical" : s === "not_applicable" ? "unconfigured" : "unknown");
const checkTone = (s: Check["status"]): Tone => (s === "pass" ? "normal" : s === "fail" ? "critical" : s === "warn" ? "degraded" : "unconfigured");

function show(v: unknown, secret: boolean | undefined, set: boolean | undefined, t: (k: "config.secretSet" | "config.secretUnset") => string) {
  if (secret) return set ? t("config.secretSet") : t("config.secretUnset");
  return v === undefined ? "" : JSON.stringify(v);
}

export function ConfigPage({ ws }: { ws: string }) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const base = `/api/v2/workspaces/${encodeURIComponent(ws)}/config`;
  const active = useQuery({ queryKey: ["config", ws], queryFn: () => api<Active>("GET", base) });
  const drafts = useQuery({ queryKey: ["drafts", ws], queryFn: () => api<Draft[]>("GET", `${base}/drafts`) });
  const ops = useQuery({
    queryKey: ["operations", ws],
    queryFn: () => api<Operation[]>("GET", `${base}/operations?limit=10`),
    refetchInterval: (q) => (q.state.data?.some((o) => !TERMINAL.has(o.state)) ? 1000 : false),
  });
  const revisions = useQuery({ queryKey: ["revisions", ws], queryFn: () => api<Revision[]>("GET", `${base}/revisions?limit=20`) });
  const [draftId, setDraftId] = useState<string>();
  const [text, setText] = useState("");
  const [jsonError, setJsonError] = useState(false);
  const [preflight, setPreflight] = useState<Preflight>();
  const draft = drafts.data?.find((d) => d.id === draftId);

  // A new Workspace selection starts from its own drafts.
  useEffect(() => {
    setDraftId(undefined);
    setPreflight(undefined);
  }, [ws]);
  useEffect(() => {
    if (draft) setText(JSON.stringify(draft.body, null, 2));
  }, [draft?.id, draft?.version]); // eslint-disable-line react-hooks/exhaustive-deps

  const refreshAll = () => {
    void qc.invalidateQueries({ queryKey: ["config", ws] });
    void qc.invalidateQueries({ queryKey: ["drafts", ws] });
    void qc.invalidateQueries({ queryKey: ["operations", ws] });
    void qc.invalidateQueries({ queryKey: ["revisions", ws] });
  };
  const create = useMutation({
    mutationFn: () => api<Draft>("POST", `${base}/drafts`, { expected_version: 0, base_revision: active.data?.revision.revision, body: active.data?.config }),
    onSuccess: (d) => {
      setDraftId(d.id);
      setPreflight(undefined);
      refreshAll();
    },
  });
  const save = useMutation({
    mutationFn: (body: unknown) => api<Draft>("PUT", `${base}/drafts/${draftId}`, { expected_version: draft?.version, base_revision: draft?.base_revision, body }),
    onSuccess: () => {
      setPreflight(undefined);
      refreshAll();
    },
  });
  const diff = useQuery({ queryKey: ["diff", ws, draftId, draft?.version], enabled: !!draftId, queryFn: () => api<DraftDiff>("GET", `${base}/drafts/${draftId}/diff`) });
  const runPreflight = useMutation({ mutationFn: () => api<Preflight>("POST", `${base}/drafts/${draftId}/preflight`), onSuccess: setPreflight });
  const apply = useMutation({
    mutationFn: () => api<{ operation: Operation; repeated: boolean }>("POST", `${base}/apply`, { draft_id: draftId, preflight_id: preflight?.id, expected_revision: active.data?.revision.revision, request_key: requestKey("ui-apply") }),
    onSuccess: () => {
      setDraftId(undefined);
      setPreflight(undefined);
      refreshAll();
    },
  });
  const restore = useMutation({
    mutationFn: (rev: number) => api<Draft>("POST", `${base}/revisions/${rev}/restore`),
    onSuccess: (d) => {
      setDraftId(d.id);
      refreshAll();
    },
  });
  const recheck = useMutation({ mutationFn: (id: string) => api<Operation>("POST", `${base}/operations/${id}/recheck`), onSuccess: refreshAll });

  const onSave = () => {
    try {
      const body: unknown = JSON.parse(text);
      setJsonError(false);
      save.mutate(body);
    } catch {
      setJsonError(true);
    }
  };

  return (
    <div className="grid gap-3 lg:grid-cols-2" data-testid="config-page">
      <Card className="lg:col-span-2">
        <CardHeader>
          <CardTitle>{t("config.title")}</CardTitle>
          <div className="flex flex-wrap items-center gap-2">
            {active.data ? <Badge testId="active-revision">{t("config.activeRevision", { rev: active.data.revision.revision })}</Badge> : null}
            <Button size="sm" variant="outline" onClick={refreshAll}>
              <RefreshCw className="h-3.5 w-3.5" aria-hidden />
              {t("common.refresh")}
            </Button>
            <Button size="sm" data-testid="new-draft" onClick={() => create.mutate()} disabled={!active.data || create.isPending}>
              <FilePlus2 className="h-3.5 w-3.5" aria-hidden />
              {t("config.newDraft")}
            </Button>
          </div>
        </CardHeader>
        <CardBody className="space-y-2">
          <ErrorText error={active.error ?? create.error} />
          {active.data && active.data.runtime.length === 0 ? <p className="text-xs text-slate-500">{t("common.empty")}</p> : null}
          {active.data && active.data.runtime.length > 0 ? (
            <table className="w-full text-left text-xs">
              <thead className="text-slate-400">
                <tr>
                  <th className="py-1 font-normal">{t("config.module")}</th>
                  <th className="py-1 font-normal">{t("config.appliedRevision")}</th>
                </tr>
              </thead>
              <tbody>
                {active.data.runtime.map((r) => (
                  <tr key={r.module} className="border-t border-bg-3">
                    <td className="py-1 font-mono">{r.module}</td>
                    <td className="py-1 font-mono">r{r.applied_revision}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          ) : null}
        </CardBody>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>{t("config.drafts")}</CardTitle>
          {draft ? (
            <span className="text-xs text-slate-400">
              {t("config.draftVersion", { version: draft.version })} · {t("config.baseRevision", { rev: draft.base_revision })}
            </span>
          ) : null}
        </CardHeader>
        <CardBody className="space-y-2">
          <div className="flex flex-wrap gap-1">
            {(drafts.data ?? []).map((d) => (
              <Button key={d.id} size="sm" variant={d.id === draftId ? "outline" : "ghost"} data-testid="draft-item" onClick={() => setDraftId(d.id)}>
                <span className="font-mono">{d.id.slice(0, 8)}</span>
              </Button>
            ))}
            {drafts.data?.length === 0 ? <span className="text-xs text-slate-500">{t("common.empty")}</span> : null}
          </div>
          {draft ? (
            <>
              <label className="block space-y-1 text-xs text-slate-400">
                <span>{t("config.draftBody")}</span>
                <Textarea data-testid="draft-body" rows={16} value={text} onChange={(e) => setText(e.target.value)} spellCheck={false} />
              </label>
              {jsonError ? <p className="text-xs text-state-critical">{t("config.invalidJson")}</p> : null}
              <ErrorText error={save.error} />
              <div className="flex flex-wrap gap-2">
                <Button size="sm" variant="outline" data-testid="save-draft" onClick={onSave} disabled={save.isPending}>
                  {t("common.save")}
                </Button>
                <Button size="sm" variant="outline" data-testid="run-preflight" onClick={() => runPreflight.mutate()} disabled={runPreflight.isPending}>
                  <ShieldCheck className="h-3.5 w-3.5" aria-hidden />
                  {t("config.preflight")}
                </Button>
                <Button size="sm" data-testid="apply" onClick={() => apply.mutate()} disabled={!preflight?.ok || apply.isPending}>
                  <Play className="h-3.5 w-3.5" aria-hidden />
                  {apply.isPending ? t("config.applying") : t("config.apply")}
                </Button>
              </div>
              <ErrorText error={runPreflight.error ?? apply.error} />
            </>
          ) : null}
        </CardBody>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>{t("config.diff")}</CardTitle>
          {(diff.data?.changed_since_base?.total ?? 0) > 0 ? <Badge tone="degraded">{t("config.changedSinceBase")}</Badge> : null}
        </CardHeader>
        <CardBody className="space-y-2">
          <ErrorText error={diff.error} />
          {diff.data && (diff.data.diff?.changes.length ?? 0) === 0 ? <p className="text-xs text-slate-500">{t("config.noChanges")}</p> : null}
          {diff.data?.diff && diff.data.diff.changes.length > 0 ? (
            <table className="w-full table-fixed text-left text-xs" data-testid="diff-table">
              <thead className="text-slate-400">
                <tr>
                  <th className="w-20 py-1 font-normal">{t("config.operation")}</th>
                  <th className="py-1 font-normal">{t("config.path")}</th>
                  <th className="py-1 font-normal">{t("config.before")}</th>
                  <th className="py-1 font-normal">{t("config.after")}</th>
                </tr>
              </thead>
              <tbody>
                {diff.data.diff.changes.map((c) => (
                  <tr key={c.path} className="border-t border-bg-3 align-top">
                    <td className="py-1">{t(`config.changeOp.${c.op}`)}</td>
                    <td className="break-all py-1 font-mono">{c.path}</td>
                    <td className="break-all py-1 font-mono text-slate-400">{show(c.before, c.secret, c.before_set, t)}</td>
                    <td className="break-all py-1 font-mono">{show(c.after, c.secret, c.after_set, t)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          ) : null}
          {preflight ? (
            <div className="space-y-2" data-testid="preflight-result" data-ok={preflight.ok}>
              <Badge tone={preflight.ok ? "normal" : "critical"}>{preflight.ok ? t("config.preflightOk") : t("config.preflightFailed")}</Badge>
              <p className="text-xs text-slate-400">
                {t("config.impact")}: {t("config.riskLabel")} {t(`config.risk.${preflight.impact.risk}`)}
                {preflight.impact.reasons.map((r) => ` · ${t(`config.impactReason.${r}` as "config.impactReason.runtime_reload")}`).join("")}
              </p>
              <table className="w-full text-left text-xs">
                <thead className="text-slate-400">
                  <tr>
                    <th className="py-1 font-normal">{t("config.check")}</th>
                    <th className="py-1 font-normal">{t("config.result")}</th>
                    <th className="py-1 font-normal">{t("config.reasonLabel")}</th>
                  </tr>
                </thead>
                <tbody>
                  {preflight.checks.map((c, i) => (
                    <tr key={`${c.id}-${i}`} className="border-t border-bg-3">
                      <td className="py-1 font-mono">{c.id}</td>
                      <td className="py-1">
                        <Badge tone={checkTone(c.status)}>{t(`config.checkStatus.${c.status}`)}</Badge>
                      </td>
                      <td className="py-1">{c.reason ? t(`config.checkReason.${c.reason}` as "config.checkReason.monitor_invalid") : ""}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : null}
        </CardBody>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>{t("config.operations")}</CardTitle>
        </CardHeader>
        <CardBody className="space-y-3">
          <ErrorText error={ops.error ?? recheck.error} />
          {(ops.data ?? []).map((o) => (
            <div key={o.id} className="space-y-1 rounded border border-bg-3 p-2" data-testid="operation" data-op-id={o.id} data-state={o.state}>
              <div className="flex flex-wrap items-center gap-2 text-xs">
                <Badge tone={opTone(o.state)} testId="operation-state">{t(`config.opState.${o.state}` as "config.opState.pending")}</Badge>
                <span>{t(`config.kind.${o.kind}` as "config.kind.apply")}</span>
                <span className="font-mono text-slate-400">r{o.from_revision} → r{o.to_revision}</span>
                {o.error_reason ? (
                  <span className="text-state-critical" data-testid="operation-error" data-code={o.error_reason}>
                    {i18n.exists(`config.opError.${o.error_reason}`) ? t(`config.opError.${o.error_reason}` as "config.opError.runtime_load_failed") : o.error_reason}
                  </span>
                ) : null}
                {!TERMINAL.has(o.state) ? (
                  <Button size="sm" variant="ghost" onClick={() => recheck.mutate(o.id)}>
                    {t("config.recheck")}
                  </Button>
                ) : null}
              </div>
              <table className="w-full text-left text-xs">
                <thead className="text-slate-400">
                  <tr>
                    <th className="py-0.5 font-normal">{t("config.module")}</th>
                    {(["runtime_loaded", "published", "sampled"] as const).map((k) => (
                      <th key={k} className="py-0.5 font-normal">{t(`config.stepColumns.${k}`)}</th>
                    ))}
                    <th className="py-0.5 font-normal">{t("config.stepColumns.verified")}</th>
                  </tr>
                </thead>
                <tbody>
                  {Object.entries(o.steps ?? {}).map(([m, s]) => (
                    <tr key={m} className="border-t border-bg-3">
                      <td className="py-0.5 font-mono">{m}</td>
                      {(["runtime_loaded", "published", "sampled"] as const).map((k) => (
                        <td key={k} className="py-0.5">
                          <Badge tone={stepTone(s[k])}>{t(`config.stepState.${s[k]}` as "config.stepState.done")}</Badge>
                        </td>
                      ))}
                      <td className="py-0.5">
                        {s.verified ? "✓" : "—"}
                        {s.error ? (
                          <span className="ml-1 text-state-critical" data-code={s.error}>
                            {i18n.exists(`config.opError.${s.error}`) ? t(`config.opError.${s.error}` as "config.opError.runtime_load_failed") : s.error}
                          </span>
                        ) : null}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ))}
        </CardBody>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>{t("config.revisions")}</CardTitle>
        </CardHeader>
        <CardBody>
          <ErrorText error={restore.error} />
          <table className="w-full text-left text-xs">
            <tbody>
              {(revisions.data ?? []).map((r) => (
                <tr key={r.revision} className="border-t border-bg-3">
                  <td className="py-1 font-mono">r{r.revision}</td>
                  <td className="py-1 font-mono text-slate-400">{r.source}</td>
                  <td className="py-1 font-mono text-slate-400">{r.created_at}</td>
                  <td className="py-1 text-right">
                    <Button size="sm" variant="ghost" onClick={() => restore.mutate(r.revision)}>
                      <Undo2 className="h-3.5 w-3.5" aria-hidden />
                      {t("config.restore")}
                    </Button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </CardBody>
      </Card>
    </div>
  );
}
