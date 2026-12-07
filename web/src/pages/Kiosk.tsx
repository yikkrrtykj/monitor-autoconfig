import { useEffect } from "react";
import { useTranslation } from "react-i18next";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, setCsrf, type Principal } from "@/lib/api";
import { useSession } from "@/lib/session";
import { isLanguage } from "@/i18n";
import { ErrorText } from "@/components/ErrorText";
import { Badge } from "@/components/ui/badge";
import { FixtureProvider } from "@/proto/data";
import { TimeProvider } from "@/proto/time";
import { TournamentScreen } from "@/proto/views/Bigscreen";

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
  stage_groups?: number[][];
  language: string;
  network_health: string;
  freshness: string;
}

// C11: the big screen's language is its own configuration (bigscreen
// projection), never an operator's preference.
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
  // The big screen: read only (the kiosk principal cannot write, enforced
  // by the server), LIVE only, in the screen's configured language.
  return (
    <div className="flex h-screen flex-col overflow-hidden" data-testid="kiosk">
      <ErrorText error={exchange.error ?? screen.error} />
      {screen.data ? (
        <>
          <div className="flex items-center gap-2 px-2 pt-1 text-xs text-slate-400">
            <span className="font-semibold text-slate-200">{screen.data.workspace_name}</span>
            <Badge testId="kiosk-language">{t(`common.languages.${isLanguage(screen.data.language) ? screen.data.language : "zh-CN"}`)}</Badge>
          </div>
          <div className="min-h-0 flex-1">
            <TimeProvider locked>
              <FixtureProvider scenario="normal" workspace={ws ?? "demo"}>
                <TournamentScreen layoutId={screen.data.stage_layout} groups={screen.data.stage_groups} kiosk />
              </FixtureProvider>
            </TimeProvider>
          </div>
        </>
      ) : (
        <p className="p-6 text-sm text-slate-400">{t("common.loading")}</p>
      )}
    </div>
  );
}
