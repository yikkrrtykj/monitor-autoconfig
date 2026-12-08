import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Gavel } from "lucide-react";
import { api, requestKey } from "@/lib/api";
import { Card, CardBody, CardHeader, CardTitle } from "@/components/ui/card";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { Dialog } from "@/components/ui/dialog";
import { Select } from "@/components/ui/select";
import { ErrorText } from "@/components/ErrorText";

interface Review {
  id: string;
  subject: string;
  conflict_type: string;
  candidates: string[];
  state: string;
  occurrences: number;
  revision: number;
  last_seen: string;
}

const DECISIONS = ["confirmed_same", "confirmed_replacement", "kept_separate", "evidence_rejected"] as const;
type Decision = (typeof DECISIONS)[number];
const NEEDS_TARGET: ReadonlySet<Decision> = new Set(["confirmed_same", "confirmed_replacement"]);

// C6: identity review list and the four decisions. The decision carries
// the review revision it was made on (a stale decision gets 409) and a
// request key (a repeated click returns the recorded result). Viewer and
// Kiosk never reach this page; the server enforces RBAC either way.
export function IdentityPage({ ws, canDecide }: { ws: string; canDecide: boolean }) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const base = `/api/v2/workspaces/${encodeURIComponent(ws)}/identity-reviews`;
  const [state, setState] = useState("pending");
  const reviews = useQuery({ queryKey: ["reviews", ws, state], queryFn: ({ signal }) => api<Review[]>("GET", `${base}?state=${state}&limit=100`, undefined, signal) });
  const [open, setOpen] = useState<Review>();
  const [decision, setDecision] = useState<Decision>("confirmed_same");
  const [target, setTarget] = useState("");
  const [key, setKey] = useState("");
  const decide = useMutation({
    mutationFn: (r: Review) =>
      api("POST", `${base}/${encodeURIComponent(r.id)}/decisions`, {
        decision,
        expected_revision: r.revision,
        target_device_id: NEEDS_TARGET.has(decision) ? target : undefined,
        request_key: key,
      }),
    onSuccess: () => {
      setOpen(undefined);
      void qc.invalidateQueries({ queryKey: ["reviews", ws] });
    },
  });
  const begin = (r: Review) => {
    setOpen(r);
    setDecision("confirmed_same");
    setTarget(r.candidates[0] ?? "");
    setKey(requestKey("ui-review"));
    decide.reset();
  };
  const conflictLabel = (c: string) => (i18n.exists(`identity.conflict.${c}`) ? t(`identity.conflict.${c}` as "identity.conflict.other") : t("identity.conflict.other"));

  return (
    <Card data-testid="identity-page">
      <CardHeader>
        <CardTitle>{t("identity.title")}</CardTitle>
        <Select
          testId="review-state"
          label={t("identity.state")}
          value={state}
          onValueChange={setState}
          options={(["pending", "resolved"] as const).map((s) => ({ value: s, label: t(`identity.reviewState.${s}`) }))}
        />
      </CardHeader>
      <CardBody className="space-y-2">
        {!canDecide ? <p className="text-xs text-slate-400">{t("identity.noPermission")}</p> : null}
        <ErrorText error={reviews.error} />
        {reviews.data?.length === 0 ? <p className="text-xs text-slate-500">{t("common.empty")}</p> : null}
        {reviews.data && reviews.data.length > 0 ? (
          <div className="overflow-x-auto">
            <table className="w-full text-left text-xs">
              <thead className="text-slate-400">
                <tr>
                  <th className="py-1 font-normal">{t("identity.subject")}</th>
                  <th className="py-1 font-normal">{t("identity.conflictType")}</th>
                  <th className="py-1 font-normal">{t("identity.candidates")}</th>
                  <th className="py-1 font-normal">{t("identity.occurrences")}</th>
                  <th className="py-1 font-normal">{t("identity.lastSeen")}</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {reviews.data.map((r) => (
                  <tr key={r.id} className="border-t border-bg-3" data-testid="review-row">
                    <td className="py-1 font-mono">{r.subject}</td>
                    <td className="py-1">
                      <Badge tone="degraded">{conflictLabel(r.conflict_type)}</Badge>
                    </td>
                    <td className="py-1 font-mono">{r.candidates.join(", ")}</td>
                    <td className="py-1 font-mono">{r.occurrences}</td>
                    <td className="py-1 font-mono text-slate-400">{r.last_seen}</td>
                    <td className="py-1 text-right">
                      {canDecide && r.state === "pending" ? (
                        <Button size="sm" variant="outline" data-testid="review-decide" onClick={() => begin(r)}>
                          <Gavel className="h-3.5 w-3.5" aria-hidden />
                          {t("identity.decide")}
                        </Button>
                      ) : null}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
      </CardBody>
      <Dialog open={!!open} onOpenChange={(o) => !o && setOpen(undefined)} title={t("identity.decide")} closeLabel={t("common.close")}>
        {open ? (
          <div className="space-y-3 text-sm">
            <p className="font-mono text-xs text-slate-400">{open.subject}</p>
            <Select
              testId="decision-select"
              label={t("identity.decide")}
              value={decision}
              onValueChange={(v) => setDecision(v as Decision)}
              options={DECISIONS.map((d) => ({ value: d, label: t(`identity.decision.${d}`) }))}
              className="w-full"
            />
            {NEEDS_TARGET.has(decision) ? (
              <Select
                testId="target-select"
                label={t("identity.target")}
                value={target}
                onValueChange={setTarget}
                options={open.candidates.map((c) => ({ value: c, label: c }))}
                className="w-full"
              />
            ) : null}
            <ErrorText error={decide.error} />
            <div className="flex justify-end gap-2">
              <Button variant="ghost" size="sm" onClick={() => setOpen(undefined)}>
                {t("common.cancel")}
              </Button>
              <Button size="sm" data-testid="decision-confirm" disabled={decide.isPending || (NEEDS_TARGET.has(decision) && !target)} onClick={() => decide.mutate(open)}>
                {t("common.confirm")}
              </Button>
            </div>
          </div>
        ) : null}
      </Dialog>
    </Card>
  );
}
