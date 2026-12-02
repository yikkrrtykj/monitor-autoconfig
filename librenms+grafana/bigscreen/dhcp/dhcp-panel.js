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

  function formatDhcpClock(epochSec) {
    const date = new Date(epochSec * 1000);
    const mod = getI18n();
    if (mod && typeof mod.fmt === 'function') return mod.fmt().timeSec.format(date);
    return date.toLocaleTimeString("zh-CN", { hour12: false });
  }

  function formatError(errOrMsg) {
    const mod = getI18n();
    if (mod && typeof mod.formatError === 'function') return mod.formatError(errOrMsg);
    if (!errOrMsg) return "";
    return typeof errOrMsg === "object" && typeof errOrMsg.message === "string" ? errOrMsg.message : String(errOrMsg);
  }

  function createDhcpPanel({
    document,
    window: browserWindow,
    model,
    escapeHtml,
    groupAddressesByCBlock,
    setText,
    fetchDhcpDashboard,
    fetchDhcpBindings,
    isPageActive,
    onDataSuccess
  }) {
    const {
      dhcpRangeAddresses, compactDhcpAddresses, dhcpPoolKey,
      dhcpPoolMatchesSearch, dhcpPoolMatchesFilter, compareDhcpPools,
      buildDhcpAddressContext, dhcpAddressState
    } = model;

    let dhcpTimer = null;
    let dhcpSeq = 0;
    let dhcpRefreshing = false;
    let dhcpHasData = false;
    let dhcpLastPayload = null;
    let dhcpBindingPayload = null;
    let dhcpBindingsRefreshing = false;
    let dhcpBindingsState = null;
    let dhcpDashboardState = null;
    let dhcpSelectedPoolKey = "";
    let dhcpPoolSearchText = "";
    let dhcpPoolFilterValue = "all";

    function stop() {
      if (dhcpTimer) {
        browserWindow.clearTimeout(dhcpTimer);
        dhcpTimer = null;
      }
      dhcpSeq += 1;
      dhcpRefreshing = false;
    }

    function dhcpSummaryCard(label, value, note, level = "") {
      return `
        <div class="dhcp-summary-card ${level}">
          <span>${escapeHtml(label)}</span>
          <strong>${escapeHtml(value)}</strong>
          <small>${escapeHtml(note || "")}</small>
        </div>
      `;
    }

    function dhcpPoolCard(pool, conflicts) {
      const pct = Math.max(0, Math.min(100, Number(pool.utilization || 0)));
      const addressBlockCount = groupAddressesByCBlock(dhcpRangeAddresses(pool.range)).length;
      return `
        <article class="dhcp-pool-card ${escapeHtml(pool.level || "good")}${addressBlockCount > 1 ? " multi-block" : ""}">
          <header>
            <div><strong>${escapeHtml(pool.name || tr("dhcp.unnamedPool", "未命名地址池"))}</strong><span>${escapeHtml(pool.range || tr("dhcp.noRangeReturned", "交换机未返回地址范围"))}</span></div>
            <b>${pct.toFixed(1)}%</b>
          </header>
          <div class="dhcp-pool-bar"><i style="width:${pct}%"></i></div>
          <dl>
            <div><dt>${escapeHtml(tr("dhcp.pool.total", "总地址"))}</dt><dd>${Number(pool.total || 0)}</dd></div>
            <div><dt>${escapeHtml(tr("dhcp.pool.leased", "已租用"))}</dt><dd>${Number(pool.leased || 0)}</dd></div>
            <div><dt>${escapeHtml(tr("dhcp.pool.available", "剩余"))}</dt><dd>${Number(pool.available || 0)}</dd></div>
            <div><dt>${escapeHtml(tr("dhcp.pool.excluded", "排除"))}</dt><dd>${Number(pool.excluded || 0)}</dd></div>
          </dl>
          ${dhcpAddressMap(pool, conflicts, dhcpBindingPayload)}
        </article>
      `;
    }

    function renderDhcpPoolBrowser(pools, conflicts) {
      const poolsElement = document.getElementById("dhcpPools");
      if (!poolsElement) return;
      const previousDirectory = poolsElement.querySelector(".dhcp-pool-directory");
      const previousDetail = poolsElement.querySelector(".dhcp-pool-detail");
      const directoryScrollTop = previousDirectory ? previousDirectory.scrollTop : 0;
      const detailScrollTop = previousDetail ? previousDetail.scrollTop : 0;
      const previousSelectedPoolKey = dhcpSelectedPoolKey;
      const sortedPools = [...pools].sort(compareDhcpPools);
      const visiblePools = sortedPools.filter((pool) =>
        dhcpPoolMatchesSearch(pool, dhcpPoolSearchText) && dhcpPoolMatchesFilter(pool, conflicts, dhcpPoolFilterValue)
      );
      if (!visiblePools.some((pool) => dhcpPoolKey(pool) === dhcpSelectedPoolKey)) {
        dhcpSelectedPoolKey = visiblePools.length ? dhcpPoolKey(visiblePools[0]) : "";
      }
      const selectedPool = visiblePools.find((pool) => dhcpPoolKey(pool) === dhcpSelectedPoolKey);
      setText("dhcpPoolCount", tr("dhcp.poolCount", "显示 {visible} / {total} 个网段", { visible: visiblePools.length, total: pools.length }));
      if (!visiblePools.length) {
        poolsElement.innerHTML = `<div class="dhcp-empty">${escapeHtml(tr("dhcp.noMatchingPools", "没有符合当前搜索或筛选条件的网段。"))}</div>`;
        return;
      }
      poolsElement.innerHTML = `
        <aside class="dhcp-pool-directory" aria-label="${escapeHtml(tr("dhcp.dirAria", "DHCP 网段目录"))}">
          ${visiblePools.map((pool) => {
            const key = dhcpPoolKey(pool);
            const pct = Math.max(0, Math.min(100, Number(pool.utilization || 0)));
            return `
              <button type="button" class="dhcp-pool-option ${escapeHtml(pool.level || "good")}${key === dhcpSelectedPoolKey ? " selected" : ""}" data-dhcp-pool="${escapeHtml(key)}">
                <span><strong>${escapeHtml(pool.name || tr("dhcp.unnamedPool", "未命名地址池"))}</strong><small>${escapeHtml(pool.range || tr("dhcp.noRangeShort", "无地址范围"))}</small></span>
                <span><b>${escapeHtml(tr("dhcp.usedCount", "{n} 已用", { n: Number(pool.leased || 0) }))}</b><small>${pct.toFixed(1)}%</small></span>
              </button>
            `;
          }).join("")}
        </aside>
        <div class="dhcp-pool-detail">
          ${selectedPool ? dhcpPoolCard(selectedPool, conflicts) : ""}
        </div>
      `;
      const selectionChanged = previousSelectedPoolKey !== dhcpSelectedPoolKey;
      const nextDirectory = poolsElement.querySelector(".dhcp-pool-directory");
      const nextDetail = poolsElement.querySelector(".dhcp-pool-detail");
      if (nextDirectory) nextDirectory.scrollTop = selectionChanged ? 0 : directoryScrollTop;
      if (nextDetail) nextDetail.scrollTop = selectionChanged ? 0 : detailScrollTop;
    }

    function dhcpAddressMap(pool, conflicts, bindingPayload) {
      const addresses = dhcpRangeAddresses(pool.range);
      if (!addresses.length) return `<div class="dhcp-address-note">${escapeHtml(tr("dhcp.noExpandableRange", "交换机未返回可展开的地址范围。"))}</div>`;
      const addressBlocks = groupAddressesByCBlock(addresses);
      const {
        excluded, conflictSet, bindingDetails, arpDetails, used, reservedUsed
      } = buildDhcpAddressContext(pool, conflicts, bindingPayload);
      const excludedList = [...excluded];
      const exclusionNote = excludedList.length
        ? tr("dhcp.excludedList", "排除地址：{list}", { list: compactDhcpAddresses(excludedList) })
        : (Number(pool.excluded || 0)
          ? tr("dhcp.excludedNoDetail", "交换机返回了排除数量，但未返回具体排除配置")
          : tr("dhcp.excludedNone", "没有排除地址"));
      const mapAria = tr("dhcp.addressMapAria", "{pool} IP 地址格", { pool: pool.name || tr("dhcp.poolFallback", "地址池") });
      return `
        <section class="dhcp-address-map" aria-label="${escapeHtml(mapAria)}">
          <div class="dhcp-address-map-head">
            <div class="dhcp-address-legend">
              <span><i class="pool"></i>${escapeHtml(tr("dhcp.legend.pool", "池内地址"))}</span>
              <span><i class="used"></i>${escapeHtml(tr("dhcp.legend.used", "已用"))}</span>
              <span><i class="excluded"></i>${escapeHtml(tr("dhcp.legend.excluded", "排除（未发现）"))}</span>
              <span><i class="reserved-used"></i>${escapeHtml(tr("dhcp.legend.reservedUsed", "排除且已发现"))}</span>
              <span><i class="conflict"></i>${escapeHtml(tr("dhcp.legend.conflict", "冲突"))}</span>
            </div>
            <span class="dhcp-exclusion-list">${escapeHtml(exclusionNote)}</span>
          </div>
          <div class="dhcp-address-blocks">
            ${addressBlocks.map((block) => `
              <div class="dhcp-address-block">
                <strong>${escapeHtml(`${block.prefix}.0/24`)}</strong>
                <div class="dhcp-address-grid">
                  ${block.addresses.map((ip) => {
                    const status = dhcpAddressState(ip, conflictSet, reservedUsed, excluded, used);
                    const label = ip.slice(ip.lastIndexOf("."));
                    const statusText = status === "conflict" ? tr("dhcp.cell.conflict", "冲突")
                      : status === "reserved-used"
                        ? `${tr("dhcp.cell.reservedUsed", "排除地址已发现")}${arpDetails.get(ip) ? ` · ${arpDetails.get(ip)}` : bindingDetails.get(ip) ? ` · ${bindingDetails.get(ip)}` : ""}`
                      : status === "excluded" ? tr("dhcp.cell.excluded", "排除地址（当前租约和 ARP 表均未发现）") : status === "used"
                      ? `${tr("dhcp.cell.used", "已租用")}${bindingDetails.get(ip) ? ` · ${bindingDetails.get(ip)}` : ""}`
                      : (bindingPayload
                        ? tr("dhcp.cell.notInLease", "未在当前租约表中")
                        : tr("dhcp.cell.waitLease", "地址池内；等待租约信息，可点击“刷新租约 / ARP”。"));
                    return `<span class="dhcp-address-cell ${status}" title="${escapeHtml(`${ip} · ${statusText}`)}" aria-label="${escapeHtml(`${ip} ${statusText}`)}">${escapeHtml(label)}</span>`;
                  }).join("")}
                </div>
              </div>
            `).join("")}
          </div>
        </section>
      `;
    }

    function renderBindingsStatus() {
      const status = document.getElementById("dhcpBindingsStatus");
      if (!status || !dhcpBindingsState) return;
      if (dhcpBindingsState.mode === "loading") {
        status.textContent = tr("dhcp.bindings.loading", "正在读取租约与 ARP 表…");
        return;
      }
      if (dhcpBindingsState.mode === "error") {
        status.textContent = tr("dhcp.bindings.failed", "已用 IP 查询失败：{error}", {
          error: formatError(dhcpBindingsState.error) || tr("app.unknownError", "未知错误")
        });
        return;
      }
      if (dhcpBindingsState.mode === "ready" && dhcpBindingPayload) {
        const payload = dhcpBindingPayload;
        const captured = payload.capturedAt ? formatDhcpClock(payload.capturedAt) : tr("app.justNow", "刚刚");
        const returned = Number((payload.usedAddresses || []).length);
        const exclusions = new Set((dhcpLastPayload && dhcpLastPayload.pools || [])
          .flatMap((pool) => pool.excludedAddresses || []));
        const discovered = new Set([
          ...(payload.usedAddresses || []),
          ...(payload.observedAddresses || [])
        ]);
        const reservedUsed = [...exclusions].filter((ip) => discovered.has(ip)).length;
        const expected = (dhcpLastPayload && dhcpLastPayload.pools || [])
          .reduce((sum, pool) => sum + Number(pool.leased || 0), 0);
        const statusText = returned === 0 && expected > 0
          ? tr("dhcp.bindings.noDetail", "交换机统计有 {n} 个已租地址，但暂时无法显示租约明细。", { n: expected })
          : tr("dhcp.bindings.summary", "DHCP 租约（绿色）{returned} 个 · 排除且已发现（蓝色）{reserved} 个 · {time}", {
              returned,
              reserved: reservedUsed,
              time: captured
            });
        status.textContent = payload.arpWarning ? `${statusText} · ${payload.arpWarning}` : statusText;
      }
    }

    function renderDhcpDashboard(payload, { triggerBindings = true } = {}) {
      dhcpLastPayload = payload;
      dhcpDashboardState = { mode: "ready" };
      const summary = payload.summary || {};
      const pools = payload.pools || [];
      const conflicts = payload.conflicts || [];
      const captured = payload.capturedAt ? formatDhcpClock(payload.capturedAt) : "—";
      const refreshSeconds = Number(payload.refreshSeconds || 60);
      setText("dhcpConnection", tr("dhcp.connInfo", "{host} · 每 {sec} 秒更新", { host: payload.host || "—", sec: refreshSeconds }));

      const status = document.getElementById("dhcpStatus");
      if (status) {
        status.className = "dhcp-status good";
        status.textContent = payload.refreshing
          ? tr("dhcp.status.refreshing", "正在刷新，当前显示上次结果 · 采集于 {time}", { time: captured })
          : payload.cached
            ? tr("dhcp.status.cached", "当前显示 {age} 秒前的结果 · 更新时间 {time}", {
                age: Number(payload.cacheAgeSeconds || 0).toFixed(0),
                time: captured
              })
            : tr("dhcp.status.updated", "已更新 · 更新时间 {time}", { time: captured });
      }

      const utilization = Number(summary.utilization || 0);
      const utilizationLevel = utilization >= 90 ? "bad" : utilization >= 80 ? "warn" : "good";
      const conflictSep = getI18n()?.isEnglish?.() ? ", " : "、";
      const summaryElement = document.getElementById("dhcpSummary");
      if (summaryElement) {
        summaryElement.innerHTML = [
          dhcpSummaryCard(tr("dhcp.card.pools", "地址池"), String(summary.poolCount || 0), tr("dhcp.card.coreSwitch", "核心交换机")),
          dhcpSummaryCard(tr("dhcp.card.allocatable", "可分配地址"), String(summary.total || 0), tr("dhcp.card.excludedNote", "排除 {n}", { n: summary.excluded || 0 })),
          dhcpSummaryCard(tr("dhcp.card.leased", "已租用"), String(summary.leased || 0), tr("dhcp.card.activeAddr", "当前活动地址")),
          dhcpSummaryCard(tr("dhcp.card.available", "剩余"), String(summary.available || 0), tr("dhcp.card.stillAvailable", "仍可分配")),
          dhcpSummaryCard(tr("dhcp.card.utilization", "总体使用率"), `${utilization.toFixed(1)}%`, tr("dhcp.card.thresholdNote", "80% 提醒 / 90% 告警"), utilizationLevel),
          dhcpSummaryCard(tr("dhcp.card.conflicts", "冲突地址"), String(summary.conflictCount || 0), conflicts.slice(0, 3).join(conflictSep) || tr("dhcp.card.noConflicts", "未发现冲突"), conflicts.length ? "bad" : "good")
        ].join("");
      }

      if (pools.length) renderDhcpPoolBrowser(pools, conflicts);
      else {
        const poolsElement = document.getElementById("dhcpPools");
        if (poolsElement) poolsElement.innerHTML = `<div class="dhcp-empty">${escapeHtml(tr("dhcp.noPoolsReturned", "核心交换机当前没有返回 DHCP 地址池。"))}</div>`;
        setText("dhcpPoolCount", tr("dhcp.poolCountZero", "0 个网段"));
      }

      const warnSep = getI18n()?.isEnglish?.() ? "; " : "；";
      const warningText = (payload.warnings || []).join(warnSep);
      setText(
        "dhcpFootnote",
        `${warningText ? `${warningText} · ` : ""}${tr("dhcp.footnote", "地址池数量自动刷新；进入页面时读取租约与 ARP 表。排除地址未被发现不代表设备一定离线（设备可能不响应或 ARP 已老化）。")}`
      );
      if (triggerBindings && !dhcpBindingPayload && !dhcpBindingsRefreshing) {
        browserWindow.setTimeout(refreshDhcpBindings, 0);
      }
    }

    async function refreshDhcpBindings() {
      if (!isPageActive() || dhcpBindingsRefreshing) return;
      const button = document.getElementById("dhcpBindings");
      dhcpBindingsRefreshing = true;
      if (button) button.disabled = true;
      dhcpBindingsState = { mode: "loading" };
      renderBindingsStatus();
      try {
        const payload = await fetchDhcpBindings();
        if (!isPageActive()) return;
        dhcpBindingPayload = payload;
        dhcpBindingsState = { mode: "ready" };
        renderBindingsStatus();
        if (dhcpLastPayload) renderDhcpDashboard(dhcpLastPayload, { triggerBindings: false });
      } catch (error) {
        dhcpBindingsState = { mode: "error", error };
        renderBindingsStatus();
      } finally {
        dhcpBindingsRefreshing = false;
        if (button) button.disabled = false;
      }
    }

    function scheduleDhcpRefresh(seconds = 60) {
      if (dhcpTimer) browserWindow.clearTimeout(dhcpTimer);
      if (!isPageActive() || document.visibilityState === "hidden") {
        dhcpTimer = null;
        return;
      }
      dhcpTimer = browserWindow.setTimeout(() => refreshDhcpDashboard(false), Math.max(30, Number(seconds || 60)) * 1000);
    }

    function renderDashboardError(errorOrMessage) {
      const status = document.getElementById("dhcpStatus");
      if (status) {
        status.className = "dhcp-status bad";
        status.textContent = tr("dhcp.status.readFailed", "读取失败：{error}", {
          error: formatError(errorOrMessage) || tr("app.unknownError", "未知错误")
        });
      }
      if (!dhcpHasData) {
        const poolsElement = document.getElementById("dhcpPools");
        const summaryElement = document.getElementById("dhcpSummary");
        if (summaryElement) summaryElement.innerHTML = "";
        if (poolsElement) poolsElement.innerHTML = `
          <div class="dhcp-empty bad">
            <span>${escapeHtml(tr("dhcp.failHint", "请检查核心 IP、Telnet 登录信息和交换机连通性。"))}</span>
            <a class="dhcp-config-link" href="/control#core-telnet">${escapeHtml(tr("dhcp.goControl", "去赛事控制台配置"))}</a>
          </div>
        `;
      }
    }

    async function refreshDhcpDashboard(force = false) {
      if (!isPageActive() || document.visibilityState === "hidden" || dhcpRefreshing) return;
      const seq = ++dhcpSeq;
      dhcpRefreshing = true;
      const refreshButton = document.getElementById("dhcpRefresh");
      if (refreshButton) refreshButton.disabled = true;
      dhcpDashboardState = { mode: "loading", hadData: dhcpHasData };
      const status = document.getElementById("dhcpStatus");
      if (status) {
        status.className = "dhcp-status loading";
        status.textContent = dhcpHasData
          ? tr("dhcp.status.loadingMore", "正在从核心交换机刷新…")
          : tr("dhcp.status.loadingFirst", "正在连接核心交换机并读取 DHCP…");
      }
      let nextSeconds = 60;
      try {
        const payload = await fetchDhcpDashboard(force);
        if (seq !== dhcpSeq || !isPageActive()) return;
        dhcpHasData = true;
        nextSeconds = Number(payload.refreshSeconds || 60);
        renderDhcpDashboard(payload);
        onDataSuccess();
      } catch (error) {
        if (seq !== dhcpSeq || !isPageActive()) return;
        dhcpDashboardState = { mode: "error", error };
        renderDashboardError(error);
      } finally {
        if (seq === dhcpSeq) {
          dhcpRefreshing = false;
          if (refreshButton) refreshButton.disabled = false;
          scheduleDhcpRefresh(nextSeconds);
        }
      }
    }

    function redraw() {
      if (!isPageActive()) return;
      if (dhcpLastPayload) {
        renderDhcpDashboard(dhcpLastPayload, { triggerBindings: false });
      }
      if (dhcpDashboardState?.mode === "loading") {
        const status = document.getElementById("dhcpStatus");
        if (status) {
          status.className = "dhcp-status loading";
          status.textContent = dhcpDashboardState.hadData
            ? tr("dhcp.status.loadingMore", "正在从核心交换机刷新…")
            : tr("dhcp.status.loadingFirst", "正在连接核心交换机并读取 DHCP…");
        }
      } else if (dhcpDashboardState?.mode === "error") {
        renderDashboardError(dhcpDashboardState.error);
      }
      renderBindingsStatus();
    }

    function start() {
      stop();
      const refreshButton = document.getElementById("dhcpRefresh");
      if (refreshButton && !refreshButton.dataset.bound) {
        refreshButton.addEventListener("click", () => refreshDhcpDashboard(true));
        refreshButton.dataset.bound = "1";
      }
      const bindingsButton = document.getElementById("dhcpBindings");
      if (bindingsButton && !bindingsButton.dataset.bound) {
        bindingsButton.addEventListener("click", refreshDhcpBindings);
        bindingsButton.dataset.bound = "1";
      }
      const poolSearch = document.getElementById("dhcpPoolSearch");
      if (poolSearch && !poolSearch.dataset.bound) {
        poolSearch.addEventListener("input", () => {
          dhcpPoolSearchText = poolSearch.value;
          if (dhcpLastPayload) renderDhcpPoolBrowser(dhcpLastPayload.pools || [], dhcpLastPayload.conflicts || []);
        });
        poolSearch.dataset.bound = "1";
      }
      const poolFilter = document.getElementById("dhcpPoolFilter");
      if (poolFilter && !poolFilter.dataset.bound) {
        poolFilter.addEventListener("change", () => {
          dhcpPoolFilterValue = poolFilter.value;
          if (dhcpLastPayload) renderDhcpPoolBrowser(dhcpLastPayload.pools || [], dhcpLastPayload.conflicts || []);
        });
        poolFilter.dataset.bound = "1";
      }
      const poolsElement = document.getElementById("dhcpPools");
      if (poolsElement && !poolsElement.dataset.bound) {
        poolsElement.addEventListener("click", (event) => {
          const option = event.target.closest("[data-dhcp-pool]");
          if (!option) return;
          dhcpSelectedPoolKey = option.dataset.dhcpPool || "";
          if (dhcpLastPayload) {
            renderDhcpPoolBrowser(dhcpLastPayload.pools || [], dhcpLastPayload.conflicts || []);
            const detail = poolsElement.querySelector(".dhcp-pool-detail");
            if (detail) detail.scrollTop = 0;
          }
        });
        poolsElement.dataset.bound = "1";
      }
      refreshDhcpDashboard(false);
    }

    function hasScheduledRefresh() {
      return Boolean(dhcpTimer);
    }

    document.addEventListener("visibilitychange", () => {
      if (!isPageActive()) return;
      if (document.visibilityState === "hidden") stop();
      else start();
    });

    return { start, stop, redraw, hasScheduledRefresh };
  }

  const ns = { createDhcpPanel };

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = ns;
  } else {
    window.BSDhcpPanel = ns;
  }
}());
