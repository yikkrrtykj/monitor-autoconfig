;(function () {
  'use strict';

  const model = window.BSPingModel;
  const charts = window.BSPingCharts;
  const history = window.BSPingHistory;
  const { createHistoryPanel, localInput } = window.BSPingDetail;
  const { createTrendLoader, refreshSeconds } = window.BSPingTrends;
  const { queryError } = window.BSPingData;
  const stateFallbacks = { UP: "在线", DOWN: "离线", DEGRADED: "质量异常", UNKNOWN: "未知" };
  const now = () => Math.floor(Date.now() / 1000);

  function i18n() {
    return typeof window !== "undefined" ? window.BSI18n : null;
  }

  function tr(key, fallback, params) {
    const mod = i18n();
    if (mod && typeof mod.t === "function") return mod.t(key, params);
    if (!params) return fallback;
    return String(fallback).replace(/\{([a-zA-Z0-9_]+)\}/g, (m, k) => (params[k] != null ? String(params[k]) : m));
  }

  function trEnum(group, value) {
    if (!value) return "";
    const mod = i18n();
    if (mod && typeof mod.translateEnum === "function") return mod.translateEnum(group, value);
    return value;
  }

  function stateLabel(key) {
    return tr(`ping.status.${key}`, stateFallbacks[key] || key);
  }

  function createPingPanel(root, data, settings) {
    const firewall = window.BSOverviewModel.firewallExpectations(window.BIGSCREEN_CONFIG?.firewallPing);
    const byId = (id) => root.querySelector(`#ping${id}`);
    const category = byId("Category");
    const status = byId("Status");
    const search = byId("Search");
    const wallView = byId("WallView");
    const detail = byId("Detail");
    const requests = new Map();
    const selected = new Map();
    let active = false;
    let inHistory = false;
    let timer = null;
    let targets = [];
    let baseTargets = [];
    let custom = { catalog: null, items: [], notice: "" };
    let agedOut = 0;
    let visible = new Map();
    let nearby = [];
    let lastSuccess = null;
    let dataState = "loading";
    let dataError = "";
    let dataErrorReason = null;
    let snapshotError = false;
    let snapshotAt = null;
    let restore = null;
    let restoreFrame = null;
    const wall = window.BSPingWall.createPingWall({ root, grid: byId("Wall"), viewportChanged });
    async function liveTrends(targets, start, end, signal) {
      const options = { waitForErrorBody: true };
      if (!targets[0].dns) return data.raw(targets, start, end, signal, options);
      const dynamic = await data.dnsRaw(targets, start, end, signal, true, options);
      for (const target of targets) dynamic.set(target.key, dynamic.get(target.key)
        .filter((point) => point.t > target.sampleNotBefore));
      return dynamic;
    }

    const trends = createTrendLoader({ raw: liveTrends, changed: wall.paint });
    const client = window.BSPingCustomAPI.createClient({ fetch: window.fetch.bind(window), crypto: window.crypto });
    const historyData = window.BSPingCustomHistory.createHistoryData(client, data);
    const historyPanel = createHistoryPanel({ byId, data: historyData, run, cancel, replaceUrl, back: backToWall });
    const customMonitor = window.BSPingCustomModel.createMonitor({ client, sample: data.custom, settings,
      now: () => Date.now() / 1000,
      visible: () => !document.hidden, changed: (update) => {
        custom = update;
        if (active && !inHistory && snapshotAt === null) renderSnapshot();
      } });
    const customManager = window.BSPingCustomManager.createManager({ byId, client, monitor: customMonitor, auth: window.BSApi });

    function renderPolicy() {
      byId("Policy").textContent = tr(
        "ping.policyText",
        "内置目标依据最近 {minutes} 分钟的抓取记录，超出窗口后移出列表。自定义目标来自已保存的启用清单。质量异常阈值为 Loss ≥ {loss}% 或当前 RTT ≥ {rtt} ms。统计覆盖至少 80%，P50 / P95 / STDDEV 至少 30 个有效 RTT。",
        {
          minutes: model.inventorySeconds / 60,
          loss: settings.lossThreshold,
          rtt: settings.rttThreshold
        }
      );
    }

    function cancel(name) {
      requests.get(name)?.abort();
      requests.delete(name);
    }

    async function run(name, load, done, failed) {
      cancel(name);
      const controller = new AbortController();
      requests.set(name, controller);
      try {
        const result = await load(controller.signal);
        if (!active || requests.get(name) !== controller) return false;
        done(result);
        return true;
      } catch (error) {
        if (!active || requests.get(name) !== controller) return false;
        failed(error);
        return true;
      } finally {
        if (requests.get(name) === controller) requests.delete(name);
      }
    }

    function list({ skipTrendFetch = false } = {}) {
      const term = search.value.trim().toLowerCase();
      const filtered = targets.filter((target) =>
        (!category.value || category.value === target.category || category.value === target.group ||
          category.value === `custom-${target.customGroup}`) &&
        (!status.value || (status.value === "abnormal" ? target.status !== "UP" : status.value === target.status)) &&
        (!term || [target.name, target.ip, target.subtitle, target.group, model.groupLabel(target)].some((value) => String(value || "").toLowerCase().includes(term))));
      visible = new Map(filtered.map((target) => [target.key, target]));
      if (skipTrendFetch) wall.redraw(visible, selected);
      else wall.render(visible, selected);
      const empty = dataState === "loading"
        ? tr("ping.empty.loading", "正在读取监控目标…")
        : dataState === "unavailable"
          ? tr("ping.empty.unavailable", "Monitoring Unavailable · 监控数据不可用")
          : tr("ping.empty.noMatch", "没有符合条件的目标");
      byId("Empty").textContent = visible.size ? "" : empty;
      byId("VisibleCount").textContent = tr("ping.visibleCount", "显示 {visible} / {total} 个目标", {
        visible: visible.size,
        total: targets.length
      });
      byId("Comparison").disabled = !selected.size;
      byId("Comparison").textContent = tr("ping.compareBtn", "查看历史 / 对比（{count}/{max}）", {
        count: selected.size,
        max: model.maxCompared
      });
      if (!skipTrendFetch) refreshTrends();
    }

    function renderSnapshot({ skipTrendFetch = false } = {}) {
      const live = snapshotAt === null;
      const customItems = live ? custom.items : [];
      targets = [...baseTargets, ...customItems];
      if (live) {
        const byKey = new Map(customItems.map((target) => [target.key, target]));
        for (const [key, target] of selected) {
          if (target.category !== "custom") continue;
          if (byKey.has(key)) selected.set(key, byKey.get(key));
          else if (custom.catalog) selected.delete(key);
        }
      }
      byId("CustomActions").hidden = !live;
      const customNotice = live
        ? (custom.notice
          ? trEnum("customNotice", custom.notice)
          : (custom.catalog && custom.sync !== "已发现"
            ? tr("ping.customNoticePrefix", "自定义目标 · {sync}", { sync: trEnum("customSync", custom.sync) })
            : ""))
        : "";
      byId("CustomNotice").textContent = customNotice;
      customManager.update(custom);
      const counts = { UP: 0, DOWN: 0, DEGRADED: 0, UNKNOWN: 0 };
      for (const { status } of targets) counts[status] += 1;
      const available = targets.length > counts.UNKNOWN;
      const missing = dataState === "ready" ? model.missingFirewall(targets, firewall.ips) : [];
      const partial = counts.UNKNOWN > 0 || agedOut > 0 || missing.length > 0 || firewall.invalid ||
        dataState === "unavailable" || !!customNotice;
      const mode = snapshotAt === null
        ? tr("ping.mode.live", "实时监控")
        : tr("ping.mode.snapshot", "历史快照 · {time}", { time: localInput(snapshotAt).replace("T", " ") });
      const source = byId("Source");
      const state = !available ? "UNKNOWN" : partial ? "DEGRADED" : "UP";
      if (source.dataset.state !== state) source.dataset.state = state;
      const resolvedDataError = dataErrorReason
        ? tr("ping.monitorQueryError", "监控{err}", { err: queryError(dataErrorReason) })
        : trEnum("pingReason", dataError);
      source.textContent = dataState === "loading"
        ? tr("ping.source.loading", "正在读取")
        : !available
          ? [tr("ping.source.unavailable", "Monitoring Unavailable"), resolvedDataError].filter(Boolean).join(" · ")
          : partial
            ? tr("ping.source.partial", "{mode} · 部分不可用", { mode })
            : mode;
      byId("Counts").textContent = Object.keys(stateFallbacks).map((key) => `${stateLabel(key)} ${counts[key]}`).join(" · ");
      const coverage = byId("Coverage");
      const coverageText = [
        firewall.invalid ? tr("ping.coverage.invalidFw", "FW VIP 配置无法完整核对") : "",
        missing.length ? tr("ping.coverage.missingFw", "已配置 FW VIP 缺少 {n} 个监控目标", { n: missing.length }) : "",
        agedOut ? tr("ping.coverage.agedOut", "{n} 个目标已超出 {minutes} 分钟观察窗口并移出列表，消失原因未知。", {
          n: agedOut,
          minutes: model.inventorySeconds / 60
        }) : ""
      ].filter(Boolean).join(" · ");
      if (coverage.textContent !== coverageText) coverage.textContent = coverageText;
      byId("Updated").textContent = tr("ping.updated", "最后成功更新 {time}", {
        time: lastSuccess === null ? "—" : charts.formatTime(lastSuccess)
      });
      list({ skipTrendFetch });
      restoreWall();
    }

    function viewportChanged(targets) {
      nearby = targets;
      refreshTrends();
    }

    function refreshTrends() {
      if (!active || inHistory) return;
      if (dataState !== "ready" && !custom.items.length) {
        trends.update([], null);
        return;
      }
      const end = snapshotAt ?? Math.floor(now() / refreshSeconds) * refreshSeconds;
      const current = nearby.map(({ key }) => visible.get(key)).filter((target) => target &&
        (!target.dns || target.status !== "UNKNOWN" && target.sampleNotBefore < end));
      trends.update(current, end);
      for (const { key } of current) wall.paint(key, trends.get(key));
    }

    function unavailable(errorObj) {
      dataState = "unavailable";
      dataErrorReason = errorObj || null;
      const reason = tr("ping.monitorQueryError", "监控{err}", { err: queryError(errorObj) });
      dataError = reason;
      trends.stop();
      baseTargets = baseTargets.map((target) => ({ ...target, status: "UNKNOWN", rtt: null, sourceAt: null,
        loss: { ...target.loss, total: 0, success: 0, failed: 0, coverage: 0, loss: null }, reason }));
      renderSnapshot();
    }

    async function refreshSnapshot() {
      clearTimeout(timer);
      const at = snapshotAt ?? now();
      const applied = await run("summary", (signal) => data.summary(at, signal), (result) => {
        agedOut = result.agedOut;
        baseTargets = result.targets.sort(model.wallOrder);
        dataState = baseTargets.length ? "ready" : "unavailable";
        dataError = "";
        dataErrorReason = null;
        if (baseTargets.some((target) => target.sourceAt !== null)) lastSuccess = now();
        renderSnapshot();
      }, (error) => unavailable(error));
      if (applied && active && !requests.has("summary") && !inHistory && snapshotAt === null) {
        clearTimeout(timer);
        timer = setTimeout(refreshSnapshot, Math.max(500, 5000 - (now() - at) * 1000));
      }
    }

    function setSnapshot(at) {
      snapshotAt = at;
      trends.stop();
      nearby = [];
      selected.clear();
      dataState = "loading";
      dataError = "";
      dataErrorReason = null;
      baseTargets = [];
      agedOut = 0;
      lastSuccess = null;
      renderSnapshot();
      refreshSnapshot();
    }

    function navigate(url, state = null) {
      window.history.pushState(state, "", i18n()?.withLangParam?.(url) ?? url);
      window.dispatchEvent(new PopStateEvent("popstate", { state }));
    }

    function replaceUrl(url) {
      window.history.replaceState(window.history.state, "", i18n()?.withLangParam?.(url) ?? url);
    }

    function showDetails(chosen, origin) {
      if (!chosen.length) return;
      const wallState = {
        top: root.scrollTop, category: category.value, status: status.value, search: search.value,
        selected: [...selected.keys()], focusKey: origin.closest(".ping-card")?.dataset.key ?? null
      };
      window.history.replaceState({ ...window.history.state, pingWall: wallState }, "");
      const end = snapshotAt ?? now();
      navigate(history.urlFor(chosen, { start: end - 300, end }, snapshotAt), { pingFromWall: true });
    }

    function restoreWall() {
      if (!restore || !active || inHistory || dataState === "loading") return;
      const state = restore;
      restore = null;
      restoreFrame = requestAnimationFrame(() => {
        restoreFrame = null;
        if (!active || inHistory) return;
        root.scrollTop = Number.isFinite(state.top) ? Math.max(0, state.top) : 0;
        const card = state.focusKey && [...byId("Wall").querySelectorAll(".ping-card")]
          .find((node) => node.dataset.key === state.focusKey);
        const focus = state.focusKey ? card?.querySelector(".ping-card-open") : byId("Comparison");
        (focus && !focus.disabled ? focus : search).focus({ preventScroll: true });
      });
    }

    function backToWall() {
      if (window.history.state?.pingFromWall) window.history.back();
      else navigate("/ping");
    }

    wallView.addEventListener("click", (event) => {
      const button = event.target.closest("button[data-action]");
      const key = button?.closest(".ping-card")?.dataset.key;
      const target = visible.get(key);
      if (!target) return;
      if (button.dataset.action === "open") showDetails([target], button);
      if (button.dataset.action === "compare") {
        if (selected.has(key)) selected.delete(key);
        else if (selected.size < model.maxCompared) selected.set(key, target);
        list();
      }
    });
    for (const field of [category, status, search]) field.addEventListener("input", () => list());
    byId("Comparison").addEventListener("click", (event) => showDetails([...selected.values()], event.currentTarget));
    byId("Refresh").addEventListener("click", () => {
      void refreshSnapshot();
      if (snapshotAt === null) void customMonitor.refresh();
    });
    byId("SnapshotApply").addEventListener("click", () => {
      const at = Date.parse(byId("SnapshotAt").value) / 1000;
      if (!Number.isInteger(at) || at <= 300 || at > now()) {
        snapshotError = true;
        byId("Error").textContent = tr("ping.snapshotInvalid", "请选择有效的历史快照时间。");
        return;
      }
      snapshotError = false;
      byId("Error").textContent = "";
      navigate("/ping?at=" + at);
    });
    byId("SnapshotLive").addEventListener("click", () => {
      snapshotError = false;
      byId("Error").textContent = "";
      if (snapshotAt !== null) navigate("/ping");
    });
    renderPolicy();

    function redraw() {
      renderPolicy();
      if (!active) return;
      if (inHistory) {
        historyPanel.redraw();
        return;
      }
      if (snapshotError) {
        byId("Error").textContent = tr("ping.snapshotInvalid", "请选择有效的历史快照时间。");
      }
      if (dataState === "unavailable" && dataErrorReason) {
        const reason = tr("ping.monitorQueryError", "监控{err}", { err: queryError(dataErrorReason) });
        dataError = reason;
        baseTargets = baseTargets.map((target) => ({ ...target, reason }));
      }
      renderSnapshot({ skipTrendFetch: true });
      customManager.redraw();
    }

    function stop() {
      active = false;
      clearTimeout(timer);
      if (restoreFrame !== null) cancelAnimationFrame(restoreFrame);
      restoreFrame = null;
      wall.stop();
      trends.stop();
      historyPanel.stop();
      customMonitor.stop();
      customManager.stop();
      for (const name of requests.keys()) cancel(name);
    }

    function start(params) {
      stop();
      active = true;
      renderPolicy();
      const route = history.parseRoute(params, now(), settings);
      inHistory = history.isHistory(params);
      wallView.hidden = inHistory;
      detail.hidden = !inHistory;
      root.setAttribute("aria-labelledby", inHistory ? "pingHistoryTitle" : "pingWorkspaceTitle");
      if (inHistory) {
        root.scrollTop = 0;
        const known = snapshotAt === route.at ? targets : [];
        historyPanel.start(route, known);
        if (route.targets.length && route.targets.some(({ key }) => !known.some((target) => target.key === key))) {
          run("summary", (signal) => data.summary(route.at ?? now(), signal),
            (result) => historyPanel.snapshot(result.targets), () => {});
        }
        return;
      }
      restore = window.history.state?.pingWall ?? null;
      if (restore) {
        category.value = restore.category;
        status.value = restore.status;
        search.value = restore.search;
      }
      wall.start();
      if (route.at === null) customMonitor.start();
      byId("SnapshotAt").value = localInput(route.at ?? now());
      if (snapshotAt !== route.at || !targets.length) setSnapshot(route.at);
      else {
        renderSnapshot();
        refreshSnapshot();
      }
      if (restore && Array.isArray(restore.selected)) {
        selected.clear();
        for (const key of restore.selected.slice(0, model.maxCompared)) {
          const target = history.parseTarget(key, settings);
          if (target) selected.set(key, target);
        }
        list();
      }
      root.scrollTop = restore?.top ?? 0;
      restoreWall();
    }

    document.addEventListener("visibilitychange", () => {
      if (document.hidden) customMonitor.pause();
      else if (active && !inHistory && snapshotAt === null) void customMonitor.refresh();
    });
    window.addEventListener("pagehide", stop);
    window.addEventListener("pageshow", (event) => {
      if (event.persisted && /^\/ping\/?$/.test(window.location.pathname)) start(new URLSearchParams(window.location.search));
    });
    return { start, stop, redraw };
  }

  window.BSPingPanel = { createPingPanel };
})();
