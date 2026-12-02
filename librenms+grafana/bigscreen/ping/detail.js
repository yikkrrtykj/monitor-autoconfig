;(function () {
  'use strict';

  const model = window.BSPingModel;
  const charts = window.BSPingCharts;
  const history = window.BSPingHistory;
  const timeline = window.BSPingTimeline;
  const dnsHistory = window.BSPingCustomHistory;
  const { queryError } = window.BSPingData;
  const { escapeHtml: esc, buildCsv } = window.BSUtils;
  const now = () => Math.floor(Date.now() / 1000);
  const pct = (value) => value == null ? "N/A" : value.toFixed(1) + "%";
  const localInput = (t) => {
    const date = new Date(Math.floor(t) * 1000);
    return new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 19);
  };
  const fromInput = (field) => Date.parse(field.value) / 1000;
  const csvText = (value) => /^[\t\r\n]|^\s*[=+\-@]/.test(value) ? "'" + value : value;
  const sameRange = (a, b) => a.start === b.start && a.end === b.end;

  function i18n() {
    return typeof window !== "undefined" ? window.BSI18n : null;
  }

  function tr(key, fallback, params) {
    const mod = i18n();
    if (mod && typeof mod.t === "function") return mod.t(key, params);
    if (!params) return fallback;
    return String(fallback).replace(/\{([a-zA-Z0-9_]+)\}/g, (m, k) => (params[k] != null ? String(params[k]) : m));
  }

  function displayName(target) {
    if (target.dns && !target.address) return tr("ping.custom.domainFallback", "域名目标");
    if (target.category === "player" && !target.metric?.display_name && (target.metric?.team || target.metric?.seat)) {
      const { team, seat, network } = target.metric;
      const net = network && window.BSUtils?.networkLabel ? window.BSUtils.networkLabel(network) : network;
      return [
        team && tr("player.seatTag", "队 {team}", { team }),
        seat && tr("player.seatNum", "座 {seat}", { seat }),
        net
      ].filter(Boolean).join(" · ");
    }
    const mod = i18n();
    return mod && typeof mod.formatFallbackName === "function"
      ? mod.formatFallbackName(target.name, target.syntheticName)
      : target.name;
  }

  function duration(seconds) {
    let remaining = Math.round(seconds * 1000);
    const units = [
      [86400000, tr("unit.day", "天")],
      [3600000, tr("unit.hour", "小时")],
      [60000, tr("unit.minute", "分钟")],
      [1000, tr("unit.second", "秒")],
      [1, tr("unit.millisecond", "毫秒")]
    ];
    return units.map(([unit, label]) => {
      const count = Math.floor(remaining / unit);
      remaining %= unit;
      return count ? count + " " + label : "";
    }).filter(Boolean).join(" ") || ("0 " + tr("unit.second", "秒"));
  }

  function createHistoryPanel({ byId, data, run, cancel, replaceUrl, back }) {
    const main = byId("OverviewChart");
    const raw = byId("Distribution");
    const earlier = byId("GoEarlier");
    const later = byId("GoLater");
    const statsField = byId("StatsWindow");
    const historyStack = [];
    let targets = [];
    let at = null;
    let range;
    let home;
    let overview = null;
    let drill = null;
    let pin = null;
    let plot = null;
    let rawPlot = null;
    let activeError = null;
    let routeInvalid = false;
    let historyState = "idle";
    let historyFailedReason = null;

    function renderError() {
      byId("HistoryError").textContent = activeError
        ? tr(activeError.key, activeError.fallback, activeError.params)
        : "";
    }

    function error(key = "", fallback = "", params) {
      activeError = key ? { key, fallback: fallback || key, params } : null;
      renderError();
    }

    function identity() {
      const singleDomain = targets.length === 1 && targets[0].dns;
      byId("HistoryTitle").textContent = singleDomain
        ? displayName(targets[0])
        : tr("ping.history.title", "Ping 历史");
      byId("Selected").innerHTML = targets.map((target, index) => {
        const name = displayName(target);
        const ipPart = target.ip
          ? (target.dns ? tr("ping.history.currentResolved", "现解析 {ip}", { ip: target.ip }) : target.ip)
          : "";
        return `
        <div class="ping-history-target" style="--ping-series:${charts.colors[index]}">
          <strong>${esc(name)}</strong><small>${esc(
            [target.friendlyName, ipPart, model.groupLabel(target)]
              .filter(Boolean).join(" · "))}</small>
          <span class="ping-badge" data-state="${target.status ?? "UNKNOWN"}">${target.status ?? "UNKNOWN"}</span>
          ${targets.length > 1 ? `<button type="button" data-remove="${index}" aria-label="${esc(tr("ping.wall.removeAria", "移除 {name}", { name }))}">×</button>` : ""}
        </div>`;
      }).join("");
    }

    function renderSegments() {
      const domains = targets.filter((target) => target.dns);
      byId("DnsHistory").hidden = domains.length === 0;
      byId("DnsSegments").innerHTML = domains.map((target) => {
        const segments = dnsHistory.ranges(target, range.start, range.end);
        return `<section><strong>${esc(displayName(target))}</strong>
          <small>${esc(tr("ping.history.dnsSegCount", "{n} 个解析分段 · 未确认分段仅保留来源和原始记录", { n: segments.length }))}</small>
          ${segments.slice(-100).map((segment) => `<div>
            ${esc(segment.address)} · ${esc(segment.ip)} · ${esc(tr("ping.history.generation", "代次 {n}", { n: segment.generation }))}
            <small>${timeline.time(segment.start)} — ${segment.end === null ? esc(tr("ping.history.current", "当前")) : timeline.time(segment.end)}
            · ${segment.sampleNotBefore == null
              ? esc(tr("ping.history.unverifiedSample", "未确认采样"))
              : esc(tr("ping.history.sampleAfter", "采样严格晚于 {time}", { time: timeline.time(segment.sampleNotBefore) }))}</small>
          </div>`).join("")}
          ${segments.length > 100 ? `<small>${esc(tr("ping.history.dnsTruncated", "显示最近 100 段。缩小范围可查看更早分段。"))}</small>` : ""}
        </section>`;
      }).join("");
    }

    function snapshot(entries) {
      const byKey = new Map(entries.map((entry) => [entry.key, entry]));
      targets = targets.map((target) => byKey.get(target.key) || target);
      identity();
    }

    function updateUrl() { replaceUrl(history.urlFor(targets, range, at)); }

    function renderRangeControls() {
      const span = range.end - range.start;
      byId("PrevRange").disabled = !historyStack.length;
      byId("ResetRange").disabled = sameRange(range, home) && !historyStack.length;
      const backSpan = Math.min(span, range.start - 1);
      const forwardSpan = Math.min(span, Math.max(0, now() - range.end));
      earlier.disabled = !backSpan;
      later.disabled = !forwardSpan;
      earlier.value = String(-backSpan);
      later.value = String(forwardSpan);
      earlier.textContent = tr("ping.history.earlier", "← 前 {dur}", { dur: duration(backSpan || span) });
      later.textContent = tr("ping.history.later", "后 {dur} →", { dur: duration(forwardSpan || span) });
      byId("RangeStart").value = localInput(range.start);
      byId("RangeEnd").value = localInput(range.end);
      const mode = span > model.maxRaw
        ? tr("ping.history.modeAgg", "聚合 · RTT 为抽样趋势，丢包按完整探测分桶")
        : tr("ping.history.modeRaw", "原始样本");
      byId("HistoryCaption").textContent = tr(
        "ping.history.caption",
        "当前查询（{dur}） {start} 至 {end} · {mode}",
        { dur: duration(span), start: timeline.time(range.start), end: timeline.time(range.end), mode }
      );
      byId("Presets").querySelectorAll("[data-span]").forEach((button) => {
        button.setAttribute("aria-pressed", String(history.presets[button.dataset.span] === span));
      });
    }

    function renderPins() {
      plot?.marker(pin?.time);
      rawPlot?.marker(pin?.time);
      const pinHead = pin
        ? (pin.aggregated
          ? tr("ping.history.pinnedAgg", "已固定聚合桶 · {time}", { time: timeline.time(pin.time) })
          : tr("ping.history.pinnedRaw", "已固定 · {time}", { time: timeline.time(pin.time) }))
        : "";
      byId("Pinned").innerHTML = pin ? `<h4>${esc(pinHead)}</h4>${timeline.describe(pin)}` : "";
      byId("ClearPin").hidden = !pin;
      byId("Cursor").value = localInput(pin?.time ?? range.end);
    }

    function statistics(container, series, start, end, aggregated = false) {
      const groups = series.flatMap((entry) => dnsHistory.splitStatistics(entry, start, end, aggregated));
      container.innerHTML = groups.map(({ target, points, buckets, start: from, end: to, span }, index) => {
        const stats = aggregated ? model.lossStats(
          buckets.reduce((n, bucket) => n + bucket.total, 0),
          buckets.reduce((n, bucket) => n + bucket.success, 0), span, target.interval
        ) : model.rawStats(points, span, target.interval);
        const fields = [["P50", charts.fmt(stats.p50)], ["P95", charts.fmt(stats.p95)], ["Max", charts.fmt(stats.max)],
          ["STDDEV", charts.fmt(stats.stddev)], ["Loss", pct(stats.loss)]];
        const genText = target.generation
          ? " · " + tr("ping.history.generation", "代次 {n}", { n: target.generation })
          : "";
        return `<article class="ping-metrics-card" style="--ping-series:${charts.colors[index % charts.colors.length]}">
          <h4>${esc(displayName(target))} · ${esc(target.ip)}${esc(genText)}</h4>
          <dl>${fields.map(([label, value]) => `<div><dt>${label}</dt><dd>${value}</dd></div>`).join("")}</dl>
          <small>${esc(tr("ping.history.statsLine", "{success} 成功 · {failed} 失败 · 采样覆盖 {coverage}（按 {dur}）", {
            success: stats.success,
            failed: stats.failed,
            coverage: pct(stats.coverage * 100),
            dur: duration(span)
          }))}<br>
          ${target.generation ? `${esc(tr("ping.history.coverRange", "覆盖范围 {from} — {to}", { from: timeline.time(from), to: timeline.time(to) }))}<br>` : ""}
          ${aggregated
            ? esc(tr("ping.history.zoomForRaw", "缩小至 1 小时内查看原始 RTT 统计"))
            : esc(tr("ping.history.validRtt", "{n} 个有效 RTT 样本", { n: stats.rttSamples }))}</small>
        </article>`;
      }).join("") || `<p class="ping-empty">${esc(tr("ping.history.noStats", "当前范围没有已确认的探测统计。"))}</p>`;
    }

    function seriesFor(rows, start, end) {
      return targets.map((target) => {
        const points = rows.get(target.key);
        if (target.dns) return dnsHistory.rawSeries(target, points, start, end);
        return { target, points, gap: target.interval * 1.5,
          buckets: model.bucketRows(points, start, end, Math.max(10, Math.ceil((end - start) / 90)), target.interval) };
      });
    }

    function graph(container, series, start, end, aggregated, isRaw) {
      container.innerHTML = charts.chart(series, start, end, null, { sampled: aggregated, interactive: true });
      return timeline.bind(container, series, { aggregated, onPin: (pick) => setPin(pick, isRaw), onZoom: zoom, onClear: clearPin });
    }

    function renderDrillSummary() {
      const show = Boolean(pin && drill?.data);
      byId("DrillStatistics").hidden = !show;
      if (!show) return;
      // Raw overviews already hold the whole history range. The drill still owns
      // its graph and CSV window, including after a click within the raw graph.
      const loaded = overview.raw ? range : drill;
      const rows = overview.raw ? overview.data : drill.data;
      const { start, end, selected, historyClipped, loadClipped } =
        history.statisticsWindow(range, loaded, pin.time, Number(statsField.value));
      const reasons = [
        historyClipped && tr("ping.history.clipHistory", "历史查询边界"),
        loadClipped && tr("ping.history.clipLoad", "下钻加载范围不足")
      ].filter(Boolean);
      const actual = duration(Math.max(0, end - start));
      const sep = i18n()?.isEnglish?.() ? ", " : "、";
      const limit = reasons.length
        ? tr("ping.history.clipPrefix", "（受限于{reasons}）", { reasons: reasons.join(sep) })
        : "";
      byId("DrillStatistics").querySelector("h4").textContent = tr(
        "ping.history.drillHeader",
        "固定点原始窗口统计 · 所选 {selected} · 实际 {actual}{limit} · {start} — {end}",
        { selected: duration(selected), actual, limit, start: timeline.time(start), end: timeline.time(end) }
      );
      const metrics = byId("DrillMetrics");
      if (end <= start) {
        metrics.innerHTML = `<p class="ping-empty">${esc(tr("ping.history.noLoadedBeforePin", "固定点前没有已加载的统计区间。"))}</p>`;
        return;
      }
      const series = targets.map((target) => ({
        target,
        points: rows.get(target.key).filter(({ t }) => t > start && t <= end)
      }));
      statistics(metrics, series, start, end);
    }

    function renderRaw() {
      rawPlot?.dispose();
      rawPlot = null;
      byId("Export").disabled = !drill?.data || ![...drill.data.values()].some((rows) => rows.length);
      raw.innerHTML = "";
      renderDrillSummary();
      byId("Events").innerHTML = `<tr><td colspan="4">${esc(tr("ping.history.noEvents", "该窗口没有探测记录"))}</td></tr>`;
      if (!drill) {
        byId("DrillCaption").textContent = tr("ping.history.longRangeHint", "长区间仅显示聚合统计。固定一个聚合桶可下钻原始记录。");
        return;
      }
      const { start, end, data: rows, failed, failedReason } = drill;
      const failedText = failedReason ? queryError(failedReason) : failed;
      const info = failedText || (!rows
        ? tr("ping.history.loadingRaw", "正在读取原始样本…")
        : tr("ping.history.csvRangeNote", "UTC CSV 使用此原始窗口"));
      byId("DrillCaption").textContent = `${timeline.time(start)} — ${timeline.time(end)} · ${info}`;
      if (!rows) return;
      if (!overview?.raw && end > start) {
        const series = seriesFor(rows, start, end);
        rawPlot = graph(raw, series, start, end, false, true);
        rawPlot?.marker(pin?.time);
      }
      renderEvents();
    }

    function renderEvents() {
      if (!drill?.data) return;
      const failures = byId("Failures").checked;
      const events = targets.flatMap((target) => drill.data.get(target.key).map((point) => ({ target, point })))
        .filter(({ point }) => !failures || point.success !== 1)
        .sort((a, b) => pin ? Math.abs(a.point.t - pin.time) - Math.abs(b.point.t - pin.time) ||
          Number(b.target.key === pin.targetKey) - Number(a.target.key === pin.targetKey) : b.point.t - a.point.t);
      byId("Events").innerHTML = events.length ? events.slice(0, 20).map(({ target, point }) => `
        <tr><td>${esc(timeline.time(point.t))}</td><td>${esc(point.segment?.address || displayName(target))} · ${esc(point.ip || target.ip)}</td>
        <td>${esc(history.sampleStatus(point))}${target.dns ? (point.verified
          ? " · " + esc(tr("ping.history.generation", "代次 {n}", { n: point.segment.generation }))
          : " · " + esc(tr("ping.history.unverifiedRecord", "未确认原始记录"))) : ""}</td><td>${charts.fmt(point.rtt)}</td></tr>`).join("")
        : `<tr><td colspan="4">${esc(tr("ping.history.noEvents", "该窗口没有探测记录"))}</td></tr>`;
    }

    function refreshDrill() {
      cancel("drill");
      if (!overview || (!overview.raw && !pin)) {
        drill = null;
        renderRaw();
        return;
      }
      const end = pin ? Math.min(range.end, Math.max(range.start + 1, pin.time)) : range.end;
      const start = pin ? Math.max(range.start, end - Number(statsField.value)) : range.start;
      if (overview.raw) {
        drill = { start, end, data: new Map([...overview.data].map(([key, rows]) =>
          [key, rows.filter(({ t }) => t > start && t <= end)])) };
        renderRaw();
        return;
      }
      drill = { start, end };
      renderRaw();
      run("drill", (signal) => data.raw(targets, start, end, signal), (rows) => {
        drill = { start, end, data: rows };
        renderRaw();
      }, (reason) => { drill = { start, end, failed: queryError(reason), failedReason: reason }; renderRaw(); });
    }

    function clearPin() {
      if (!pin) return;
      pin = null;
      error();
      renderPins();
      refreshDrill();
    }

    function setPin(pick, isRaw = false) {
      const sameWindow = pin?.time === pick.time && pin.aggregated === pick.aggregated;
      if (sameWindow && pin.targetKey === pick.targetKey) {
        clearPin();
        return;
      }
      pin = pick;
      error();
      renderPins();
      // A click within the drill or a different target at the same anchor
      // can reuse the existing chart, CSV range and in-flight window request.
      if (isRaw || sameWindow) {
        renderDrillSummary();
        renderEvents();
      } else refreshDrill();
    }

    function locate(t) {
      if (!Number.isFinite(t) || t < range.start || t > range.end || !overview) {
        error("ping.history.selectValidPoint", "请选择当前图上的时间点。");
        return;
      }
      const pick = history.selection(overview.series, t, !overview.raw);
      if (pick.canPin) setPin(pick);
      else error("ping.history.noRawHere", "此处无原始样本。");
    }

    function renderOverviewFromCache() {
      if (!overview || !range) return;
      plot?.dispose();
      plot = graph(main, overview.series, range.start, range.end, !overview.raw, false);
      byId("OverviewLoss").innerHTML = charts.heatmap(overview.series);
      statistics(byId("Metrics"), overview.series, range.start, range.end, !overview.raw);
    }

    function refreshHistory() {
      cancel("history");
      cancel("drill");
      plot?.dispose();
      plot = null;
      overview = drill = pin = null;
      historyState = "loading";
      historyFailedReason = null;
      main.textContent = tr("ping.history.loadingHistory", "正在读取历史数据…");
      byId("Metrics").innerHTML = byId("OverviewLoss").innerHTML = "";
      renderPins();
      renderRaw();
      const { start, end } = range;
      const isRaw = end - start <= model.maxRaw;
      const selection = targets;
      byId("DnsHistory").hidden = true;
      run("history", async (signal) => {
        const resolved = selection.some((target) => target.dns) ? await data.hydrate(selection, signal) : selection;
        const rows = await (isRaw ? data.raw : data.overview)(resolved, start, end, signal);
        return { resolved, rows };
      }, ({ resolved, rows }) => {
        targets = resolved;
        historyState = "ready";
        identity();
        renderSegments();
        const series = isRaw ? seriesFor(rows, start, end) : targets.map((target) => {
          const result = rows.get(target.key);
          return { target, ...result, gap: result.step * 1.5 };
        });
        overview = { data: rows, series, raw: isRaw };
        renderOverviewFromCache();
        refreshDrill();
      }, (reason) => {
        historyState = "error";
        historyFailedReason = reason;
        main.textContent = tr("ping.history.loadFailed", "历史{err}。可使用刷新重试。", { err: queryError(reason) });
      });
    }

    function apply(next, action) {
      if (action === "reset" && sameRange(next, range)) {
        historyStack.length = 0;
        renderRangeControls();
        return;
      }
      if (action === "remember") {
        if (sameRange(next, range)) return;
        historyStack.push(range);
        if (historyStack.length > 24) historyStack.shift();
      }
      if (action === "reset") historyStack.length = 0;
      range = next;
      error();
      renderRangeControls();
      updateUrl();
      refreshHistory();
    }

    function zoom(start, end) {
      const next = history.validateRange(start, end, now());
      if (!next || end - start < history.minZoom) {
        error("ping.history.minZoomError", "拖选范围至少 30 秒。");
        return;
      }
      apply(next, "remember");
    }

    function moveRange(event) {
      const seconds = Number(event.currentTarget.value);
      if (seconds) apply(history.shiftRange(range, seconds, now()), "remember");
    }

    function download() {
      if (!drill?.data) return;
      const rows = [["timestamp_utc", "job", "name", "ip", "target_labels", "scrape_up", "probe_success", "rtt_ms"]];
      const domains = targets.some((target) => target.dns);
      if (domains) rows[0].push("resolution_generation", "sample_verified");
      for (const target of targets) {
        for (const point of drill.data.get(target.key)) {
          const row = [new Date(point.t * 1000).toISOString(), target.job,
            csvText(point.segment?.address || target.name), csvText(point.ip || target.ip),
            point.targetKey || target.key, point.scrape, point.success, point.rtt];
          if (domains) row.push(point.segment?.generation ?? "", target.dns ? String(point.verified) : "");
          rows.push(row);
        }
      }
      const url = URL.createObjectURL(new Blob([buildCsv(rows)], { type: "text/csv;charset=utf-8" }));
      const anchor = document.createElement("a");
      anchor.href = url;
      anchor.download = `ping-${new Date(drill.end * 1000).toISOString().replace(/:/g, "-")}.csv`;
      anchor.click();
      setTimeout(() => URL.revokeObjectURL(url), 0);
    }

    byId("BackToWall").addEventListener("click", back);
    byId("HistoryRefresh").addEventListener("click", refreshHistory);
    byId("Presets").addEventListener("click", (event) => {
      const span = history.presets[event.target.closest("[data-span]")?.dataset.span];
      if (!span) return;
      const end = range.end;
      home = { start: Math.max(1, end - span), end };
      apply(home, "reset");
    });
    byId("HistoryApply").addEventListener("click", () => {
      const next = history.validateRange(fromInput(byId("RangeStart")), fromInput(byId("RangeEnd")), now());
      if (!next) {
        error("ping.history.invalidRange", "请输入有效的起止时间，范围最长 7 天，结束时间不能晚于当前时间。");
        return;
      }
      home = next;
      apply(next, "reset");
    });
    byId("PrevRange").addEventListener("click", () => { if (historyStack.length) apply(historyStack.pop()); });
    byId("ResetRange").addEventListener("click", () => apply(home, "reset"));
    earlier.addEventListener("click", moveRange);
    later.addEventListener("click", moveRange);
    byId("Detail").addEventListener("keydown", (event) => {
      if (event.key === "Escape") clearPin();
    });
    byId("Locate").addEventListener("click", () => locate(fromInput(byId("Cursor"))));
    byId("ClearPin").addEventListener("click", clearPin);
    byId("OverviewLoss").addEventListener("click", (event) => {
      const button = event.target.closest("[data-bucket-index]");
      if (!button || !overview) return;
      const key = button.closest("[data-target-key]")?.dataset.targetKey;
      const series = overview.series.find(({ target }) => target.key === key);
      const bucket = series?.buckets[Number(button.dataset.bucketIndex)];
      if (!bucket) return;
      const pick = history.bucketSelection(series, bucket, !overview.raw);
      if (pick) setPin(pick);
      else error("ping.history.noRawHere", "此处无原始样本。");
    });
    statsField.addEventListener("change", refreshDrill);
    byId("Failures").addEventListener("change", renderEvents);
    byId("Export").addEventListener("click", download);
    byId("Selected").addEventListener("click", (event) => {
      const button = event.target.closest("[data-remove]");
      if (!button || targets.length <= 1) return;
      targets = targets.filter((_, index) => index !== Number(button.dataset.remove));
      identity();
      updateUrl();
      refreshHistory();
    });

    function start(route, known) {
      targets = route.targets;
      at = route.at;
      routeInvalid = Boolean(route.invalid);
      const visible = targets.length > 0;
      byId("HistoryBody").hidden = !visible;
      byId("HistoryEmpty").hidden = visible;
      byId("HistoryEmpty").textContent = routeInvalid
        ? tr("ping.history.invalidTargetLink", "无法识别链接中的设备身份。")
        : tr("ping.history.selectFromWall", "请先在监控墙选择设备。");
      byId("HistoryTitle").focus({ preventScroll: true });
      if (!visible) return;
      const knownKeys = new Map(known.map((target) => [target.key, target]));
      targets = targets.map((target) => knownKeys.get(target.key) || target);
      identity();
      range = home = route.range;
      historyStack.length = 0;
      statsField.value = String(model.defaultStats);
      byId("Failures").checked = false;
      if (routeInvalid) error("ping.history.partialInvalidTargets", "链接中有无法识别的设备，已显示其余设备。");
      else error();
      renderRangeControls();
      refreshHistory();
    }

    function redraw() {
      const visible = targets.length > 0;
      byId("HistoryEmpty").textContent = routeInvalid
        ? tr("ping.history.invalidTargetLink", "无法识别链接中的设备身份。")
        : tr("ping.history.selectFromWall", "请先在监控墙选择设备。");
      if (!visible || !range) return;
      identity();
      renderError();
      renderRangeControls();
      if (historyState === "loading") {
        main.textContent = tr("ping.history.loadingHistory", "正在读取历史数据…");
      } else if (historyState === "error") {
        main.textContent = tr("ping.history.loadFailed", "历史{err}。可使用刷新重试。", { err: queryError(historyFailedReason) });
      } else if (overview) {
        renderSegments();
        renderOverviewFromCache();
      }
      renderPins();
      renderRaw();
    }

    function stop() {
      plot?.dispose();
      rawPlot?.dispose();
      plot = rawPlot = null;
      overview = drill = pin = null;
      historyState = "idle";
      historyFailedReason = null;
    }

    return { start, stop, snapshot, redraw };
  }

  window.BSPingDetail = { createHistoryPanel, localInput };
})();
