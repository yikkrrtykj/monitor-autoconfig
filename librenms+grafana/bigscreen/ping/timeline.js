;(function () {
  'use strict';

  const charts = window.BSPingCharts;
  const history = window.BSPingHistory;
  const { escapeHtml: esc } = window.BSUtils;
  const i18n = () => window.BSI18n || null;
  function tr(key, fallback, params) {
    const mod = i18n();
    if (mod && typeof mod.t === "function") return mod.t(key, params);
    if (!params) return fallback;
    return String(fallback).replace(/\{([a-zA-Z0-9_]+)\}/g, (m, k) => (params[k] != null ? String(params[k]) : m));
  }
  const timeOptions = {
    year: "numeric", month: "2-digit", day: "2-digit",
    hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23", timeZoneName: "short"
  };
  const localTime = new Intl.DateTimeFormat("zh-CN", timeOptions);
  const preciseTime = new Intl.DateTimeFormat("zh-CN", { ...timeOptions, fractionalSecondDigits: 3 });
  const time = (t) => {
    const ms = Math.round(t * 1000);
    const mod = i18n();
    if (mod && typeof mod.fmt === "function") {
      const f = mod.fmt();
      return (ms % 1000 ? f.timelinePrecise : f.timelineLocal).format(new Date(ms));
    }
    return (ms % 1000 ? preciseTime : localTime).format(new Date(ms));
  };
  const subMillisecond = new Intl.NumberFormat("zh-CN", { maximumFractionDigits: 3 });
  const milliseconds = new Intl.NumberFormat("zh-CN", { maximumFractionDigits: 2 });
  const formatRtt = (value) => {
    if (!Number.isFinite(value) || value < 0) return "N/A";
    const mod = i18n();
    const f = mod && typeof mod.fmt === "function" ? mod.fmt() : null;
    const numFmt = value < 1 ? (f ? f.subMs : subMillisecond) : (f ? f.ms : milliseconds);
    return numFmt.format(value) + " ms";
  };
  const percent = (value) => value == null ? "N/A" : value.toFixed(1) + "%";

  function describe({ rows, aggregated }) {
    return rows.map(({ target, sample, bucket }) => {
      const segment = sample?.segment || bucket?.segment;
      const ip = sample?.ip || segment?.ip || (target.dns ? "" : target.ip);
      const genText = segment ? " · " + tr("ping.history.generation", "代次 {n}", { n: segment.generation }) : "";
      const identity = `<strong>${esc(segment?.address || target.name)}${ip ? " · " + esc(ip) : ""}${esc(genText)}</strong>`;
      if (aggregated) {
        const text = bucket
          ? tr("ping.history.aggBucket", "聚合桶 {from} — {to} · Loss {loss} · {failed}/{total} 失败", {
              from: time(bucket.from), to: time(bucket.to), loss: percent(bucket.loss),
              failed: bucket.failed, total: bucket.total
            })
          : tr("ping.history.noAggBucket", "此处无聚合桶");
        return `<div>${identity}<span>${esc(text)}</span></div>`;
      }
      return `<div>${identity}<span>${sample ? `${esc(time(sample.t))} · ` : ""}${esc(history.sampleStatus(sample))} · RTT ${esc(formatRtt(sample?.rtt))}</span></div>`;
    }).join("");
  }

  function bind(container, series, { aggregated, onPin, onZoom, onClear }) {
    const svg = container.querySelector("[data-chart-start]");
    if (!svg) return null;
    const tooltip = container.querySelector(".ping-tooltip");
    const vertical = svg.querySelector(".ping-hover-x");
    const horizontal = svg.querySelector(".ping-hover-y");
    const pinned = svg.querySelector(".ping-pin");
    const brush = svg.querySelector(".ping-brush");
    const { chartStart: startValue, chartEnd: endValue } = svg.dataset;
    const start = Number(startValue);
    const end = Number(endValue);
    const { left, right, top, bottom } = charts.plot;
    const x = (t) => left + (t - start) * (right - left) / (end - start);
    let gesture = null;
    let frame = null;
    let latest = null;
    let keyboard = null;
    const events = new AbortController();
    const listen = (type, callback) => svg.addEventListener(type, callback, { signal: events.signal });
    const at = (event) => charts.chartTime(svg, event.clientX);
    const inRange = (t) => t >= start && t <= end;

    function clearHover() {
      tooltip.hidden = true;
      vertical.classList.add("ping-plot-hidden");
      horizontal.classList.add("ping-plot-hidden");
      brush.classList.add("ping-plot-hidden");
    }

    function hover(t, relativeX) {
      const pick = history.selection(series, t, aggregated);
      const px = x(pick.time);
      vertical.setAttribute("d", `M${px} ${top}V${bottom}`);
      vertical.classList.remove("ping-plot-hidden");
      horizontal.classList.toggle("ping-plot-hidden", pick.rtt == null);
      if (pick.rtt != null) {
        const py = bottom - pick.rtt * (bottom - top) / Number(svg.dataset.chartMax);
        horizontal.setAttribute("d", `M${left} ${py}H${right}`);
      }
      tooltip.innerHTML = describe(pick);
      tooltip.hidden = false;
      tooltip.classList.toggle("ping-tooltip-left", relativeX > 0.58);
      return pick;
    }

    function preview(from, to) {
      const a = Math.min(from, to);
      const b = Math.max(from, to);
      brush.setAttribute("x", x(a));
      brush.setAttribute("width", Math.max(1, x(b) - x(a)));
      brush.classList.remove("ping-plot-hidden");
      vertical.classList.add("ping-plot-hidden");
      horizontal.classList.add("ping-plot-hidden");
      tooltip.textContent = `${time(Math.round(a))} — ${time(Math.round(b))}`;
      tooltip.hidden = false;
    }

    function cancelMove() {
      if (frame !== null) cancelAnimationFrame(frame);
      frame = null;
      latest = null;
    }

    listen("pointermove", (event) => {
      if (gesture && gesture.id !== event.pointerId) return;
      if (event.pointerType === "touch" && !gesture) return;
      latest = { clientX: event.clientX };
      if (frame !== null) return;
      frame = requestAnimationFrame(() => {
        frame = null;
        const t = at(latest);
        if (gesture && Math.abs(latest.clientX - gesture.x) >= 6) gesture.drag = true;
        if (gesture?.drag) preview(gesture.time, t);
        else hover(t, (t - start) / (end - start));
      });
    });
    listen("pointerleave", () => {
      if (!gesture) { cancelMove(); clearHover(); }
    });
    listen("pointerdown", (event) => {
      if (event.button !== 0 || !event.isPrimary || gesture) return;
      gesture = { id: event.pointerId, x: event.clientX, time: at(event), drag: false };
      svg.setPointerCapture(event.pointerId);
    });
    listen("pointerup", (event) => {
      if (gesture?.id !== event.pointerId) return;
      const t = at(event);
      const down = gesture;
      gesture = null;
      cancelMove();
      clearHover();
      if (down.drag || Math.abs(event.clientX - down.x) >= 6) {
        onZoom(Math.round(Math.min(t, down.time)), Math.round(Math.max(t, down.time)));
      } else {
        const pick = hover(t, (t - start) / (end - start));
        if (pick.canPin) onPin(pick);
      }
    });
    listen("pointercancel", () => { gesture = null; cancelMove(); clearHover(); });
    listen("lostpointercapture", () => {
      if (gesture) { gesture = null; cancelMove(); clearHover(); }
    });
    listen("keydown", (event) => {
      if (event.key === "Escape") { clearHover(); onClear(); return; }
      if (event.key === "Enter" || event.key === " ") {
        event.preventDefault();
        const t = keyboard ?? end;
        const pick = hover(t, (t - start) / (end - start));
        if (pick.canPin) onPin(pick);
        return;
      }
      if (!["ArrowLeft", "ArrowRight", "Home", "End"].includes(event.key)) return;
      event.preventDefault();
      const step = aggregated ? series[0]?.step ?? Math.ceil((end - start) / 240)
        : Math.min(...series.map(({ target }) => target.interval));
      const next = (keyboard ?? end) + (event.key === "ArrowLeft" ? -step : step);
      keyboard = event.key === "Home" ? start : event.key === "End" ? end : Math.max(start, Math.min(end, next));
      hover(keyboard, (keyboard - start) / (end - start));
    });
    listen("blur", clearHover);
    return {
      marker(t) {
        pinned.classList.toggle("ping-plot-hidden", !Number.isFinite(t) || !inRange(t));
        if (Number.isFinite(t) && inRange(t)) pinned.setAttribute("d", `M${x(t)} ${top}V${bottom}`);
      },
      dispose() { events.abort(); cancelMove(); }
    };
  }

  window.BSPingTimeline = { bind, time, describe };
})();
