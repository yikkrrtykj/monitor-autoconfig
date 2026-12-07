import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { LogOut, Settings2, ShieldCheck, SlidersHorizontal } from "lucide-react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type Workspace } from "@/lib/api";
import { roleFor, useLogout, usePreferences, useSession, useSetPreferences } from "@/lib/session";
import { LANGUAGES, type Language } from "@/i18n";
import { Button } from "@/components/ui/button";
import { Select } from "@/components/ui/select";
import { Badge } from "@/components/ui/badge";
import { ErrorText } from "@/components/ErrorText";
import { LoginPage } from "@/pages/Login";
import { ConfigPage } from "@/pages/Config";
import { IdentityPage } from "@/pages/Identity";
import { SettingsPage } from "@/pages/Settings";
import { KioskPage, kioskToken } from "@/pages/Kiosk";

type Tab = "config" | "identity" | "settings";

export function App() {
  const { t } = useTranslation();
  const [token] = useState(kioskToken);
  const session = useSession();
  if (token) return <KioskPage token={token} />;
  if (session.isLoading) return <p className="p-6 text-sm text-slate-400">{t("common.loading")}</p>;
  if (session.error) return <div className="p-6"><ErrorText error={session.error} /></div>;
  if (!session.data) return <LoginPage />;
  if (session.data.kind === "kiosk") return <KioskPage />;
  return <Shell />;
}

function Shell() {
  const { t, i18n } = useTranslation();
  const session = useSession();
  const prefs = usePreferences(true);
  const setPrefs = useSetPreferences();
  const logout = useLogout();
  const qc = useQueryClient();
  const workspaces = useQuery({ queryKey: ["workspaces"], queryFn: ({ signal }) => api<Workspace[]>("GET", "/api/v2/workspaces", undefined, signal) });
  // UI state lives here: a language switch re-renders text only and never
  // resets the Workspace, tab or any page state.
  const [ws, setWs] = useState<string>();
  const [tab, setTab] = useState<Tab>("config");
  // dirty: the configuration page holds unsaved draft text.
  const [dirty, setDirty] = useState(false);

  // The stored Workspace is restored only once preferences have settled
  // (success or failure): choosing the first Workspace before the
  // preference arrives would override it.
  useEffect(() => {
    if (ws || !workspaces.data?.length || !prefs.isFetched) return;
    const stored = prefs.data?.current_workspace;
    setWs(workspaces.data.find((w) => w.id === stored)?.id ?? workspaces.data[0]?.id);
  }, [workspaces.data, prefs.data, prefs.isFetched, ws]);

  const role = roleFor(session.data, ws);
  // scope: Workspace × principal × role. A change cancels the previous
  // scope's requests and drops its cache; pages remount (keyed) so a late
  // response of the old scope never renders in the new one.
  const scope = `${session.data?.id ?? ""}|${ws ?? ""}|${role ?? ""}`;
  const last = useRef({ scope, ws });
  if (last.current.scope !== scope) {
    // Synchronously, before the new scope's pages subscribe (idempotent).
    const old = last.current.ws;
    if (old) {
      const mine = { predicate: (q: { queryKey: readonly unknown[] }) => q.queryKey[1] === old };
      void qc.cancelQueries(mine);
      qc.removeQueries(mine);
    }
    last.current = { scope, ws };
  }
  useEffect(() => setDirty(false), [scope]);

  // Leaving unsaved draft text (Workspace, tab, sign-out) asks first.
  const guarded = (fn: () => void) => () => {
    if (dirty && !window.confirm(t("config.leaveUnsaved"))) return;
    setDirty(false);
    fn();
  };
  const canConfig = role === "admin" || role === "operator";
  const tabs: { id: Tab; icon: typeof Settings2; show: boolean }[] = [
    { id: "config", icon: SlidersHorizontal, show: canConfig },
    { id: "identity", icon: ShieldCheck, show: canConfig },
    { id: "settings", icon: Settings2, show: true },
  ];
  const visible = tabs.filter((x) => x.show);
  const current = visible.some((x) => x.id === tab) ? tab : "settings";

  const changeLanguage = (l: string) => {
    void i18n.changeLanguage(l);
    setPrefs.mutate({ language: l });
  };
  const changeWs = (id: string) =>
    guarded(() => {
      setWs(id);
      setPrefs.mutate({ current_workspace: id });
    })();

  return (
    <div className="flex min-h-screen flex-col">
      <header className="flex flex-wrap items-center gap-3 border-b border-bg-3 bg-bg-1 px-4 py-2">
        <span className="text-sm font-semibold text-slate-100">{t("common.appName")}</span>
        {workspaces.data && workspaces.data.length > 0 && ws ? (
          <Select
            testId="workspace-select"
            label={t("common.selectWorkspace")}
            value={ws}
            onValueChange={changeWs}
            options={workspaces.data.map((w) => ({ value: w.id, label: w.name || w.id }))}
          />
        ) : (
          <span className="text-xs text-slate-400">{workspaces.isLoading ? t("common.loading") : t("common.noWorkspaces")}</span>
        )}
        <nav className="flex flex-wrap gap-1" aria-label={t("common.appName")}>
          {visible.map(({ id, icon: Icon }) => (
            <Button key={id} data-testid={`nav-${id}`} size="sm" variant={current === id ? "outline" : "ghost"} onClick={guarded(() => setTab(id))} aria-current={current === id ? "page" : undefined}>
              <Icon className="h-3.5 w-3.5" aria-hidden />
              {t(`common.nav.${id}`)}
            </Button>
          ))}
        </nav>
        <div className="ml-auto flex flex-wrap items-center gap-2">
          <Select
            testId="language-select"
            label={t("common.language")}
            value={i18n.language}
            onValueChange={changeLanguage}
            options={LANGUAGES.map((l: Language) => ({ value: l, label: t(`common.languages.${l}`) }))}
          />
          {role ? <Badge testId="role-badge">{t(`common.roles.${role}` as "common.roles.viewer")}</Badge> : null}
          <span className="text-xs text-slate-400" data-testid="signed-in">{t("common.signedInAs", { name: session.data?.username ?? "" })}</span>
          <Button size="sm" variant="ghost" data-testid="logout" onClick={guarded(() => logout.mutate())}>
            <LogOut className="h-3.5 w-3.5" aria-hidden />
            {t("common.signOut")}
          </Button>
        </div>
      </header>
      <main className="mx-auto w-full max-w-6xl flex-1 space-y-3 p-4">
        <p className="text-xs text-slate-500" data-testid="prototype-notice">{t("common.prototypeNotice")}</p>
        {ws && current === "config" ? <ConfigPage key={scope} ws={ws} onDirty={setDirty} /> : null}
        {ws && current === "identity" ? <IdentityPage key={scope} ws={ws} canDecide={canConfig} /> : null}
        {current === "settings" ? <SettingsPage /> : null}
      </main>
    </div>
  );
}
