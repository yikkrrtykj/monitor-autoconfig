const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");

const root = path.resolve(__dirname, "../bigscreen");
const BSI18n = require(path.join(root, "i18n.js"));
const utils = require(path.join(root, "utils.js"));
const players = require(path.join(root, "players.js"));
const networkRead = require(path.join(root, "network-read.js"));
const topology = require(path.join(root, "topology.js"));
const portPanel = require(path.join(root, "charts/port-panel.js"));
const apPlacement = require(path.join(root, "ap-placement.js"));
const pingHistory = require(path.join(root, "ping/history.js"));
const pingData = require(path.join(root, "ping/data.js"));
const trafficBc = require(path.join(root, "infra/traffic-bc.js"));
const ispChart = require(path.join(root, "charts/isp-chart.js"));
const evidenceChart = require(path.join(root, "charts/evidence-chart.js"));

// 1. Unified dictionary key parity & parameter placeholder parity
{
  const zhKeys = Object.keys(BSI18n.MESSAGES["zh-CN"]).sort();
  const enKeys = Object.keys(BSI18n.MESSAGES.en).sort();
  assert.deepEqual(enKeys, zhKeys, "zh-CN and en dictionaries must have identical key sets");
  assert.ok(zhKeys.length >= 400, "dictionary should cover P0/P1 UI strings");

  const placeholderRe = /\{([a-zA-Z0-9_]+)\}/g;
  const extractParams = (str) => [...String(str).matchAll(placeholderRe)].map((m) => m[1]).sort();
  for (const key of zhKeys) {
    const zhVal = BSI18n.MESSAGES["zh-CN"][key];
    const enVal = BSI18n.MESSAGES.en[key];
    assert.equal(typeof zhVal, "string", `zh-CN[${key}] must be string`);
    assert.equal(typeof enVal, "string", `en[${key}] must be string`);
    assert.ok(zhVal.length > 0, `zh-CN[${key}] must be non-empty`);
    assert.ok(enVal.length > 0, `en[${key}] must be non-empty`);
    assert.deepEqual(extractParams(enVal), extractParams(zhVal), `placeholder mismatch for key: ${key}`);
  }
}

// 2. Mandatory professional network terminology
{
  const zh = BSI18n.MESSAGES["zh-CN"];
  const en = BSI18n.MESSAGES.en;
  assert.equal(zh["infra.title"], "网络总览");
  assert.equal(en["infra.title"], "Network Overview");
  assert.ok(zh["infra.vlanTitle"].includes("业务 VLAN"));
  assert.ok(en["infra.vlanTitle"].includes("Business VLAN"));
  assert.ok(en["infra.obTitle"].includes("Remote OB Tunnel"));
  assert.equal(en["ping.legend.loss"], "Packet Loss");
  assert.ok(en["panel.lossHeatmap"].includes("Packet Loss"));
  assert.equal(zh["topo.detail.latency"], "延迟");
  assert.equal(en["topo.detail.latency"], "Latency");
  assert.ok(en["infra.infraTargetsLabel"].includes("Devices Online"));
  assert.equal(en["port.field.oper"], "Interface Status");
  assert.equal(zh["infra.gatewayTitle"], "网关状态");
  assert.equal(en["infra.gatewayTitle"], "Gateway Status");
  assert.equal(zh["app.stale"], "数据过期");
  assert.equal(en["app.stale"], "Stale");
  assert.equal(zh["app.unconfigured"], "未配置");
  assert.equal(en["app.unconfigured"], "Unconfigured");
  assert.equal(zh["app.unknown"], "未知");
  assert.equal(en["app.unknown"], "Unknown");
}

// 3. Every data-i18n* attribute in index.html exists in both dictionaries & zero external CDN
{
  const html = fs.readFileSync(path.join(root, "index.html"), "utf8");
  const attrRe = /data-i18n(?:-[a-z-]+)?="([^"]+)"/g;
  const usedKeys = [...html.matchAll(attrRe)].map((m) => m[1]);
  assert.ok(usedKeys.length > 100, "index.html should declare declarative data-i18n keys");
  for (const key of usedKeys) {
    assert.ok(Object.hasOwn(BSI18n.MESSAGES["zh-CN"], key), `missing zh-CN key referenced in index.html: ${key}`);
    assert.ok(Object.hasOwn(BSI18n.MESSAGES.en, key), `missing en key referenced in index.html: ${key}`);
  }
  assert.ok(!/https?:\/\//i.test(html), "index.html must not add external HTTP/HTTPS CDN dependencies");
  assert.ok(html.includes('./i18n.js?v=20261201i18n'), "index.html must load versioned i18n.js");
  assert.ok(html.indexOf('./i18n.js?v=20261201i18n') < html.indexOf('./utils.js?v=20261201i18n'),
    "i18n.js must load before utils.js and app modules");
}

// 4. Locale normalization, default zh-CN, deep link ?lang=en, independent storage isolation
function makeMemoryStorage() {
  const map = new Map();
  return {
    getItem(k) { return map.has(k) ? map.get(k) : null; },
    setItem(k, v) { map.set(k, String(v)); },
    removeItem(k) { map.delete(k); }
  };
}

{
  assert.equal(BSI18n.normalizeLocale("en"), "en");
  assert.equal(BSI18n.normalizeLocale("EN-US"), "en");
  assert.equal(BSI18n.normalizeLocale("zh"), "zh-CN");
  assert.equal(BSI18n.normalizeLocale("zh-CN"), "zh-CN");
  assert.equal(BSI18n.normalizeLocale("fr-FR"), null);
  assert.equal(BSI18n.normalizeLocale(""), null);

  assert.equal(BSI18n.localeFromSearch("?lang=en"), "en");
  assert.equal(BSI18n.localeFromSearch("?target=abc&lang=EN"), "en");
  assert.equal(BSI18n.localeFromSearch("?lang=zh"), "zh-CN");
  assert.equal(BSI18n.localeFromSearch("?lang=invalid"), null);

  // Strip lang param without disturbing route/query parameters
  assert.equal(BSI18n.stripLangParam("?lang=en"), "");
  assert.equal(BSI18n.stripLangParam("?lang=en&at=1700000000"), "?at=1700000000");
  assert.equal(BSI18n.stripLangParam("?target=foo&lang=zh-CN&span=5m"), "?target=foo&span=5m");
  assert.equal(BSI18n.stripLangParam(""), "");

  // Default remains zh-CN even with empty storage
  const storageA = makeMemoryStorage();
  const storageB = makeMemoryStorage();
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "" }, storage: storageA }), "zh-CN");

  // ?lang=en overrides and persists to storageA only; storageB remains unaffected
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "?lang=en" }, storage: storageA }), "en");
  assert.equal(storageA.getItem(BSI18n.STORAGE_KEY), "en");
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "" }, storage: storageA }), "en", "refresh without query keeps persisted English");
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "" }, storage: storageB }), "zh-CN", "other browser storage stays Chinese");

  // Invalid query param falls back to stored preference or zh-CN
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "?lang=jp" }, storage: storageA }), "en");
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "?lang=jp" }, storage: storageB }), "zh-CN");
}

// 5. Live declarative applyDom + onChange listener + shared modules switch cleanly & preserve raw data
{
  function makeEl(attrs = {}, textContent = "") {
    const map = new Map(Object.entries(attrs));
    return {
      textContent,
      getAttribute(k) { return map.has(k) ? map.get(k) : null; },
      setAttribute(k, v) { map.set(k, String(v)); },
      dataset: Object.fromEntries(
        Object.entries(attrs)
          .filter(([k]) => k.startsWith("data-"))
          .map(([k, v]) => [k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase()), v])
      ),
      classList: {
        set: new Set(),
        toggle(cls, force) { if (force) this.set.add(cls); else this.set.delete(cls); }
      }
    };
  }

  const titleEl = makeEl({ "data-i18n": "infra.title" }, "网络总览");
  const rawDeviceEl = makeEl({}, "CORE-SW-01 · 10.70.0.1 · Gi1/0/48 · VLAN 100");
  const inputEl = makeEl({ "data-i18n-placeholder": "ping.searchPlaceholder", placeholder: "名称或 IP" });
  const btnEl = makeEl({ "data-i18n-title": "dhcp.refreshPoolsTitle", title: "old" });
  const navEl = makeEl({ "data-i18n-aria-label": "app.navAria", "aria-label": "页面导航" });
  const optGroupEl = makeEl({ "data-i18n-label": "ping.cat.lanGroup", label: "内网" });
  const zhBtn = makeEl({ "data-lang": "zh-CN" }, "中文");
  const enBtn = makeEl({ "data-lang": "en" }, "EN");

  const fakeDoc = {
    nodeType: 9,
    documentElement: { lang: "zh-CN" },
    getElementById(id) {
      if (id === "langSwitch") {
        return {
          querySelectorAll(sel) {
            return sel === "[data-lang]" ? [zhBtn, enBtn] : [];
          }
        };
      }
      return null;
    },
    querySelectorAll(sel) {
      if (sel === "[data-i18n]") return [titleEl];
      if (sel === "[data-i18n-placeholder]") return [inputEl];
      if (sel === "[data-i18n-title]") return [btnEl];
      if (sel === "[data-i18n-aria-label]") return [navEl];
      if (sel === "[data-i18n-label]") return [optGroupEl];
      return [];
    }
  };

  globalThis.BSI18n = BSI18n;
  const changes = [];
  const off = BSI18n.onChange((loc) => changes.push(loc));

  BSI18n.setLocale("en", { persist: false, syncUrl: false, document: fakeDoc });
  assert.equal(BSI18n.getLocale(), "en");
  assert.equal(fakeDoc.documentElement.lang, "en");
  assert.equal(titleEl.textContent, "Network Overview");
  assert.equal(inputEl.getAttribute("placeholder"), "Name or IP");
  assert.ok(btnEl.getAttribute("title").includes("Refresh pool capacity"));
  assert.equal(navEl.getAttribute("aria-label"), "Page Navigation");
  assert.equal(optGroupEl.getAttribute("label"), "LAN");
  assert.equal(rawDeviceEl.textContent, "CORE-SW-01 · 10.70.0.1 · Gi1/0/48 · VLAN 100",
    "raw device/interface/IP/VLAN nodes must never be altered");
  assert.equal(enBtn.getAttribute("aria-pressed"), "true");
  assert.equal(zhBtn.getAttribute("aria-pressed"), "false");
  assert.deepEqual(changes, ["en"]);

  // All locale formatters exist and work cleanly
  for (const key of ["clockDate", "clockTime", "timeSec", "timeOnly", "shortDateTime", "timelineLocal", "timelinePrecise", "subMs", "ms"]) {
    assert.equal(typeof BSI18n.fmt()[key]?.format, "function", `missing formatter: ${key}`);
  }
  assert.ok(BSI18n.fmt().timeSec.format(new Date(1700000000000)).includes(":"));

  // Shared modules reflect English immediately
  assert.equal(utils.networkLabel("wired"), "Wired");
  assert.equal(utils.networkLabel("wireless"), "Wireless");
  assert.deepEqual(utils.formatUptime(90060), { value: "1.04", unit: "d" });
  assert.equal(players.playerStatusText({ success: false }), "Offline");
  assert.equal(players.playerStatusText({ success: true, latency: 0.012 }), "Normal");
  assert.equal(topology.topologyNodeKindLabel("firewall"), "Firewall");
  assert.equal(topology.topologyNodeKindLabel("core"), "Core");
  assert.equal(portPanel.portState({ adminState: "up", operState: "up" }).label, "Up");
  assert.equal(portPanel.portState({ adminState: "up", operState: "down" }).label, "Link Down");
  assert.equal(apPlacement.formatAge(125), "2 m 5 s");
  assert.equal(pingHistory.sampleStatus({ scrape: 1, success: 0 }), "Packet Loss (DOWN)");
  assert.equal(pingData.queryError({ name: "TimeoutError" }), "Query timed out");
  assert.deepEqual(networkRead.networkIssueNotice({ devices: { state: "stale" } }), { state: "stale", text: "Devices Stale" });

  // ISP chart localizes download/upload display labels without mutating source
  let renderedIsp = null;
  const renderIsp = ispChart.createIspChartRenderer({
    renderLineChart: (id, series) => { renderedIsp = { id, series }; },
    formatBits: utils.formatBits,
    ispChartMaxBps: () => 1e9
  });
  const srcDown = { name: "下载", role: "download", values: [{ t: 100, v: 10 }] };
  const srcUp = { name: "上传", role: "upload", values: [{ t: 100, v: 5 }] };
  renderIsp({ containerId: "isp", result: { name: "ISP1", download: srcDown, upload: srcUp } });
  assert.equal(renderedIsp.series[0].name, "Download");
  assert.equal(renderedIsp.series[1].name, "Upload");
  assert.equal(srcDown.name, "下载", "source series object must not be mutated");

  // Evidence chart renders English verdict & KPIs
  const summaryNode = { innerHTML: "" };
  const renderEvidence = evidenceChart.createEvidenceChartRenderer({
    document: { getElementById: () => summaryNode },
    renderLineChart: () => {},
    formatPingText: utils.formatPingText,
    estimateStepSeconds: () => 1,
    average: utils.average,
    escapeHtml: utils.escapeHtml
  });
  renderEvidence({
    summaryContainerId: "s",
    latencyContainerId: "l",
    successContainerId: "u",
    context: { label: "Team 1 S1 · 10.70.1.11" },
    latencySeries: [{ values: [{ t: 1, v: 0.004 }] }],
    successSeries: [{ values: [{ t: 1, v: 1 }] }]
  });
  assert.ok(summaryNode.innerHTML.includes("No obvious network anomaly"));
  assert.ok(summaryNode.innerHTML.includes("Avg Latency"));
  assert.ok(summaryNode.innerHTML.includes("10.70.1.11"));

  // Traffic B/C renders Remote OB Tunnel and Business VLAN notes in English & preserves raw names
  const obHtml = trafficBc.render({
    state: "ready",
    max_age_seconds: 120,
    items: [{
      name: "OB-Tunnel-01",
      interface: "tunnel1",
      interface_status: "up",
      interface_sample_at: 1000,
      traffic_validity: "VALID",
      configured_isp: "ISP-1",
      rx: { bps: 1e6, sample_at: 1000, points: [] },
      tx: { bps: 2e6, sample_at: 1000, points: [] }
    }]
  }, "ready", "remote_ob", 1010);
  assert.ok(obHtml.includes("Continuous counters"));
  assert.ok(obHtml.includes("Configured ISP: ISP-1"));
  assert.ok(obHtml.includes("OB-Tunnel-01"));
  assert.ok(obHtml.includes("tunnel1"));

  const vlanHtml = trafficBc.render({ state: "unconfigured" }, "ready", "business_vlans", 1010);
  assert.ok(vlanHtml.includes("Unconfigured"));

  // Switch back to zh-CN restores exact original Chinese behavior
  BSI18n.setLocale("zh-CN", { persist: false, syncUrl: false, document: fakeDoc });
  assert.equal(BSI18n.getLocale(), "zh-CN");
  assert.equal(titleEl.textContent, "网络总览");
  assert.equal(utils.networkLabel("wired"), "有线");
  assert.equal(players.playerStatusText({ success: false }), "离线");
  assert.equal(topology.topologyNodeKindLabel("firewall"), "防火墙");
  assert.equal(portPanel.portState({ adminState: "up", operState: "up" }).label, "在线");
  assert.equal(apPlacement.formatAge(125), "2 分 5 秒");
  assert.equal(pingHistory.sampleStatus({ scrape: 1, success: 0 }), "ICMP 丢包（DOWN）");
  assert.deepEqual(changes, ["en", "zh-CN"]);

  off();
  delete globalThis.BSI18n;
}

console.log("bigscreen i18n unit & module integration tests passed");
