import { useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import cytoscape, { type Core } from "cytoscape";
import { Crosshair, Maximize2, Minus, Plus, X } from "lucide-react";
import { cn } from "@/lib/utils";
import { Chart } from "../Chart";
import { useFixture } from "../data";
import { FIXTURE_EPOCH, pingSeries, topology, type PortInfo, type State, type TopoEdge, type TopoNode } from "../fixtures";
import { fmtBps, fmtDateTime, fmtPct } from "../format";
import { setParam, useHashRoute, useTime } from "../time";
import { SampleBadge, StatePill } from "../ui";
import { useNarrow } from "./Bigscreen";

// D-P04 topology + unified Inspector (Switch, Firewall, Port, Gateway,
// Tunnel, Ping Target). The selection, and so the Inspector, lives in the
// URL (?node= / ?edge=). Port data carries the server's attribution
// evidence (C-R01): the UI never joins history by IP or ifIndex.

const COLOR: Record<State, string> = {
  normal: "#10B981",
  degraded: "#F59E0B",
  critical: "#EF4444",
  stale: "#8B5CF6",
  unknown: "#64748B",
  unconfigured: "#94A3B8",
};
const SHAPE: Record<TopoNode["kind"], string> = {
  isp: "round-rectangle",
  gateway: "diamond",
  firewall: "hexagon",
  switch: "round-rectangle",
  pingTarget: "ellipse",
  tunnel: "tag",
};

function Row({ k, v, testId }: { k: string; v: React.ReactNode; testId?: string }) {
  return (
    <div className="grid grid-cols-[minmax(7rem,40%)_minmax(0,1fr)] gap-2 border-b border-bg-3 py-1 text-xs" data-testid={testId}>
      <dt className="text-slate-400">{k}</dt>
      <dd className="min-w-0 break-words tabular-nums text-slate-200">{v}</dd>
    </div>
  );
}

function PortInspector({ p }: { p: PortInfo }) {
  const { t, i18n } = useTranslation();
  const util = p.rxBps === null ? null : (Math.max(p.rxBps, p.txBps ?? 0) / p.capacityBps) * 100;
  return (
    <dl data-testid="inspector-port">
      <Row k={t("proto.topo.port")} v={p.name} />
      <Row k={t("proto.topo.status")} v={<StatePill state={p.status === "up" ? "normal" : "critical"} />} testId="inspector-port-status" />
      <Row k={t("proto.infra.rx")} v={fmtBps(p.rxBps)} testId="inspector-port-rx" />
      <Row k={t("proto.infra.tx")} v={fmtBps(p.txBps)} />
      <Row k={t("proto.infra.capacity")} v={fmtBps(p.capacityBps)} />
      <Row k={t("proto.infra.utilization")} v={fmtPct(util, 1)} />
      <Row k={t("proto.topo.errors")} v={p.errors === null ? "—" : p.errors} />
      <Row k={t("proto.topo.discards")} v={p.discards === null ? "—" : p.discards} />
      <Row k={t("proto.topo.sampleAt")} v={fmtDateTime(p.sampleAt, i18n.language)} testId="inspector-port-sample" />
      <h4 className="mt-2 text-[11px] font-semibold uppercase tracking-wide text-slate-400">{t("proto.topo.evidence")}</h4>
      <Row k={t("proto.topo.deviceId")} v={p.deviceId} />
      <Row k={t("proto.topo.portId")} v={p.portId} />
      <Row k={t("proto.topo.ifIndex")} v={p.ifIndex} />
      <Row k={t("proto.topo.bootEpoch")} v={fmtDateTime(p.bootEpoch, i18n.language)} />
      <Row k={t("proto.topo.bindingFrom")} v={fmtDateTime(p.bindingFrom, i18n.language)} />
      <Row k={t("proto.topo.fingerprint")} v={p.fingerprint} testId="inspector-port-fingerprint" />
      <p className="mt-1 text-[11px] text-slate-500">{t("proto.topo.evidenceNote")}</p>
    </dl>
  );
}

function NodeInspector({ n }: { n: TopoNode }) {
  const { t } = useTranslation();
  const f = useFixture();
  const time = useTime();
  const ps = useMemo(() => (n.kind === "pingTarget" || n.kind === "gateway" ? pingSeries(f, `topo:${n.id}`, n.kind === "gateway" ? 4.5 : 18, time.from, time.to) : null), [f, n, time.from, time.to]);
  const core = f.cores.find((c) => c.id === n.id);
  const line = f.lines.find((l) => `gw-${l.id}` === n.id || `isp-${l.id}` === n.id);
  const tunnel = f.tunnels.find((x) => `tun-${x.id}` === n.id);
  const dns = f.ping.find((p) => p.generations && n.kind === "pingTarget");
  return (
    <dl data-testid={`inspector-${n.kind}`}>
      <Row k={t("proto.topo.kind")} v={t(`proto.topo.kinds.${n.kind}`)} />
      <Row k={t("proto.topo.status")} v={<StatePill state={n.state} />} testId="inspector-state" />
      {n.address ? <Row k={t("proto.topo.address")} v={n.address} /> : null}
      {core ? (
        <>
          <Row k={t("proto.infra.cpu")} v={fmtPct(core.cpu)} />
          <Row k={t("proto.infra.mem")} v={fmtPct(core.mem)} />
          <Row k={t("proto.topo.ports")} v={t("proto.infra.portsUp", { up: core.portsUp, total: core.ports })} />
        </>
      ) : null}
      {n.kind === "firewall" ? (
        <>
          <Row k={t("proto.infra.vip")} v={f.firewall.vip} />
          <Row k={t("proto.topo.mode")} v={t(f.firewall.mode === "single" ? "proto.infra.fwSingle" : "proto.infra.fwHa")} />
          {f.firewall.units.map((u) => (
            <Row key={u.id} k={u.name} v={`${t(`proto.infra.role.${u.role}`)} · ${u.address}`} />
          ))}
        </>
      ) : null}
      {line ? (
        <>
          <Row k={t("proto.topo.line")} v={`${line.name} · ${line.isp}`} />
          <Row k={t("proto.infra.capacity")} v={fmtBps(line.capacityBps)} />
          <Row k={t("proto.topo.wanIp")} v={line.wanIp} />
        </>
      ) : null}
      {tunnel ? (
        <>
          <Row k={t("proto.topo.peer")} v={tunnel.peer} />
          <Row k={t("proto.infra.rx")} v={fmtBps(tunnel.state === "critical" ? 0 : tunnel.rxBps)} />
          <Row k={t("proto.infra.tx")} v={fmtBps(tunnel.state === "critical" ? 0 : tunnel.txBps)} />
        </>
      ) : null}
      {dns?.generations ? <Row k={t("proto.ping.generation")} v={`#${dns.generations[dns.generations.length - 1]?.generation ?? "—"}`} /> : null}
      {ps ? (
        <div className="mt-2">
          <h4 className="mb-1 text-[11px] font-semibold uppercase tracking-wide text-slate-400">{t("proto.ping.rttTrend")}</h4>
          <Chart t={ps.t} unit="ms" height={120} failed={ps.failed} series={[{ label: t("proto.ping.rtt"), color: "#38BDF8", values: ps.rtt }, { label: t("proto.ping.loss"), color: "#EF4444", values: ps.loss.map((x) => (x === 1 ? 1 : null)), bars: true }]} />
        </div>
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

export function TopologyView() {
  const { t } = useTranslation();
  const f = useFixture();
  const { params } = useHashRoute();
  const narrow = useNarrow();
  const graph = useMemo(() => topology(f), [f]);
  const box = useRef<HTMLDivElement>(null);
  const cy = useRef<Core | null>(null);
  const [width, setWidth] = useState(readWidth);
  const [query, setQuery] = useState("");
  const nodeId = params.get("node");
  const edgeId = params.get("edge");

  useEffect(() => {
    if (!box.current) return;
    const c = cytoscape({
      container: box.current,
      elements: [
        ...graph.nodes.map((n) => ({ data: { id: n.id, label: n.label, kind: n.kind, color: COLOR[n.state], shape: SHAPE[n.kind] } })),
        ...graph.edges.map((e) => ({ data: { id: e.id, source: e.source, target: e.target, port: e.port ? 1 : 0, label: e.port?.name ?? "", color: e.port?.status === "down" ? COLOR.critical : "#475569" } })),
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
        { selector: "edge[port = 1]", style: { width: 3 } },
        { selector: "edge:selected", style: { "line-color": "#38BDF8", width: 4 } },
      ],
      layout: { name: "breadthfirst", directed: true, roots: graph.nodes.filter((n) => n.kind === "isp").map((n) => `#${n.id}`), spacingFactor: 1.1, padding: 20 },
      wheelSensitivity: 0.3,
      minZoom: 0.2,
      maxZoom: 3,
    });
    c.on("tap", "node", (e) => {
      setParam("edge", undefined);
      setParam("node", e.target.id());
    });
    c.on("tap", "edge[port = 1]", (e) => {
      setParam("node", undefined);
      setParam("edge", e.target.id());
    });
    c.on("tap", (e) => {
      if (e.target === c) {
        setParam("node", undefined);
        setParam("edge", undefined);
      }
    });
    cy.current = c;
    return () => {
      c.destroy();
      cy.current = null;
    };
  }, [graph]);

  // URL → selection.
  useEffect(() => {
    const c = cy.current;
    if (!c) return;
    c.elements().unselect();
    const id = nodeId ?? edgeId;
    if (id) {
      const el = c.getElementById(id);
      if (el.nonempty()) el.select();
    }
  }, [nodeId, edgeId, graph]);

  useEffect(() => {
    cy.current?.resize();
  }, [width, narrow, nodeId, edgeId]);

  const locate = () => {
    const c = cy.current;
    const q = query.trim().toLowerCase();
    if (!c || !q) return;
    const n = graph.nodes.find((x) => x.label.toLowerCase().includes(q) || (x.address ?? "").includes(q));
    if (!n) return;
    c.animate({ center: { eles: c.getElementById(n.id) }, zoom: 1.6 }, { duration: 200 });
    setParam("edge", undefined);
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

  const node = graph.nodes.find((n) => n.id === nodeId);
  const edge: TopoEdge | undefined = graph.edges.find((e) => e.id === edgeId);
  const open = !!(node || edge?.port);
  const btn = "inline-flex h-7 w-7 items-center justify-center rounded border border-bg-3 bg-bg-1 text-slate-300 hover:bg-bg-2";
  return (
    <div className="flex h-[calc(100vh-7.5rem)] min-h-[420px] min-w-0 gap-0" data-testid="view-topology">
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
          <SampleBadge />
        </div>
        <div ref={box} className="absolute inset-0" data-testid="topo-canvas" />
      </div>
      {open ? (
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
              {node ? node.label : `${t("proto.topo.port")} ${edge?.port?.name ?? ""}`}
            </h2>
            <button
              type="button"
              className={btn}
              onClick={() => {
                setParam("node", undefined);
                setParam("edge", undefined);
              }}
              title={t("common.close")}
              aria-label={t("common.close")}
              data-testid="inspector-close"
            >
              <X className="h-3.5 w-3.5" aria-hidden />
            </button>
          </header>
          <div className="min-h-0 flex-1 overflow-y-auto px-3 py-2">{node ? <NodeInspector n={node} /> : edge?.port ? <PortInspector p={edge.port} /> : null}</div>
          <footer className="border-t border-bg-3 px-3 py-1 text-[11px] text-slate-500">{t("proto.topo.snapshotAt", { time: new Date(FIXTURE_EPOCH * 1000).toISOString() })}</footer>
        </aside>
      ) : null}
    </div>
  );
}
