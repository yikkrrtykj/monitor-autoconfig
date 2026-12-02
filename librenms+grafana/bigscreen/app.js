(function () {
  const config = window.BIGSCREEN_CONFIG || {};
  const queries = window.BIGSCREEN_QUERIES || {};
  // Keep one scrape interval of tolerance without presenting a player who
  // disconnected a minute ago as still online.
  const playerSnapshotWindow = "15s";
  const playerOfflineGraceWindow = "5m";
  const seriesColors = ["#73d17a", "#ffe32d", "#5b8ff9", "#ff9f43", "#ff4d66", "#b877db", "#40c4ff", "#b8e986", "#f8e71c"];
  const pages = window.BIGSCREEN_PAGES || [];
  const teamLayouts = window.BIGSCREEN_TEAM_LAYOUTS || {};

  // Pure helpers live in utils.js, the Prometheus/data layer in api.js and the
  // topology layout/SVG pipeline in topology.js (all loaded before this file).
  const {
    escapeHtml, escapeRegex, escapeLabel, metricName, formatPing, formatPingText,
    formatUptime, formatBits, formatTime, niceMax, roundUpToStep, average,
    networkLabel, seatLabel, gaugeColor, gaugePercent,
    linePathFromPoints, stepPathFromPoints, splitPointsOnGaps,
    seriesSignature, lineSeriesStats, lineSeriesHasTimeline,
    lineSeriesCurrentDisplay, lineFailurePoints,
    buildCsv, formatTimestampFull, groupAddressesByCBlock
  } = window.BSUtils;
  const { createConfigEditor } = window.BSConfigEditor;
  const { createDhcpPanel } = window.BSDhcpPanel;
  const { createLineChartRenderer } = window.BSLineChart;
  const { createPingChartRenderer } = window.BSPingChart;
  const { createLossHeatmapRenderer } = window.BSLossHeatmap;
  const { createIspChartRenderer } = window.BSIspChart;
  const { createEvidenceChartRenderer } = window.BSEvidenceChart;
  const { createEvidencePanel } = window.BSEvidencePanel;
  const { createWirelessPanel } = window.BSWirelessPanel;
  const { createApPlacementPanel, isPlacementEnabled } = window.BSApPlacement;
  const { createTournamentPanel } = window.BSTournamentPanel;
  const { createIperfController } = window.BSIperfController;
  const { createDeliveryPanel } = window.BSDeliveryPanel;
  const { createAuthController, createControlRefreshLifecycle } = window.BSAuthController;
  const { createIncidentRegistry } = window.BSIncidentRegistry;
  const { createTopologyPanel } = window.BSTopologyPanel;
  const { createPortPanel } = window.BSPortPanel;
  const { createInfraController } = window.BSInfraController;
  const { buildInfrastructurePingPresentation } = window.BSPingTransform;
  const {
    prometheusQuery, prometheusInstant, prometheusRangeFor,
    prometheusRangeCached, invalidateRangeCache,
    activeInfraPingQuery, activeSeriesNames,
    fetchIspInventory, ispTrafficQuery, fetchIspTraffic, ispChartMaxBps,
    fetchInfraDeviceNames, renameListWithInfraMap, partitionInfraPingItems,
    fetchTopologyTargets, fetchTopologyEdges, fetchApAttachments, fetchRuntimeStatus,
    fetchNetworkOverview, fetchNetworkDevices, fetchNetworkTopology, fetchNodeInspector, fetchNodePorts, fetchPortHistory, fetchPortHistoryFallback, fetchNetworkIsp,
    fetchApPlacement,
    fetchPlatformAuthStatus, loginPlatformAuth, logoutPlatformAuth,
    fetchPlatformConfig, fetchPlatformVersion, fetchApplyStatus, postPlatform, fetchRetirePending, patchPlatform, fetchIncidents,
    fetchDhcpDashboard, fetchDhcpBindings, testDhcpConnection, fetchDhcpSettings, saveDhcpSettings
  } = window.BSApi;
  const {
    mergeNetworkDevices, mergeIspInventory, mergeLegacyIspInventory, topologyNetworkTargets,
    createTopologyTargetCache, createTopologyLifecycle, topologyReadStatus, renderNetworkIssue,
    readApiOverview, apiControlTargets,
    createNetworkSession, loadNetworkDomains, isAuthError
  } = window.BSNetworkRead;
  const {
    buildTopologyLayers, topologyLayout, renderTopologySvg, topologyNodeKindLabel,
    topologyLatencyIp
  } = window.BSTopology;
  const {
    isGatewayAddress, buildPlayers, latencyLevel, playerStatusText
  } = window.BSPlayers;
  const {
    readinessScore,
    summarizePlayers, summarizeTargets, summarizeServices,
    buildControlStatusRows, buildConfigRisks, buildTopologyFindings, buildReadinessChecks,
    lintSwitchScene,
    APPLY_REQUEST_TIMEOUT_MS,
    waitForApplyRecovery,
    applyRecoveryRenderPayload
  } = window.BSPlatform;
  const { createIspCarousel } = window.BSIspCarousel;
  const i18n = window.BSI18n || null;
  function tr(key, fallback, params) {
    if (i18n && typeof i18n.t === "function") return i18n.t(key, params);
    if (!params) return fallback;
    return String(fallback).replace(/\{([a-zA-Z0-9_]+)\}/g, (m, k) => (params[k] != null ? String(params[k]) : m));
  }
  function pageMeta(page) {
    if (i18n && typeof i18n.pageMeta === "function") return i18n.pageMeta(page);
    return {
      label: (page && page.label) || "",
      title: (page && page.title) || "",
      description: (page && page.description) || ""
    };
  }
  if (i18n && typeof i18n.init === "function") {
    i18n.init({ document });
  }

  let controlTimer = null;
  let activePageId = "";
  let activeRoute = "";
  const topologyLifecycle = createTopologyLifecycle();
  function invalidateTopologyEdges() {
    topologyLifecycle.invalidate();
  }
  const renderSignatures = new Map();
  const lastNetworkStatusById = new Map();
  let lastDataSuccessAt = 0;
  let lastControlReport = null;
  const controlRefreshLifecycle = createControlRefreshLifecycle();
  const networkSession = createNetworkSession(fetchPlatformAuthStatus);
  const DATA_STALE_AFTER_MS = 20000;
  const CONTROL_LAYOUT_STORAGE_KEY = "bigscreen.controlLayout.v1";
  function shouldRender(key, signature) {
    if (renderSignatures.get(key) === signature) {
      return false;
    }
    renderSignatures.set(key, signature);
    return true;
  }

  function setText(id, value) {
    const element = document.getElementById(id);
    if (element) {
      element.textContent = value || "";
    }
  }

  function renderNetworkStatus(id, status) {
    lastNetworkStatusById.set(id, status || null);
    const element = document.getElementById(id);
    if (!element) return;
    renderNetworkIssue(element, status && status.domains);
  }

  async function readNetworkOverview() {
    return readApiOverview(fetchNetworkOverview);
  }

  function titleText() {
    if (config.title) {
      return config.title;
    }
    if (config.eventName) {
      return tr("app.titleWithEvent", "{event} 网络监控大屏", { event: config.eventName });
    }
    return tr("app.title", "网络监控大屏");
  }

  function pageFromPath() {
    const path = window.location.pathname.replace(/\/+$/, "") || "/";
    if (path === "/index.html") return pages[0];
    if (path === "/evidence") return pages.find((page) => page.id === "evidence") || pages[0];
    return pages.find((page) => page.path === path) || pages[0];
  }

  function activePage() {
    return pages.find((page) => page.id === activePageId) || {};
  }

  function playerLabel(team, seat, network) {
    return `${teamName({ id: "" }, team)} ${seatLabel(seat)} ${networkLabel(network)}`;
  }

  function renderNoData(container, message) {
    container.innerHTML = `<div class="no-data">${escapeHtml(message || tr("app.noData", "暂无数据"))}</div>`;
  }

  const renderLineChart = createLineChartRenderer({
    document,
    seriesColors,
    renderNoData,
    escapeHtml,
    niceMax,
    roundUpToStep,
    formatTime,
    linePathFromPoints,
    stepPathFromPoints,
    splitPointsOnGaps,
    lineSeriesStats,
    lineSeriesHasTimeline,
    lineSeriesCurrentDisplay,
    lineFailurePoints
  });
  const renderPingChart = createPingChartRenderer({
    renderLineChart,
    estimateStepSeconds,
    formatPingText
  });
  const renderLossHeatmap = createLossHeatmapRenderer({
    document,
    renderNoData,
    formatTime,
    escapeHtml
  });
  const renderIspChart = createIspChartRenderer({
    renderLineChart,
    formatBits,
    ispChartMaxBps
  });
  const infraController = createInfraController({
    document,
    window,
    console,
    queries,
    stageDeviceFilter: config.stageDeviceFilter,
    escapeHtml,
    escapeRegex,
    metricName,
    formatPing,
    formatUptime,
    gaugeColor,
    gaugePercent,
    seriesSignature,
    activeInfraPingQuery,
    activeSeriesNames,
    prometheusQuery,
    prometheusInstant,
    prometheusRangeCached,
    invalidateRangeCache,
    fetchInfraDeviceNames,
    renameListWithInfraMap,
    partitionInfraPingItems,
    fetchTopologyTargets,
    fetchIspTraffic,
    buildInfrastructurePingPresentation,
    renderPingChart,
    renderLossHeatmap,
    renderIspChart,
    renderNoData,
    setVisible,
    shouldRender,
    deleteRenderSignature: (key) => renderSignatures.delete(key),
    clearRenderSignatures: () => renderSignatures.clear(),
    isStageFilterActive: () => Boolean(activePage().kind),
    onDataSuccess: () => { lastDataSuccessAt = Date.now(); },
    createIspCarousel
  });
  const renderEvidenceCharts = createEvidenceChartRenderer({
    document,
    renderLineChart,
    formatPingText,
    estimateStepSeconds,
    average,
    escapeHtml
  });
  const evidencePanel = createEvidencePanel({
    document,
    window,
    Blob,
    URL,
    URLSearchParams,
    Date,
    console,
    escapeLabel,
    escapeRegex,
    networkLabel,
    formatTime,
    formatTimestampFull,
    buildCsv,
    dateTimeInputValue,
    playerLabel,
    renderNoData,
    prometheusInstant,
    prometheusRangeFor,
    renderEvidenceCharts
  });
  const wirelessPanel = createWirelessPanel({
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
    onDataSuccess: () => { lastDataSuccessAt = Date.now(); }
  });
  const apPlacementPanel = createApPlacementPanel({
    document,
    window,
    console,
    escapeHtml,
    fetchApPlacement,
    canRead: () => networkSession.canRead(),
    enabled: isPlacementEnabled(config.apPlacementEnabled),
    onAuthFailure: () => { networkSession.expired(); }
  });
  function stopWirelessPanel() {
    wirelessPanel.stop();
    apPlacementPanel.stop();
  }
  const tournamentPanel = createTournamentPanel({
    document,
    window,
    console,
    teamLayouts,
    getTeamOrders: () => config.teamOrders,
    seriesColors,
    escapeHtml,
    seatLabel,
    formatPingText,
    niceMax,
    average,
    linePathFromPoints,
    teamName,
    latencyUrlForPlayer,
    playerLabel,
    buildPlayers,
    latencyLevel,
    tournamentSelector,
    fetchPlayerSnapshot,
    prometheusRangeCached,
    renderNoData,
    shouldRender,
    seriesSignature,
    deleteRenderSignature: (key) => renderSignatures.delete(key),
    clearRenderSignatures: () => renderSignatures.clear(),
    invalidateRangeCache,
    onDataSuccess: () => { lastDataSuccessAt = Date.now(); }
  });
  const iperfController = createIperfController({
    document,
    window,
    fetch,
    escapeHtml,
    postPlatform,
    fetchIperfStatus: window.BSApi.fetchIperfStatus,
    fetchIperfHistory: window.BSApi.fetchIperfHistory,
    defaultCustomPreset: window.BSIperf.DEFAULT_CUSTOM_PRESET,
    resultView: window.BSIperf.resultView,
    historyHtml: window.BSIperf.historyHtml,
    loadServerConfig: window.BSIperf.loadServerConfig,
    presetView: window.BSIperf.presetView
  });
  const deliveryPanel = createDeliveryPanel({
    document,
    setTimeout: window.setTimeout.bind(window),
    escapeHtml,
    postPlatform,
    fetchRetirePending,
    iperfController
  });
  const authController = createAuthController({
    document,
    fetchPlatformAuthStatus,
    loginPlatformAuth,
    logoutPlatformAuth,
    onAuthenticated: () => {
      invalidateTopologyEdges();
      topologyPanel.clearDetail();
      wirelessPanel.clearInspector();
      networkSession.invalidate();
      invalidateControlRefresh();
      refreshControlPanel();
      apPlacementPanel.refresh();
    },
    onLoggedOut: () => {
      invalidateTopologyEdges();
      topologyPanel.clearDetail();
      wirelessPanel.clearInspector();
      networkSession.expired();
      invalidateControlRefresh();
      lastControlReport = null;
      apPlacementPanel.clear();
    }
  });
  const incidentRegistry = createIncidentRegistry({
    document,
    escapeHtml,
    formatTimestampFull,
    fetchIncidents,
    postPlatform,
    patchPlatform,
    getControlReport: () => lastControlReport,
    now: () => Date.now()
  });
  const portPanel = createPortPanel({ document, window, escapeHtml, fetchPortHistory, fetchPortHistoryFallback, renderLineChart, formatBits,
    setTimeout: window.setTimeout.bind(window), clearTimeout: window.clearTimeout.bind(window) });
  const topologyPanel = createTopologyPanel({
    document,
    getSessionStorage: () => window.sessionStorage,
    appendApLeaves: window.BSApTopology.appendApLeaves,
    onApVisibilityChange: () => refreshTopology(),
    location: window.location,
    buildTopologyLayers,
    topologyLayout,
    renderTopologySvg,
    topologyNodeKindLabel,
    topologyLatencyIp,
    escapeHtml,
    formatPingText,
    fetchNodeInspector,
    fetchNodePorts,
    portPanel
  });
  const dhcpPanel = createDhcpPanel({
    document,
    window,
    model: window.BSDhcpModel,
    escapeHtml,
    groupAddressesByCBlock,
    setText,
    fetchDhcpDashboard,
    fetchDhcpBindings,
    isPageActive: () => activePageId === "dhcp",
    onDataSuccess: () => { lastDataSuccessAt = Date.now(); }
  });
  const configEditor = createConfigEditor({
    document,
    window,
    HTMLInputElement: window.HTMLInputElement,
    pages,
    teamLayouts,
    escapeHtml,
    controlItemHtml,
    model: window.BSConfigModel,
    fetchPlatformConfig,
    fetchApplyStatus,
    postPlatform,
    saveDhcpSettings,
    testDhcpConnection,
    waitForApplyRecovery,
    applyRecoveryRenderPayload,
    applyRequestTimeoutMs: APPLY_REQUEST_TIMEOUT_MS,
    onApplyStart: () => {
      invalidateTopologyEdges();
      topologyPanel.clearDetail();
      wirelessPanel.clearInspector();
      invalidateControlRefresh();
    },
    onRefresh: refreshControlPanel
  });

  function teamName(page, team) {
    const teamNumber = Number(team);
    if (page.id === "match-5v5") {
      if (teamNumber === 1) return tr("team.stageLeft", "舞台左");
      if (teamNumber === 2) return tr("team.stageRight", "舞台右");
    }
    return tr("team.numbered", "第 {n} 队", { n: teamNumber });
  }

  function tournamentSelector(page, network = "wired") {
    const networkFilter = network === "all" ? 'network=~".*"' : `network="${escapeLabel(network)}"`;
    const teamRegex = (page.teams || []).join("|");
    const teamFilter = teamRegex ? `,team=~"${teamRegex}"` : "";
    const seatRegex = page.teamSize ? Array.from({ length: page.teamSize }, (_, index) => index + 1).join("|") : "";
    const seatFilter = seatRegex ? `,seat=~"${seatRegex}"` : "";
    return `role="player",${networkFilter}${teamFilter}${seatFilter}`;
  }

  function latencyUrlForPlayer(player) {
    const params = new URLSearchParams({
      team: String(player.team),
      seat: String(player.seat),
      network: player.network || "wired"
    });
    if (player.ip) params.set("ip", player.ip);
    return `/latency?${params.toString()}`;
  }

  function playerLatencySnapshotQuery(selector) {
    const retained = `(max_over_time(probe_success{${selector}}[${playerOfflineGraceWindow}]) == 1)`;
    return `avg_over_time(probe_icmp_duration_seconds{${selector},phase="rtt"}[${playerSnapshotWindow}]) and on(instance,team,seat,network) ${retained}`;
  }

  function playerSuccessSnapshotQuery(selector) {
    const retained = `(max_over_time(probe_success{${selector}}[${playerOfflineGraceWindow}]) == 1)`;
    return `last_over_time(probe_success{${selector}}[${playerSnapshotWindow}]) and on(instance,team,seat,network) ${retained}`;
  }

  async function fetchPlayerSnapshot(selector) {
    const [latencyItems, successItems] = await Promise.all([
      prometheusInstant(playerLatencySnapshotQuery(selector)),
      prometheusInstant(playerSuccessSnapshotQuery(selector))
    ]);
    return {
      latencyItems,
      successItems,
      players: buildPlayers(latencyItems, successItems)
    };
  }

  function triggerRescan(btn) {
    btn.disabled = true;
    btn.classList.add("spinning");
    fetch("/player-targets/rescan", { method: "POST" })
      .finally(() => {
        setTimeout(() => { btn.disabled = false; btn.classList.remove("spinning"); }, 3000);
      });
  }

  function dateTimeInputValue(date) {
    const local = new Date(date.getTime() - date.getTimezoneOffset() * 60000);
    return local.toISOString().slice(0, 16);
  }

  function estimateStepSeconds(seriesList) {
    const times = seriesList.flatMap((series) => series.values.map((point) => point.t)).sort((a, b) => a - b);
    const gaps = [];
    for (let index = 1; index < times.length; index += 1) {
      const gap = times[index] - times[index - 1];
      if (gap > 0 && gap < 300) gaps.push(gap);
    }
    if (!gaps.length) return 5;
    gaps.sort((a, b) => a - b);
    const middle = Math.floor(gaps.length / 2);
    const median = gaps.length % 2
      ? gaps[middle]
      : (gaps[middle - 1] + gaps[middle]) / 2;
    return Math.max(1, Math.round(median));
  }

  // ---- Event platform control ----

  function storedControlLayout() {
    const fallback = config.defaultLayout || "tournament-64-2layer";
    try {
      return window.localStorage.getItem(CONTROL_LAYOUT_STORAGE_KEY) || fallback;
    } catch (error) {
      return fallback;
    }
  }

  function controlPageAndNetwork() {
    const layout = storedControlLayout();
    const page = pages.find((item) => item.id === layout && item.kind) ||
      pages.find((item) => item.id === config.defaultLayout && item.kind) ||
      pages.find((item) => item.id === "tournament-64-2layer") ||
      pages.find((item) => item.kind);
    return {
      page,
      network: "wired"
    };
  }

  function controlItemHtml(item) {
    return `
      <div class="control-item ${item.level || "info"}">
        <span>${escapeHtml(item.section || "")}</span>
        <strong>${escapeHtml(item.label || "")}</strong>
        <b>${escapeHtml(item.value == null ? "" : item.value)}</b>
        <em>${escapeHtml(item.note || "")}</em>
      </div>
    `;
  }

  function renderControlReadiness(score, checks) {
    const missingHost = document.getElementById("controlReadinessMissing");
    const missing = (checks || [])
      .filter((item) => item.level === "bad" || item.level === "warn");
    if (!missingHost) return;
    missingHost.innerHTML = missing.length
      ? missing.map((item) => controlItemHtml({
          section: item.section || "待补",
          label: item.label || "检查项",
          level: item.level || "warn",
          value: item.value == null ? "" : item.value,
          note: item.note || ""
        })).join("")
      : `<div class="control-empty good">${escapeHtml(tr("control.empty.noIssues", "当前没有需要关注的问题"))}</div>`;
  }

  function renderControlTopology(targetSummary, topologyFindings, edges, networkRead) {
    const { devices, topology, isp } = networkRead.domains;
    const available = (domain) => domain.source === "network-api";
    const rows = [
      { section: "拓扑", label: "监控设备", level: available(devices) && available(isp) ? (targetSummary.total ? "good" : "warn") : "info",
        value: available(devices) && available(isp) ? String(targetSummary.total) : "不可用",
        note: available(devices) && available(isp) ? `核心 ${targetSummary.byKind.core} / 接入 ${targetSummary.byKind.dist} / ISP ${targetSummary.byKind.isp}` : "设备或 ISP 数据不可用" },
      { section: "拓扑", label: "LLDP 链路", level: available(topology) ? (edges.length ? "good" : "warn") : "info",
        value: available(topology) ? String(edges.length) : "不可用",
        note: available(topology) ? (edges.length ? "已采集拓扑关系" : "未采集到拓扑关系") : "拓扑数据不可用" },
      ...topologyFindings
    ];
    document.getElementById("controlTopology").innerHTML = rows.map(controlItemHtml).join("");
  }

  function renderControlConfig(context) {
    const { runtimeStatus, configRisks, services, platformConfig, versionInfo } = context;
    const rows = buildControlStatusRows({
      config,
      runtimeStatus,
      services,
      platformConfig,
      versionInfo
    });
    const configRows = rows.map((row) => `
      <div class="config-row">
        <span>${escapeHtml(row.label)}</span>
        <strong>${escapeHtml(row.value)}</strong>
        ${row.note ? `<em>${escapeHtml(row.note)}</em>` : ""}
      </div>
    `).join("");
    const riskRows = configRisks.length
      ? `<div class="config-risk-list">${configRisks.map((item) => controlItemHtml({ section: "配置", ...item })).join("")}</div>`
      : `<div class="control-empty good">配置风险未触发</div>`;
    document.getElementById("controlConfig").innerHTML = `${configRows}${riskRows}`;
  }


  function renderControlIncidentFlow(snapshot) {
    const worst = snapshot.readiness.level;
    const flow = [
      { label: "比赛座位", href: snapshot.page ? snapshot.page.path : "/", value: `${snapshot.seatSummary.seats}/${snapshot.seatSummary.expectedSeats}` },
      { label: "拓扑", href: "/topology", value: snapshot.networkRead.domains.topology.source === "network-api" ? `${snapshot.edges.length} 边` : "不可用" },
      { label: "网络总览", href: "/infra", value: snapshot.networkRead.domains.devices.source === "network-api" && snapshot.networkRead.domains.isp.source === "network-api" ?
        (snapshot.targetSummary.offline.length ? `${snapshot.targetSummary.offline.length} 离线` : "正常") : "不可用" }
    ];
    document.getElementById("controlIncidentFlow").innerHTML = `
      <div class="flow-state ${worst}">
        <strong>${worst === "bad" ? "需要处理" : worst === "warn" ? "需要关注" : "可比赛"}</strong>
        <span>${snapshot.checks.filter((item) => item.level === "bad" || item.level === "warn").slice(0, 2).map((item) => item.label).join("、") || "关键路径正常"}</span>
      </div>
      <div class="flow-links">
        ${flow.map((item) => `
          <a href="${escapeHtml(item.href)}">
            <span>${escapeHtml(item.label)}</span>
            <strong>${escapeHtml(item.value)}</strong>
          </a>
        `).join("")}
      </div>
    `;
  }

  function renderControlLint() {
    const coreInput = document.getElementById("controlCoreConfig");
    const input = document.getElementById("controlSwitchConfig");
    const result = document.getElementById("controlLintResult");
    const coreText = coreInput ? coreInput.value : "";
    const distText = input ? input.value : "";
    if (!coreText.trim() && !distText.trim()) {
      result.innerHTML = `<div class="control-empty">${escapeHtml(tr("control.empty.waitSnippet", "等待配置片段"))}</div>`;
      return;
    }
    const issues = lintSwitchScene(coreText, distText);
    if (!issues.length) {
      result.innerHTML = `<div class="control-empty good">${escapeHtml(tr("control.empty.noRisk", "未发现明显风险"))}</div>`;
      return;
    }
    result.innerHTML = issues.slice(0, 24).map((item) => controlItemHtml({
      section: item.source || (item.line ? `L${item.line}` : "全局"),
      label: item.label,
      level: item.level,
      value: item.level.toUpperCase(),
      note: item.note
    })).join("");
  }

  async function collectControlSnapshot() {
    const { page, network } = controlPageAndNetwork();
    const expectedSeats = page ? (page.teams || []).length * page.teamSize : 0;
    const selector = page ? tournamentSelector(page, network) : 'role="player"';
    const [snapshot, networkRead, servicesRaw, runtimeStatus, platformConfig, versionInfo, incidents, dhcpSettings] = await Promise.all([
      fetchPlayerSnapshot(selector),
      readNetworkOverview(),
      prometheusInstant("up"),
      fetchRuntimeStatus(),
      fetchPlatformConfig(),
      fetchPlatformVersion(),
      fetchIncidents(),
      fetchDhcpSettings()
    ]);
    const topology = networkRead.domains.topology;
    const targets = apiControlTargets(networkRead.domains);
    const edges = topology.source === "network-api" ? topology.data.edges : [];
    const players = page
      ? snapshot.players.filter((player) => !page.teamSize || player.seat <= page.teamSize)
      : snapshot.players;
    const seatSummary = summarizePlayers(players, expectedSeats);
    const targetSummary = summarizeTargets(targets);
    const serviceSummary = summarizeServices(servicesRaw);
    const configRisks = buildConfigRisks(config, runtimeStatus);
    const topologyFindings = networkRead.domains.devices.source === "network-api"
      ? buildTopologyFindings(targets, edges, { topologyAvailable: topology.source === "network-api" }) : [];
    const checks = buildReadinessChecks({ seatSummary, targetSummary, serviceSummary, configRisks, topologyFindings,
      devicesAvailable: networkRead.domains.devices.source === "network-api", ispAvailable: networkRead.domains.isp.source === "network-api" });
    for (const [name, label] of [["devices", "设备"], ["topology", "拓扑"], ["isp", "ISP"]]) {
      if (networkRead.domains[name].state === "unavailable") {
        checks.push({ section: "网络", label: `${label}不可用`, level: "warn", value: "不可用", note: "等待 Network API 恢复" });
      }
    }
    const readiness = readinessScore(checks);
    return {
      mode: "monitor",
      page,
      network,
      players,
      seatSummary,
      targets,
      networkRead,
      targetSummary,
      edges,
      services: serviceSummary,
      runtimeStatus,
      platformConfig,
      versionInfo,
      dhcpSettings,
      incidents,
      configRisks,
      topologyFindings,
      checks,
      readiness
    };
  }

  function renderControlPanel(snapshot) {
    renderNetworkStatus("controlNetworkStatus", snapshot.networkRead);
    renderControlReadiness(snapshot.readiness, snapshot.checks);
    renderControlTopology(snapshot.targetSummary, snapshot.topologyFindings, snapshot.edges, snapshot.networkRead);
    renderControlConfig(snapshot);
    configEditor.render(snapshot.platformConfig, snapshot.dhcpSettings);
    renderControlIncidentFlow(snapshot);
    incidentRegistry.render(snapshot.incidents);
    deliveryPanel.render();
    lastControlReport = snapshot;
    lastDataSuccessAt = Date.now();
  }

  async function refreshControlPanel() {
    // While 应用配置 is restarting services, its own flow drives the UI and waits
    // for recovery -- don't let the periodic refresh fight it with failed fetches.
    if (configEditor.isApplyInProgress()) return;
    return controlRefreshLifecycle.execute(async (isCurrent) => {
      const authenticated = await authController.ensureAuthenticated();
      if (!isCurrent()) return { discarded: true };
      if (authenticated !== true) {
        return { authenticated: false, discarded: authenticated === null };
      }
      if (!lastControlReport) {
        ["controlReadinessMissing", "controlTopology", "controlConfig", "controlIncidentFlow", "controlIncidentList", "controlDelivery"].forEach((id) => {
          const element = document.getElementById(id);
          if (element) element.innerHTML = `<div class="control-empty">${escapeHtml(tr("app.loading", "加载中"))}</div>`;
        });
      }
      try {
        return { authenticated: true, snapshot: await collectControlSnapshot() };
      } catch (error) {
        if (isAuthError(error)) {
          authController.invalidate();
          await authController.ensureAuthenticated();
          if (!isCurrent()) return { discarded: true };
          return { authenticated: false };
        }
        throw error;
      }
    }, (result) => {
      if (result.discarded) return;
      if (!result.authenticated) {
        lastControlReport = null;
        return;
      }
      renderControlPanel(result.snapshot);
    }, (error) => {
      console.error("Control panel failed:", error);
      const missingHost = document.getElementById("controlReadinessMissing");
      if (missingHost) missingHost.innerHTML = `<div class="control-empty bad">${escapeHtml(tr("control.loadFailed", "控制台加载失败"))}</div>`;
    });
  }

  function setupControlPanel() {
    authController.bind();
    const refreshBtn = document.getElementById("controlRefresh");
    if (refreshBtn && !refreshBtn.dataset.bound) {
      refreshBtn.addEventListener("click", refreshControlPanel);
      refreshBtn.dataset.bound = "1";
    }
    const rescanBtn = document.getElementById("controlRescan");
    if (rescanBtn && !rescanBtn.dataset.bound) {
      rescanBtn.addEventListener("click", function () { triggerRescan(this); });
      rescanBtn.dataset.bound = "1";
    }
    ["controlSwitchConfig", "controlCoreConfig"].forEach((id) => {
      const lintInput = document.getElementById(id);
      if (lintInput && !lintInput.dataset.bound) {
        lintInput.addEventListener("input", renderControlLint);
        lintInput.dataset.bound = "1";
      }
    });
    configEditor.bind();
    incidentRegistry.bind();
    renderControlLint();
  }

  function renderNav() {
    const nav = document.getElementById("screenNav");
    if (!nav) return;
    nav.hidden = true;
    nav.innerHTML = "";
  }

  function renderHeader(page) {
    const isHome = page && page.id === "home";
    const meta = pageMeta(page);
    const title = isHome ? meta.title : titleText();
    const logoText = config.logoText || "";
    const brand = document.getElementById("brand");
    setText("screenTitle", title);
    setText("screenSubtitle", isHome ? meta.description || "" : config.subtitle || "");
    setText("logoText", logoText);
    setText("brandMark", logoText ? logoText.slice(0, 1).toUpperCase() : "");
    brand.hidden = !logoText;
    document.title = title;
  }

  function stopControlRefresh() {
    if (controlTimer) {
      window.clearInterval(controlTimer);
      controlTimer = null;
    }
    controlRefreshLifecycle.stop();
    authController.invalidate();
  }

  function invalidateControlRefresh() {
    controlRefreshLifecycle.invalidate();
    authController.invalidate();
  }

  function startControlRefresh() {
    stopControlRefresh();
    controlRefreshLifecycle.start();
    setupControlPanel();
    refreshControlPanel();
    controlTimer = window.setInterval(refreshControlPanel, 10000);
  }

  function setVisible(id, visible) {
    const element = document.getElementById(id);
    if (element) {
      element.hidden = !visible;
    }
  }

  function pageHref(path) {
    return i18n?.withLangParam?.(path) ?? path;
  }

  function syncPageLinks() {
    if (!i18n) return;
    for (const link of document.querySelectorAll("a[href^='/']")) {
      const href = link.getAttribute("href");
      const path = href.split(/[?#]/, 1)[0];
      if (pages.some((page) => page.path === path)) link.setAttribute("href", pageHref(href));
    }
  }

  function renderHomeCards() {
    const modeGrid = document.getElementById("modeGrid");
    modeGrid.innerHTML = pages
      .filter((page) => page.id !== "home")
      .map((page, index) => {
        const meta = pageMeta(page);
        return `
        <a class="mode-card ${page.kind ? "mode-card-match" : "mode-card-network"}" href="${pageHref(page.path)}">
          <span>${String(index + 1).padStart(2, "0")}</span>
          <strong>${escapeHtml(meta.label)}</strong>
          <em>${escapeHtml(meta.title)}</em>
          <b>${escapeHtml(meta.description || "")}</b>
        </a>
      `;
      }).join("");
    modeGrid.querySelectorAll("a").forEach((link) => {
      link.addEventListener("click", (event) => {
        if (event.defaultPrevented || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
        event.preventDefault();
        window.history.pushState({}, "", link.getAttribute("href"));
        renderPage();
      });
    });
  }

  function showHome() {
    const screen = document.querySelector(".screen");
    infraController.stop();
    tournamentPanel.stop();
    stopWirelessPanel();
    stopControlRefresh();
    dhcpPanel.stop();
    stopTopologyRefresh();
    screen.className = "screen home-mode";
    setVisible("homePanel", true);
    setVisible("panelGrid", false);
    setVisible("tournamentPanel", false);
    setVisible("evidencePanel", false);
    setVisible("wirelessPanel", false);
    setVisible("controlPanel", false);
    setVisible("dhcpPanel", false);
    setVisible("topologyPanel", false);
    renderHomeCards();
  }

  function showControl() {
    const screen = document.querySelector(".screen");
    infraController.stop();
    tournamentPanel.stop();
    stopWirelessPanel();
    dhcpPanel.stop();
    stopTopologyRefresh();
    screen.className = "screen control-mode";
    setVisible("homePanel", false);
    setVisible("panelGrid", false);
    setVisible("tournamentPanel", false);
    setVisible("evidencePanel", false);
    setVisible("wirelessPanel", false);
    setVisible("controlPanel", true);
    setVisible("dhcpPanel", false);
    setVisible("topologyPanel", false);
    startControlRefresh();
  }

  function showInfra() {
    const screen = document.querySelector(".screen");
    infraController.stop();
    tournamentPanel.stop();
    stopWirelessPanel();
    stopControlRefresh();
    dhcpPanel.stop();
    stopTopologyRefresh();
    screen.className = "screen infra-mode";
    setVisible("homePanel", false);
    setVisible("panelGrid", false);
    setVisible("tournamentPanel", false);
    setVisible("evidencePanel", false);
    setVisible("wirelessPanel", false);
    setVisible("controlPanel", false);
    setVisible("dhcpPanel", false);
    setVisible("topologyPanel", false);
    if (!overviewPanel) {
      const query = window.BSApi.prometheusSamples;
      const settings = window.BSPingModel.policy(config);
      const pingData = window.BSPingData.createPingData({ query, settings, inventoryMaxAge: 30, includeAp: false });
      const data = window.BSOverviewData.createOverviewData({
        pingData,
        query: (expr, range, signal) => query(expr, range, signal, { ifMibCounterNames: true }),
        autoDiscovery: ["1", "true", "yes", "on"].includes(String(config.ispAutoDiscovery || "").trim().toLowerCase()),
        configuredNames: window.BSApi.getConfiguredIspNames(),
        bandwidthConfig: config.ispMaxBandwidthMbps
      });
      const render = window.BSOverviewView.createOverviewView(document.getElementById("infraOverview"));
      overviewPanel = window.BSOverviewController.createOverviewController({ data, render, firewallPing: config.firewallPing });
    }
    overviewPanel.start();
  }

  function showTournament(page) {
    const screen = document.querySelector(".screen");
    stopWirelessPanel();
    stopControlRefresh();
    dhcpPanel.stop();
    stopTopologyRefresh();
    screen.className = `screen tournament-mode ${page.kind === "match" ? "match-mode" : "multi-team-mode"} ${page.id}`;
    infraController.enterTournamentMode();
    setVisible("homePanel", false);
    setVisible("panelGrid", true);
    setVisible("tournamentPanel", true);
    setVisible("evidencePanel", false);
    setVisible("wirelessPanel", false);
    setVisible("controlPanel", false);
    setVisible("dhcpPanel", false);
    setVisible("topologyPanel", false);
    document.getElementById("tournamentPanel").className = `tournament-panel ${page.kind === "match" ? "match-panel" : "multi-team-panel"} ${page.id}`;
    infraController.start();
    tournamentPanel.start(page);
  }

  function showHistoryPage(page, search) {
    const screen = document.querySelector(".screen");
    infraController.stop();
    tournamentPanel.stop();
    stopWirelessPanel();
    stopControlRefresh();
    dhcpPanel.stop();
    stopTopologyRefresh();
    screen.className = `screen ${page.id}-mode`;
    setVisible("homePanel", false);
    setVisible("panelGrid", false);
    setVisible("tournamentPanel", false);
    setVisible("evidencePanel", page.id === "evidence");
    setVisible("wirelessPanel", false);
    setVisible("controlPanel", false);
    setVisible("dhcpPanel", false);
    setVisible("topologyPanel", false);
    if (page.id === "ping") {
      if (!pingPanel) {
        const settings = window.BSPingModel.policy(config);
        const data = window.BSPingData.createPingData({ query: window.BSApi.prometheusSamples, settings, resolveDeviceNames: true });
        pingPanel = window.BSPingPanel.createPingPanel(document.getElementById("pingWorkspace"), data, settings);
      }
      pingPanel.start(new URLSearchParams(search));
    } else {
      evidencePanel.start();
    }
  }

  function showWireless(page) {
    const screen = document.querySelector(".screen");
    infraController.stop();
    tournamentPanel.stop();
    stopControlRefresh();
    dhcpPanel.stop();
    stopTopologyRefresh();
    screen.className = `screen wireless-mode ${page.id}-mode`;
    setVisible("homePanel", false);
    setVisible("panelGrid", false);
    setVisible("tournamentPanel", false);
    setVisible("evidencePanel", false);
    setVisible("wirelessPanel", true);
    setVisible("controlPanel", false);
    setVisible("dhcpPanel", false);
    setVisible("topologyPanel", false);
    wirelessPanel.start(page);
    apPlacementPanel.start();
  }

  // ---- Network topology ----

  let topologyTimer = null;
  const topologyTargetCache = createTopologyTargetCache();

  function stopTopologyRefresh() {
    if (topologyTimer) {
      window.clearInterval(topologyTimer);
      topologyTimer = null;
    }
    invalidateTopologyEdges();
    topologyPanel.clearDetail();
  }

  async function readTopologyNetwork(enrichment) {
    return loadNetworkDomains(networkSession, {
      devices: fetchNetworkDevices,
      topology: fetchNetworkTopology,
      isp: fetchNetworkIsp
    }, {
      devices: () => enrichment,
      topology: () => fetchTopologyEdges({ strict: true }),
      isp: fetchIspInventory
    });
  }

  async function refreshTopology() {
    if (!topologyPanel.isAvailable()) return;
    const seq = topologyLifecycle.begin();
    try {
      const enrichmentRequest = fetchTopologyTargets();
      const enrichmentResult = enrichmentRequest.then(
        (targets) => ({ targets, failed: false }),
        (error) => ({ error, failed: true })
      );
      const apRequest = topologyPanel.isApVisible()
        ? Promise.all([wirelessPanel.fetchApStatus({ topology: true }), fetchApAttachments()])
          .then(([aps, artifact]) => ({ aps, artifact })).catch(() => null)
        : Promise.resolve(null);
      const [networkRead, probeResult, seenItems, apData] = await Promise.all([
        readTopologyNetwork(enrichmentRequest),
        enrichmentResult,
        prometheusInstant(activeInfraPingQuery()).catch(() => []),
        apRequest
      ]);
      if (!topologyLifecycle.isCurrent(seq)) return;
      if (networkRead.authExpired) {
        invalidateTopologyEdges();
        topologyPanel.clearDetail();
        renderSignatures.delete("topology");
        topologyPanel.showError({ i18nKey: "topo.error.unavailable", message: tr("topo.error.unavailable", "拓扑数据暂不可用") });
        renderNetworkStatus("topologyNetworkStatus", { domains: { topology: { state: "unavailable" } } });
        return;
      }
      if (probeResult.failed) console.warn("Topology target probe unavailable; retaining known structure", probeResult.error);
      const enrichment = probeResult.failed
        ? topologyTargetCache.recover()
        : topologyTargetCache.remember(probeResult.targets);
      const topologyDomain = networkRead.domains.topology;
      if (!networkRead.authenticated) topologyLifecycle.clearEdges();
      const edges = networkRead.authenticated ? topologyLifecycle.readEdges(topologyDomain) : (topologyDomain.data || []);
      if (edges === null) {
        const err = new Error(tr("topo.error.unavailable", "拓扑数据暂不可用"));
        err.i18nKey = "topo.error.unavailable";
        throw err;
      }
      // 与网络总览一致：隐藏从没上线过的设备（按 instance 名匹配 seen-up 集合）。
      const seenUp = activeSeriesNames(seenItems);
      const targets = topologyNetworkTargets({ ...networkRead.domains, authenticated: networkRead.authenticated }, enrichment, seenUp);
      const { layout, width } = topologyPanel.prepare(targets, edges, apData);
      if (shouldRender("topology", topologySignature(layout, width, edges))) {
        topologyPanel.render({ layout, width });
      } else {
        // Same structure and status levels: refresh only the latency readouts
        // in place, keeping the pan/zoom view and skipping the SVG rebuild.
        topologyPanel.updateLatency(layout.nodes);
      }
      topologyPanel.updateStatus(edges);
      renderNetworkStatus("topologyNetworkStatus", topologyReadStatus(networkRead, probeResult.failed));
      if (!probeResult.failed) lastDataSuccessAt = Date.now();
    } catch (error) {
      if (!topologyLifecycle.isCurrent(seq)) return;
      // The error message replaces the SVG, so the next success must rebuild
      // even when the data signature is unchanged.
      renderSignatures.delete("topology");
      console.error("Topology fetch failed:", error);
      if (error && error.i18nKey) {
        topologyPanel.showError(error);
      } else {
        topologyPanel.showError(error.message || "");
      }
      renderNetworkStatus("topologyNetworkStatus", { domains: { topology: { state: "unavailable" } } });
    }
  }

  // Skip the SVG rebuild when nothing the layout depends on changed: node set,
  // kinds, names, status levels, the LLDP edge list and the canvas width. Raw
  // latency is excluded on purpose -- it jitters every sample and is patched
  // into the existing DOM through the panel's incremental update instead.
  function topologySignature(layout, width, edges) {
    const nodesSig = layout.nodes.map((node) => `${node.kind}|${node.ip || ""}|${node.name}|${node.level}|${node.kind === "ap" ? `${node.model}|${node.clients}|${node.parentIp}|${node.parentIfindex}|${node.switchPort}|${node.vlan}` : ""}`).join("#");
    const edgesSig = (edges || []).map((edge) => [
      edge.from_ip, edge.from_port, (edge.from_member_ports || []).join(","), edge.from_aggregate_port,
      edge.to_ip, edge.to_port, (edge.to_member_ports || []).join(","), edge.to_aggregate_port,
      edge.edge_type === "server_attachment" || edge.source === "fdb" ? "attachment" : "",
      edge.stale === true ? "stale" : "live"
    ].join("|")).join("#");
    return `${width}@${nodesSig}@@${edgesSig}`;
  }

  function startTopologyRefresh() {
    stopTopologyRefresh();
    refreshTopology();
    topologyTimer = window.setInterval(refreshTopology, 10000);
  }

  function showTopology() {
    const screen = document.querySelector(".screen");
    infraController.stop();
    tournamentPanel.stop();
    stopWirelessPanel();
    stopControlRefresh();
    dhcpPanel.stop();
    screen.className = "screen topology-mode";
    setVisible("homePanel", false);
    setVisible("panelGrid", false);
    setVisible("tournamentPanel", false);
    setVisible("evidencePanel", false);
    setVisible("wirelessPanel", false);
    setVisible("controlPanel", false);
    setVisible("dhcpPanel", false);
    setVisible("topologyPanel", true);
    topologyPanel.clearDetail();
    topologyPanel.resetView();
    startTopologyRefresh();
  }

  function showDhcp() {
    const screen = document.querySelector(".screen");
    infraController.stop();
    tournamentPanel.stop();
    stopWirelessPanel();
    stopControlRefresh();
    stopTopologyRefresh();
    screen.className = "screen dhcp-mode";
    setVisible("homePanel", false);
    setVisible("panelGrid", false);
    setVisible("tournamentPanel", false);
    setVisible("evidencePanel", false);
    setVisible("wirelessPanel", false);
    setVisible("controlPanel", false);
    setVisible("dhcpPanel", true);
    setVisible("topologyPanel", false);
    dhcpPanel.start();
  }

  let pingPanel = null;
  let overviewPanel = null;

  function renderPage() {
    const page = pageFromPath();
    renderHeader(page);
    renderNav(page);
    syncPageLinks();
    const searchForRoute = i18n && typeof i18n.stripLangParam === "function"
      ? i18n.stripLangParam(window.location.search)
      : window.location.search;
    const routeKey = `${page.id}${searchForRoute}`;
    if (routeKey === activeRoute) return;
    activePageId = page.id;
    activeRoute = routeKey;
    if (page.id !== "evidence") evidencePanel.stop();
    if (page.id !== "ping") pingPanel?.stop();
    if (page.id !== "infra") overviewPanel?.stop();
    setVisible("pingWorkspace", page.id === "ping");
    setVisible("infraOverview", page.id === "infra");
    // SPA route changes otherwise preserve the long mobile home page's scroll
    // offset and can open a dashboard halfway down its content.
    window.scrollTo({ top: 0, left: 0, behavior: "auto" });
    if (page.id === "home") {
      showHome();
    } else if (page.id === "control") {
      showControl();
    } else if (page.id === "dhcp") {
      showDhcp();
    } else if (page.id === "evidence" || page.id === "ping") {
      showHistoryPage(page, searchForRoute);
    } else if (page.id === "topology") {
      showTopology();
    } else if (page.id === "wireless") {
      showWireless(page);
    } else if (page.kind) {
      showTournament(page);
    } else {
      showInfra();
    }
  }

  function anyRefreshActive() {
    return Boolean(infraController.hasScheduledRefresh() || tournamentPanel.hasScheduledRefresh() || wirelessPanel.hasScheduledRefresh() || controlTimer || dhcpPanel.hasScheduledRefresh() || topologyTimer);
  }

  // Warn when the active page's polling loop hasn't produced fresh data for a
  // while (network stall, Prometheus down, or a frozen refresh loop), so a
  // stale screen is never mistaken for live data.
  function updateFreshness() {
    const badge = document.getElementById("dataFreshness");
    if (!badge) return;
    const staleAfter = activePageId === "dhcp" ? 90000 : DATA_STALE_AFTER_MS;
    const stale = anyRefreshActive() && lastDataSuccessAt > 0 && (Date.now() - lastDataSuccessAt) > staleAfter;
    if (!stale) {
      badge.hidden = true;
      return;
    }
    const fmt = i18n && typeof i18n.fmt === "function" ? i18n.fmt() : null;
    const since = fmt
      ? fmt.timeSec.format(new Date(lastDataSuccessAt))
      : new Date(lastDataSuccessAt).toLocaleTimeString("zh-CN", { hour12: false });
    badge.textContent = tr("app.staleBanner", "⚠ 数据可能过期 · 上次更新 {time}", { time: since });
    badge.hidden = false;
  }

  // Intl.DateTimeFormat construction is comparatively heavy; build the clock
  // formatters once instead of twice a second.
  const clockDateFormat = new Intl.DateTimeFormat("zh-CN", {
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
    weekday: "short"
  });
  const clockTimeFormat = new Intl.DateTimeFormat("zh-CN", {
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false
  });

  function tick() {
    try {
      const now = new Date();
      const fmt = i18n && typeof i18n.fmt === "function" ? i18n.fmt() : null;
      setText("dateText", (fmt ? fmt.clockDate : clockDateFormat).format(now));
      setText("timeText", (fmt ? fmt.clockTime : clockTimeFormat).format(now));
      updateFreshness();
    } catch (e) {
      // ignore — will retry next second
    }
  }

  if (i18n && typeof i18n.onChange === "function") {
    i18n.onChange(() => {
      const current = activePage();
      renderHeader(current);
      syncPageLinks();
      tick();
      if (activePageId === "home") {
        renderHomeCards();
      } else if (activePageId === "infra") {
        overviewPanel?.redraw();
      } else if (activePageId === "ping") {
        pingPanel?.redraw();
      } else if (activePageId === "topology") {
        topologyPanel.redraw();
        if (lastNetworkStatusById.has("topologyNetworkStatus")) {
          renderNetworkStatus("topologyNetworkStatus", lastNetworkStatusById.get("topologyNetworkStatus"));
        }
      } else if (activePageId === "wireless") {
        wirelessPanel.redraw();
        apPlacementPanel.redraw();
      } else if (activePageId === "evidence") {
        evidencePanel.redraw();
      } else if (activePageId === "dhcp") {
        dhcpPanel.redraw();
      } else if (activePageId === "control") {
        renderControlLint();
        if (lastNetworkStatusById.has("controlNetworkStatus")) {
          renderNetworkStatus("controlNetworkStatus", lastNetworkStatusById.get("controlNetworkStatus"));
        }
        if (lastControlReport) {
          renderControlReadiness(lastControlReport.readiness, lastControlReport.checks);
        }
      } else if (current && current.kind) {
        infraController.redraw();
        tournamentPanel.redraw();
      }
    });
  }

  renderPage();
  tick();
  window.setInterval(tick, 1000);
  window.addEventListener("popstate", () => {
    if (i18n) {
      const locale = i18n.localeFromSearch(window.location.search) || i18n.DEFAULT_LOCALE;
      if (locale !== i18n.getLocale()) i18n.setLocale(locale, { persist: false, syncUrl: false });
    }
    renderPage();
  });
  window.addEventListener("pagehide", () => overviewPanel?.stop());
  window.addEventListener("pageshow", (event) => {
    if (event.persisted && activePageId === "infra") overviewPanel?.start();
  });
  // Charts are sized from the container, so a resize must force a full repaint
  // even when the underlying data is unchanged. Repaint right after the drag
  // settles instead of waiting for the next 5s tick -- the range cache makes
  // the extra refresh nearly free.
  let resizeRepaintTimer = null;
  window.addEventListener("resize", () => {
    renderSignatures.clear();
    if (resizeRepaintTimer) window.clearTimeout(resizeRepaintTimer);
    resizeRepaintTimer = window.setTimeout(() => {
      resizeRepaintTimer = null;
      infraController.refreshForResize();
      if (tournamentPanel.hasScheduledRefresh()) {
        const current = activePage();
        if (current && current.kind) tournamentPanel.refresh(current);
      }
      if (topologyTimer) refreshTopology();
    }, 200);
  });
})();
