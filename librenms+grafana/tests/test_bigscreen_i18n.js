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

// 6. Static source audit: every literal i18n key, enum group, and fmt.* formatter referenced across bigscreen/ must exist
{
  function walkJs(dir, out = []) {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const full = path.join(dir, entry.name);
      if (entry.isDirectory()) walkJs(full, out);
      else if (entry.isFile() && entry.name.endsWith(".js") && entry.name !== "i18n.js") out.push(full);
    }
    return out;
  }

  const jsFiles = walkJs(root);
  assert.ok(jsFiles.length >= 25, "should scan all bigscreen JS files");

  const keyCallRe = /\b(?:tr|makeI18nError|i18n\.t|BSI18n\.t)\(\s*["']([a-zA-Z0-9_.-]+)["']/g;
  const i18nKeyPropRe = /\bi18nKey\s*:\s*["']([a-zA-Z0-9_.-]+)["']/g;
  const enumCallRe = /\b(?:trEnum|translateEnum)\(\s*["']([a-zA-Z0-9_]+)["']/g;
  const fmtDotRe = /(?:\bfmt\(\)|[^a-zA-Z0-9_.]fmt)\.([a-zA-Z0-9_]+)/g;
  const fmtAllowedKeys = new Set(Object.keys(BSI18n.fmt()));
  // Also confirm both locales expose the exact same formatter keys with .format functions
  BSI18n.setLocale("en", { persist: false, syncUrl: false, document: null });
  const enFmtKeys = Object.keys(BSI18n.fmt()).sort();
  BSI18n.setLocale("zh-CN", { persist: false, syncUrl: false, document: null });
  const zhFmtKeys = Object.keys(BSI18n.fmt()).sort();
  assert.deepEqual(enFmtKeys, zhFmtKeys, "zh-CN and en formatters must expose identical keys");

  let checkedKeys = 0;
  let checkedEnums = 0;
  let checkedFmts = 0;

  for (const file of jsFiles) {
    const rel = path.relative(root, file);
    const src = fs.readFileSync(file, "utf8");
    for (const re of [keyCallRe, i18nKeyPropRe]) {
      for (const m of src.matchAll(re)) {
        const key = m[1];
        checkedKeys += 1;
        assert.ok(Object.hasOwn(BSI18n.MESSAGES["zh-CN"], key), `missing zh-CN key "${key}" referenced in ${rel}`);
        assert.ok(Object.hasOwn(BSI18n.MESSAGES.en, key), `missing en key "${key}" referenced in ${rel}`);
      }
    }
    for (const m of src.matchAll(enumCallRe)) {
      const group = m[1];
      checkedEnums += 1;
      assert.ok(Object.hasOwn(BSI18n.ENUM_KEY_MAPS, group), `unknown ENUM_KEY_MAPS group "${group}" referenced in ${rel}`);
    }
    for (const m of src.matchAll(fmtDotRe)) {
      const prop = m[1];
      if (prop === "format") continue;
      checkedFmts += 1;
      assert.ok(fmtAllowedKeys.has(prop), `unknown BSI18n.fmt().${prop} referenced in ${rel}`);
      assert.equal(typeof BSI18n.fmt()[prop].format, "function", `BSI18n.fmt().${prop}.format must be a function`);
    }
  }
  assert.ok(checkedKeys >= 300, `expected >= 300 static i18n key references, found ${checkedKeys}`);
  assert.ok(checkedEnums >= 10, `expected >= 10 static trEnum references, found ${checkedEnums}`);
  assert.ok(checkedFmts >= 8, `expected >= 8 static fmt.* references, found ${checkedFmts}`);

  // All 8 overview-model.js WAN reasons must be mapped in ENUM_KEY_MAPS.wanReason
  for (const wanReason of [
    "抓取失败、缺样或数据过期",
    "速率样本不足、重复或计数异常",
    "接口身份重复",
    "接口元数据冲突",
    "接口身份未核实",
    "WAN 数据源不可用",
    "数据过期",
    "监控查询失败"
  ]) {
    assert.ok(Object.hasOwn(BSI18n.ENUM_KEY_MAPS.wanReason, wanReason), `missing wanReason mapping: ${wanReason}`);
  }
}

// 7. Zero-fetch ZH -> EN -> ZH re-translation for cached synthetic names & structured API errors
{
  globalThis.BSI18n = BSI18n;
  BSI18n.setLocale("zh-CN", { persist: false, syncUrl: false, document: null });

  // Cached synthetic firewall member fallback stays canonical in data layer and translates at render time
  assert.equal(BSI18n.formatFallbackName("防火墙成员1"), "防火墙成员1");
  assert.equal(BSI18n.formatFallbackName("CORE-SW-01"), "CORE-SW-01");
  assert.equal(BSI18n.formatFallbackName("核心防火墙"), "核心防火墙");

  // Structured Error created while locale was zh-CN must re-translate cleanly in en without re-fetching
  const cache = networkRead.createTopologyTargetCache();
  let topoErr = null;
  try { cache.recover(); } catch (err) { topoErr = err; }
  assert.ok(topoErr && topoErr.i18nKey === "topo.error.unavailable");
  assert.equal(BSI18n.formatError(topoErr), "拓扑数据暂不可用");

  const httpErr = Object.assign(new Error("服务请求失败（HTTP 502）"), {
    i18nKey: "api.serviceFailed",
    i18nParams: { status: 502 }
  });
  const rawBackendErr = new Error("Telnet auth failed on 192.0.2.1");

  BSI18n.setLocale("en", { persist: false, syncUrl: false, document: null });
  assert.equal(BSI18n.formatFallbackName("防火墙成员1"), "Firewall Member 1");
  assert.equal(BSI18n.formatFallbackName("CORE-SW-01"), "CORE-SW-01", "real device names must never be altered");
  assert.equal(BSI18n.formatFallbackName("核心防火墙"), "核心防火墙", "custom operator names must never be altered");
  assert.equal(BSI18n.formatError(topoErr), "Topology data unavailable");
  assert.equal(BSI18n.formatError(httpErr), "Service request failed (HTTP 502)");
  assert.equal(BSI18n.formatError(rawBackendErr), "Telnet auth failed on 192.0.2.1", "raw backend errors must pass through untouched");

  // Switch back to zh-CN
  BSI18n.setLocale("zh-CN", { persist: false, syncUrl: false, document: null });
  assert.equal(BSI18n.formatFallbackName("防火墙成员1"), "防火墙成员1");
  assert.equal(BSI18n.formatError(topoErr), "拓扑数据暂不可用");
  assert.equal(BSI18n.formatError(httpErr), "服务请求失败（HTTP 502）");
  delete globalThis.BSI18n;
}

// 8. localStorage exception safety & ?lang=en URL sharing / clean removal on zh-CN switch
{
  const brokenStorage = {
    getItem() { throw new Error("SecurityError: storage disabled"); },
    setItem() { throw new Error("QuotaExceededError: storage disabled"); }
  };
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "" }, storage: brokenStorage }), "zh-CN");
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "?lang=en" }, storage: brokenStorage }), "en");

  let replacedUrl = null;
  const fakeHistory = {
    state: null,
    replaceState(_state, _title, url) { replacedUrl = url; }
  };
  BSI18n.setLocale("en", {
    storage: brokenStorage,
    document: null,
    location: { pathname: "/infra", search: "?lang=en", hash: "" },
    history: fakeHistory
  });
  assert.equal(BSI18n.getLocale(), "en");
  assert.equal(BSI18n.withLangParam("/ping", { search: "?lang=en" }), "/ping?lang=en");
  assert.equal(BSI18n.withLangParam("/latency?team=1#top", { search: "?lang=en" }), "/latency?team=1&lang=en#top");
  assert.equal(BSI18n.withLangParam("/ping", { search: "" }), "/ping", "non-query sessions keep clean URLs");

  // Manually switching back to zh-CN removes ?lang=en cleanly from address bar
  BSI18n.setLocale("zh-CN", {
    storage: brokenStorage,
    document: null,
    location: { pathname: "/infra", search: "?lang=en&tab=wan", hash: "#top" },
    history: fakeHistory
  });
  assert.equal(replacedUrl, "/infra?tab=wan#top");
  assert.equal(BSI18n.withLangParam("/ping", { search: "?lang=en" }), "/ping");
}

console.log("bigscreen i18n unit & module integration tests passed");
