import { Suspense, lazy, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { useTranslation, I18nextProvider } from "react-i18next";
import { Activity, Gauge, LogOut, Menu, Network, Radar, Shield, Stethoscope, Trophy, Maximize, X } from "lucide-react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, type Workspace } from "@/lib/api";
import { roleFor, useLogout, usePreferences, useSession, useSetPreferences } from "@/lib/session";
import { LANGUAGES, isLanguage, type Language } from "@/i18n";
import { Button } from "@/components/ui/button";
import { Select } from "@/components/ui/select";
import { Badge } from "@/components/ui/badge";
import { ErrorText } from "@/components/ErrorText";
import { LoginPage } from "@/pages/Login";
import { KioskPage, kioskToken } from "@/pages/Kiosk";
import { cn } from "@/lib/utils";
import { FixtureProvider, isScenario } from "@/proto/data";
import { LAYOUTS, SCENARIOS, type ScenarioId } from "@/proto/fixtures";
import { TimeProvider, useHashRoute } from "@/proto/time";
import { SampleBadge, TimePicker } from "@/proto/ui";
import { InfraView } from "@/proto/views/Infra";
import { PingView } from "@/proto/views/Ping";
import { TournamentScreen, layoutById, rowsFor } from "@/proto/views/Bigscreen";
import { TeamOrderEditor } from "@/proto/views/TeamOrder";
import { ControlView } from "@/proto/views/Control";
import { HealthView } from "@/proto/views/Health";
import { DiagnosticsView } from "@/proto/views/Diagnostics";

// Cytoscape is only needed on the topology view: a separate chunk keeps the
// first load small. It is still served from the embedded bundle (offline).
const TopologyView = lazy(() => import("@/proto/views/Topology").then((m) => ({ default: m.TopologyView })));

type View = "event" | "infra" | "ping" | "topology" | "diag" | "admin" | "health";
const VIEWS: { id: View; icon: typeof Activity }[] = [
  { id: "event", icon: Trophy },
  { id: "infra", icon: Gauge },
  { id: "ping", icon: Activity },
  { id: "topology", icon: Network },
  { id: "diag", icon: Stethoscope },
  { id: "admin", icon: Shield },
  { id: "health", icon: Radar },
];

export function App() {
  const { t } = useTranslation();
  const [token] = useState(kioskToken);
  const session = useSession();
  const route = useHashRoute();
  if (token) return <KioskPage token={token} />;
  if (session.isLoading) return <p className="p-6 text-sm text-slate-400">{t("common.loading")}</p>;
  if (session.error) return (
    <div className="p-6">
      <ErrorText error={session.error} />
    </div>
  );
  if (!session.data) return <LoginPage />;
  if (session.data.kind === "kiosk") return <KioskPage />;
  if (route.path.startsWith("/screen/")) return <Screen kind={route.path.slice(8)} params={route.params} />;
  return <Shell />;
}

function scenarioOf(params: URLSearchParams): ScenarioId {
  const s = params.get("scenario");
  return isScenario(s) ? s : "normal";
}

// Fullscreen big screens (tournament, infra, Ping): no navigation, LIVE
// only, their own language (the screen's, not the operator's).
function Screen({ kind, params }: { kind: string; params: URLSearchParams }) {
  const { i18n } = useTranslation();
  const lang = params.get("lang");
  const inst = useMemo(() => i18n.cloneInstance({ lng: isLanguage(lang) ? lang : i18n.language }), [i18n, lang]);
  return (
    <I18nextProvider i18n={inst}>
      <TimeProvider locked>
        <FixtureProvider scenario={scenarioOf(params)} workspace={params.get("ws") ?? "demo"}>
          <ScreenFrame kind={kind} layout={params.get("layout")} ws={params.get("ws") ?? undefined} />
        </FixtureProvider>
      </TimeProvider>
    </I18nextProvider>
  );
}

function ScreenFrame({ kind, layout, ws }: { kind: string; layout: string | null; ws?: string }) {
  const { t } = useTranslation();
  // Without an explicit layout the screen follows the event layout.
  const { configured, groups } = useEventLayout(layout ? undefined : ws);
  const [full, setFull] = useState(!!document.fullscreenElement);
  useEffect(() => {
    const on = () => setFull(!!document.fullscreenElement);
    document.addEventListener("fullscreenchange", on);
    return () => document.removeEventListener("fullscreenchange", on);
  }, []);
  const actions = full ? null : (
    <span className="inline-flex gap-1 opacity-70 hover:opacity-100">
      <button type="button" className="rounded border border-bg-3 bg-bg-1 px-1.5 py-0.5 text-xs text-slate-300" onClick={() => void document.documentElement.requestFullscreen?.().catch(() => undefined)} data-testid="screen-fullscreen">
        <span className="inline-flex items-center gap-1">
          <Maximize className="h-3 w-3" aria-hidden />
          {t("proto.screen.enterFullscreen")}
        </span>
      </button>
      <a className="rounded border border-bg-3 bg-bg-1 px-1.5 py-0.5 text-xs text-slate-300" href="#/event" data-testid="screen-exit">
        {t("proto.screen.exit")}
      </a>
    </span>
  );
  // The controls sit in the flow (tournament: inside its header), never over
  // the clock or the data.
  return (
    <div className={cn("flex h-screen flex-col overflow-hidden", kind !== "tournament" && "overflow-y-auto")} data-testid={`screen-${kind}`}>
      {kind !== "tournament" && actions ? <div className="flex justify-end px-2 pt-1">{actions}</div> : null}
      {kind === "tournament" ? <TournamentScreen layoutId={layout ?? configured} groups={layout ? null : groups} actions={actions} /> : kind === "ping" ? <PingView screen /> : <InfraView screen />}
    </div>
  );
}

function useWide(): boolean {
  const q = "(min-width: 1280px)";
  const [wide, setWide] = useState(() => window.matchMedia(q).matches);
  useEffect(() => {
    const m = window.matchMedia(q);
    const on = () => setWide(m.matches);
    m.addEventListener("change", on);
    return () => m.removeEventListener("change", on);
  }, []);
  return wide;
}

function Shell() {
  const { t, i18n } = useTranslation();
  const session = useSession();
  const prefs = usePreferences(true);
  const setPrefs = useSetPreferences();
  const logout = useLogout();
  const qc = useQueryClient();
  const route = useHashRoute();
  const wide = useWide();
  const [menu, setMenu] = useState(false);
  const workspaces = useQuery({ queryKey: ["workspaces"], queryFn: ({ signal }) => api<Workspace[]>("GET", "/api/v2/workspaces", undefined, signal) });
  // UI state lives here: a language switch re-renders text only and never
  // resets the Workspace, view or any page state.
  const [ws, setWs] = useState<string>();
  // dirty: the configuration page holds unsaved draft text.
  const [dirty, setDirty] = useState(false);
  const scenario = scenarioOf(route.params);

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

  // Leaving unsaved draft text (Workspace, view, tab, sign-out) asks first.
  const guarded = (fn: () => void) => () => {
    if (dirty && !window.confirm(t("config.leaveUnsaved"))) return;
    setDirty(false);
    fn();
  };
  const view: View = (VIEWS.find((v) => `/${v.id}` === route.path)?.id ?? "infra") as View;
  // The fixture "restricted" state hides control; real permissions are
  // enforced by the server per request (roles), never by hiding alone.
  const nav = VIEWS.filter((v) => v.id !== "admin" || scenario !== "restricted");
  const go = (v: View) =>
    guarded(() => {
      setMenu(false);
      route.go(`/${v}`, { scenario: scenario === "normal" ? undefined : scenario, tab: v === "admin" ? (route.params.get("tab") ?? undefined) : undefined });
    })();

  const changeLanguage = (l: string) => {
    void i18n.changeLanguage(l);
    setPrefs.mutate({ language: l });
  };
  const changeWs = (id: string) =>
    guarded(() => {
      setWs(id);
      setPrefs.mutate({ current_workspace: id });
    })();
  const setScenario = (s: string) => {
    const p: Record<string, string | undefined> = {};
    route.params.forEach((v, k) => (p[k] = v));
    p.scenario = s === "normal" ? undefined : s;
    route.go(route.path, p);
  };

  const navButtons = (
    <nav className={cn("flex gap-0.5", wide ? "flex-nowrap" : "flex-col")} aria-label={t("proto.nav.main")}>
      {nav.map(({ id, icon: Icon }) => (
        <button
          key={id}
          type="button"
          data-testid={`top-${id}`}
          onClick={() => go(id)}
          aria-current={view === id ? "page" : undefined}
          className={cn(
            "inline-flex h-8 items-center gap-1.5 whitespace-nowrap rounded px-2 text-[13px]",
            view === id ? "bg-bg-3 text-slate-50" : "text-slate-400 hover:bg-bg-2 hover:text-slate-200",
          )}
        >
          <Icon className="h-3.5 w-3.5" aria-hidden />
          {t(`proto.nav.${id}`)}
        </button>
      ))}
    </nav>
  );

  let body: ReactNode = null;
  if (view === "infra") body = <InfraView />;
  else if (view === "ping") body = <PingView />;
  else if (view === "event") body = <EventView ws={ws} canConfig={role === "admin" || role === "operator"} />;
  else if (view === "topology") body = (
      <Suspense fallback={<p className="p-2 text-xs text-slate-400">{t("common.loading")}</p>}>
        <TopologyView />
      </Suspense>
    );
  else if (view === "diag") body = <DiagnosticsView />;
  else if (view === "health") body = <HealthView />;
  else body = <ControlView ws={ws} scope={scope} role={role} onDirty={setDirty} guarded={guarded} />;

  const timeVisible = view !== "admin" && view !== "event" && view !== "health";
  return (
    <TimeProvider>
      <FixtureProvider scenario={scenario} workspace={ws ?? "demo"}>
        <div className="flex min-h-screen flex-col">
          <header className="sticky top-0 z-30 border-b border-bg-3 bg-bg-1/95 backdrop-blur">
            <div className="flex items-center gap-2 px-3 py-1.5">
              {!wide ? (
                <button type="button" className="inline-flex h-8 w-8 items-center justify-center rounded text-slate-300 hover:bg-bg-2" onClick={() => setMenu((m) => !m)} aria-label={t("proto.nav.menu")} aria-expanded={menu} data-testid="nav-menu">
                  {menu ? <X className="h-4 w-4" aria-hidden /> : <Menu className="h-4 w-4" aria-hidden />}
                </button>
              ) : null}
              <span className="hidden shrink-0 text-sm font-semibold text-slate-100 sm:inline">{t("common.appName")}</span>
              {workspaces.data && workspaces.data.length > 0 && ws ? (
                <Select testId="workspace-select" label={t("common.selectWorkspace")} value={ws} onValueChange={changeWs} options={workspaces.data.map((w) => ({ value: w.id, label: w.name || w.id }))} />
              ) : (
                <span className="text-xs text-slate-400">{workspaces.isLoading ? t("common.loading") : t("common.noWorkspaces")}</span>
              )}
              {wide ? navButtons : null}
              <div className="ml-auto flex min-w-0 items-center gap-2">
                {wide && timeVisible ? <TimePicker /> : null}
                <Select
                  testId="scenario-select"
                  label={t("proto.common.scenario")}
                  value={scenario}
                  onValueChange={setScenario}
                  className="hidden min-w-[9rem] sm:inline-flex"
                  options={SCENARIOS.map((s) => ({ value: s, label: `${t("proto.common.sample")} · ${t(`proto.scenario.${s}`)}` }))}
                />
                <Select testId="language-select" label={t("common.language")} value={i18n.language} onValueChange={changeLanguage} className="min-w-[5.5rem]" options={LANGUAGES.map((l: Language) => ({ value: l, label: t(`common.languages.${l}`) }))} />
                {role ? (
                  <span className="hidden sm:inline-flex">
                    <Badge testId="role-badge">{t(`common.roles.${role}` as "common.roles.viewer")}</Badge>
                  </span>
                ) : null}
                <span className="hidden text-xs text-slate-400 md:inline" data-testid="signed-in">
                  {t("common.signedInAs", { name: session.data?.username ?? "" })}
                </span>
                <Button size="sm" variant="ghost" data-testid="logout" onClick={guarded(() => logout.mutate())} aria-label={t("common.signOut")}>
                  <LogOut className="h-3.5 w-3.5" aria-hidden />
                  <span className="hidden lg:inline">{t("common.signOut")}</span>
                </Button>
              </div>
            </div>
            {!wide && timeVisible ? (
              <div className="border-t border-bg-3 px-3 py-1">
                <TimePicker compact />
              </div>
            ) : null}
            {!wide && menu ? <div className="border-t border-bg-3 px-3 py-2">{navButtons}</div> : null}
            <StatusStrip scenario={scenario} />
          </header>
          <main className="w-full min-w-0 flex-1 p-2">{body}</main>
        </div>
      </FixtureProvider>
    </TimeProvider>
  );
}

// Configuration / identity / permission states of the fixture matrix are
// announced here, in place, without moving the page below.
function StatusStrip({ scenario }: { scenario: ScenarioId }) {
  const { t } = useTranslation();
  const msg: Partial<Record<ScenarioId, { key: string; tone: string }>> = {
    configApplying: { key: "proto.status.configApplying", tone: "text-sky-300" },
    configFailed: { key: "proto.status.configFailed", tone: "text-state-critical" },
    configRecovered: { key: "proto.status.configRecovered", tone: "text-state-degraded" },
    identityConflict: { key: "proto.status.identityConflict", tone: "text-state-degraded" },
    restricted: { key: "proto.status.restricted", tone: "text-slate-300" },
    stale: { key: "proto.status.stale", tone: "text-state-stale" },
    sourceDown: { key: "proto.status.sourceDown", tone: "text-state-critical" },
  };
  const m = msg[scenario];
  if (!m) return null;
  return (
    <div className={cn("flex h-6 items-center gap-2 border-t border-bg-3 px-3 text-xs", m.tone)} data-testid="status-strip" data-scenario={scenario}>
      <SampleBadge />
      {t(m.key as "proto.status.stale")}
    </div>
  );
}

// Event monitor: the tournament screen preview with V1 layouts and the
// three fullscreen entries.
// The event layout is decided on site (stage differs per event): it is the
// Workspace's applied configuration (bigscreen.layout), shared by this
// view, the fullscreen screen and Kiosk. Other tabs are previews only.
function useEventLayout(ws?: string) {
  const q = useQuery({
    queryKey: ["workspace-detail", ws],
    enabled: !!ws,
    queryFn: ({ signal }) => api<{ stage_layout?: string; stage_groups?: number[][] }>("GET", `/api/v2/workspaces/${encodeURIComponent(ws ?? "")}`, undefined, signal),
  });
  const id = q.data?.stage_layout;
  return { configured: id && LAYOUTS.some((l) => l.id === id) ? id : null, groups: q.data?.stage_groups ?? null, loading: q.isLoading };
}

function EventView({ ws, canConfig }: { ws?: string; canConfig: boolean }) {
  const { t } = useTranslation();
  const route = useHashRoute();
  const { configured, groups } = useEventLayout(ws);
  const layout = layoutById(route.params.get("layout") ?? configured);
  const [editing, setEditing] = useState(false);
  const rows = layout.id === configured ? groups : null;
  const preview = configured !== null && layout.id !== configured;
  const scenario = route.params.get("scenario") ?? undefined;
  const q = (extra: Record<string, string>) => {
    const p = new URLSearchParams(extra);
    if (ws) p.set("ws", ws);
    if (scenario) p.set("scenario", scenario);
    return p.toString();
  };
  const name = (id: string) => t(`proto.layouts.${id}` as "proto.layouts.match-5v5");
  return (
    <div className="flex h-[calc(100vh-4.25rem)] min-h-[560px] flex-col gap-2" data-testid="view-event" data-configured={configured ?? ""}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs" data-testid="event-layout-status">
        {configured ? (
          <span className="rounded border border-sky-500/50 px-1.5 py-0.5 text-sky-300" title={t("proto.event.configuredSource")} data-testid="event-configured">
            {t("proto.event.configured", { name: name(configured) })}
          </span>
        ) : (
          <span className="text-slate-400" data-testid="event-not-configured">
            {t("proto.event.notConfigured")}
          </span>
        )}
        {preview ? (
          <span className="inline-flex items-center gap-2 text-state-degraded" data-testid="event-preview">
            {t("proto.event.preview")}
            <button type="button" className="rounded border border-bg-3 px-1.5 py-0.5 text-slate-300 hover:bg-bg-2" onClick={() => route.go("/event", scenario ? { scenario } : {})} data-testid="event-back-configured">
              {t("proto.event.backToConfigured")}
            </button>
          </span>
        ) : null}
        {canConfig ? (
          <a className="text-slate-400 underline-offset-2 hover:text-slate-200 hover:underline" href="#/admin?tab=config" data-testid="event-change-layout">
            {t("proto.event.changeInConfig")}
          </a>
        ) : null}
        {canConfig && ws ? (
          <button type="button" className="rounded border border-bg-3 px-1.5 py-0.5 text-slate-300 hover:bg-bg-2" onClick={() => setEditing((e) => !e)} aria-expanded={editing} data-testid="event-edit-order">
            {t("proto.event.editOrder")}
          </button>
        ) : null}
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <div className="flex flex-wrap gap-1" role="tablist" aria-label={t("proto.event.layout")}>
          {LAYOUTS.map((l) => (
            <button
              key={l.id}
              type="button"
              role="tab"
              aria-selected={layout.id === l.id}
              className={cn("inline-flex h-7 items-center gap-1 rounded px-2 text-xs", layout.id === l.id ? "bg-bg-3 text-slate-100" : "text-slate-400 hover:bg-bg-2")}
              onClick={() => route.go("/event", { layout: l.id, scenario })}
              data-testid={`layout-${l.id}`}
              data-configured={l.id === configured ? "true" : "false"}
            >
              {l.id === configured ? <span className="h-1.5 w-1.5 rounded-full bg-sky-400" aria-hidden /> : null}
              {name(l.id)}
            </button>
          ))}
        </div>
        <div className="ml-auto flex flex-wrap gap-1">
          <a className="inline-flex h-7 items-center gap-1 rounded border border-bg-3 px-2 text-xs text-slate-300 hover:bg-bg-2" href={`#/screen/tournament?${q(preview || !configured ? { layout: layout.id } : {})}`} data-testid="open-screen-tournament">
            <Maximize className="h-3.5 w-3.5" aria-hidden />
            {t("proto.event.openTournament")}
          </a>
          <a className="inline-flex h-7 items-center gap-1 rounded border border-bg-3 px-2 text-xs text-slate-300 hover:bg-bg-2" href={`#/screen/infra?${q({})}`} data-testid="open-screen-infra">
            <Maximize className="h-3.5 w-3.5" aria-hidden />
            {t("proto.event.openInfra")}
          </a>
          <a className="inline-flex h-7 items-center gap-1 rounded border border-bg-3 px-2 text-xs text-slate-300 hover:bg-bg-2" href={`#/screen/ping?${q({})}`} data-testid="open-screen-ping">
            <Maximize className="h-3.5 w-3.5" aria-hidden />
            {t("proto.event.openPing")}
          </a>
        </div>
      </div>
      {editing && ws ? <TeamOrderEditor key={`${layout.id}|${JSON.stringify(rows)}`} ws={ws} layoutId={layout.id} initial={rowsFor(layout, rows)} onCancel={() => setEditing(false)} /> : null}
      <div className="min-h-0 flex-1 overflow-hidden rounded-md border border-bg-3">
        <TimeProvider locked>
          <TournamentScreen layoutId={layout.id} groups={rows} />
        </TimeProvider>
      </div>
    </div>
  );
}
