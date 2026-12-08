import { useEffect, useRef } from "react";
import { useTranslation } from "react-i18next";
import uPlot from "uplot";
import "uplot/dist/uPlot.min.css";
import { bitScale } from "./format";
import { useTime } from "./time";

// uPlot time-series chart (UI-DESIGN-SYSTEM 5): real time scale, one value
// axis with explicit units, shared cursor (crosshair) across every chart,
// box zoom → HISTORY range, null gaps drawn as gaps (never as zero). A
// collection failure is an overlay over the plot, not a flat line.

export type Unit = "bps" | "ms" | "pct" | "ratio";

export interface ChartSeries {
  label: string;
  color: string;
  values: (number | null)[];
  // bars: drawn as pulses (e.g. loss) on a 0..1 scale on the right.
  bars?: boolean;
  dash?: boolean;
}

const SYNC = "monitor-v2";

function axisValues(unit: Unit) {
  return (_u: uPlot, splits: number[]) => {
    if (unit === "bps") {
      const { div, unit: u } = bitScale(Math.max(...splits.map(Math.abs), 1));
      return splits.map((v) => `${+(v / div).toFixed(1)} ${u}`);
    }
    if (unit === "ms") return splits.map((v) => `${+v.toFixed(1)} ms`);
    if (unit === "pct") return splits.map((v) => `${+v.toFixed(0)}%`);
    return splits.map((v) => `${+(v * 100).toFixed(0)}%`);
  };
}

export function Chart({
  t,
  series,
  unit,
  height,
  failed,
  failedText,
  range,
  testId,
  compact,
  yFloor,
}: {
  t: number[];
  series: ChartSeries[];
  unit: Unit;
  height: number;
  failed?: boolean;
  // failedText: why there are no samples, when it is known (default: the
  // collection failed).
  failedText?: string;
  // range: the time window the data was read for (history charts show the
  // whole window, gaps included); default: the data's own extent.
  range?: [number, number];
  testId?: string;
  compact?: boolean;
  // yFloor: the least top of the value axis (so a quiet line does not
  // look alarming); never a cap — larger values always scale the axis.
  yFloor?: number;
}) {
  const { t: tr, i18n } = useTranslation();
  const time = useTime();
  const box = useRef<HTMLDivElement>(null);
  const plot = useRef<uPlot | null>(null);
  const zoomRef = useRef(time.setRange);
  zoomRef.current = time.setRange;
  const rangeRef = useRef(range);
  rangeRef.current = range;
  const shape = `${series.map((s) => `${s.label}|${s.bars ? 1 : 0}`).join(",")}|${unit}|${compact ? 1 : 0}|${height}|${i18n.language}|${yFloor ?? ""}`;

  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const hasBars = series.some((s) => s.bars);
    const opts: uPlot.Options = {
      width: Math.max(el.clientWidth, 120),
      height,
      legend: { show: !compact },
      cursor: {
        sync: { key: SYNC, setSeries: false },
        drag: { x: !compact && !time.locked, y: false, setScale: false },
        points: { size: 5 },
      },
      select: { show: !compact && !time.locked, left: 0, top: 0, width: 0, height: 0 },
      scales: {
        // A short extent (one sample) still gets a readable minute axis.
        x: { time: true, range: (_u, min, max) => rangeRef.current ?? (max - min < 60 ? [max - 60, max] : [min, max]) },
        y: { range: (_u, min, max) => [Math.min(0, min ?? 0), Math.max(max ?? 1, yFloor ?? (unit === "ms" ? 10 : 1)) * 1.1] },
        loss: { range: [0, 1] },
      },
      axes: [
        {
          stroke: "#94A3B8",
          grid: { stroke: "#232B3A", width: 1 },
          ticks: { stroke: "#232B3A" },
          font: "11px system-ui",
          show: !compact,
          values: (_u, splits) => splits.map((v) => new Date(v * 1000).toLocaleTimeString(i18n.language, { hour: "2-digit", minute: "2-digit", hour12: false })),
        },
        {
          stroke: "#94A3B8",
          grid: { stroke: "#232B3A", width: 1 },
          ticks: { stroke: "#232B3A" },
          font: "11px system-ui",
          size: 72,
          show: !compact,
          values: axisValues(unit),
        },
        ...(hasBars && !compact ? [{ scale: "loss", side: 1 as const, stroke: "#94A3B8", grid: { show: false }, font: "11px system-ui", size: 44, values: axisValues("ratio") }] : []),
      ],
      series: [
        { value: (_u, v) => (v === null ? "—" : new Date(v * 1000).toLocaleTimeString(i18n.language, { hour12: false })) },
        ...series.map((s) => ({
          label: s.label,
          stroke: s.color,
          width: compact ? 1.25 : 1.5,
          scale: s.bars ? "loss" : "y",
          dash: s.dash ? [4, 3] : undefined,
          spanGaps: false,
          fill: s.bars ? `${s.color}AA` : undefined,
          paths: s.bars ? uPlot.paths.bars?.({ size: [0.9, 6] }) : undefined,
          points: { show: false },
          value: (_u: uPlot, v: number | null) => {
            if (v === null || v === undefined) return "—";
            if (s.bars) return `${(v * 100).toFixed(0)}%`;
            if (unit === "bps") {
              const { div, unit: u } = bitScale(Math.abs(v));
              return `${(v / div).toFixed(2)} ${u}`;
            }
            return unit === "ms" ? `${v.toFixed(1)} ms` : `${v.toFixed(1)}%`;
          },
        })),
      ],
      hooks: {
        setSelect: [
          (u) => {
            if (u.select.width < 4) return;
            const from = u.posToVal(u.select.left, "x");
            const to = u.posToVal(u.select.left + u.select.width, "x");
            u.setSelect({ left: 0, top: 0, width: 0, height: 0 }, false);
            zoomRef.current({ mode: "history", from: Math.floor(from), to: Math.ceil(to) });
          },
        ],
      },
    };
    const u = new uPlot(opts, [t, ...series.map((s) => s.values)] as uPlot.AlignedData, el);
    plot.current = u;
    const ro = new ResizeObserver(() => {
      const w = Math.max(el.clientWidth, 120);
      if (w !== u.width) u.setSize({ width: w, height });
    });
    ro.observe(el);
    return () => {
      ro.disconnect();
      u.destroy();
      plot.current = null;
    };
    // The plot is rebuilt only when its shape changes; data updates below.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [shape, time.locked]);

  useEffect(() => {
    plot.current?.setData([t, ...series.map((s) => s.values)] as uPlot.AlignedData);
  }, [t, series]);

  return (
    <div className="relative min-w-0" data-testid={testId} data-failed={failed ? "true" : "false"}>
      <div ref={box} className="min-w-0" style={{ minHeight: height }} />
      {failed ? (
        <div className="absolute inset-0 flex items-center justify-center bg-bg-0/70 text-xs font-medium text-state-critical" data-testid={testId ? `${testId}-failed` : undefined}>
          {failedText ?? tr("proto.common.collectionFailed")}
        </div>
      ) : null}
    </div>
  );
}
