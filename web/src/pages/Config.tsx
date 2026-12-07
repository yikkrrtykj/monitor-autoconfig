import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { FilePlus2, Play, RefreshCw, ShieldCheck, Undo2 } from "lucide-react";
import { api, ApiError, loadJSON, requestKey, storeJSON } from "@/lib/api";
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
// params: structured, language-neutral arguments of the reason (never a secret).
interface Check { id: string; status: "pass" | "warn" | "fail" | "not_applicable"; reason?: string; params?: Record<string, unknown> }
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

// A pre-flight result is bound to the exact saved draft version it checked.
interface BoundPreflight { draftId: string; version: number; result: Preflight }
// A pending Apply keeps its request key so any retry (button or after a
// refresh) is the same idempotent request (C-R05).
interface PendingApply { draft_id: string; preflight_id: string; expected_revision: number; request_key: string }

export function ConfigPage({ ws, onDirty, initialDraft }: { ws: string; onDirty?: (dirty: boolean) => void; initialDraft?: string }) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const base = `/api/v2/workspaces/${encodeURIComponent(ws)}/config`;
  const pendingKey = `monitor.apply.${ws}`;
  const trackedKey = `monitor.op.${ws}`;
  const active = useQuery({ queryKey: ["config", ws], queryFn: ({ signal }) => api<Active>("GET", base, undefined, signal) });
  const drafts = useQuery({ queryKey: ["drafts", ws], queryFn: ({ signal }) => api<Draft[]>("GET", `${base}/drafts`, undefined, signal) });
  const ops = useQuery({
    queryKey: ["operations", ws],
    queryFn: ({ signal }) => api<Operation[]>("GET", `${base}/operations?limit=10`, undefined, signal),
    refetchInterval: (q) => (q.state.data?.some((o) => !TERMINAL.has(o.state)) ? 1000 : false),
  });
  const revisions = useQuery({ queryKey: ["revisions", ws], queryFn: ({ signal }) => api<Revision[]>("GET", `${base}/revisions?limit=20`, undefined, signal) });
  // initialDraft: a draft created elsewhere (e.g. the event team order) opens here for diff, pre-flight and apply.
  const [draftId, setDraftId] = useState<string | undefined>(initialDraft);
  const [text, setText] = useState("");
  // loaded: the draft id/version the editor text was loaded from.
  const [loaded, setLoaded] = useState("");
  const [jsonError, setJsonError] = useState(false);
  const [bound, setBound] = useState<BoundPreflight>();
  const [pending, setPending] = useState<PendingApply | null>(() => loadJSON<PendingApply>(pendingKey));
  const [trackedId, setTrackedId] = useState<string | null>(() => loadJSON<string>(trackedKey));
  const draft = drafts.data?.find((d) => d.id === draftId);
  const draftKey = draft ? `${draft.id}@${draft.version}` : "";

  useEffect(() => {
    if (!draft) return;
    setText(JSON.stringify(draft.body, null, 2));
    setLoaded(`${draft.id}@${draft.version}`);
  }, [draft?.id, draft?.version]); // eslint-disable-line react-hooks/exhaustive-deps

  // Unsaved: the editor differs from the saved draft version it shows.
  const dirty = !!draft && loaded === draftKey && text !== JSON.stringify(draft.body, null, 2);
  useEffect(() => onDirty?.(dirty), [dirty, onDirty]);
  useEffect(() => {
    if (!dirty) return;
    const warn = (e: BeforeUnloadEvent) => {
      e.preventDefault();
      e.returnValue = "";
    };
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [dirty]);

  // Only the pre-flight of the saved version shown, with no unsaved edit,
  // is current; anything else is stale and cannot be applied.
  const preflight = bound && draft && bound.draftId === draft.id && bound.version === draft.version && !dirty ? bound.result : undefined;
  const stalePreflight = !!bound && !preflight;

  const refreshAll = () => {
    void qc.invalidateQueries({ queryKey: ["config", ws] });
    void qc.invalidateQueries({ queryKey: ["drafts", ws] });
    void qc.invalidateQueries({ queryKey: ["operations", ws] });
    void qc.invalidateQueries({ queryKey: ["revisions", ws] });
  };
  const selectDraft = (id: string | undefined) => {
    if (id === draftId) return;
    if (dirty && !window.confirm(t("config.leaveUnsaved"))) return;
    setDraftId(id);
    setBound(undefined);
  };
  const create = useMutation({
    mutationFn: () => api<Draft>("POST", `${base}/drafts`, { expected_version: 0, base_revision: active.data?.revision.revision, body: active.data?.config }),
    onSuccess: (d) => {
      setDraftId(d.id);
      setBound(undefined);
      refreshAll();
    },
  });
  const save = useMutation({
    mutationFn: (body: unknown) => api<Draft>("PUT", `${base}/drafts/${draftId}`, { expected_version: draft?.version, base_revision: draft?.base_revision, body }),
    onSuccess: (d) => {
      // Load the saved version immediately (no dirty flash while refetching).
      qc.setQueryData<Draft[]>(["drafts", ws], (list) => list?.map((x) => (x.id === d.id ? d : x)));
      setBound(undefined);
      refreshAll();
    },
  });
  const diff = useQuery({ queryKey: ["diff", ws, draftId, draft?.version], enabled: !!draftId, queryFn: ({ signal }) => api<DraftDiff>("GET", `${base}/drafts/${draftId}/diff`, undefined, signal) });
  const runPreflight = useMutation({
    mutationFn: (d: Draft) => api<Preflight>("POST", `${base}/drafts/${d.id}/preflight`).then((result) => ({ draftId: d.id, version: d.version, result })),
    onSuccess: setBound,
  });
  const track = (id: string | null) => {
    setTrackedId(id);
    storeJSON(trackedKey, id);
  };
  const apply = useMutation({
    mutationFn: (p: PendingApply) => api<{ operation: Operation; repeated: boolean }>("POST", `${base}/apply`, p),
    onSuccess: (r) => {
      setPending(null);
      storeJSON(pendingKey, null);
      track(r.operation.id);
      setDraftId(undefined);
      setBound(undefined);
      refreshAll();
    },
    onError: (e) => {
      // A definite refusal ends the pending request; a network failure
      // keeps it so the retry reuses the same request key.
      if (e instanceof ApiError && e.status !== 0) {
        setPending(null);
        storeJSON(pendingKey, null);
      }
    },
  });
  const startApply = () => {
    if (!preflight?.ok || !draft || !active.data) return;
    const p: PendingApply = { draft_id: draft.id, preflight_id: preflight.id, expected_revision: active.data.revision.revision, request_key: requestKey("ui-apply") };
    setPending(p);
    storeJSON(pendingKey, p);
    // The previous operation's terminal state must not read as the result
    // of this Apply while its request is in flight.
    track(null);
    apply.mutate(p);
  };
  // The operation started by this browser tab is restored by its id after
  // a refresh, even when it is no longer among the latest operations.
  const tracked = useQuery({
    queryKey: ["operation", ws, trackedId],
    enabled: !!trackedId,
    queryFn: ({ signal }) => api<Operation>("GET", `${base}/operations/${trackedId}`, undefined, signal),
    refetchInterval: (q) => (q.state.data && TERMINAL.has(q.state.data.state) ? false : 1000),
  });
  const restore = useMutation({
    mutationFn: (rev: number) => api<Draft>("POST", `${base}/revisions/${rev}/restore`),
    onSuccess: (d) => {
      setDraftId(d.id);
      setBound(undefined);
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
    <div className="grid grid-cols-1 gap-3 lg:grid-cols-2" data-testid="config-page">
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
            <div className="overflow-x-auto">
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
            </div>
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
              <Button key={d.id} size="sm" variant={d.id === draftId ? "outline" : "ghost"} data-testid="draft-item" onClick={() => selectDraft(d.id)}>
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
              {dirty ? (
                <p className="text-xs text-state-degraded" data-testid="draft-dirty">
                  {t("config.unsavedChanges")}
                </p>
              ) : null}
              <ErrorText error={save.error} />
              <div className="flex flex-wrap gap-2">
                <Button size="sm" variant="outline" data-testid="save-draft" onClick={onSave} disabled={save.isPending}>
                  {t("common.save")}
                </Button>
                <Button size="sm" variant="outline" data-testid="run-preflight" onClick={() => runPreflight.mutate(draft)} disabled={runPreflight.isPending || dirty}>
                  <ShieldCheck className="h-3.5 w-3.5" aria-hidden />
                  {t("config.preflight")}
                </Button>
                <Button size="sm" data-testid="apply" onClick={startApply} disabled={!preflight?.ok || apply.isPending || !!pending}>
                  <Play className="h-3.5 w-3.5" aria-hidden />
                  {apply.isPending ? t("config.applying") : t("config.apply")}
                </Button>
              </div>
              <ErrorText error={runPreflight.error ?? apply.error} />
            </>
          ) : null}
          {pending && !apply.isPending ? (
            <div className="flex flex-wrap items-center gap-2 text-xs" data-testid="apply-pending" data-request-key={pending.request_key}>
              <span className="text-state-degraded">{t("config.applyPending")}</span>
              <Button size="sm" variant="outline" data-testid="apply-retry" onClick={() => apply.mutate(pending)}>
                {t("config.retryApply")}
              </Button>
            </div>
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
          {stalePreflight ? (
            <p className="text-xs text-state-degraded" data-testid="preflight-stale">
              {t("config.preflightStale")}
            </p>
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
                      <td className="py-1">{c.reason ? t(`config.checkReason.${c.reason}` as "config.checkReason.monitor_invalid", { ...(c.params ?? {}), interpolation: { escapeValue: false } }) : ""}</td>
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
          <ErrorText error={ops.error ?? recheck.error ?? tracked.error} />
          {tracked.data ? (
            <div className="flex flex-wrap items-center gap-2 rounded border border-bg-3 p-2 text-xs" data-testid="tracked-operation" data-op-id={tracked.data.id} data-state={tracked.data.state}>
              <span className="text-slate-400">{t("config.trackedOperation")}</span>
              <Badge tone={opTone(tracked.data.state)}>{t(`config.opState.${tracked.data.state}` as "config.opState.pending")}</Badge>
              <span className="font-mono text-slate-400">
                r{tracked.data.from_revision} → r{tracked.data.to_revision}
              </span>
              {TERMINAL.has(tracked.data.state) ? (
                <Button size="sm" variant="ghost" onClick={() => track(null)}>
                  {t("config.dismiss")}
                </Button>
              ) : null}
            </div>
          ) : null}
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
