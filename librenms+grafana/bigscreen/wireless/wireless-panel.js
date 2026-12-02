;(function () {
  'use strict';

  function getI18n() {
    if (typeof window !== 'undefined' && window.BSI18n) return window.BSI18n;
    if (typeof globalThis !== 'undefined' && globalThis.BSI18n) return globalThis.BSI18n;
    return null;
  }

  function tr(key, fallback, params) {
    const mod = getI18n();
    if (mod && typeof mod.t === 'function') return mod.t(key, params);
    if (!params) return fallback;
    return String(fallback).replace(/\{([a-zA-Z0-9_]+)\}/g, (m, k) => (params[k] != null ? String(params[k]) : m));
  }

  function createWirelessPanel(dependencies) {
    const {
      document,
      window,
      console,
      escapeHtml,
      seatLabel,
      formatPingText,
      isGatewayAddress,
      latencyLevel,
      playerStatusText,
      teamName,
      latencyUrlForPlayer,
      renderNoData,
      fetchPlayerSnapshot,
      prometheusQuery,
      fetchNodeInspector,
      triggerRescan,
      onDataSuccess
    } = dependencies;

    let wirelessTimer = null;
    let inspectorRequest = 0;
    let lastOverview = null;
    let lastInspector = null;

    function renderInspectorState(state) {
      const detail = document.getElementById("wirelessInspector");
      if (!detail || !state) return;
      detail.hidden = false;
      if (state.mode === "auth") {
        detail.innerHTML = `<p>${escapeHtml(tr("wireless.inspector.loginRequired", "登录后可查看 AP 详情"))}</p>`;
        return;
      }
      if (state.mode === "error") {
        detail.innerHTML = `<p class="topology-inspector-warnings">${escapeHtml(tr("wireless.inspector.unavailable", "AP 详情暂不可用"))}</p>`;
        return;
      }
      const data = state.data;
      const value = (item) => escapeHtml(item == null || item === "" ? "—" : String(item));
      const statusText = data.online === "up"
        ? tr("app.online", "在线")
        : data.online === "down" ? tr("app.offline", "离线") : tr("app.unknown", "未知");
      detail.innerHTML = `<header><strong>${value(data.name)}</strong><button type="button" class="topology-detail-close" aria-label="${escapeHtml(tr("topo.detail.closeAria", "关闭详情"))}">×</button></header>
        <dl><dt>IP</dt><dd>${value(data.ip)}</dd><dt>${escapeHtml(tr("topo.detail.model", "型号"))}</dt><dd>${value(data.model)}</dd>
        <dt>${escapeHtml(tr("topo.detail.status", "状态"))}</dt><dd>${escapeHtml(statusText)}</dd>
        <dt>${escapeHtml(tr("topo.detail.clients", "客户端"))}</dt><dd>${value(data.clients)}</dd><dt>${escapeHtml(tr("wireless.inspector.uplink", "上联"))}</dt><dd>${value(data.uplink)}</dd>
        <dt>${escapeHtml(tr("wireless.inspector.radio", "射频"))}</dt><dd>${value(data.radio)}</dd></dl>
        ${(data.warnings || []).map((warning) => `<p class="topology-inspector-warnings">${value(warning)}</p>`).join("")}`;
      const closeBtn = detail.querySelector(".topology-detail-close");
      if (closeBtn) {
        closeBtn.onclick = () => {
          inspectorRequest += 1;
          lastInspector = null;
          detail.hidden = true;
        };
      }
    }

    function bindApInspector() {
      const board = document.getElementById("wirelessBoard");
      const detail = document.getElementById("wirelessInspector");
      if (!board || !detail || !fetchNodeInspector || board.dataset.inspectorBound) return;
      board.dataset.inspectorBound = "1";
      board.addEventListener("click", async (event) => {
        const chip = event.target.closest && event.target.closest(".ap-chip[data-ip]");
        if (!chip || !chip.dataset.ip) return;
        const request = ++inspectorRequest;
        try {
          const data = await fetchNodeInspector(chip.dataset.ip);
          if (request !== inspectorRequest) return;
          lastInspector = { mode: "data", data };
          renderInspectorState(lastInspector);
        } catch (error) {
          if (request !== inspectorRequest) return;
          lastInspector = { mode: error.status === 401 || error.status === 403 ? "auth" : "error", data: null };
          renderInspectorState(lastInspector);
        }
      });
    }

    function renderWirelessKpis(items) {
      document.getElementById("wirelessSummary").innerHTML = items.map((item) => `
        <div class="wireless-kpi ${item.level || "info"}">
          <span>${escapeHtml(item.label)}</span>
          <strong>${escapeHtml(item.value)}</strong>
          <em>${escapeHtml(item.note || "")}</em>
        </div>
      `).join("");
    }

    function renderWirelessControls() {
      const controls = document.getElementById("wirelessControls");
      if (!controls) return;
      const locale = getI18n()?.getLocale?.() || "zh-CN";
      const modeKey = `wireless:${locale}`;
      if (controls.dataset.mode === modeKey) return;
      controls.dataset.mode = modeKey;
      controls.innerHTML = `
        <div class="wireless-title">
          <strong>${escapeHtml(tr("wireless.title", "无线异常总览"))}</strong>
          <span>${escapeHtml(tr("wireless.subtitle", "只统计无线选手，用来确认是否有人连入 WiFi，以及是否出现高延迟或离线。"))}</span>
        </div>
      `;
    }

    function renderWirelessBoard(players) {
      const board = document.getElementById("wirelessBoard");
      if (!players.length) {
        renderNoData(board, tr("wireless.noPlayers", "当前没有无线选手"));
        return;
      }
      const colTeam = tr("wireless.col.team", "队伍");
      const colSeat = tr("wireless.col.seat", "座位");
      const colIp = tr("wireless.col.ip", "IP");
      const colLatency = tr("wireless.col.latency", "延迟");
      const colStatus = tr("wireless.col.status", "状态");
      const rows = players
        .slice()
        .sort((a, b) => Number(a.success) - Number(b.success) || (b.latency || 0) - (a.latency || 0) || a.team - b.team || a.seat - b.seat)
        .map((player) => `
          <a class="wireless-table-row ${latencyLevel(player)}" href="${escapeHtml(latencyUrlForPlayer(player))}">
            <span data-label="${escapeHtml(colTeam)}">${escapeHtml(teamName({ id: "" }, player.team))}</span>
            <span data-label="${escapeHtml(colSeat)}">${escapeHtml(seatLabel(player.seat))}</span>
            <span data-label="IP">${escapeHtml(player.ip)}</span>
            <span data-label="${escapeHtml(colLatency)}">${escapeHtml(Number.isFinite(player.latency) ? formatPingText(player.latency) : "-")}</span>
            <span data-label="${escapeHtml(colStatus)}">${escapeHtml(playerStatusText(player))}</span>
          </a>
        `).join("");
      board.innerHTML = `
        <div class="wireless-table">
          <div class="wireless-table-head"><span>${escapeHtml(colTeam)}</span><span>${escapeHtml(colSeat)}</span><span>${escapeHtml(colIp)}</span><span>${escapeHtml(colLatency)}</span><span>${escapeHtml(colStatus)}</span></div>
          ${rows}
        </div>
      `;
    }

    async function optionalPrometheusQuery(query) {
      try {
        return await prometheusQuery(query);
      } catch (error) {
        return [];
      }
    }

    function apOnlineFromLabels(metric) {
      const fields = ["state", "status", "stat", "connected", "up", "disabled"];
      for (const field of fields) {
        const raw = String(metric[field] || "").trim().toLowerCase();
        if (!raw) continue;
        if (field === "disabled" && ["1", "true", "yes"].includes(raw)) return false;
        if (/offline|disconnect|disconnected|down|unknown|false|^0$/.test(raw)) return false;
        if (/online|connected|active|adopted|true|^1$/.test(raw)) return true;
      }
      return null;
    }

    function mergeApOnlineMap(target, items) {
      items.forEach((item) => {
        const name = item.metric.name || item.name;
        if (!name) return;
        target.set(name, item.value > 0);
      });
    }

    // UniFi AP 状态（来自 unpoller / UniFi 控制器 API）。
    // device_info 可能包含离线 AP，所以不能把“有 info”直接当在线；优先看在线/uptime
    // 指标或状态 label，最后才兜底为在线，避免无 UniFi 状态指标时整段空掉。
    async function fetchApStatus(options = {}) {
      let infos;
      let stations;
      try {
        [infos, stations] = await Promise.all([
          prometheusQuery('unpoller_device_info{type="uap"}'),
          prometheusQuery('sum by (name) (unpoller_device_stations{type="uap"})')
        ]);
      } catch (error) {
        return [];
      }
      const clients = {};
      stations.forEach((s) => { clients[s.metric.name] = s.value; });
      const onlineMaps = await Promise.all([
        optionalPrometheusQuery('max by (name) (unpoller_device_up{type="uap"})'),
        optionalPrometheusQuery('max by (name) (unpoller_device_connected{type="uap"})'),
        optionalPrometheusQuery('max by (name) (unpoller_device_state{type="uap"})'),
        optionalPrometheusQuery('max by (name) (unpoller_device_status{type="uap"})'),
        optionalPrometheusQuery('max by (name) (unpoller_device_uptime_seconds{type="uap"} > bool 0)'),
        optionalPrometheusQuery('max by (name) (unpoller_device_uptime{type="uap"} > bool 0)')
      ]);
      const onlineByName = new Map();
      const nameCounts = new Map();
      infos.forEach((info) => nameCounts.set(info.metric.name, (nameCounts.get(info.metric.name) || 0) + 1));
      onlineMaps.forEach((items) => mergeApOnlineMap(onlineByName, items));

      const pingByIp = new Map();
      if (options.topology) {
        const [success, rtt] = await Promise.all([
          optionalPrometheusQuery('probe_success{job="infra-ap-ping"}'),
          optionalPrometheusQuery('probe_icmp_duration_seconds{job="infra-ap-ping",phase="rtt"}')
        ]);
        const exact = (items, ip) => items.filter((item) => item.metric?.target_ip === ip);
        infos.forEach((info) => {
          const ip = info.metric.ip;
          const sameIp = infos.filter((other) => other.metric.ip === ip);
          const reachable = exact(success, ip);
          const latency = exact(rtt, ip);
          if (ip && sameIp.length === 1 && reachable.length === 1 && reachable[0].value === 1
            && latency.length === 1 && Number.isFinite(latency[0].value) && latency[0].value >= 0) {
            pingByIp.set(ip, latency[0].value);
          }
        });
      }

      return infos
        .map((i) => {
          const name = i.metric.name || "?";
          const labelState = apOnlineFromLabels(i.metric);
          const online = options.topology && nameCounts.get(name) > 1 ? labelState
            : onlineByName.has(name) ? onlineByName.get(name) : (labelState == null ? (options.topology ? null : true) : labelState);
          return {
            name,
            ip: i.metric.ip || "",
            model: i.metric.model || "",
            mac: i.metric.mac || "",
            site: i.metric.site || "",
            online,
            ...(options.topology ? { latency: pingByIp.get(i.metric.ip) ?? null } : {}),
            clients: options.topology ? (nameCounts.get(name) > 1 || clients[name] == null ? null : online === false ? 0 : clients[name])
              : online && clients[name] != null ? clients[name] : 0
          };
        })
        .filter((ap) => ap.name && ap.name !== "?")
        .sort((a, b) => Number(b.online) - Number(a.online) || b.clients - a.clients || a.name.localeCompare(b.name, "zh-CN"));
    }

    function renderApStrip(aps) {
      const board = document.getElementById("wirelessBoard");
      if (!board || !aps.length) return;
      const onlineCount = aps.filter((ap) => ap.online).length;
      const totalClients = aps.reduce((sum, ap) => sum + (ap.online ? ap.clients : 0), 0);
      const onlineLabel = tr("app.online", "在线");
      const offlineLabel = tr("app.offline", "离线");
      const chips = aps.map((ap) => `
        <button type="button" class="ap-chip ${ap.online ? "online" : "offline"}" data-ip="${escapeHtml(ap.ip)}" ${ap.ip ? "" : "disabled"} title="${escapeHtml(`${ap.name} · ${ap.online ? onlineLabel : offlineLabel}${ap.model ? ` · ${ap.model}` : ""}`)}">
          <i class="dot"></i>
          <span class="ap-name">${escapeHtml(ap.name)}</span>
          <span class="ap-clients">${ap.online ? tr("wireless.apClients", "<b>{n}</b> 人", { n: escapeHtml(ap.clients) }) : escapeHtml(offlineLabel)}</span>
        </button>
      `).join("");
      const headText = tr("wireless.apStripHead", "无线 AP：{online} 台在线 / {total} 台 · {clients} 客户端", {
        online: onlineCount,
        total: aps.length,
        clients: totalClients
      });
      board.insertAdjacentHTML("afterbegin", `
        <div class="ap-strip">
          <div class="ap-strip-head">${escapeHtml(headText)}</div>
          <div class="ap-grid">${chips}</div>
        </div>
      `);
    }

    function renderOverviewFromCache() {
      renderWirelessControls();
      if (!lastOverview) return;
      if (lastOverview.failed) {
        renderNoData(document.getElementById("wirelessSummary"), tr("app.queryFailed", "查询失败"));
        renderNoData(document.getElementById("wirelessBoard"));
        return;
      }
      const { players, aps, gatewayCount } = lastOverview;
      const online = players.filter((player) => player.success).length;
      const high = players.filter((player) => player.success && Number.isFinite(player.latency) && player.latency >= 0.08).length;
      const maxLatency = players
        .filter((player) => Number.isFinite(player.latency))
        .map((player) => player.latency)
        .sort((a, b) => b - a)[0];
      renderWirelessKpis([
        { label: tr("wireless.kpi.targets", "无线目标"), value: players.length, note: tr("wireless.kpi.targetsNote", "当前识别到的无线选手") },
        { label: tr("wireless.kpi.online", "在线"), value: online, level: !players.length || online === players.length ? "good" : "warn", note: tr("wireless.kpi.onlineNote", "当前可达") },
        { label: tr("wireless.kpi.high", "高延迟"), value: high, level: high ? "warn" : "good", note: ">= 80 ms" },
        { label: tr("wireless.kpi.gateway", "疑似网关"), value: gatewayCount, level: gatewayCount ? "bad" : "good", note: ".254" },
        { label: tr("wireless.kpi.maxLatency", "最高延迟"), value: Number.isFinite(maxLatency) ? formatPingText(maxLatency) : "-", level: maxLatency >= 0.08 ? "warn" : "good" }
      ]);
      renderWirelessBoard(players);
      renderApStrip(aps);
    }

    async function refreshWirelessOverview() {
      renderWirelessControls();
      try {
        const [snapshot, aps] = await Promise.all([
          fetchPlayerSnapshot('role="player",network="wireless"'),
          fetchApStatus()
        ]);
        const rawItems = [...snapshot.latencyItems, ...snapshot.successItems];
        const gatewayIps = new Set(rawItems.map((item) => item.metric.instance).filter(isGatewayAddress));
        lastOverview = { players: snapshot.players, aps, gatewayCount: gatewayIps.size, failed: false };
        renderOverviewFromCache();
        onDataSuccess();
      } catch (error) {
        lastOverview = { players: [], aps: [], gatewayCount: 0, failed: true };
        renderOverviewFromCache();
        console.error(error);
      }
    }

    function redraw() {
      renderOverviewFromCache();
      const detail = document.getElementById("wirelessInspector");
      if (lastInspector && detail && !detail.hidden) {
        renderInspectorState(lastInspector);
      }
    }

    function clearInspector() {
      inspectorRequest += 1;
      lastInspector = null;
      const detail = document.getElementById("wirelessInspector");
      if (detail) detail.hidden = true;
    }

    function stop() {
      clearInspector();
      if (wirelessTimer) {
        window.clearInterval(wirelessTimer);
        wirelessTimer = null;
      }
    }

    function start(page) {
      stop();
      bindApInspector();
      const refresh = refreshWirelessOverview;
      refresh();
      wirelessTimer = window.setInterval(refresh, 5000);
      const rescanBtn = document.getElementById("wirelessRescan");
      if (rescanBtn) {
        rescanBtn.hidden = page.id === "wireless";
        if (!rescanBtn.dataset.bound) {
          rescanBtn.addEventListener("click", function () { triggerRescan(this); });
          rescanBtn.dataset.bound = "1";
        }
      }
    }

    function hasScheduledRefresh() {
      return Boolean(wirelessTimer);
    }

    return { start, stop, redraw, hasScheduledRefresh, clearInspector, fetchApStatus };
  }

  const ns = { createWirelessPanel };

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = ns;
  } else {
    window.BSWirelessPanel = ns;
  }
}());
