import { useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import cytoscape, { type Core } from "cytoscape";
import { Crosshair, Maximize2, Minus, Plus, X } from "lucide-react";
import { cn } from "@/lib/utils";
import { flatten, windowOf, useHistory } from "@/live/history";
import { dash, okValue, pingState } from "@/live/infra";
import { domainView, useLive, useNow } from "@/live/live";
import type { State } from "@/live/state";
import { statusOf } from "@/live/tournament";
import { useInspector, type InspectorPort, type TopoEdge, type TopoPublished } from "@/live/topology";
import { Chart } from "../Chart";
import { fmtBps, fmtDateTime, fmtDuration, fmtMs, fmtPct } from "../format";
import { setParam, useHashRoute, useTime } from "../time";
import { StatePill } from "../ui";
import { DataState, useNarrow } from "./Bigscreen";

// D4 topology + unified Inspector on the real topology domain and node
// Inspector. The selection lives in the URL (?node= / ?port=). Port data
// carries the server's attribution evidence (C-R01): the UI never joins
// history by IP or ifIndex. Node colour is the worst Ping state of the
// device's targets; a device without targets is unknown, never healthy.

const COLOR: Record<State, string> = {
  normal: "#10B981",
  degraded: "#F59E0B",
  critical: "#EF4444",
  stale: "#8B5CF6",
  unknown: "#64748B",
  unconfigured: "#94A3B8",
};
const shape = (kind: string) => (kind === "firewall" ? "hexagon" : kind === "router" || kind === "gateway" ? "diamond" : kind === "server" ? "ellipse" : "round-rectangle");
const at = (s: string | null | undefined, lang: string) => (s ? fmtDateTime(Date.parse(s) / 1000, lang) : "—");

function Row({ k, v, testId }: { k: string; v: React.ReactNode; testId?: string }) {
  return (
    <div className="grid grid-cols-[minmax(7rem,40%)_minmax(0,1fr)] gap-2 border-b border-bg-3 py-1 text-xs" data-testid={testId}>
      <dt className="text-slate-400">{k}</dt>
      <dd className="min-w-0 break-words tabular-nums text-slate-200">{v}</dd>
    </div>
  );
}

function PortInspector({ p }: { p: InspectorPort }) {
  const { t, i18n } = useTranslation();
  const l = p.live;
  const util = l && (l.in_utilization !== null || l.out_utilization !== null) ? Math.max(l.in_utilization ?? 0, l.out_utilization ?? 0) * 100 : null;
  const status = l?.status ?? p.operational.status;
  return (
    <dl data-testid="inspector-port">
      <Row k={t("proto.topo.port")} v={p.name} />
      <Row k={t("proto.topo.status")} v={<StatePill state={status === "up" ? "normal" : status === "down" ? "critical" : "unknown"} />} testId="inspector-port-status" />
      <Row k={t("proto.infra.rx")} v={fmtBps(l?.in_bps)} testId="inspector-port-rx" />
      <Row k={t("proto.infra.tx")} v={fmtBps(l?.out_bps)} />
      <Row k={t("proto.infra.capacity")} v={fmtBps(l?.capacity_bps)} />
      <Row k={t("proto.infra.utilization")} v={fmtPct(util, 1)} />
      <Row k={t("proto.topo.errors")} v={dash(p.operational.errors)} />
      <Row k={t("proto.topo.discards")} v={dash(p.operational.discards)} />
      <Row k={t("proto.topo.sampleAt")} v={at(l?.sampled_at ?? p.operational.sampled_at, i18n.language)} testId="inspector-port-sample" />
      <Row k={t("proto.topo.validity")} v={l?.validity ?? p.operational.reason ?? "—"} />
      <h4 className="mt-2 text-[11px] font-semibold uppercase tracking-wide text-slate-400">{t("proto.topo.evidence")}</h4>
      <Row k={t("proto.topo.portId")} v={p.id} />
      <Row k={t("proto.topo.ifIndex")} v={p.if_index?.if_index ?? "—"} />
      <Row k={t("proto.topo.bootEpoch")} v={at(p.if_index?.boot_epoch, i18n.language)} />
      <Row k={t("proto.topo.bindingFrom")} v={at(p.if_index?.since, i18n.language)} testId="inspector-port-fingerprint" />
      {(p.bindings ?? []).map((b) => (
        <Row key={b.service_id} k={b.kind} v={`${b.service} · ${b.role}`} />
      ))}
      <p className="mt-1 text-[11px] text-slate-500">{t("proto.topo.evidenceNote")}</p>
    </dl>
  );
}

function NodeInspector({ ws, id, portId }: { ws?: string; id: string; portId: string | null }) {
  const { t, i18n } = useTranslation();
  const time = useTime();
  const q = useInspector(ws, id);
  const d = q.data;
  const key = d?.ping?.[0]?.key;
  const hist = useHistory(ws, key ? [key] : [], time.from, time.to, time.range.mode === "live");
  const f = useMemo(() => flatten(hist.data?.series[0]), [hist.data]);
  if (!d) return <DataState status={statusOf(q)} testId="inspector-state" />;
  const port = portId ? d.ports?.find((p) => p.id === portId) : undefined;
  if (port) return <PortInspector p={port} />;
  const r = d.infra?.resources;
  const up = okValue(r?.uptime_seconds);
  const cpu = okValue(r?.cpu_percent);
  const mem = okValue(r?.memory_used_fraction);
  return (
    <dl data-testid={`inspector-${d.node.kind}`}>
      <Row k={t("proto.topo.kind")} v={`${d.node.kind} · ${d.node.role}`} />
      <Row k={t("proto.topo.status")} v={<StatePill state={pingState(d.node.status)} />} testId="inspector-state" />
      <Row k={t("proto.topo.address")} v={dash(d.management_addresses?.join(", "))} />
      <Row k={t("proto.topo.identity")} v={`${d.node.identity_state} · ${d.node.lifecycle}`} />
      {d.serial ? <Row k={t("proto.topo.serial")} v={d.serial} /> : null}
      {r ? (
        <>
          <Row k={t("proto.infra.cpu")} v={fmtPct(cpu)} />
          <Row k={t("proto.infra.mem")} v={fmtPct(mem === null ? null : mem * 100)} />
          <Row k={t("proto.topo.uptime")} v={up === null ? "—" : fmtDuration(up, i18n.language)} />
        </>
      ) : null}
      {d.freshness ? <Row k={t("proto.topo.sampleAt")} v={`${at(d.freshness.observed_at, i18n.language)} · ${d.freshness.continuity}`} /> : null}
      {(d.ping ?? []).map((p) => (
        <Row key={p.key} k={p.name} v={`${t(`status.${pingState(p.state)}`)} · ${fmtMs(p.rtt_ms)} · ${fmtPct(p.loss === null ? null : p.loss * 100, 1)}`} />
      ))}
      {key ? (
        <div className="mt-2">
          <h4 className="mb-1 text-[11px] font-semibold uppercase tracking-wide text-slate-400">{t("proto.ping.rttTrend")}</h4>
          <Chart t={f.t} range={windowOf(hist.data)} unit="ms" height={120} series={[{ label: t("proto.ping.rtt"), color: "#38BDF8", values: f.rtt }, { label: t("proto.ping.loss"), color: "#EF4444", values: f.loss.map((x) => (x !== null && x > 0 ? x : null)), bars: true }]} />
        </div>
      ) : null}
      {d.ports?.length ? (
        <>
          <h4 className="mt-2 text-[11px] font-semibold uppercase tracking-wide text-slate-400">{t("proto.topo.ports")}</h4>
          <ul className="mt-1 space-y-0.5 text-xs" data-testid="inspector-ports">
            {d.ports.map((p) => (
              <li key={p.id}>
                <button type="button" className="flex w-full justify-between gap-2 rounded px-1 text-left hover:bg-bg-2" onClick={() => setParam("port", p.id)}>
                  <span className="truncate text-slate-200">{p.name}</span>
                  <span className="tabular-nums text-slate-400">
                    {p.live?.status ?? p.operational.status} · {fmtBps(p.live?.in_bps)} / {fmtBps(p.live?.out_bps)}
                  </span>
                </button>
              </li>
            ))}
          </ul>
        </>
      ) : null}
    </dl>
  );
}

function readWidth(): number {
  try {
    const v = Number(localStorage.getItem("monitor.inspector.width"));
    return v >= 280 && v <= 720 ? v : 360;
  } catch {
    return 360;
  }
}

export function TopologyView({ ws }: { ws?: string }) {
  const { t, i18n } = useTranslation();
  const now = useNow();
  const live = useLive(ws);
  const view = domainView<TopoPublished>(live, "topology", now);
  const { params } = useHashRoute();
  const narrow = useNarrow();
  const box = useRef<HTMLDivElement>(null);
  const cy = useRef<Core | null>(null);
  const [width, setWidth] = useState(readWidth);
  const [query, setQuery] = useState("");
  const nodeId = params.get("node");
  const portId = params.get("port");
  const nodes = useMemo(() => view.body?.nodes ?? [], [view.body]);
  const edges = useMemo(() => view.body?.edges ?? [], [view.body]);
  // Rebuild the graph only when its structure changes; status changes
  // recolour in place (no layout jump on every publication).
  const structure = useMemo(() => `${nodes.map((n) => n.id).join(",")}|${edges.map((e) => e.id).join(",")}`, [nodes, edges]);

  useEffect(() => {
    if (!box.current || !nodes.length) return;
    const c = cytoscape({
      container: box.current,
      elements: [
        ...nodes.map((n) => ({ data: { id: n.id, label: n.name || n.id, kind: n.kind, color: COLOR[pingState(n.status)], shape: shape(n.kind) } })),
        ...edges.map((e) => ({ data: { id: e.id, source: e.a.device_id, target: e.b.device_id, label: `${e.a.port_name} ↔ ${e.b.port_name}`, color: e.validity === "valid" ? "#475569" : "#8B5CF6" } })),
      ],
      style: [
        {
          selector: "node",
          style: {
            label: "data(label)",
            color: "#E2E8F0",
            "font-size": 11,
            "text-valign": "bottom",
            "text-margin-y": 4,
            "background-color": "#181E2A",
            "border-width": 2,
            "border-color": "data(color)",
            shape: "data(shape)" as never,
            width: 34,
            height: 26,
          },
        },
        { selector: "node:selected", style: { "border-width": 4, "border-color": "#38BDF8" } },
        { selector: "edge", style: { width: 2, "line-color": "data(color)", "curve-style": "bezier", label: "data(label)", "font-size": 9, color: "#94A3B8", "text-background-color": "#0B0E14", "text-background-opacity": 0.8 } },
        { selector: "edge:selected", style: { "line-color": "#38BDF8", width: 4 } },
      ],
      layout: { name: "breadthfirst", directed: false, spacingFactor: 1.1, padding: 20 },
      wheelSensitivity: 0.3,
      minZoom: 0.2,
      maxZoom: 3,
    });
    c.on("tap", "node", (e) => {
      setParam("port", undefined);
      setParam("node", e.target.id());
    });
    // An edge opens its A-side port in that device's Inspector.
    c.on("tap", "edge", (e) => {
      const edge = edges.find((x) => x.id === e.target.id());
      if (!edge) return;
      setParam("node", edge.a.device_id);
      setParam("port", edge.a.port_id);
    });
    c.on("tap", (e) => {
      if (e.target === c) {
        setParam("node", undefined);
        setParam("port", undefined);
      }
    });
    cy.current = c;
    return () => {
      c.destroy();
      cy.current = null;
    };
  }, [structure]);

  // Status recolour without relayout.
  useEffect(() => {
    const c = cy.current;
    if (!c) return;
    for (const n of nodes) c.getElementById(n.id).data("color", COLOR[pingState(n.status)]);
  }, [nodes]);

  // URL → selection.
  useEffect(() => {
    const c = cy.current;
    if (!c) return;
    c.elements().unselect();
    if (nodeId) {
      const el = c.getElementById(nodeId);
      if (el.nonempty()) el.select();
    }
  }, [nodeId, structure]);

  useEffect(() => {
    cy.current?.resize();
  }, [width, narrow, nodeId, portId]);

  const locate = () => {
    const c = cy.current;
    const q = query.trim().toLowerCase();
    if (!c || !q) return;
    const n = nodes.find((x) => x.name.toLowerCase().includes(q) || x.id.toLowerCase().includes(q));
    if (!n) return;
    c.animate({ center: { eles: c.getElementById(n.id) }, zoom: 1.6 }, { duration: 200 });
    setParam("port", undefined);
    setParam("node", n.id);
  };

  const startResize = (e: React.PointerEvent) => {
    const x0 = e.clientX;
    const w0 = width;
    const move = (ev: PointerEvent) => setWidth(Math.min(720, Math.max(280, w0 + (x0 - ev.clientX))));
    const up = () => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", up);
      setWidth((w) => {
        try {
          localStorage.setItem("monitor.inspector.width", String(w));
        } catch {
          // Per-viewer convenience only.
        }
        return w;
      });
    };
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", up);
  };

  if (!view.body)
    return (
      <div className="grid gap-2" data-testid="view-topology">
        <DataState status={view.status} testId="topo-state" />
      </div>
    );
  const node = nodes.find((n) => n.id === nodeId);
  const edge: TopoEdge | undefined = portId ? edges.find((e) => (e.a.device_id === nodeId && e.a.port_id === portId) || (e.b.device_id === nodeId && e.b.port_id === portId)) : undefined;
  const btn = "inline-flex h-7 w-7 items-center justify-center rounded border border-bg-3 bg-bg-1 text-slate-300 hover:bg-bg-2";
  return (
    <div className="flex h-[calc(100vh-7.5rem)] min-h-[420px] min-w-0 gap-0" data-testid="view-topology" data-status={view.status}>
      <div className="relative min-w-0 flex-1 rounded-md border border-bg-3 bg-bg-1">
        <div className="absolute left-2 top-2 z-10 flex flex-wrap items-center gap-1">
          <input
            className="h-7 w-44 rounded border border-bg-3 bg-bg-0 px-2 text-xs text-slate-200"
            placeholder={t("proto.topo.locatePlaceholder")}
            aria-label={t("proto.topo.locate")}
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && locate()}
            data-testid="topo-locate"
          />
          <button type="button" className={btn} onClick={locate} title={t("proto.topo.locate")} aria-label={t("proto.topo.locate")}>
            <Crosshair className="h-3.5 w-3.5" aria-hidden />
          </button>
          <button type="button" className={btn} onClick={() => cy.current?.zoom((cy.current?.zoom() ?? 1) * 1.25)} title={t("proto.topo.zoomIn")} aria-label={t("proto.topo.zoomIn")} data-testid="topo-zoom-in">
            <Plus className="h-3.5 w-3.5" aria-hidden />
          </button>
          <button type="button" className={btn} onClick={() => cy.current?.zoom((cy.current?.zoom() ?? 1) / 1.25)} title={t("proto.topo.zoomOut")} aria-label={t("proto.topo.zoomOut")}>
            <Minus className="h-3.5 w-3.5" aria-hidden />
          </button>
          <button type="button" className={btn} onClick={() => cy.current?.fit(undefined, 20)} title={t("proto.topo.fit")} aria-label={t("proto.topo.fit")}>
            <Maximize2 className="h-3.5 w-3.5" aria-hidden />
          </button>
          {view.status === "stale" ? <StatePill state="stale" /> : null}
        </div>
        {nodes.length ? (
          <div ref={box} className="absolute inset-0" data-testid="topo-canvas" />
        ) : (
          <p className="absolute inset-0 grid place-items-center text-xs text-slate-400" data-testid="topo-empty">
            {t("proto.topo.empty")}
          </p>
        )}
      </div>
      {nodeId ? (
        <aside
          className={cn("flex min-h-0 flex-col border-bg-3 bg-bg-1", narrow ? "fixed inset-0 z-40" : "relative ml-2 rounded-md border")}
          style={narrow ? undefined : { width }}
          data-testid="inspector"
          aria-label={t("proto.topo.inspector")}
        >
          {!narrow ? (
            <div
              className="absolute -left-1.5 top-0 h-full w-3 cursor-col-resize"
              onPointerDown={startResize}
              role="separator"
              aria-orientation="vertical"
              aria-label={t("proto.topo.resize")}
              data-testid="inspector-resize"
            />
          ) : null}
          <header className="flex items-center justify-between gap-2 border-b border-bg-3 px-3 py-2">
            <h2 className="min-w-0 truncate text-sm font-semibold text-slate-100" data-testid="inspector-title">
              {node?.name ?? nodeId}
              {portId ? ` · ${t("proto.topo.port")} ${edge ? (edge.a.port_id === portId ? edge.a.port_name : edge.b.port_name) : portId}` : ""}
            </h2>
            <button
              type="button"
              className={btn}
              onClick={() => {
                setParam("node", undefined);
                setParam("port", undefined);
              }}
              title={t("common.close")}
              aria-label={t("common.close")}
              data-testid="inspector-close"
            >
              <X className="h-3.5 w-3.5" aria-hidden />
            </button>
          </header>
          <div className="min-h-0 flex-1 overflow-y-auto px-3 py-2">
            <NodeInspector ws={ws} id={nodeId} portId={portId} />
          </div>
          <footer className="border-t border-bg-3 px-3 py-1 text-[11px] text-slate-500">{t("proto.topo.snapshotAt", { time: at(view.body.computed_at, i18n.language) })}</footer>
        </aside>
      ) : null}
    </div>
  );
}
