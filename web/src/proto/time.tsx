import { createContext, useContext, useEffect, useMemo, useState, type ReactNode } from "react";
import { FIXTURE_EPOCH } from "./fixtures";

// Global time context (UI-DESIGN-SYSTEM 6): LIVE with a trailing window,
// or HISTORY over a fixed range (preset, custom, or box zoom). Live health
// (current state) is never derived from a history range. Big screens lock
// the context to LIVE.

export const WINDOWS = [300, 900, 1800, 3600, 21600, 86400] as const;
export type Window = (typeof WINDOWS)[number];

export type Range = { mode: "live"; window: number } | { mode: "history"; from: number; to: number };

interface Ctx {
  range: Range;
  now: number;
  from: number;
  to: number;
  locked: boolean;
  setRange: (r: Range) => void;
  backToLive: () => void;
}

const TimeCtx = createContext<Ctx | null>(null);

// The replay clock: the fixture epoch advanced by the time since load, in
// 2 s ticks (the cadence of the snapshot stream). Values change in place;
// the layout never depends on the tick.
function useReplayClock(): number {
  const [start] = useState(() => Date.now());
  const [now, setNow] = useState(FIXTURE_EPOCH);
  useEffect(() => {
    const id = window.setInterval(() => setNow(FIXTURE_EPOCH + Math.floor((Date.now() - start) / 2000) * 2), 2000);
    return () => window.clearInterval(id);
  }, [start]);
  return now;
}

export function parseRange(s: string | null): Range | null {
  if (!s) return null;
  const live = /^live:(\d+)$/.exec(s);
  if (live) return { mode: "live", window: Number(live[1]) };
  const h = /^(\d+)-(\d+)$/.exec(s);
  if (h && Number(h[1]) < Number(h[2])) return { mode: "history", from: Number(h[1]), to: Number(h[2]) };
  return null;
}

export function formatRange(r: Range): string {
  return r.mode === "live" ? `live:${r.window}` : `${Math.floor(r.from)}-${Math.floor(r.to)}`;
}

export function TimeProvider({ children, locked = false, initial }: { children: ReactNode; locked?: boolean; initial?: Range | null }) {
  const now = useReplayClock();
  const [range, setRangeState] = useState<Range>(initial ?? { mode: "live", window: 900 });
  const effective: Range = locked ? { mode: "live", window: range.mode === "live" ? range.window : 900 } : range;
  const value = useMemo<Ctx>(() => {
    const [from, to] = effective.mode === "live" ? [now - effective.window, now] : [effective.from, effective.to];
    return {
      range: effective,
      now,
      from,
      to,
      locked,
      setRange: (r) => {
        if (!locked) setRangeState(r);
      },
      backToLive: () => setRangeState((r) => ({ mode: "live", window: r.mode === "live" ? r.window : 900 })),
    };
  }, [effective.mode, effective.mode === "live" ? effective.window : effective.from, effective.mode === "live" ? 0 : effective.to, now, locked]);
  return <TimeCtx.Provider value={value}>{children}</TimeCtx.Provider>;
}

export function useTime(): Ctx {
  const c = useContext(TimeCtx);
  if (!c) throw new Error("TimeProvider missing");
  return c;
}

// Hash route: #/path?key=value. Views keep their state (selection, range)
// in the URL so a refresh or a shared link restores it.
export function useHashRoute(): { path: string; params: URLSearchParams; go: (path: string, params?: Record<string, string | undefined>) => void } {
  const read = () => {
    const raw = window.location.hash.replace(/^#/, "") || "/infra";
    const [p, q] = raw.split("?");
    return { path: p || "/infra", params: new URLSearchParams(q ?? "") };
  };
  const [state, setState] = useState(read);
  useEffect(() => {
    const on = () => setState(read());
    window.addEventListener("hashchange", on);
    return () => window.removeEventListener("hashchange", on);
  }, []);
  const go = (path: string, params?: Record<string, string | undefined>) => {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(params ?? {})) if (v !== undefined && v !== "") q.set(k, v);
    const s = q.toString();
    window.location.hash = `${path}${s ? `?${s}` : ""}`;
  };
  return { ...state, go };
}

export function setParam(key: string, value: string | undefined) {
  const raw = window.location.hash.replace(/^#/, "") || "/infra";
  const [p, q] = raw.split("?");
  const params = new URLSearchParams(q ?? "");
  if (value === undefined || value === "") params.delete(key);
  else params.set(key, value);
  const s = params.toString();
  history.replaceState(null, "", `#${p}${s ? `?${s}` : ""}`);
  window.dispatchEvent(new HashChangeEvent("hashchange"));
}
