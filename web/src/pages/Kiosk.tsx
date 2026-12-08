import { useEffect } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, setCsrf, type Principal } from "@/lib/api";
import { useSession } from "@/lib/session";
import { isLanguage } from "@/i18n";
import { ErrorText } from "@/components/ErrorText";
import { Badge } from "@/components/ui/badge";

// The kiosk token travels in the URL fragment (never sent to the server or
// logged by proxies) and is removed from the address bar after reading.
export function kioskToken(): string | null {
  const m = /^#kiosk=([A-Za-z0-9_\-.~]+)$/.exec(window.location.hash);
  if (!m) return null;
  history.replaceState(null, "", window.location.pathname + window.location.search);
  return m[1] ?? null;
}

interface Bigscreen {
  workspace_name: string;
  stage_layout: string;
  language: string;
  network_health: string;
  freshness: string;
}

// C11: the big screen's language is its own configuration (bigscreen
// projection), never an operator's preference. The six-view screen itself
// is D-stage work; this page only proves the session and language path.
export function KioskPage({ token }: { token?: string }) {
  const { t, i18n } = useTranslation();
  const qc = useQueryClient();
  const session = useSession();
  const exchange = useMutation({
    mutationFn: (tk: string) => api<{ principal: Principal; csrf_token: string }>("POST", "/api/v2/auth/kiosk", { token: tk }),
    onSuccess: (r) => {
      setCsrf(r.csrf_token);
      qc.setQueryData(["session"], r.principal);
    },
  });
  useEffect(() => {
    if (token && !exchange.isPending && !exchange.isSuccess && !exchange.isError) exchange.mutate(token);
  }, [token, exchange]);
  const ws = session.data?.kind === "kiosk" ? session.data.bindings[0]?.workspace_id : undefined;
  const screen = useQuery({
    queryKey: ["bigscreen", ws],
    enabled: !!ws,
    refetchInterval: 15000,
    queryFn: () => api<Bigscreen>("GET", `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}/projections/bigscreen`),
  });
  useEffect(() => {
    const l = screen.data?.language;
    if (isLanguage(l) && i18n.language !== l) void i18n.changeLanguage(l);
  }, [screen.data, i18n]);
  return (
    <div className="flex min-h-screen flex-col items-center justify-center gap-3 p-6" data-testid="kiosk">
      <ErrorText error={exchange.error ?? screen.error} />
      {screen.data ? (
        <>
          <h1 className="text-2xl font-semibold text-slate-100">{screen.data.workspace_name}</h1>
          <div className="flex gap-2">
            <Badge testId="kiosk-language">{t(`common.languages.${isLanguage(screen.data.language) ? screen.data.language : "zh-CN"}`)}</Badge>
            <Badge>{screen.data.stage_layout}</Badge>
          </div>
          <p className="text-sm text-slate-400">{t("common.prototypeNotice")}</p>
        </>
      ) : (
        <p className="text-sm text-slate-400">{t("common.loading")}</p>
      )}
    </div>
  );
}
