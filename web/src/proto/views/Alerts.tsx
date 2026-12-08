import { useTranslation } from "react-i18next";
import { Send } from "lucide-react";
import { ErrorText } from "@/components/ErrorText";
import { roleFor, useSession } from "@/lib/session";
import { cn } from "@/lib/utils";
import {
  useAlerts,
  useDeliveries,
  useNotifyTest,
  type AlertEvent,
  type NotificationDelivery,
} from "@/live/alerts";
import { fmtDateTime } from "../format";
import { Panel } from "../ui";

// V2.0-E E3: alert events (open first) and Feishu deliveries. Shadow mode
// is shown as a banner: nothing is ever sent while it is on.

const btn =
  "inline-flex h-7 items-center gap-1 rounded border border-bg-3 bg-bg-2 px-2 text-xs text-slate-200 hover:bg-bg-3 disabled:opacity-50";

const eventTone = (e: AlertEvent) =>
  e.resolved_at
    ? e.resolution === "withdrawn"
      ? "text-slate-400"
      : "text-state-normal"
    : e.phase === "recovering"
      ? "text-state-degraded"
      : "text-state-critical";

const deliveryTone: Record<NotificationDelivery["state"], string> = {
  sent: "text-state-normal",
  pending: "text-state-degraded",
  sending: "text-state-degraded",
  failed: "text-state-critical",
  uncertain: "text-state-degraded",
  suppressed_shadow: "text-slate-400",
  suppressed_disabled: "text-slate-400",
  suppressed_lifecycle: "text-slate-400",
  suppressed_target_changed: "text-slate-400",
};

export function AlertsPanel({ ws }: { ws?: string }) {
  const { t, i18n } = useTranslation();
  const session = useSession();
  const role = roleFor(session.data, ws);
  const canTest = role === "admin" || role === "operator";
  const alerts = useAlerts(ws);
  const deliveries = useDeliveries(ws);
  const test = useNotifyTest(ws);
  const shadow =
    alerts.data?.status.shadow_mode ?? deliveries.data?.shadow_mode;
  const code = (c: string | null) => {
    if (!c) return "";
    const k = `alerts.error.${c}`;
    return i18n.exists(k) ? t(k as "alerts.error.timeout") : c;
  };
  const events = alerts.data?.events ?? [];
  const open = events.filter((e) => !e.resolved_at);
  return (
    <Panel
      testId="alerts-panel"
      title={t("alerts.title")}
      extra={
        canTest ? (
          <button
            type="button"
            className={btn}
            data-testid="notify-test"
            disabled={test.isPending || !ws}
            onClick={() => test.mutate()}
          >
            <Send className="h-3.5 w-3.5" aria-hidden />
            {t("alerts.test")}
          </button>
        ) : null
      }
    >
      <div className="space-y-2 text-xs">
        {shadow ? (
          <p
            className="rounded border border-state-degraded/40 bg-state-degraded/10 px-2 py-1 text-state-degraded"
            data-testid="alerts-shadow"
          >
            {t("alerts.shadow")}
          </p>
        ) : null}
        <ErrorText error={alerts.error ?? test.error} />
        {test.data ? (
          <p
            data-testid="notify-test-result"
            data-state={test.data.state}
            className={deliveryTone[test.data.state]}
          >
            {t("alerts.testResult", {
              state: t(`alerts.delivery.${test.data.state}`),
            })}
            {test.data.last_error ? ` · ${code(test.data.last_error)}` : ""}
          </p>
        ) : null}
        <div
          className="flex flex-wrap gap-3 text-slate-400"
          data-testid="alerts-summary"
          data-open={open.length}
        >
          <span>{t("alerts.open", { n: open.length })}</span>
          <span>{t("alerts.total", { n: events.length })}</span>
        </div>
        {alerts.data && events.length === 0 ? (
          <p className="text-slate-500" data-testid="alerts-empty">
            {t("alerts.none")}
          </p>
        ) : null}
        {events.length > 0 ? (
          <div className="max-h-64 overflow-auto">
            <table className="w-full text-left">
              <thead className="text-slate-500">
                <tr>
                  <th className="py-0.5 pr-2 font-normal">
                    {t("alerts.col.subject")}
                  </th>
                  <th className="pr-2 font-normal">
                    {t("alerts.col.category")}
                  </th>
                  <th className="pr-2 font-normal">{t("alerts.col.since")}</th>
                  <th className="font-normal">{t("alerts.col.state")}</th>
                </tr>
              </thead>
              <tbody>
                {events.map((e) => (
                  <tr
                    key={e.id}
                    className="border-t border-bg-3"
                    data-testid={`alert-${e.id}`}
                    data-category={e.category}
                    data-open={e.resolved_at ? "0" : "1"}
                  >
                    <td className="py-0.5 pr-2 text-slate-200">{e.subject}</td>
                    <td className="pr-2 text-slate-400">
                      {t(`alerts.category.${e.category}`)}
                    </td>
                    <td className="pr-2 font-mono text-[11px] text-slate-400">
                      {fmtDateTime(Date.parse(e.problem_since), i18n.language)}
                    </td>
                    <td className={cn("whitespace-nowrap", eventTone(e))}>
                      {e.resolved_at
                        ? t(`alerts.resolution.${e.resolution ?? "recovered"}`)
                        : t(`alerts.phase.${e.phase || "firing"}`)}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
        <div>
          <p className="mb-1 font-semibold text-slate-300">
            {t("alerts.deliveries")}
          </p>
          {deliveries.data?.deliveries.length === 0 ? (
            <p className="text-slate-500">{t("alerts.none")}</p>
          ) : null}
          <ul className="space-y-0.5">
            {(deliveries.data?.deliveries ?? []).map((d) => (
              <li
                key={d.id}
                className="flex flex-wrap gap-2"
                data-testid={`delivery-${d.id}`}
                data-state={d.state}
              >
                <span className="font-mono text-[11px] text-slate-500">
                  {fmtDateTime(Date.parse(d.created_at), i18n.language)}
                </span>
                <span className="text-slate-300">
                  {t(`alerts.kind.${d.kind}`)}
                </span>
                <span className={deliveryTone[d.state]}>
                  {t(`alerts.delivery.${d.state}`)}
                </span>
                {d.last_error ? (
                  <span className="text-slate-500">{code(d.last_error)}</span>
                ) : null}
              </li>
            ))}
          </ul>
        </div>
      </div>
    </Panel>
  );
}
