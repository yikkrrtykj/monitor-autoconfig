import { useEffect, useState, useSyncExternalStore } from "react";
import { ApiError, api } from "@/lib/api";

// V2.0-D D1: the unified live snapshot of a Workspace (GET /live) kept
// current by its event stream (GET /stream, SSE). One store per Workspace
// is shared by every component of the page; the stream reconnects with
// Last-Event-ID (the browser does) or, after a refused connection, with a
// bounded back-off. Credentials are the session cookie only (never in the
// URL). A domain the reader may not read is absent: "denied", never empty.

export interface DomainState<T = unknown> {
  available: boolean;
  version: number;
  config_generation: number;
  computed_at?: string;
  valid_until?: string;
  expired: boolean;
  body?: T;
}

export interface LiveSnapshot {
  workspace_id: string;
  seq: number;
  event_id: string;
  composed_at: string;
  domains: Record<string, DomainState>;
}

// Data states of a view (FRONTEND-CONTRACT 5.x): Loading, Valid, Stale,
// Unavailable (source down / not yet published), Denied (no right),
// Unconfigured (decided by the domain body, see the callers).
export type DataStatus = "loading" | "valid" | "stale" | "unavailable" | "denied" | "error";

type Phase = "loading" | "ready" | "unavailable" | "denied" | "error";

interface Store {
  ws: string;
  phase: Phase;
  snap?: LiveSnapshot;
  error?: ApiError;
  connected: boolean;
  listeners: Set<() => void>;
  refs: number;
  es?: EventSource;
  timer?: ReturnType<typeof setTimeout>;
  abort?: AbortController;
  retries: number;
  closed: boolean;
  version: number; // bumps on every change (useSyncExternalStore snapshot)
}

const stores = new Map<string, Store>();

function emit(s: Store) {
  s.version++;
  for (const l of s.listeners) l();
}

function setSnapshot(s: Store, snap: LiveSnapshot) {
  // An older snapshot never replaces a newer one (late GET after events).
  if (s.snap && snap.seq < s.snap.seq) return;
  s.snap = snap;
  s.phase = "ready";
  s.error = undefined;
}

function patchDomain(s: Store, domain: string, seq: number, state: DomainState) {
  if (!s.snap) return;
  const cur = s.snap.domains[domain];
  if (cur && cur.available && state.available && state.version < cur.version) return;
  s.snap = { ...s.snap, seq: Math.max(s.snap.seq, seq), domains: { ...s.snap.domains, [domain]: state } };
}

function failure(e: unknown): { phase: Phase; error?: ApiError } {
  if (e instanceof ApiError) {
    if (e.status === 401 || e.status === 403 || e.status === 404) return { phase: "denied", error: e };
    if (e.status === 503) return { phase: "unavailable", error: e };
    return { phase: "error", error: e };
  }
  return { phase: "error" };
}

async function load(s: Store) {
  s.abort?.abort();
  const ac = new AbortController();
  s.abort = ac;
  try {
    const snap = await api<LiveSnapshot>("GET", `/api/v2/workspaces/${encodeURIComponent(s.ws)}/live`, undefined, ac.signal);
    if (s.closed || ac.signal.aborted) return;
    setSnapshot(s, snap);
  } catch (e) {
    if (s.closed || ac.signal.aborted) return;
    const f = failure(e);
    // Keep the last good snapshot through a transient failure (it turns
    // stale by its own valid_until), never blank the page.
    if (!s.snap || f.phase === "denied") {
      s.phase = f.phase;
      s.error = f.error;
    }
  }
  emit(s);
}

function connect(s: Store) {
  if (s.closed || typeof EventSource === "undefined") return;
  const es = new EventSource(`/api/v2/workspaces/${encodeURIComponent(s.ws)}/stream`, { withCredentials: true });
  s.es = es;
  es.onopen = () => {
    s.retries = 0;
    s.connected = true;
    emit(s);
  };
  const onSnapshot = (ev: MessageEvent<string>) => {
    try {
      const d = JSON.parse(ev.data) as LiveSnapshot | { available: false };
      if ("domains" in d) setSnapshot(s, d);
      else s.phase = s.snap ? s.phase : "unavailable";
    } catch {
      return;
    }
    emit(s);
  };
  es.addEventListener("snapshot", onSnapshot as EventListener);
  es.addEventListener("domain", ((ev: MessageEvent<string>) => {
    try {
      const d = JSON.parse(ev.data) as { domain: string; seq: number; state: DomainState };
      patchDomain(s, d.domain, d.seq, d.state);
    } catch {
      return;
    }
    emit(s);
  }) as EventListener);
  // resync: a snapshot event follows on the same stream.
  es.addEventListener("revoked", () => {
    es.close();
    s.connected = false;
    s.phase = "denied";
    emit(s);
  });
  es.onerror = () => {
    s.connected = false;
    emit(s);
    if (es.readyState === EventSource.CLOSED && !s.closed && s.phase !== "denied") {
      // Refused (e.g. 503 before the first publication, 429 when too many
      // streams): reload the snapshot and retry with back-off.
      const delay = Math.min(30_000, 2_000 * 2 ** Math.min(s.retries++, 4));
      s.timer = setTimeout(() => {
        void load(s);
        connect(s);
      }, delay);
    }
  };
}

function acquire(ws: string): Store {
  let s = stores.get(ws);
  if (!s) {
    s = { ws, phase: "loading", connected: false, listeners: new Set(), refs: 0, retries: 0, closed: false, version: 0 };
    stores.set(ws, s);
    void load(s);
    connect(s);
  }
  s.refs++;
  return s;
}

function release(s: Store) {
  if (--s.refs > 0) return;
  s.closed = true;
  s.es?.close();
  s.abort?.abort();
  if (s.timer) clearTimeout(s.timer);
  stores.delete(s.ws);
}

export interface Live {
  phase: Phase;
  snap?: LiveSnapshot;
  error?: ApiError;
  connected: boolean;
}

const idle: Live = { phase: "loading", connected: false };

export function useLive(ws?: string): Live {
  const [store, setStore] = useState<Store | null>(null);
  useEffect(() => {
    if (!ws) return;
    const s = acquire(ws);
    setStore(s);
    return () => {
      setStore(null);
      release(s);
    };
  }, [ws]);
  const version = useSyncExternalStore(
    (cb) => {
      if (!store) return () => undefined;
      store.listeners.add(cb);
      return () => store.listeners.delete(cb);
    },
    () => store?.version ?? -1,
  );
  void version;
  if (!store) return idle;
  return { phase: store.phase, snap: store.snap, error: store.error, connected: store.connected };
}

// now ticks every 5 s so validity is re-evaluated without new events.
export function useNow(periodMs = 5000): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), periodMs);
    return () => clearInterval(id);
  }, [periodMs]);
  return now;
}

export function expiredAt(validUntil: string | undefined, now: number): boolean {
  if (!validUntil) return true;
  const t = Date.parse(validUntil);
  return !Number.isFinite(t) || t <= now;
}

export interface DomainView<T> {
  status: DataStatus;
  body?: T;
  computedAt?: string;
  validUntil?: string;
}

// domain maps the live phase and one domain's state to a data status.
// A stale body is still returned (shown as last known, marked stale).
export function domainView<T>(live: Live, domain: string, now: number): DomainView<T> {
  if (live.phase === "loading" && !live.snap) return { status: "loading" };
  if (live.phase === "denied") return { status: "denied" };
  if (!live.snap) return { status: live.phase === "error" ? "error" : "unavailable" };
  const d = live.snap.domains[domain];
  if (!d) return { status: "denied" };
  if (!d.available || d.body === undefined) return { status: "unavailable" };
  const stale = d.expired || expiredAt(d.valid_until, now);
  return { status: stale ? "stale" : "valid", body: d.body as T, computedAt: d.computed_at, validUntil: d.valid_until };
}
