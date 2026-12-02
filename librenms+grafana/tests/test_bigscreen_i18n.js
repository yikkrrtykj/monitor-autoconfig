const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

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
  assert.ok(html.includes('./i18n.js?v=20261202i18n'), "index.html must load versioned i18n.js");
  assert.ok(html.indexOf('./i18n.js?v=20261202i18n') < html.indexOf('./utils.js?v=20261202i18n'),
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

// 7. Zero-fetch ZH -> EN -> ZH re-translation for provenance-tagged synthetic names & strict formatError boundary
{
  globalThis.BSI18n = BSI18n;
  BSI18n.setLocale("zh-CN", { persist: false, syncUrl: false, document: null });

  const synMeta = { key: "api.fwMember", params: { n: 1 } };
  // Without explicit synthetic provenance, even a real device literally named "防火墙成员1" stays untouched.
  assert.equal(BSI18n.formatFallbackName("防火墙成员1"), "防火墙成员1");
  assert.equal(BSI18n.formatFallbackName("防火墙成员1", null), "防火墙成员1");
  assert.equal(BSI18n.formatFallbackName("防火墙成员1", synMeta), "防火墙成员1");
  assert.equal(BSI18n.formatFallbackName("CORE-SW-01"), "CORE-SW-01");
  assert.equal(BSI18n.formatFallbackName("核心防火墙"), "核心防火墙");

  // Structured Error created while locale was zh-CN must re-translate cleanly in en without re-fetching.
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
  // Raw backend diagnostic payloads whose text coincides with a local frontend phrase MUST NOT be translated.
  const backendMatchingPhrase = Object.assign(new Error("拓扑数据暂不可用"), {
    isBackendError: true,
    payload: { error: "拓扑数据暂不可用" }
  });
  const backendMatchingHttp = Object.assign(new Error("服务请求失败（HTTP 502）"), {
    payload: { error: "服务请求失败（HTTP 502）" }
  });
  const untaggedError = new Error("拓扑数据暂不可用");

  BSI18n.setLocale("en", { persist: false, syncUrl: false, document: null });
  assert.equal(BSI18n.formatFallbackName("防火墙成员1", synMeta), "Firewall Member 1");
  assert.equal(BSI18n.formatFallbackName("防火墙成员1"), "防火墙成员1", "untagged real device named 防火墙成员1 must NEVER be translated");
  assert.equal(BSI18n.formatFallbackName("防火墙成员1", { key: "other.key", params: { n: 1 } }), "防火墙成员1");
  assert.equal(BSI18n.formatFallbackName("CORE-SW-01"), "CORE-SW-01", "real device names must never be altered");
  assert.equal(BSI18n.formatFallbackName("核心防火墙"), "核心防火墙", "custom operator names must never be altered");
  assert.equal(BSI18n.formatError(topoErr), "Topology data unavailable");
  assert.equal(BSI18n.formatError(httpErr), "Service request failed (HTTP 502)");
  assert.equal(BSI18n.formatError(rawBackendErr), "Telnet auth failed on 192.0.2.1", "raw backend errors must pass through untouched");
  assert.equal(BSI18n.formatError(backendMatchingPhrase), "拓扑数据暂不可用", "raw backend diagnostic evidence must never be translated");
  assert.equal(BSI18n.formatError(backendMatchingHttp), "服务请求失败（HTTP 502）", "backend payload.error must never be rewritten");
  assert.equal(BSI18n.formatError(untaggedError), "拓扑数据暂不可用", "untagged Error objects must pass through untouched");
  assert.equal(BSI18n.formatError("服务请求失败（HTTP 502）"), "服务请求失败（HTTP 502）", "plain strings must pass through untouched");

  // Switch back to zh-CN
  BSI18n.setLocale("zh-CN", { persist: false, syncUrl: false, document: null });
  assert.equal(BSI18n.formatFallbackName("防火墙成员1", synMeta), "防火墙成员1");
  assert.equal(BSI18n.formatError(topoErr), "拓扑数据暂不可用");
  assert.equal(BSI18n.formatError(httpErr), "服务请求失败（HTTP 502）");
  delete globalThis.BSI18n;
}

// 8. F01: localStorage getter SecurityError, getItem/setItem errors & ?lang=en URL sharing
{
  const brokenStorage = {
    getItem() { throw new Error("SecurityError: getItem blocked"); },
    setItem() { throw new Error("QuotaExceededError: setItem blocked"); }
  };
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "" }, storage: brokenStorage }), "zh-CN");
  assert.equal(BSI18n.resolveInitialLocale({ location: { search: "?lang=en" }, storage: brokenStorage }), "en");

  // window.localStorage getter itself throws SecurityError (not just getItem/setItem)
  const makeThrowingWindow = (search) => {
    const win = {
      location: { pathname: "/infra", search, hash: "" },
      history: { state: null, replaceState(_s, _t, url) { win.__replacedUrl = url; } },
      __replacedUrl: null
    };
    Object.defineProperty(win, "localStorage", {
      get() {
        const err = new Error("Access is denied for this document.");
        err.name = "SecurityError";
        throw err;
      }
    });
    return win;
  };
  const winDefault = makeThrowingWindow("");
  assert.equal(BSI18n.resolveInitialLocale({ window: winDefault }), "zh-CN");
  const winDeepLink = makeThrowingWindow("?lang=en");
  assert.equal(BSI18n.resolveInitialLocale({ window: winDeepLink }), "en");
  // Options object whose own `storage` getter throws
  const throwingOptions = { location: { search: "" } };
  Object.defineProperty(throwingOptions, "storage", {
    get() {
      const err = new Error("Storage getter blocked");
      err.name = "SecurityError";
      throw err;
    }
  });
  assert.equal(BSI18n.resolveInitialLocale(throwingOptions), "zh-CN");
  assert.equal(BSI18n.setLocale("en", { window: winDefault, document: null }), "en");
  assert.equal(BSI18n.setLocale("zh-CN", { window: winDefault, document: null }), "zh-CN");

  // Full script-load test in an isolated VM where global window.localStorage getter throws SecurityError
  const i18nSource = fs.readFileSync(path.join(root, "i18n.js"), "utf8");
  const loadIsolatedI18n = (search) => {
    const docEl = { lang: "zh-CN" };
    const titleNode = { dataset: { i18n: "page.infra.title" }, textContent: "网络总览" };
    const fakeDoc = {
      nodeType: 9,
      documentElement: docEl,
      getElementById: () => null,
      querySelectorAll: (sel) => (sel === "[data-i18n]" ? [titleNode] : [])
    };
    let replaced = null;
    const ctx = {
      URLSearchParams,
      Intl,
      console,
      document: fakeDoc,
      window: null
    };
    ctx.window = {
      location: { pathname: "/infra", search, hash: "" },
      history: { state: null, replaceState(_s, _t, u) { replaced = u; } }
    };
    Object.defineProperty(ctx.window, "localStorage", {
      get() {
        const err = new Error("Access is denied for this document.");
        err.name = "SecurityError";
        throw err;
      }
    });
    ctx.globalThis = ctx;
    vm.runInNewContext(i18nSource, ctx, { filename: "i18n.js" });
    return { mod: ctx.window.BSI18n, docEl, titleNode, getReplaced: () => replaced };
  };

  // Default Chinese with throwing window.localStorage getter + in-memory ZH -> EN -> ZH toggle
  const isoDefault = loadIsolatedI18n("");
  assert.equal(isoDefault.mod.getLocale(), "zh-CN");
  assert.equal(isoDefault.docEl.lang, "zh-CN");
  const seen = [];
  isoDefault.mod.onChange((loc) => seen.push(loc));
  isoDefault.mod.setLocale("en");
  assert.equal(isoDefault.mod.getLocale(), "en");
  assert.equal(isoDefault.docEl.lang, "en");
  assert.equal(isoDefault.titleNode.textContent, "Network Overview");
  assert.equal(isoDefault.getReplaced(), "/infra?lang=en");
  isoDefault.mod.setLocale("zh-CN");
  assert.equal(isoDefault.mod.getLocale(), "zh-CN");
  assert.equal(isoDefault.docEl.lang, "zh-CN");
  assert.equal(isoDefault.titleNode.textContent, "网络总览");
  assert.deepEqual(seen, ["en", "zh-CN"]);

  // Deep link ?lang=en with throwing window.localStorage getter
  const isoDeep = loadIsolatedI18n("?lang=en");
  assert.equal(isoDeep.mod.getLocale(), "en");
  assert.equal(isoDeep.docEl.lang, "en");
  isoDeep.mod.setLocale("zh-CN");
  assert.equal(isoDeep.mod.getLocale(), "zh-CN");
  assert.equal(isoDeep.getReplaced(), "/infra");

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
  assert.equal(BSI18n.withLangParam("/ping"), "/ping?lang=en");
  assert.equal(BSI18n.withLangParam("/latency?team=1#top"), "/latency?team=1&lang=en#top");
  assert.equal(BSI18n.withLangParam("/ping?lang=zh&lang=en"), "/ping?lang=en");
  assert.equal(BSI18n.withLangParam("https://example.invalid/ping"), "https://example.invalid/ping");
  assert.equal(BSI18n.withLangParam("//example.invalid/ping"), "//example.invalid/ping");

  BSI18n.setLocale("en", {
    storage: brokenStorage,
    document: null,
    location: { pathname: "/infra", search: "?tab=wan&lang=EN&lang=zh", hash: "#top" },
    history: fakeHistory
  });
  assert.equal(replacedUrl, "/infra?tab=wan&lang=en#top");

  // Manually switching back to zh-CN removes ?lang=en cleanly from address bar
  BSI18n.setLocale("zh-CN", {
    storage: brokenStorage,
    document: null,
    location: { pathname: "/infra", search: "?lang=en&tab=wan", hash: "#top" },
    history: fakeHistory
  });
  assert.equal(replacedUrl, "/infra?tab=wan#top");
  assert.equal(BSI18n.withLangParam("/ping?lang=en"), "/ping");
}

// 9. F02: End-to-end synthetic vs real "防火墙成员1" isolation, persisted cache compatibility & backend error tagging
const apiSource = fs.readFileSync(path.join(root, "api.js"), "utf8");
const lineChartModule = require(path.join(root, "charts/line-chart.js"));
const lossHeatmapModule = require(path.join(root, "charts/loss-heatmap.js"));

function loadFreshApi({ store = {}, fetchImpl }) {
  const localStorage = {
    getItem: (k) => (Object.prototype.hasOwnProperty.call(store, k) ? store[k] : null),
    setItem: (k, v) => { store[k] = String(v); }
  };
  const win = {
    BIGSCREEN_CONFIG: {},
    BIGSCREEN_QUERIES: {},
    BSI18n,
    localStorage
  };
  const ctx = {
    window: win,
    globalThis: null,
    fetch: fetchImpl,
    URL,
    URLSearchParams,
    AbortController,
    AbortSignal,
    DOMException,
    setTimeout,
    clearTimeout,
    Date,
    console,
    require: (id) => require(path.resolve(root, id)),
    module: { exports: {} },
    exports: {}
  };
  ctx.globalThis = ctx;
  vm.runInNewContext(apiSource, ctx, { filename: "api.js" });
  return ctx.module.exports;
}

(async () => {
  globalThis.BSI18n = BSI18n;
  BSI18n.setLocale("en", { persist: false, syncUrl: false, document: null });

  // 9a. Simultaneous real "防火墙成员1" (192.0.2.4, 192.0.2.1) & synthetic "防火墙成员1" (192.0.2.3)
  const storeA = {};
  const apiA = loadFreshApi({
    store: storeA,
    fetchImpl: async (url) => {
      const parsed = new URL(String(url), "http://localhost");
      if (parsed.pathname === "/platform-api/network/dhcp") {
        return { ok: false, status: 500, json: async () => ({ ok: false, error: "拓扑数据暂不可用" }) };
      }
      if (parsed.pathname === "/platform-api/network/overview") {
        return { ok: false, status: 502, json: async () => { throw new Error("non-json"); } };
      }
      const q = parsed.searchParams.get("query") || "";
      let result = [];
      if (q.includes("sysName")) {
        result = [
          { metric: { job: "infra-switch-snmp", instance: "192.0.2.1", target_ip: "192.0.2.1", sysName: "防火墙成员1" }, value: [0, "1"] },
          { metric: { job: "infra-fw-unit-snmp", instance: "192.0.2.4", target_ip: "192.0.2.4", display_name: "防火墙成员1", sysName: "防火墙成员1" }, value: [0, "1"] }
        ];
      } else if (q.includes('up{job="infra-fw-unit-snmp"}')) {
        result = [
          { metric: { job: "infra-fw-unit-snmp", instance: "192.0.2.3", target_ip: "192.0.2.3", display_name: "192.0.2.3" }, value: [0, "1"] },
          { metric: { job: "infra-fw-unit-snmp", instance: "192.0.2.4", target_ip: "192.0.2.4", display_name: "防火墙成员1" }, value: [0, "1"] }
        ];
      } else if (q.includes("probe_success")) {
        result = [
          { metric: { job: "infra-core-ping", instance: "192.0.2.1", target_ip: "192.0.2.1", display_name: "防火墙成员1" }, value: [0, "1"] }
        ];
      }
      return { ok: true, json: async () => ({ status: "success", data: { result } }) };
    }
  });

  const nameMap = await apiA.fetchInfraDeviceNames();
  assert.equal(nameMap.get("192.0.2.3"), "防火墙成员1");
  assert.equal(nameMap.get("192.0.2.4"), "防火墙成员1");
  assert.equal(nameMap.get("192.0.2.1"), "防火墙成员1");

  const targets = await apiA.fetchTopologyTargets();
  const synTarget = targets.find((t) => t.targetIp === "192.0.2.3");
  const realFwTarget = targets.find((t) => t.targetIp === "192.0.2.4");
  const realCoreTarget = targets.find((t) => t.targetIp === "192.0.2.1");
  assert.ok(synTarget && synTarget.displayName === "防火墙成员1" && synTarget.syntheticName?.key === "api.fwMember" && synTarget.syntheticName?.params?.n === 1);
  assert.ok(realFwTarget && realFwTarget.displayName === "防火墙成员1" && !realFwTarget.syntheticName);
  assert.ok(realCoreTarget && realCoreTarget.displayName === "防火墙成员1" && !realCoreTarget.syntheticName);

  // Verify renameListWithInfraMap attaches syntheticName ONLY to 192.0.2.3
  const renamed = apiA.renameListWithInfraMap([
    { name: "192.0.2.3", metric: { target_ip: "192.0.2.3", instance: "192.0.2.3" }, values: [{ t: 100, v: 0.01 }] },
    { name: "192.0.2.4", metric: { target_ip: "192.0.2.4", instance: "192.0.2.4" }, values: [{ t: 100, v: 0.01 }] }
  ], nameMap);
  assert.equal(renamed[0].name, "防火墙成员1");
  assert.equal(JSON.stringify(renamed[0].syntheticName), JSON.stringify({ key: "api.fwMember", params: { n: 1 } }));
  assert.equal(renamed[1].name, "防火墙成员1");
  assert.equal(renamed[1].syntheticName, undefined);

  // Verify Topology SVG translates ONLY synthetic 192.0.2.3 in EN while keeping real devices intact
  const layers = topology.buildTopologyLayers(targets);
  const layout = topology.topologyLayout(layers, 1200, 680, []);
  const svgEn = topology.renderTopologySvg(layout, 1200);
  const synNodeBlock = svgEn.match(/<g [^>]*data-ip="192\.0\.2\.3"[\s\S]*?<\/g>/)?.[0] || "";
  const realFwBlock = svgEn.match(/<g [^>]*data-ip="192\.0\.2\.4"[\s\S]*?<\/g>/)?.[0] || "";
  const realCoreBlock = svgEn.match(/<g [^>]*data-ip="192\.0\.2\.1"[\s\S]*?<\/g>/)?.[0] || "";
  assert.ok(synNodeBlock.includes(">Firewall Member 1</text>"), "synthetic topology node must translate in EN");
  assert.ok(synNodeBlock.includes('data-name="防火墙成员1"'), "canonical topology data-name must stay unchanged");
  assert.ok(realFwBlock.includes(">防火墙成员1</text>"), "real firewall named 防火墙成员1 must NOT be translated");
  assert.ok(realCoreBlock.includes(">防火墙成员1</text>"), "real core switch named 防火墙成员1 must NOT be translated");

  // Verify Line Chart & Loss Heatmap translate ONLY synthetic series in EN
  const chartSlot = { innerHTML: "", clientWidth: 480, clientHeight: 220, getBoundingClientRect: () => ({ width: 480, height: 220 }) };
  const legendSlot = { innerHTML: "" };
  const lineHost = {
    innerHTML: "",
    clientWidth: 640,
    clientHeight: 240,
    getBoundingClientRect: () => ({ width: 640, height: 240 }),
    querySelector: (sel) => (sel === ".line-chart-slot" ? chartSlot : (sel === ".side-legend" || sel === ".bottom-legend") ? legendSlot : null)
  };
  const renderLine = lineChartModule.createLineChartRenderer({
    ...utils,
    document: { getElementById: () => lineHost },
    renderNoData: () => {},
    formatTime: () => "12:00",
    seriesColors: ["#111", "#222"]
  });
  renderLine("c", renamed, { valueFormatter: (v) => `${v}ms` });
  assert.ok(legendSlot.innerHTML.includes('<span class="legend-name">Firewall Member 1</span>'));
  assert.ok(legendSlot.innerHTML.includes('<span class="legend-name">防火墙成员1</span>'));

  const heatHost = { innerHTML: "" };
  const renderHeat = lossHeatmapModule.createLossHeatmapRenderer({
    document: { getElementById: () => heatHost },
    renderNoData: () => {},
    formatTime: () => "12:00",
    escapeHtml: utils.escapeHtml
  });
  renderHeat("h", renamed);
  assert.ok(heatHost.innerHTML.includes('title="Firewall Member 1">Firewall Member 1</span>'));
  assert.ok(heatHost.innerHTML.includes('title="防火墙成员1">防火墙成员1</span>'));

  // Verify overview-view, ping/wall & ping/detail preserve real targets named "防火墙成员1" while translating synthetic-tagged targets
  const overviewViewSource = fs.readFileSync(path.join(root, "infra/overview-view.js"), "utf8");
  const ovCtx = {
    window: {
      BSUtils: utils,
      BSOverviewModel: { pingHref: (t) => `/ping?target=${encodeURIComponent(t.key)}` },
      BSBusinessTraffic: null,
      BSI18n
    },
    document: { activeElement: null },
    Intl,
    Date
  };
  vm.runInNewContext(overviewViewSource, ovCtx, { filename: "overview-view.js" });
  const ovSlots = new Map();
  const makeSlot = () => ({
    innerHTML: "",
    textContent: "",
    dataset: {},
    hidden: false,
    querySelector: () => null,
    querySelectorAll: () => [],
    contains: () => false
  });
  const ovRoot = {
    addEventListener: () => {},
    querySelector: (sel) => {
      const m = /data-overview="([^"]+)"/.exec(sel);
      if (!m) return null;
      if (!ovSlots.has(m[1])) ovSlots.set(m[1], makeSlot());
      return ovSlots.get(m[1]);
    }
  };
  const renderOverview = ovCtx.window.BSOverviewView.createOverviewView(ovRoot);
  renderOverview({
    health: "fault",
    availability: "ready",
    infraCounts: { UP: 1, DOWN: 1, DEGRADED: 0, UNKNOWN: 0 },
    ispCounts: { UP: 0, DOWN: 0, DEGRADED: 0, UNKNOWN: 0 },
    total: { UP: 1, DOWN: 1, DEGRADED: 0, UNKNOWN: 0 },
    wans: [],
    gatewayRows: [
      { key: "syn-1", name: "防火墙成员1", syntheticName: { key: "api.fwMember", params: { n: 1 } }, ip: "192.0.2.3", category: "lan", status: "UP", rtt: 1.2, stddev: 0.2, loss: { loss: 0 }, group: "FW Unit" },
      { key: "real-1", name: "防火墙成员1", ip: "192.0.2.4", category: "lan", status: "DOWN", rtt: null, stddev: null, loss: { loss: 100 }, group: "FW Unit" }
    ],
    faults: [
      { key: "real-1", name: "防火墙成员1", ip: "192.0.2.4", status: "DOWN", rtt: null, loss: { loss: 100 }, group: "FW Unit" }
    ],
    agedOut: 0,
    uncovered: 0,
    unconfigured: 0,
    ambiguous: 0,
    missingGroups: false,
    missingFirewallVips: 0,
    firewallConfigInvalid: false,
    incomplete: false,
    statsUnavailable: false,
    wanUnavailable: false
  }, { pingState: "ready", wanState: "ready", lastProbe: 1700000000 });
  const gwHtml = ovSlots.get("gateways").innerHTML;
  const faultHtml = ovSlots.get("faults").innerHTML;
  assert.ok(gwHtml.includes('title="192.0.2.3">Firewall Member 1</a>'), "overview gateway translates synthetic member");
  assert.ok(gwHtml.includes('title="192.0.2.4">防火墙成员1</a>'), "overview gateway keeps real device 防火墙成员1 untouched");
  assert.ok(faultHtml.includes('title="192.0.2.4">防火墙成员1</a>'), "overview fault card keeps real device 防火墙成员1 untouched");

  // 9b. Legacy persisted cache (2-tuple lacking provenance) MUST NOT be guessed as synthetic
  const legacyStore = {
    "bigscreen.infraDeviceNames.v1": JSON.stringify([["192.0.2.3", "防火墙成员1"]])
  };
  const apiLegacy = loadFreshApi({
    store: legacyStore,
    fetchImpl: async (url) => {
      const q = new URL(String(url), "http://localhost").searchParams.get("query") || "";
      const result = q.includes('up{job="infra-fw-unit-snmp"}')
        ? [{ metric: { job: "infra-fw-unit-snmp", instance: "192.0.2.3", target_ip: "192.0.2.3", display_name: "192.0.2.3" }, value: [0, "1"] }]
        : [];
      return { ok: true, json: async () => ({ status: "success", data: { result } }) };
    }
  });
  const legacyTargets = await apiLegacy.fetchTopologyTargets();
  const legacyNode = legacyTargets.find((t) => t.targetIp === "192.0.2.3");
  assert.equal(legacyNode.displayName, "防火墙成员1");
  assert.equal(legacyNode.syntheticName, undefined, "legacy cache entry lacking provenance must NEVER be guessed as synthetic");
  assert.equal(BSI18n.formatFallbackName(legacyNode.displayName, legacyNode.syntheticName), "防火墙成员1");

  // 9c. New persisted 3-tuple cache is backward-compatible with Map(entries), preserves synthetic provenance, and clears on real sysName
  const persistedRaw = JSON.parse(storeA["bigscreen.infraDeviceNames.v1"]);
  const compatMap = new Map(persistedRaw);
  assert.equal(compatMap.get("192.0.2.3"), "防火墙成员1", "3-tuple storage remains backward-compatible with old new Map(entries)");
  const apiReloaded = loadFreshApi({
    store: storeA,
    fetchImpl: async (url) => {
      const q = new URL(String(url), "http://localhost").searchParams.get("query") || "";
      const result = q.includes('up{job="infra-fw-unit-snmp"}')
        ? [{ metric: { job: "infra-fw-unit-snmp", instance: "192.0.2.3", target_ip: "192.0.2.3", display_name: "192.0.2.3" }, value: [0, "1"] }]
        : [];
      return { ok: true, json: async () => ({ status: "success", data: { result } }) };
    }
  });
  const reloadedTarget = (await apiReloaded.fetchTopologyTargets()).find((t) => t.targetIp === "192.0.2.3");
  assert.equal(JSON.stringify(reloadedTarget.syntheticName), JSON.stringify({ key: "api.fwMember", params: { n: 1 } }));

  const apiUpgradedToReal = loadFreshApi({
    store: { ...storeA },
    fetchImpl: async (url) => {
      const q = new URL(String(url), "http://localhost").searchParams.get("query") || "";
      if (q.includes("sysName")) {
        return { ok: true, json: async () => ({ status: "success", data: { result: [{ metric: { job: "infra-fw-unit-snmp", instance: "192.0.2.3", target_ip: "192.0.2.3", sysName: "防火墙成员1" }, value: [0, "1"] }] } }) };
      }
      if (q.includes('up{job="infra-fw-unit-snmp"}')) {
        return { ok: true, json: async () => ({ status: "success", data: { result: [{ metric: { job: "infra-fw-unit-snmp", instance: "192.0.2.3", target_ip: "192.0.2.3" }, value: [0, "1"] }] } }) };
      }
      return { ok: true, json: async () => ({ status: "success", data: { result: [] } }) };
    }
  });
  const upgradedTarget = (await apiUpgradedToReal.fetchTopologyTargets()).find((t) => t.targetIp === "192.0.2.3");
  assert.equal(upgradedTarget.displayName, "防火墙成员1");
  assert.equal(upgradedTarget.syntheticName, undefined, "real sysName must clear previous synthetic provenance");

  // 9d. platformApi marks backend payload.error with isBackendError so formatError keeps raw backend evidence verbatim
  let backendCaught = null;
  try { await apiA.fetchDhcpDashboard(); } catch (e) { backendCaught = e; }
  assert.ok(backendCaught && backendCaught.isBackendError === true);
  assert.equal(BSI18n.formatError(backendCaught), "拓扑数据暂不可用");

  let http502Caught = null;
  try { await apiA.fetchNetworkOverview(); } catch (e) { http502Caught = e; }
  assert.ok(http502Caught && http502Caught.i18nKey === "api.serviceFailed" && !http502Caught.isBackendError);
  assert.equal(BSI18n.formatError(http502Caught), "Service request failed (HTTP 502)");

  BSI18n.setLocale("zh-CN", { persist: false, syncUrl: false, document: null });
  delete globalThis.BSI18n;
  console.log("bigscreen i18n unit & module integration tests passed");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
