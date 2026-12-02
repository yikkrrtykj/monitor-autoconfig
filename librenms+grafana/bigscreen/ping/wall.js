;(function () {
  'use strict';

  const { BSPingCharts: charts, BSPingModel: model } = window;
  const { viewportLimit } = window.BSPingTrends;
  const { formatQueryError } = window.BSPingData;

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

  function formatDnsLabel(target) {
    if (!target.dns) return "";
    if (!target.dnsStatus) return target.dnsLabel || "";
    const stateFallbacks = {
      DNS_PENDING: "等待解析",
      DNS_OK: "正常",
      DNS_ERROR: "解析失败",
      DNS_STALE: "解析已过期",
      DNS_POLICY_BLOCKED: "解析地址未获授权"
    };
    const key = Object.hasOwn(stateFallbacks, target.dnsStatus)
      ? `ping.custom.dns.${target.dnsStatus}`
      : "ping.custom.dns.unavailable";
    const state = tr(key, stateFallbacks[target.dnsStatus] || "暂不可用");
    let text = tr("ping.custom.dnsPrefix", "DNS：{state}", { state });
    if (Number.isInteger(target.aCount) && target.aCount > 0) {
      text += tr("ping.custom.dnsACount", " · {n} 个 A 记录", { n: target.aCount });
    }
    if (target.dnsReady) {
      text += tr("ping.custom.dnsMonitoredOne", "，当前监控 1 个");
    }
    return text;
  }

  function trendLabel({ target, trend }) {
    const syncText = trEnum("customSync", target.sync);
    const reasonText = trEnum("pingReason", target.reason);
    if (target.dns && target.status === "UNKNOWN") return [syncText, reasonText].filter(Boolean).join(" · ");
    if (trend?.errorCode) return formatQueryError(trend.errorCode);
    if (target.sync) return [syncText, reasonText].filter(Boolean).join(" · ");
    if (target.reason) return reasonText;
    if (!trend) return tr("ping.wall.loadingSpark", "正在读取小图…");
    return trend.rows.length
      ? tr("ping.wall.last5m", "近 5 分钟")
      : tr("ping.wall.noSample5m", "近 5 分钟无样本");
  }

  function createPingWall({ root, grid, viewportChanged }) {
    const cards = new Map();
    const nearby = new Map();
    let timer;
    let observer;

    function readViewport() {
      clearTimeout(timer);
      // Coalesce observer notifications during a scroll or a filter change.
      timer = setTimeout(() => viewportChanged([...nearby.values()]
        .slice(0, viewportLimit).map(({ target }) => target)), 100);
    }

    function start() {
      observer = new IntersectionObserver((entries, source) => {
        if (observer !== source) return;
        for (const entry of entries) {
          const { key } = entry.target.dataset;
          const card = cards.get(key);
          if (card?.node !== entry.target) continue;
          if (entry.isIntersecting) nearby.set(key, card);
          else if (nearby.delete(key)) clearTrend(card);
        }
        readViewport();
      }, { root, rootMargin: "160px 0px" });
      for (const { node } of cards.values()) observer.observe(node);
    }

    function clearTrend(card) {
      card.trend = null;
      card.chart.textContent = "";
      card.note.textContent = card.target.sync
        ? trendLabel(card)
        : trEnum("pingReason", card.target.reason) || tr("ping.wall.last5m", "近 5 分钟");
      card.note.removeAttribute("title");
    }

    function stop() {
      clearTimeout(timer);
      observer?.disconnect();
      observer = null;
      for (const card of nearby.values()) clearTrend(card);
      nearby.clear();
    }

    function createCard(key) {
      const node = document.createElement("article");
      node.className = "ping-card";
      node.dataset.key = key;
      node.innerHTML = `<button type="button" class="ping-card-open" data-action="open">
        <span class="ping-card-header"><strong></strong><span class="ping-badge"></span></span>
        <span class="ping-card-meta"><span class="ping-card-group"></span><span class="ping-card-ip"></span></span>
        <span class="ping-card-dns" hidden></span>
        <small class="ping-card-last-resolution" hidden></small>
        <span class="ping-card-metrics"><span>RTT <b></b></span><span>Loss <b></b></span></span>
        <span class="ping-card-chart"></span><span class="ping-card-note">${tr("ping.wall.last5m", "近 5 分钟")}</span>
      </button><button type="button" class="ping-card-compare" data-action="compare"></button>`;
      const [rtt, loss] = node.querySelectorAll("b");
      return {
        node, title: node.querySelector("strong"), badge: node.querySelector(".ping-badge"),
        group: node.querySelector(".ping-card-group"), ip: node.querySelector(".ping-card-ip"),
        dns: node.querySelector(".ping-card-dns"), resolved: node.querySelector(".ping-card-last-resolution"), rtt, loss,
        chart: node.querySelector(".ping-card-chart"), note: node.querySelector(".ping-card-note"),
        compare: node.querySelector(".ping-card-compare"), locale: null
      };
    }

    function updateCard(card, target, selected) {
      const set = (element, text) => {
        if (element.textContent !== text) element.textContent = text;
      };
      const previous = card.target;
      const locale = i18n()?.getLocale?.() || "zh-CN";
      const localeChanged = card.locale !== locale;
      const { ip, reason, status, rtt, loss } = target;
      const name = displayName(target);
      const reasonText = trEnum("pingReason", reason);
      const picked = selected.has(target.key);
      card.target = target;
      card.locale = locale;
      if (card.title.textContent !== name) card.title.title = name;
      set(card.title, name);
      set(card.group, target.dns ? [target.friendlyName, target.customGroup].filter(Boolean).join(" · ") : model.groupLabel(target));
      set(card.ip, target.dns && ip
        ? (target.dnsStatus === "DNS_OK"
          ? tr("ping.wall.dnsCurrent", "当前解析：")
          : tr("ping.wall.dnsPrevious", "上次解析：")) + ip
        : ip);
      card.node.classList.toggle("ping-card-domain", !!target.dns);
      card.dns.hidden = !target.dns;
      set(card.dns, formatDnsLabel(target));
      const priorResolution = target.dns && target.dnsStatus !== "DNS_OK" && ip &&
        Number.isFinite(target.resolvedAt) && target.resolvedAt > 0;
      card.resolved.hidden = !priorResolution;
      set(card.resolved, priorResolution
        ? tr("ping.wall.dnsLastOk", "最近成功解析：{time}", { time: charts.formatTime(target.resolvedAt) })
        : "");
      if (target.dns && previous && (previous.ip !== ip ||
          previous.resolutionGeneration !== target.resolutionGeneration || previous.sampleNotBefore !== target.sampleNotBefore ||
          status === "UNKNOWN")) clearTrend(card);
      if (card.node.dataset.state !== status) {
        card.node.dataset.state = status;
        card.badge.dataset.state = status;
      }
      set(card.badge, status);
      if (card.badge.title !== reasonText) card.badge.title = reasonText;
      if (localeChanged || previous?.reason !== reason || previous?.status !== status || previous?.sync !== target.sync) {
        card.badge.setAttribute("aria-label", reasonText ? `${status} · ${reasonText}` : status);
        set(card.note, nearby.has(target.key) || target.sync
          ? trendLabel(card)
          : reasonText || tr("ping.wall.last5m", "近 5 分钟"));
      }
      set(card.rtt, rtt === null ? "N/A" : `${charts.fmt(rtt)} ms`);
      set(card.loss, loss.loss === null ? "N/A" : `${loss.loss.toFixed(1)}%`);
      card.loss.title = tr(
        "ping.wall.lossTitle",
        "{minutes} 分钟 · {failed} 失败 / {total} 有效 · 覆盖 {coverage}%",
        {
          minutes: target.lossWindow / 60,
          failed: loss.failed,
          total: loss.total,
          coverage: (loss.coverage * 100).toFixed(1)
        }
      );
      set(card.compare, picked ? tr("ping.wall.selected", "✓ 已选") : tr("ping.wall.compare", "+ 对比"));
      const disabled = !picked && selected.size >= model.maxCompared;
      if (card.compare.disabled !== disabled) card.compare.disabled = disabled;
      if (localeChanged || card.compare.getAttribute("aria-pressed") !== String(picked)) {
        card.compare.setAttribute("aria-pressed", String(picked));
        card.compare.setAttribute(
          "aria-label",
          picked
            ? tr("ping.wall.removeAria", "移除 {name}", { name })
            : tr("ping.wall.compareAria", "对比 {name}", { name })
        );
      }
    }

    function render(targets, selected) {
      for (const [key, card] of cards) {
        if (targets.has(key)) continue;
        observer?.unobserve(card.node);
        nearby.delete(key);
        card.node.remove();
        cards.delete(key);
      }
      let next = grid.firstElementChild;
      for (const [key, target] of targets) {
        let card = cards.get(key);
        if (!card) {
          card = createCard(key);
          cards.set(key, card);
          observer?.observe(card.node);
        }
        updateCard(card, target, selected);
        if (card.node !== next) grid.insertBefore(card.node, next);
        next = card.node.nextElementSibling;
      }
    }

    function paint(key, trend, { force = false } = {}) {
      const card = nearby.get(key);
      if (!card || (!force && card.trend === trend)) return;
      if (!trend && card.trend) return; // Keep the preceding window until its successor arrives.
      card.trend = trend;
      card.chart.innerHTML = trend?.rows
        ? charts.sparkline(trend.rows, trend.end - model.defaultStats, trend.end, card.target.interval)
        : "";
      card.note.textContent = trendLabel(card);
      card.note.title = trend
        ? tr("ping.wall.windowEnd", "窗口结束 {time}", { time: charts.formatTime(trend.end) })
        : "";
    }

    function redraw(targets, selected) {
      render(targets, selected);
      for (const [key, card] of nearby) {
        if (card.trend) paint(key, card.trend, { force: true });
      }
    }

    return { start, stop, render, paint, redraw };
  }

  window.BSPingWall = { createPingWall };
})();
