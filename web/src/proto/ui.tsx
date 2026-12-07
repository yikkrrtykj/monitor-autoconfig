import { useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { Clock, History, Radio } from "lucide-react";
import { cn } from "@/lib/utils";
import type { State } from "./fixtures";
import { WINDOWS, useTime } from "./time";

export const stateText: Record<State, string> = {
  normal: "text-state-normal",
  degraded: "text-state-degraded",
  critical: "text-state-critical",
  stale: "text-state-stale",
  unknown: "text-slate-400",
  unconfigured: "text-state-unconfigured",
};
export const stateBorder: Record<State, string> = {
  normal: "border-bg-3",
  degraded: "border-state-degraded/70",
  critical: "border-state-critical/80",
  stale: "border-state-stale/60",
  unknown: "border-state-unknown/60",
  unconfigured: "border-dashed border-state-unconfigured/40",
};
const dot: Record<State, string> = {
  normal: "bg-state-normal",
  degraded: "bg-state-degraded",
  critical: "bg-state-critical",
  stale: "bg-state-stale",
  unknown: "bg-state-unknown",
  unconfigured: "bg-transparent border border-state-unconfigured",
};

// State is never colour alone: a dot plus the state word (UI-DESIGN-SYSTEM 3.2).
export function StatePill({ state, testId, hideText }: { state: State; testId?: string; hideText?: boolean }) {
  const { t } = useTranslation();
  return (
    <span className={cn("inline-flex shrink-0 items-center gap-1 text-xs", stateText[state])} data-testid={testId} data-state={state}>
      <span className={cn("h-2 w-2 rounded-full", dot[state])} aria-hidden />
      <span className={hideText ? "sr-only" : undefined}>{t(`status.${state}`)}</span>
    </span>
  );
}

export function Panel({ title, extra, children, testId, className, state }: { title: ReactNode; extra?: ReactNode; children: ReactNode; testId?: string; className?: string; state?: State }) {
  return (
    <section className={cn("min-w-0 rounded-md border bg-bg-1", stateBorder[state ?? "normal"], className)} data-testid={testId}>
      <header className="flex min-h-[2rem] flex-wrap items-center justify-between gap-x-2 gap-y-1 border-b border-bg-3 px-2.5 py-1">
        <h2 className="min-w-0 text-[13px] font-semibold text-slate-100">{title}</h2>
        {extra ? <div className="flex flex-wrap items-center gap-2 text-xs text-slate-400">{extra}</div> : null}
      </header>
      <div className="p-2.5">{children}</div>
    </section>
  );
}

export function Metric({ label, value, sub, state, testId }: { label: ReactNode; value: ReactNode; sub?: ReactNode; state?: State; testId?: string }) {
  return (
    <div className="min-w-0" data-testid={testId}>
      <div className="truncate text-[11px] text-slate-400">{label}</div>
      <div className={cn("text-base font-semibold tabular-nums leading-tight", state ? stateText[state] : "text-slate-100")}>{value}</div>
      {sub ? <div className="truncate text-[11px] text-slate-500">{sub}</div> : null}
    </div>
  );
}

export function SampleBadge() {
  const { t } = useTranslation();
  return (
    <span className="inline-flex shrink-0 items-center rounded border border-amber-400/50 px-1.5 py-0.5 text-[11px] font-medium text-amber-300" data-testid="sample-badge">
      {t("proto.common.sample")}
    </span>
  );
}

const winKey = (w: number) => `proto.time.w${w}` as "proto.time.w300";

function toLocalInput(ts: number): string {
  const d = new Date(ts * 1000);
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

// Global time picker: LIVE window, history presets, custom range and
// back-to-LIVE. Locked (big screens): LIVE only, no history controls.
export function TimePicker({ compact }: { compact?: boolean }) {
  const { t, i18n } = useTranslation();
  const time = useTime();
  const [custom, setCustom] = useState(false);
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const live = time.range.mode === "live";
  if (time.locked) {
    return (
      <span className="inline-flex items-center gap-1 rounded border border-state-normal/50 px-2 py-1 text-xs text-state-normal" data-testid="time-locked">
        <Radio className="h-3.5 w-3.5" aria-hidden />
        {t("proto.time.liveLocked")}
      </span>
    );
  }
  const btn = (active: boolean) => cn("h-7 rounded px-1.5 text-xs tabular-nums", active ? "bg-bg-3 text-slate-100" : "text-slate-400 hover:bg-bg-2 hover:text-slate-200");
  return (
    <div className="flex flex-wrap items-center gap-1" data-testid="time-picker" data-mode={time.range.mode}>
      <button type="button" className={cn(btn(live), live && "text-state-normal")} data-testid="time-live" onClick={() => time.setRange({ mode: "live", window: live ? (time.range as { window: number }).window : 900 })}>
        <span className="inline-flex items-center gap-1">
          <Radio className="h-3.5 w-3.5" aria-hidden />
          {t("proto.time.live")}
        </span>
      </button>
      {!compact
        ? WINDOWS.map((w) => (
            <button
              key={w}
              type="button"
              className={btn(live ? time.range.mode === "live" && time.range.window === w : false)}
              data-testid={`time-w${w}`}
              title={t(live ? "proto.time.liveWindow" : "proto.time.historyWindow")}
              onClick={() => time.setRange(live ? { mode: "live", window: w } : { mode: "history", from: time.now - w, to: time.now })}
            >
              {t(winKey(w))}
            </button>
          ))
        : null}
      <button type="button" className={btn(!live)} data-testid="time-history" onClick={() => time.setRange({ mode: "history", from: time.from, to: time.to })}>
        <span className="inline-flex items-center gap-1">
          <History className="h-3.5 w-3.5" aria-hidden />
          {t("proto.time.history")}
        </span>
      </button>
      <button
        type="button"
        className={btn(custom)}
        data-testid="time-custom"
        onClick={() => {
          setFrom(toLocalInput(time.from));
          setTo(toLocalInput(time.to));
          setCustom((c) => !c);
        }}
      >
        <span className="inline-flex items-center gap-1">
          <Clock className="h-3.5 w-3.5" aria-hidden />
          {t("proto.time.custom")}
        </span>
      </button>
      {!live ? (
        <>
          <span className="text-xs tabular-nums text-slate-400" data-testid="time-range-text">
            {new Date(time.from * 1000).toLocaleString(i18n.language, { hour12: false, month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit" })}
            {" → "}
            {new Date(time.to * 1000).toLocaleString(i18n.language, { hour12: false, month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit" })}
          </span>
          <button type="button" className="h-7 rounded border border-state-normal/50 px-1.5 text-xs text-state-normal" data-testid="time-back-live" onClick={time.backToLive}>
            {t("proto.time.backToLive")}
          </button>
        </>
      ) : null}
      {custom ? (
        <div className="flex w-full flex-wrap items-center gap-1 rounded border border-bg-3 bg-bg-2 p-1.5 text-xs" data-testid="time-custom-form">
          <label className="flex items-center gap-1 text-slate-400">
            {t("proto.time.from")}
            <input type="datetime-local" className="rounded border border-bg-3 bg-bg-1 px-1 py-0.5 text-slate-200" value={from} onChange={(e) => setFrom(e.target.value)} data-testid="time-from" />
          </label>
          <label className="flex items-center gap-1 text-slate-400">
            {t("proto.time.to")}
            <input type="datetime-local" className="rounded border border-bg-3 bg-bg-1 px-1 py-0.5 text-slate-200" value={to} onChange={(e) => setTo(e.target.value)} data-testid="time-to" />
          </label>
          <button
            type="button"
            className="h-6 rounded bg-bg-3 px-2 text-slate-100"
            data-testid="time-apply"
            onClick={() => {
              const f = new Date(from).getTime() / 1000;
              const e = new Date(to).getTime() / 1000;
              if (Number.isFinite(f) && Number.isFinite(e) && f < e) {
                time.setRange({ mode: "history", from: f, to: e });
                setCustom(false);
              }
            }}
          >
            {t("proto.time.apply")}
          </button>
        </div>
      ) : null}
    </div>
  );
}
