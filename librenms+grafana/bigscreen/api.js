;(function () {
  'use strict';

  // Data layer: everything that talks to Prometheus / the topology endpoints,
  // plus the ISP-name/bandwidth config helpers those queries need. Pure
  // formatting/parsing lives in utils.js; DOM rendering stays in app.js.
  const utils = (typeof module !== 'undefined' && module.exports)
    ? require('./utils.js')
    : window.BSUtils;
  const {
    metricName, escapeRegex, escapeLabel, uniqueNames, parseIspBandwidthConfig
  } = utils;

  const config = (typeof window !== 'undefined' && window.BIGSCREEN_CONFIG) || {};
  const queries = (typeof window !== 'undefined' && window.BIGSCREEN_QUERIES) || {};
  const infraPingJobs = queries.infraPingJobs || "infra-isp-ping|infra-core-ping|infra-dist-ping|infra-fw-ping";

  function prometheusBaseUrl() {
    if (config.prometheusBaseUrl) {
      return config.prometheusBaseUrl.replace(/\/$/, "");
    }
    return "/prometheus";
  }

  function rangeWindow(stepSeconds = 10) {
    const step = Math.max(1, Math.floor(Number(stepSeconds) || 10));
    const now = Math.floor(Date.now() / 1000);
    // Anchor every range query to the same epoch-aligned step boundaries.
    // Otherwise a page reload at :01 and another at :06 evaluate Prometheus
    // at different timestamps and can select different raw 2-second probes.
    const end = Math.floor(now / step) * step;
    const start = end - 15 * 60;
    return { start, end, step };
  }

  function tr(key, fallback, params) {
    const mod = (typeof window !== "undefined" && window.BSI18n) || (typeof globalThis !== "undefined" && globalThis.BSI18n);
    if (mod && typeof mod.t === "function") return mod.t(key, params);
    if (!params) return fallback;
    return String(fallback).replace(/\{([a-zA-Z0-9_]+)\}/g, (m, k) => (params[k] != null ? String(params[k]) : m));
  }

  function makeI18nError(key, fallback, params, domName) {
    const message = tr(key, fallback, params);
    const err = domName ? new DOMException(message, domName) : new Error(message);
    err.i18nKey = key;
    if (params) err.i18nParams = params;
    return err;
  }

  function fetchWithTimeout(url, options, timeoutMs = 15000) {
    const controller = new AbortController();
    const id = setTimeout(() => controller.abort(), timeoutMs);
    return fetch(url, { ...options, signal: controller.signal }).finally(() => clearTimeout(id));
  }

  async function prometheusQuery(query) {
    const url = `${prometheusBaseUrl()}/api/v1/query?query=${encodeURIComponent(query)}`;
    const response = await fetchWithTimeout(url, { cache: "no-store" });
    if (!response.ok) {
      throw makeI18nError("api.queryHttpFailed", "监控数据查询失败（HTTP {status}）", { status: response.status });
    }
    const payload = await response.json();
    if (payload.status !== "success") {
      throw makeI18nError("api.queryRetry", "监控数据查询失败，请稍后再试。");
    }
    return payload.data.result
      .map((item) => ({
        name: metricName(item.metric),
        value: Number(item.value[1]),
        metric: item.metric || {}
      }))
      .filter((item) => Number.isFinite(item.value))
      .sort((a, b) => a.name.localeCompare(b.name, "zh-CN"));
  }

  async function prometheusInstant(query) {
    const url = `${prometheusBaseUrl()}/api/v1/query?query=${encodeURIComponent(query)}`;
    const response = await fetchWithTimeout(url, { cache: "no-store" });
    if (!response.ok) {
      throw makeI18nError("api.queryHttpFailed", "监控数据查询失败（HTTP {status}）", { status: response.status });
    }
    const payload = await response.json();
    if (payload.status !== "success") {
      throw makeI18nError("api.queryRetry", "监控数据查询失败，请稍后再试。");
    }
    return payload.data.result
      .map((item) => ({
        metric: item.metric || {},
        value: Number(item.value[1])
      }))
      .filter((item) => Number.isFinite(item.value));
  }

  async function prometheusRangeFor(query, window, nameGetter = metricName, raw = false, base = prometheusBaseUrl()) {
    const params = new URLSearchParams({
      query,
      ...Object.fromEntries(Object.entries(window).map(([key, value]) => [key, String(value)]))
    });
    const response = await fetchWithTimeout(`${base}/api/v1/query_range?${params.toString()}`, { cache: "no-store" });
    if (!response.ok) {
      throw makeI18nError("api.historyHttpFailed", "历史监控数据查询失败（HTTP {status}）", { status: response.status });
    }
    const payload = await response.json();
    if (payload.status !== "success") {
      throw makeI18nError("api.historyRetry", "历史监控数据查询失败，请稍后再试。");
    }
    if (raw) return payload.data.result;
    return payload.data.result
      .map((item) => ({
        name: nameGetter(item.metric || {}),
        metric: item.metric || {},
        values: item.values
          .map(([timestamp, value]) => ({ t: Number(timestamp), v: Number(value) }))
          .filter((point) => Number.isFinite(point.t) && Number.isFinite(point.v))
      }))
      .filter((item) => item.values.length)
      .sort((a, b) => a.name.localeCompare(b.name, "zh-CN"));
  }

  async function prometheusRange(query, nameGetter = metricName, step = 10) {
    return prometheusRangeFor(query, rangeWindow(step), nameGetter);
  }

  async function prometheusSamples(query, window, signal, { ifMibCounterNames = false, waitForErrorBody = false } = {}) {
    const ranged = Object.hasOwn(window, "step");
    const params = new URLSearchParams({ query, ...window, timeout: "7s" });
    const endpoint = ranged ? "query_range" : "query";
    const url = `${prometheusBaseUrl()}/api/v1/${endpoint}?${params}`;
    if (url.length > 7600) throw makeI18nError("api.queryTooLong", "监控查询超出长度限制");
    const response = await fetch(url, {
      cache: "no-store", signal: AbortSignal.any([signal, AbortSignal.timeout(9000)])
    });
    const jsonUnavailable = response.status === 503 && response.headers.get("content-type")?.includes("application/json");
    // A mini-trend slot owns the transfer through its body, including HTTP errors.
    if (waitForErrorBody && !response.ok && !jsonUnavailable) await response.body?.pipeTo(new WritableStream());
    if (response.status === 408 || response.status === 504) {
      throw makeI18nError("api.queryTimeout", "监控查询超时", null, "TimeoutError");
    }
    if (jsonUnavailable) {
      const error = await response.json();
      if (error?.errorType === "timeout") throw makeI18nError("api.queryTimeout", "监控查询超时", null, "TimeoutError");
    }
    if (!response.ok) throw makeI18nError("api.queryFailed", "监控数据查询失败");
    const payload = await response.json();
    const type = payload.data?.resultType;
    const warnings = payload.warnings || [];
    const counterNameInfo = /^PromQL info: metric might not be a counter, name does not end in _total\/_sum\/_count\/_bucket: "(?:ifHCInOctets|ifHCOutOctets)" \(\d+:\d+\)$/;
    const unsafeWarnings = !Array.isArray(warnings) || warnings.some((warning) =>
      !ifMibCounterNames || typeof warning !== "string" || !counterNameInfo.test(warning));
    if (payload.status !== "success" || unsafeWarnings ||
        !["matrix", "vector"].includes(type) || (ranged && type !== "matrix") ||
        !Array.isArray(payload.data.result)) throw makeI18nError("api.dataUnavailable", "监控数据不可用");
    return payload.data.result;
  }

  // Incremental range cache: the first call fetches the whole 15-minute window;
  // subsequent calls re-fetch a short overlap at the live edge, then merge +
  // trim to the sliding window. Prometheus can fill/correct the most recent
  // query_range evaluations after scrape lag. Treating that tail as immutable
  // froze provisional values in the browser and produced artificial ramps.
  // The overlap keeps the bandwidth saving while allowing those points to be
  // replaced by their final values.
  const rangeCache = new Map();

  function invalidateRangeCache() {
    rangeCache.clear();
  }

  async function prometheusRangeCached(query, nameGetter = metricName, step = 10) {
    const win = rangeWindow(step);
    const cacheKey = `${query}|${win.step}`;
    const cached = rangeCache.get(cacheKey);

    let fetchWin = win;
    let existingMap = new Map();

    if (cached && cached.fetchedUpTo > win.start) {
      const nextSample = cached.fetchedUpTo + win.step;
      if (nextSample > win.end) {
        // No new sample is due yet -- trim the stale head and return as-is.
        const result = [];
        cached.seriesMap.forEach((item) => {
          const trimmed = item.values.filter((point) => point.t >= win.start);
          if (trimmed.length) result.push({ ...item, values: trimmed });
        });
        return result.sort((a, b) => a.name.localeCompare(b.name, "zh-CN"));
      }
      const overlapSeconds = Math.max(10, win.step * 3);
      const fetchStart = Math.max(win.start, cached.fetchedUpTo - overlapSeconds);
      fetchWin = { start: fetchStart, end: win.end, step: win.step };
      existingMap = cached.seriesMap;
    }

    const newSeries = await prometheusRangeFor(query, fetchWin, nameGetter);

    // Advance the watermark to the newest real sample we actually received, not
    // the requested end -- a point still in flight (scrape lag) is then re-tried
    // next tick instead of skipped. Fall back to the requested end when the
    // window came back empty so a dead query can't pin us in place forever.
    let maxNewT = 0;
    newSeries.forEach((item) => {
      const last = item.values.length ? item.values[item.values.length - 1].t : 0;
      if (last > maxNewT) maxNewT = last;
    });
    const fetchedUpTo = maxNewT > 0 ? Math.max(maxNewT, cached ? cached.fetchedUpTo : 0) : fetchWin.end;

    const mergedMap = new Map(existingMap);
    newSeries.forEach((item) => {
      const prev = mergedMap.get(item.name);
      if (prev) {
        const byTimestamp = new Map(prev.values.map((point) => [point.t, point]));
        // New values are authoritative inside the overlap and intentionally
        // overwrite provisional cached points with the same timestamp.
        item.values.forEach((point) => byTimestamp.set(point.t, point));
        const mergedValues = Array.from(byTimestamp.values())
          .sort((left, right) => left.t - right.t);
        mergedMap.set(item.name, { ...item, values: mergedValues });
      } else {
        mergedMap.set(item.name, { ...item });
      }
    });

    // Trim every series to the sliding window; drop series that aged out.
    mergedMap.forEach((item, name) => {
      const trimmed = item.values.filter((point) => point.t >= win.start);
      if (trimmed.length) {
        mergedMap.set(name, { ...item, values: trimmed });
      } else {
        mergedMap.delete(name);
      }
    });

    rangeCache.set(cacheKey, { fetchedUpTo, seriesMap: mergedMap });

    return Array.from(mergedMap.values())
      .sort((a, b) => a.name.localeCompare(b.name, "zh-CN"));
  }

  // Infra ping instances that have actually been online at least once in the
  // same 24-hour window used by switch/edge retention.
  // ("deployed"). Lets the overview hide configured-but-never-online targets
  // (e.g. a DIST_SWITCH_PING=SW:.11-30 range where only a few switches exist)
  // while keeping deployed-but-currently-down ones (they still show red).
  // Mirrors DEVICE_DOWN_REQUIRE_SEEN_UP on the alerting side.
  function activeInfraPingQuery() {
    const jobs = "infra-isp-ping|infra-core-ping|infra-dist-ping|infra-fw-ping|infra-srv-ping";
    return `max by (instance) (max_over_time(probe_success{job=~"${jobs}"}[24h])) >= 1`;
  }

  function activeSeriesNames(items) {
    const names = new Set();
    items.forEach((item) => {
      const metric = item.metric || {};
      [metricName(metric), metric.target_ip, metric.display_name, metric.instance]
        .map((value) => String(value || "").trim())
        .filter(Boolean)
        .forEach((value) => names.add(value));
    });
    return names;
  }

  function looksLikeIp(value) {
    return /^\d{1,3}(?:\.\d{1,3}){3}$/.test(String(value || ""));
  }

  // HA 设备的 Member0/Member1/Member2 是区分物理成员所必需的设备自带名称，
  // 必须保留。只过滤完全没有识别价值的出厂通用名。
  const GENERIC_SYSNAME_RE = /^(switch|router|firewall|amnesiac)$/i;

  function isMeaningfulSysName(value) {
    return Boolean(value) && !looksLikeIp(value) && !GENERIC_SYSNAME_RE.test(value);
  }

  function bestSysName(metric) {
    const candidates = [
      metric.sysName,
      metric.system_name,
      metric.systemName,
      metric.snmp_sysName
    ];
    for (const candidate of candidates) {
      const value = String(candidate || "").trim();
      if (isMeaningfulSysName(value)) return value;
    }
    return "";
  }

  let infraNameCache = null;
  let infraNameCachedAt = 0;
  const INFRA_NAME_STORAGE_KEY = "bigscreen.infraDeviceNames.v1";

  function normalizeSyntheticMeta(meta) {
    if (!meta || typeof meta !== "object") return null;
    if (meta.key === "api.fwMember" && Number.isInteger(meta.params && meta.params.n) && meta.params.n > 0) {
      return { key: "api.fwMember", params: { n: meta.params.n } };
    }
    return null;
  }

  function attachSyntheticMap(map, synthetic) {
    Object.defineProperty(map, "_synthetic", {
      value: synthetic instanceof Map ? synthetic : new Map(),
      writable: false,
      enumerable: false,
      configurable: true
    });
    return map;
  }

  function cloneInfraNameMap(source) {
    const map = new Map(source || []);
    const synthetic = new Map(source && source._synthetic instanceof Map ? source._synthetic : []);
    return attachSyntheticMap(map, synthetic);
  }

  function readStoredInfraDeviceNames() {
    const map = attachSyntheticMap(new Map(), new Map());
    try {
      const storage = typeof window !== "undefined" ? window.localStorage : null;
      if (!storage) return map;
      const entries = JSON.parse(storage.getItem(INFRA_NAME_STORAGE_KEY) || "[]");
      if (!Array.isArray(entries)) return map;
      // isMeaningfulSysName 同时清掉历史版本缓存下来的 IP/通用占位名。
      // Legacy 2-tuple entries lack provenance and are NEVER guessed as synthetic.
      entries.forEach((entry) => {
        if (!Array.isArray(entry) || entry.length < 2) return;
        const key = entry[0];
        const value = entry[1];
        if (!key || !isMeaningfulSysName(String(value || ""))) return;
        map.set(key, value);
        const meta = entry.length >= 3 && entry[2] && entry[2].synthetic === true
          ? normalizeSyntheticMeta(entry[2])
          : null;
        if (meta) map._synthetic.set(key, meta);
      });
      return map;
    } catch (error) {
      return map;
    }
  }

  function writeStoredInfraDeviceNames(map) {
    try {
      const storage = typeof window !== "undefined" ? window.localStorage : null;
      if (!storage) return;
      const synthetic = map && map._synthetic instanceof Map ? map._synthetic : null;
      const serialized = Array.from(map.entries()).slice(-500).map(([key, value]) => {
        const meta = synthetic && synthetic.get(key);
        return meta ? [key, value, { synthetic: true, key: meta.key, params: meta.params }] : [key, value];
      });
      storage.setItem(INFRA_NAME_STORAGE_KEY, JSON.stringify(serialized));
    } catch (error) {
      // Storage can be disabled in kiosk browsers; the in-memory cache is enough.
    }
  }

  function rememberInfraName(map, metric, name, syntheticMeta = null) {
    if (!isMeaningfulSysName(String(name || ""))) return;
    const normalizedMeta = normalizeSyntheticMeta(syntheticMeta);
    const synthetic = map._synthetic instanceof Map ? map._synthetic : null;
    [metric.target_ip, metric.instance, metric.display_name]
      .map((value) => String(value || "").trim())
      .filter(Boolean)
      .forEach((key) => {
        map.set(key, name);
        if (!synthetic) return;
        if (normalizedMeta) synthetic.set(key, normalizedMeta);
        else synthetic.delete(key);
      });
  }

  async function fetchInfraDeviceNames() {
    const now = Date.now();
    if (infraNameCache && now - infraNameCachedAt < 15000) {
      return infraNameCache;
    }

    const map = cloneInfraNameMap(infraNameCache || readStoredInfraDeviceNames());
    const queries = [
      'max_over_time(sysName{job=~"infra-switch-snmp|infra-fw-snmp|infra-fw-unit-snmp"}[12h])',
      'sysName{job=~"infra-switch-snmp|infra-fw-snmp|infra-fw-unit-snmp"}'
    ];
    for (const query of queries) {
      try {
        const items = await prometheusInstant(query);
        items.forEach((item) => {
          const metric = item.metric || {};
          rememberInfraName(map, metric, bestSysName(metric), null);
        });
      } catch (error) {
        // Older deployments may not have sysName in the lightweight SNMP module yet.
      }
    }
    try {
      const units = await prometheusInstant('last_over_time(up{job="infra-fw-unit-snmp"}[25m])');
      units
        .slice()
        .sort((a, b) => String(a.metric.target_ip || a.metric.instance || "")
          .localeCompare(String(b.metric.target_ip || b.metric.instance || ""), "zh-CN", { numeric: true }))
        .forEach((item, index) => {
          const metric = item.metric || {};
          const keys = [metric.target_ip, metric.instance, metric.display_name]
            .map((value) => String(value || "").trim())
            .filter(Boolean);
          const hasRealEntry = keys.some((key) => map.has(key) && !map._synthetic.has(key));
          if (hasRealEntry) return;
          const configuredName = String(metric.display_name || "").trim();
          if (isMeaningfulSysName(configuredName)) {
            rememberInfraName(map, metric, configuredName, null);
            return;
          }
          if (keys.some((key) => map.has(key))) return;
          rememberInfraName(map, metric, `防火墙成员${index + 1}`, {
            key: "api.fwMember",
            params: { n: index + 1 }
          });
        });
    } catch (error) {
      // Unit targets are optional; deployments without FireCluster keep the old name map.
    }
    infraNameCache = map;
    infraNameCachedAt = now;
    if (map.size) writeStoredInfraDeviceNames(map);
    return map;
  }

  function lookupInfraName(nameMap, keys) {
    if (!nameMap || typeof nameMap.get !== "function") {
      return { name: null, syntheticName: null };
    }
    const synthetic = nameMap._synthetic instanceof Map ? nameMap._synthetic : null;
    for (const rawKey of keys) {
      const key = String(rawKey || "").trim();
      if (key && nameMap.has(key)) {
        return {
          name: nameMap.get(key),
          syntheticName: synthetic ? (synthetic.get(key) || null) : null
        };
      }
    }
    return { name: null, syntheticName: null };
  }

  function renameWithInfraMap(item, nameMap) {
    const metric = item.metric || {};
    const { name: mapped, syntheticName } = lookupInfraName(nameMap, [metric.target_ip, metric.instance, item.name]);
    if (!mapped || mapped === item.name) {
      if (syntheticName && !item.syntheticName) {
        return { ...item, syntheticName };
      }
      return item;
    }
    const renamed = {
      ...item,
      originalName: item.originalName || item.name,
      name: mapped
    };
    if (syntheticName) renamed.syntheticName = syntheticName;
    return renamed;
  }

  function renameListWithInfraMap(list, nameMap) {
    return list.map((item) => renameWithInfraMap(item, nameMap));
  }

  function infraIdentityKeys(item) {
    const metric = (item && item.metric) || {};
    return [
      item && item.name,
      item && item.originalName,
      metric.target_ip,
      metric.instance,
      metric.display_name
    ]
      .map((value) => String(value || "").trim().toLowerCase())
      .filter(Boolean);
  }

  // SERVER_PING is a monitoring list, not a reliable device-type declaration.
  // A managed switch may also be listed there (for example "Lan-Server").
  // Prefer its observed switch SNMP identity, so names containing "server" do
  // not move a real switch out of the network-device section.
  function partitionInfraPingItems(items, switchSnmpItems = []) {
    const switchKeys = new Set();
    (items || [])
      .filter((item) => ((item.metric || {}).job || "") !== "infra-srv-ping")
      .forEach((item) => infraIdentityKeys(item).forEach((key) => switchKeys.add(key)));
    (switchSnmpItems || [])
      .forEach((item) => infraIdentityKeys(item).forEach((key) => switchKeys.add(key)));

    const network = [];
    const servers = [];
    (items || []).forEach((item) => {
      const isServerJob = ((item.metric || {}).job || "") === "infra-srv-ping";
      const isObservedSwitch = infraIdentityKeys(item).some((key) => switchKeys.has(key));
      (isServerJob && !isObservedSwitch ? servers : network).push(item);
    });
    return { network, servers };
  }

  function filterSeriesByNames(seriesList, names) {
    return seriesList.filter((item) => names.has(item.name));
  }

  function isIspAutoDiscoveryEnabled() {
    return ["1", "true", "yes", "on"].includes(String(config.ispAutoDiscovery || "").trim().toLowerCase());
  }

  function wanFilterPattern() {
    // 以数字结尾的关键词按边界匹配：WatchGuard 这类防火墙 SNMP 只报 eth0/eth1
    // 物理名，运维只能填 eth1 来圈 WAN 口，不能让它顺带命中 eth10~eth15。
    // 不以数字结尾的关键词维持包含匹配（WAN 仍命中 WAN1）。
    return String(config.wanIfFilter || "telecom,telcom,unicom,isp,wan")
      .split(",")
      .map((name) => name.trim())
      .filter(Boolean)
      .map((name) => (/\d$/.test(name) ? `${escapeRegex(name)}(?:[^0-9]|$)` : escapeRegex(name)))
      .join("|") || "telecom|telcom|unicom|isp|wan";
  }

  function ispDiscoveryQuery() {
    const pattern = wanFilterPattern();
    return `group by (ifAlias,ifIndex) (ifHCInOctets{job="firewall-snmp",ifAlias=~".+",ifAlias=~"(?i).*(${pattern}).*"}) or group by (ifName,ifIndex) (ifHCInOctets{job="firewall-snmp",ifAlias="",ifName=~".+",ifName=~"(?i).*(${pattern}).*"}) or group by (ifDescr,ifIndex) (ifHCInOctets{job="firewall-snmp",ifAlias="",ifName="",ifDescr=~".+",ifDescr=~"(?i).*(${pattern}).*"})`;
  }

  // 运维显式填写的 ISP 名字（不注入默认）。未填则为空数组。
  function getConfiguredIspNames() {
    return uniqueNames(String(config.ispNames || "")
      .split(",")
      .map((name) => name.trim())
      .filter(Boolean));
  }

  // 非自动发现 / 兜底时使用：有显式名字用显式的，否则回退 ISP1,ISP2 默认（保持旧行为）。
  function getIspNames() {
    const configured = getConfiguredIspNames();
    return configured.length ? configured : ["ISP1", "ISP2"];
  }

  let ispInventoryCache = null;
  let ispInventoryCachedAt = 0;

  function manualIspInventory() {
    return getConfiguredIspNames().map((name) => ({
      name,
      metricName: name,
      gateway: "",
      wanIp: "",
      discoverySource: "manual"
    }));
  }

  function parseIspTargetInventory(payload) {
    if (!Array.isArray(payload)) return [];
    const inventory = [];
    const seen = new Set();
    payload.forEach((entry) => {
      const labels = entry && typeof entry.labels === "object" ? entry.labels : {};
      const targets = entry && Array.isArray(entry.targets) ? entry.targets : [];
      const name = String(labels.display_name || "").trim();
      const gateway = String(targets[0] || "").trim();
      const identity = name.toLocaleLowerCase();
      if (!entry || !Array.isArray(entry.targets) || !name || seen.has(identity)) return;
      seen.add(identity);
      inventory.push({
        name,
        metricName: String(labels.metric_name || name).trim(),
        metricTarget: String(labels.metric_target || "").trim(),
        metricIfindex: String(labels.metric_ifindex || "").trim(),
        metadataConflict: String(labels.metadata_conflict || "").trim().toLocaleLowerCase() === "true",
        gateway,
        wanIp: String(labels.wan_ip || "").trim(),
        discoverySource: String(labels.discovery_source || "").trim()
      });
    });
    return inventory;
  }

  async function prometheusIspInventory() {
    const discovered = await prometheusInstant(ispDiscoveryQuery());
    discovered.sort((a, b) => {
      const aIndex = Number(a.metric.ifIndex);
      const bIndex = Number(b.metric.ifIndex);
      if (Number.isFinite(aIndex) && Number.isFinite(bIndex) && aIndex !== bIndex) return aIndex - bIndex;
      const aName = a.metric.ifAlias || a.metric.ifName || a.metric.ifDescr || "";
      const bName = b.metric.ifAlias || b.metric.ifName || b.metric.ifDescr || "";
      return aName.localeCompare(bName, "zh-CN", { numeric: true });
    });
    return uniqueNames(discovered.map((item) => item.metric.ifAlias || item.metric.ifName || item.metric.ifDescr))
      .map((name) => ({ name, metricName: name, gateway: "", wanIp: "", discoverySource: "prometheus" }));
  }

  async function fetchIspInventory() {
    const configured = manualIspInventory();
    if (!isIspAutoDiscoveryEnabled()) {
      return configured.length
        ? configured
        : getIspNames().map((name) => ({ name, metricName: name, gateway: "", wanIp: "", discoverySource: "default" }));
    }

    const now = Date.now();
    if (ispInventoryCache && now - ispInventoryCachedAt < 60000) {
      return ispInventoryCache;
    }

    try {
      const response = await fetchWithTimeout("/topology/isp_targets.json", { cache: "no-store" });
      if (!response.ok) throw new Error(`ISP inventory HTTP ${response.status}`);
      const payload = await response.json();
      if (!Array.isArray(payload)) throw new Error("ISP inventory is not an array");
      const inventory = parseIspTargetInventory(payload);
      if (inventory.length !== payload.length) throw new Error("ISP inventory is malformed");
      ispInventoryCache = inventory;
      ispInventoryCachedAt = now;
      return ispInventoryCache;
    } catch (topologyError) {
      console.warn("ISP topology inventory failed; using Prometheus fallback", topologyError);
      try {
        const inventory = await prometheusIspInventory();
        ispInventoryCache = inventory.length
          ? inventory
          : (configured.length ? configured : getIspNames().map((name) => ({
            name, metricName: name, gateway: "", wanIp: "", discoverySource: "default"
          })));
        ispInventoryCachedAt = now;
        return ispInventoryCache;
      } catch (error) {
        console.warn("ISP discovery failed", error);
        return configured.length
          ? configured
          : getIspNames().map((name) => ({ name, metricName: name, gateway: "", wanIp: "", discoverySource: "default" }));
      }
    }
  }

  async function fetchIspNames() {
    return (await fetchIspInventory()).map((item) => item.name);
  }

  function ispTrafficQuery(metric, identity) {
    if (identity && typeof identity === "object") {
      const metricTarget = String(identity.metricTarget || "").trim();
      const metricIfindex = String(identity.metricIfindex || "").trim();
      if (metricTarget && /^\d+$/.test(metricIfindex) && Number(metricIfindex) > 0) {
        return `sum(rate(${metric}{job="firewall-snmp",instance="${escapeLabel(metricTarget)}",ifIndex="${escapeLabel(metricIfindex)}"}[1m])) * 8`;
      }
    }
    const name = typeof identity === "object"
      ? (identity.metricName || identity.name)
      : identity;
    const label = escapeLabel(name);
    return `sum(rate(${metric}{job="firewall-snmp",ifAlias="${label}"}[1m]) or rate(${metric}{job="firewall-snmp",ifAlias="",ifName="${label}"}[1m]) or rate(${metric}{job="firewall-snmp",ifAlias="",ifName="",ifDescr="${label}"}[1m])) * 8`;
  }

  async function fetchIspTraffic(inventoryOverride) {
    const inventory = inventoryOverride || await fetchIspInventory();
    return Promise.all(inventory.map(async (item) => {
      const [downloadResult, uploadResult] = await Promise.allSettled([
        prometheusRangeCached(ispTrafficQuery("ifHCInOctets", item)),
        prometheusRangeCached(ispTrafficQuery("ifHCOutOctets", item))
      ]);
      const download = downloadResult.status === "fulfilled" ? downloadResult.value : [];
      const upload = uploadResult.status === "fulfilled" ? uploadResult.value : [];
      const downloadValues = download[0] ? download[0].values : [];
      const uploadValues = upload[0] ? upload[0].values : [];
      return {
        ...item,
        download: { name: "下载", role: "download", color: "#73d17a", values: downloadValues },
        upload: { name: "上传", role: "upload", color: "#5b8ff9", values: uploadValues },
        hasTrafficData: Boolean(downloadValues.length || uploadValues.length)
      };
    }));
  }

  const warnedIspBandwidthNames = new Set();

  function ispCapacityBps(name, direction, allowNamed = true) {
    const cfg = parseIspBandwidthConfig(config.ispMaxBandwidthMbps);
    const configuredName = allowNamed
      ? Object.keys(cfg.perIsp)
        .find((item) => item.toLocaleLowerCase() === String(name || "").toLocaleLowerCase())
      : null;
    if (!configuredName && Object.keys(cfg.perIsp).length && !warnedIspBandwidthNames.has(name)) {
      warnedIspBandwidthNames.add(name);
      console.warn(`No exact bandwidth metadata match for ISP ${name}; using global fallback`);
    }
    const entry = (configuredName && cfg.perIsp[configuredName]) || cfg.default;
    const mbps = direction === "in" ? entry.down : entry.up;
    return Math.max(1, Number(mbps) || 1000) * 1000 * 1000;
  }

  function ispChartMaxBps(name, allowNamed = true) {
    return Math.max(
      ispCapacityBps(name, "in", allowNamed),
      ispCapacityBps(name, "out", allowNamed)
    );
  }

  async function fetchTopologyTargets() {
    const jobs = ["infra-isp-ping", "infra-fw-ping", "infra-core-ping", "infra-dist-ping", "infra-srv-ping"];
    const filter = jobs.join("|");
    const [success, latency, unitStatus, nameMap] = await Promise.all([
      prometheusInstant(`probe_success{job=~"${filter}"}`),
      prometheusInstant(`probe_icmp_duration_seconds{job=~"${filter}",phase="rtt"}`),
      // Keep both HA members visible through an occasional missed/late SNMP scrape.
      // The last sample still carries the current target labels and up/down value.
      prometheusInstant('last_over_time(up{job="infra-fw-unit-snmp"}[25m])'),
      fetchInfraDeviceNames()
    ]);
    const map = new Map();
    success.forEach((item) => {
      const key = `${item.metric.job}|${item.metric.target_ip || item.metric.instance}`;
      const lookup = lookupInfraName(nameMap, [item.metric.target_ip, item.metric.instance]);
      const displayName = lookup.name || item.metric.display_name || item.metric.instance;
      const entry = {
        job: item.metric.job,
        instance: item.metric.instance || item.metric.target_ip,
        targetIp: item.metric.target_ip || item.metric.instance,
        wanIp: item.metric.wan_ip || "",
        displayName,
        success: item.value >= 1,
        latency: null
      };
      if (lookup.syntheticName) entry.syntheticName = lookup.syntheticName;
      map.set(key, entry);
    });
    latency.forEach((item) => {
      const key = `${item.metric.job}|${item.metric.target_ip || item.metric.instance}`;
      const node = map.get(key);
      if (node) node.latency = item.value;
    });
    unitStatus
      .slice()
      .sort((a, b) => String(a.metric.target_ip || a.metric.instance || "")
        .localeCompare(String(b.metric.target_ip || b.metric.instance || ""), "zh-CN", { numeric: true }))
      .forEach((item, index) => {
        const metric = item.metric || {};
        const targetIp = metric.target_ip || metric.instance;
        if (!targetIp) return;
        const key = `infra-fw-unit-snmp|${targetIp}`;
        const lookup = lookupInfraName(nameMap, [metric.target_ip, metric.instance]);
        const configuredName = String(metric.display_name || "").trim();
        let displayName;
        let syntheticName = null;
        if (lookup.name) {
          displayName = lookup.name;
          syntheticName = lookup.syntheticName;
        } else if (isMeaningfulSysName(configuredName)) {
          displayName = configuredName;
        } else {
          displayName = `防火墙成员${index + 1}`;
          syntheticName = { key: "api.fwMember", params: { n: index + 1 } };
        }
        const entry = {
          job: "infra-fw-unit-snmp",
          instance: metric.instance || targetIp,
          targetIp,
          displayName,
          success: item.value >= 1,
          latency: null
        };
        if (syntheticName) entry.syntheticName = syntheticName;
        map.set(key, entry);
      });
    return Array.from(map.values());
  }

  async function fetchApAttachments() {
    const controller = new AbortController();
    const deadline = setTimeout(() => controller.abort(), 5000);
    try {
      const response = await fetch("/topology/ap-attachments.json", { cache: "no-store", signal: controller.signal });
      if (!response.ok) return null;
      const reader = response.body.getReader();
      const chunks = [];
      let bytes = 0;
      try {
        while (true) {
          const chunk = await reader.read();
          if (chunk.done) break;
          bytes += chunk.value.byteLength;
          if (bytes > 4 * 1024 * 1024) { await reader.cancel(); return null; }
          chunks.push(chunk.value);
        }
      } finally { reader.releaseLock(); }
      const body = new Uint8Array(bytes);
      let offset = 0;
      chunks.forEach((chunk) => { body.set(chunk, offset); offset += chunk.byteLength; });
      return JSON.parse(new TextDecoder().decode(body));
    } catch (error) { return null; }
    finally { clearTimeout(deadline); }
  }

  async function fetchTopologyEdges(options = {}) {
    try {
      const response = await fetchWithTimeout("/topology/edges.json", { cache: "no-store" });
      if (!response.ok) throw new Error(`topology edges HTTP ${response.status}`);
      const data = await response.json();
      if (!Array.isArray(data)) throw new Error("topology edges malformed");
      return data;
    } catch (error) {
      if (options.strict) throw error;
      return [];
    }
  }

  async function fetchRuntimeStatus() {
    try {
      const response = await fetchWithTimeout("/player-targets/status", { cache: "no-store" }, 5000);
      if (!response.ok) {
        return { ok: false, error: `HTTP ${response.status}` };
      }
      return await response.json();
    } catch (error) {
      return { ok: false, error: error.message || "runtime status unavailable" };
    }
  }

  async function platformApi(path, options = {}) {
    const response = await fetchWithTimeout(`/platform-api${path}`, {
      cache: "no-store",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json", ...(options.headers || {}) },
      ...options
    }, options.timeoutMs || 15000);
    if (!response.ok) {
      const payload = await response.json().catch(() => null);
      const isBackendError = Boolean(payload && typeof payload.error === "string" && payload.error);
      const error = isBackendError
        ? new Error(payload.error)
        : makeI18nError("api.serviceFailed", "服务请求失败（HTTP {status}）", { status: response.status });
      if (isBackendError) error.isBackendError = true;
      error.status = response.status;
      error.payload = payload;
      throw error;
    }
    return response.json();
  }

  function fetchNetworkOverview() {
    return platformApi("/network/overview", { timeoutMs: 10000 });
  }

  function fetchNetworkDevices() {
    return platformApi("/network/devices", { timeoutMs: 10000 });
  }

  function fetchNetworkTopology() {
    return platformApi("/network/topology", { timeoutMs: 10000 });
  }

  function fetchApPlacement() {
    return platformApi("/network/ap-placement", { timeoutMs: 10000 });
  }

  function fetchNodeInspector(ip) {
    return platformApi(`/network/nodes/${encodeURIComponent(ip)}/inspector`, { timeoutMs: 15000 });
  }

  function fetchNodePorts(ip) {
    return platformApi(`/network/nodes/${encodeURIComponent(ip)}/ports`, { timeoutMs: 15000 });
  }

  async function fetchPortHistory(device, port) {
    const index = port && port.ifIndex;
    const ip = device && device.ip;
    if (!device || !['cisco', 'generic-switch', 'hillstone'].includes(device.kind) ||
        !Number.isInteger(index) || index <= 0 || index > 2147483647 ||
        typeof ip !== 'string' || !/^\d{1,3}(?:\.\d{1,3}){3}$/.test(ip) ||
        !ip.split('.').every((part) => Number(part) <= 255 && String(Number(part)) === part)) {
      throw makeI18nError('api.portHistoryIdUnavailable', '接口历史身份不可用');
    }
    const job = device.kind === 'hillstone' ? 'firewall-snmp' : 'infra-switch-ifmib';
    const label = device.kind === 'hillstone' ? 'instance' : 'target_ip';
    const window = rangeWindow(30);
    const read = async (metric) => {
      const query = `rate(${metric}{job="${job}",${label}="${ip}",ifIndex="${index}"}[5m]) * 8`;
      const rows = await prometheusRangeFor(query, window, metricName, true, '/prometheus');
      if (!Array.isArray(rows)) throw makeI18nError('api.portHistoryInvalid', '接口历史响应无效');
      const matches = rows.filter((row) => row && row.metric && row.metric.job === job &&
        row.metric[label] === ip && row.metric.ifIndex === String(index));
      if (matches.length > 1) return { points: [], coverage: 'ambiguous' };
      if (!matches.length) return { points: [], coverage: 'empty' };
      if (!Array.isArray(matches[0].values)) throw makeI18nError('api.portHistoryInvalid', '接口历史响应无效');
      const points = [];
      const seen = new Set();
      for (const sample of matches[0].values) {
        if (!Array.isArray(sample) || sample.length !== 2 || sample[0] == null || sample[1] == null ||
            typeof sample[0] === 'boolean' || typeof sample[1] === 'boolean' ||
            String(sample[0]).trim() === '' || String(sample[1]).trim() === '') continue;
        const t = Number(sample[0]);
        const v = Number(sample[1]);
        if (!Number.isFinite(t) || !Number.isFinite(v) || v < 0 ||
            t < window.start || t > window.end || (t - window.start) % window.step !== 0) continue;
        if (seen.has(t)) return { points: [], coverage: 'ambiguous' };
        seen.add(t);
        points.push({ t, v });
      }
      points.sort((a, b) => a.t - b.t);
      return { points, coverage: points.length ? 'available' : 'empty' };
    };
    const directions = await Promise.allSettled([read('ifHCInOctets'), read('ifHCOutOctets')]);
    if (directions.every((item) => item.status === 'rejected')) throw makeI18nError('api.portHistoryFailed', '接口历史查询失败');
    const [rx, tx] = directions.map((item) => item.status === 'fulfilled' ? item.value : { points: [], coverage: 'unavailable' });
    return { source: 'Prometheus', ...window, rx: rx.points, tx: tx.points,
      coverage: { rx: rx.coverage, tx: tx.coverage } };
  }

  async function fetchPortHistoryFallback(ip, ifIndex) {
    if (typeof ip !== 'string' || !/^\d{1,3}(?:\.\d{1,3}){3}$/.test(ip) ||
        !ip.split('.').every((part) => Number(part) <= 255 && String(Number(part)) === part) ||
        !Number.isInteger(ifIndex) || ifIndex <= 0 || ifIndex > 2147483647) throw makeI18nError('api.portHistoryIdUnavailable', '接口历史身份不可用');
    const result = await platformApi(`/network/nodes/${encodeURIComponent(ip)}/ports/${ifIndex}/history`, { timeoutMs: 15000 });
    if (result.source !== 'LibreNMS RRD' || result.ip !== ip || result.ifIndex !== ifIndex ||
        !Array.isArray(result.rx) || !Array.isArray(result.tx) || !result.coverage) throw makeI18nError('api.portHistoryInvalid', '接口历史响应无效');
    return result;
  }

  function fetchNetworkIsp() {
    return platformApi("/network/isp", { timeoutMs: 10000 });
  }

  async function fetchPlatformAuthStatus() {
    try {
      return await platformApi("/auth/status", { timeoutMs: 5000 });
    } catch (error) {
      // No HTTP status means a transport failure (fetch rejected) -- the proxy is
      // briefly unreachable, e.g. bigscreen restarting during 应用配置. Flag it as
      // transient so the UI can hold the current view instead of bouncing to login.
      const transient = error.status == null;
      return { ok: false, enabled: true, authenticated: false, transient, error: error.message || "auth unavailable" };
    }
  }

  function loginPlatformAuth(username, password) {
    return platformApi("/auth/login", {
      method: "POST",
      body: JSON.stringify({ username, password })
    });
  }

  function logoutPlatformAuth() {
    return platformApi("/auth/logout", { method: "POST", body: JSON.stringify({}) });
  }

  async function fetchPlatformConfig() {
    try {
      return await platformApi("/config", { timeoutMs: 5000 });
    } catch (error) {
      return { ok: false, error: error.message || "platform config unavailable" };
    }
  }

  async function fetchPlatformVersion() {
    try {
      return await platformApi("/version", { timeoutMs: 5000 });
    } catch (error) {
      return { ok: false, error: error.message || "platform version unavailable" };
    }
  }

  async function fetchApplyStatus(operationId) {
    try {
      const query = new URLSearchParams({ operationId: String(operationId || "") });
      return await platformApi(`/config/apply-status?${query.toString()}`, { timeoutMs: 5000 });
    } catch (error) {
      return { ok: false, state: "unavailable", operationId, error: error.message || "apply status unavailable" };
    }
  }

  function postPlatform(path, payload, options) {
    return platformApi(path, { method: "POST", body: JSON.stringify(payload || {}), ...(options || {}) });
  }

  async function fetchIperfStatus(taskId = "") {
    try {
      const query = taskId ? `?${new URLSearchParams({ taskId }).toString()}` : "";
      return await platformApi(`/network/iperf3/status${query}`, { timeoutMs: 3000 });
    } catch (error) {
      return { ok: false, state: "unavailable", error: error.message || "测速状态不可用" };
    }
  }

  async function fetchIperfHistory() {
    try {
      return await platformApi("/network/iperf3/history", { timeoutMs: 3000 });
    } catch (error) {
      return { ok: false, history: [], error: error.message || "测速历史不可用" };
    }
  }

  async function fetchRetirePending() {
    try {
      return await platformApi("/network/retire/pending", { timeoutMs: 10000 });
    } catch (error) {
      return { ok: false, enabled: false, pending: [], error: error.message || "待删除列表不可用" };
    }
  }

  function patchPlatform(path, payload) {
    return platformApi(path, { method: "PATCH", body: JSON.stringify(payload || {}) });
  }

  async function fetchIncidents() {
    try {
      return await platformApi("/incidents", { timeoutMs: 5000 });
    } catch (error) {
      return { ok: false, incidents: [], error: error.message || "incident store unavailable" };
    }
  }

  function fetchDhcpDashboard(force = false) {
    const query = force ? "?force=1" : "";
    return platformApi(`/network/dhcp${query}`, { timeoutMs: 30000 });
  }

  function fetchDhcpBindings() {
    return platformApi("/network/dhcp/bindings", { timeoutMs: 45000 });
  }

  function testDhcpConnection() {
    return platformApi("/network/dhcp/test", {
      method: "POST",
      body: JSON.stringify({}),
      timeoutMs: 30000
    });
  }

  async function fetchDhcpSettings() {
    try {
      return await platformApi("/network/dhcp/settings", { timeoutMs: 5000 });
    } catch (error) {
      return { ok: false, error: error.message || "Telnet settings unavailable" };
    }
  }

  function saveDhcpSettings(payload) {
    return platformApi("/network/dhcp/settings", {
      method: "POST",
      body: JSON.stringify(payload || {}),
      timeoutMs: 10000
    });
  }

  const ns = {
    prometheusSamples,
    prometheusBaseUrl,
    rangeWindow,
    fetchWithTimeout,
    prometheusQuery,
    prometheusInstant,
    prometheusRangeFor,
    prometheusRange,
    prometheusRangeCached,
    invalidateRangeCache,
    activeInfraPingQuery,
    activeSeriesNames,
    filterSeriesByNames,
    isIspAutoDiscoveryEnabled,
    wanFilterPattern,
    ispDiscoveryQuery,
    getConfiguredIspNames,
    getIspNames,
    parseIspTargetInventory,
    fetchIspInventory,
    fetchIspNames,
    ispTrafficQuery,
    fetchIspTraffic,
    ispCapacityBps,
    ispChartMaxBps,
    fetchInfraDeviceNames,
    renameListWithInfraMap,
    partitionInfraPingItems,
    fetchTopologyTargets,
    fetchTopologyEdges,
    fetchApAttachments,
    fetchNetworkOverview,
    fetchNetworkDevices,
    fetchNetworkTopology,
    fetchApPlacement,
    fetchNodeInspector,
    fetchNodePorts,
    fetchPortHistory,
    fetchPortHistoryFallback,
    fetchNetworkIsp,
    fetchRuntimeStatus,
    fetchPlatformAuthStatus,
    loginPlatformAuth,
    logoutPlatformAuth,
    fetchPlatformConfig,
    fetchPlatformVersion,
    fetchApplyStatus,
    postPlatform,
    fetchIperfStatus,
    fetchIperfHistory,
    fetchRetirePending,
    patchPlatform,
    fetchIncidents,
    fetchDhcpDashboard,
    fetchDhcpBindings,
    testDhcpConnection,
    fetchDhcpSettings,
    saveDhcpSettings
  };

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = ns;
  } else {
    window.BSApi = ns;
  }
}());
