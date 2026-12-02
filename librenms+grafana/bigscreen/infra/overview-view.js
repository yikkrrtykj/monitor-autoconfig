;(function () {
  'use strict';

  const { escapeHtml: esc } = window.BSUtils;
  const { pingHref } = window.BSOverviewModel;
  const business = window.BSBusinessTraffic;
  const maxFaults = 8;
  const fallbackTime = new Intl.DateTimeFormat("zh-CN", { hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false });
  const number = (value, places = 2) => value == null ? "N/A" : value.toFixed(places);
  const count = (values) => values.UP + values.DOWN + values.DEGRADED + values.UNKNOWN;

  const i18n = () => window.BSI18n || null;
  function tr(key, fallback, params) {
    const mod = i18n();
    if (mod && typeof mod.t === "function") return mod.t(key, params);
    if (!params) return fallback;
    return String(fallback).replace(/\{([a-zA-Z0-9_]+)\}/g, (m, k) => (params[k] != null ? String(params[k]) : m));
  }
  function trReason(reason) {
    const mod = i18n();
    return mod && typeof mod.translateEnum === "function" ? mod.translateEnum("wanReason", reason) : reason;
  }
  function formatClockTime(date) {
    const mod = i18n();
    return mod && typeof mod.fmt === "function" ? mod.fmt().clockTime.format(date) : fallbackTime.format(date);
  }
  function healthLabels() {
    return {
      healthy: tr("infra.health.healthy", "All Good"),
      fault: tr("infra.health.fault", "检测到网络异常"),
      partial: tr("infra.health.partial", "监控部分不可用"),
      unavailable: tr("infra.health.unavailable", "监控不可用")
    };
  }
  function faultLabels() {
    return {
      DOWN: tr("infra.fault.DOWN", "已确认离线"),
      DEGRADED: tr("infra.fault.DEGRADED", "质量异常"),
      UNKNOWN: tr("infra.fault.UNKNOWN", "探测未知")
    };
  }

  function targetLink(target) {
    const mod = i18n();
    const label = mod && typeof mod.formatFallbackName === "function"
      ? mod.formatFallbackName(target.name, target.syntheticName)
      : target.name;
    return `<a href="${pingHref(target)}" title="${esc(target.ip)}">${esc(label)}</a>`;
  }

  function badge(status) {
    return `<span class="overview-badge" data-status="${status}">${status}</span>`;
  }

  function sparkline(card) {
    const series = [card.in.points, card.out.points];
    const points = series.flat();
    const peak = points.reduce((max, point) => Math.max(max, point.v ?? 0), 0);
    if (!points.some(({ v }) => v !== null)) {
      return `<div class="overview-no-trend">${esc(tr("infra.wan.noTrend", "近 15 分钟暂无数据"))}</div>`;
    }
    const start = points[0].t;
    const end = points.at(-1).t;
    const path = (values) => {
      let connected = false;
      return values.map(({ t, v }) => {
        if (v === null) {
          connected = false;
          return "";
        }
        const command = connected ? "L" : "M";
        connected = true;
        return `${command}${((t - start) * 198 / (end - start) + 1).toFixed(1)} ${(23 - v * 20 / (peak || 1)).toFixed(1)}`;
      }).join("");
    };
    return `<svg viewBox="0 0 200 26" preserveAspectRatio="none" role="img" aria-label="${esc(tr("infra.wan.sparklineAria", "最近 15 分钟 WAN 入站和出站趋势"))}">
      <path d="M0 23H200" class="overview-baseline" />
      <path d="${path(series[0])}" class="overview-rx" /><path d="${path(series[1])}" class="overview-tx" />
    </svg>`;
  }

  function direction(data, label, color) {
    const valid = data.bps !== null;
    const mbps = valid ? data.bps / 1e6 : null;
    const percent = valid && data.capacity ? mbps * 100 / data.capacity : null;
    const small = valid && data.bps > 0 && mbps < 0.1;
    const rate = small ? number(data.bps / 1000, 1) : number(mbps, 1);
    const rateText = small && rate === "0.0" ? "<0.1" : rate;
    const reasonText = trReason(data.reason);
    const utilAria = percent === null ? "" : tr("infra.wan.utilAria", "占配置容量 {pct}%", { pct: number(percent, 1) });
    const capTitle = percent === null ? "" : tr("infra.wan.capTitle", "配置容量 {cap} Mbps", { cap: data.capacity });
    return `<div class="overview-rate" data-direction="${color}" title="${esc(reasonText)}">
      <span>${esc(label)}</span><strong>${esc(rateText)}${valid ? ` <small>${small ? "Kbps" : "Mbps"}</small>` : ""}</strong>
      <div class="overview-capacity">${percent === null ? "" : `<div class="overview-util" aria-label="${esc(utilAria)}">
        <i style="width:${Math.min(100, percent)}%"></i></div>
        <small title="${esc(capTitle)}">${number(percent, 1)}%<span class="overview-capacity-limit"> / ${data.capacity} Mbps</span></small>`}</div>
    </div>`;
  }

  function bandwidthCard(card) {
    const warnings = [...new Set([card.in.reason, card.out.reason].filter(Boolean))].map(trReason);
    const identity = card.instance && card.index ? `${card.instance} · ifIndex ${card.index}` : tr("infra.wan.identityPending", "接口待核实");
    const capacity = card.in.capacity !== null || card.out.capacity !== null ? "" :
      card.ambiguousName ? tr("infra.wan.ambiguousCap", "同名接口 · 容量待核实") : tr("infra.wan.capPending", "容量待核实");
    const probe = card.probeCoverage;
    const probeLabels = {
      missing: tr("infra.wan.probeMissing", "网关未匹配探测"),
      unconfigured: tr("infra.wan.probeUnconfigured", "未提供网关 · 探测关联待核实"),
      ambiguous: tr("infra.wan.probeAmbiguous", "探测关联有歧义")
    };
    const probeText = probe.state === "matched"
      ? `<a href="${pingHref(probe.target)}">${esc(tr("infra.wan.probeMatched", "探测已关联 · {status}", { status: probe.target.status }))}</a>`
      : esc(probeLabels[probe.state]);
    return `<article class="overview-wan" data-wan-key="${esc(card.key || "")}">
      <h4 title="${esc(`${card.name} · ${identity}`)}">${esc(card.name)}</h4>
      <div class="overview-rates">${direction(card.in, tr("infra.wan.in", "入站 ↓"), "in")}${direction(card.out, tr("infra.wan.out", "出站 ↑"), "out")}</div>
      ${sparkline(card)}
      <div class="overview-wan-notes">
        ${warnings.map((warning) => `<p class="overview-wan-note overview-warning">${esc(warning)}</p>`).join("")}
        ${capacity ? `<p class="overview-wan-note">${esc(capacity)}</p>` : ""}
        <p class="overview-wan-note${probe.state !== "matched" ? " overview-warning" : ""}" data-probe-coverage="${probe.state}">${probeText}</p>
      </div>
    </article>`;
  }

  function faultsMarkup(state) {
    const labels = faultLabels();
    const down = state.faults.filter(({ status }) => status === "DOWN");
    const rows = down.slice(0, maxFaults).map((target) => `<li>
      <div>${targetLink(target)} <small>${esc(target.group)}</small></div>${badge(target.status)}
    </li>`).join("");
    const other = ["DEGRADED", "UNKNOWN"].map((status) => {
      const list = state.faults.filter((target) => target.status === status);
      if (!list.length) return "";
      return `<section class="overview-other-faults"><b>${esc(labels[status])} ${list.length}</b>
        <span>${list.slice(0, 3).map(targetLink).join(" · ")}${list.length > 3 ? ` · <a href="/ping">${esc(tr("infra.faults.otherTargets", "其余目标"))}</a>` : ""}</span></section>`;
    }).join("");
    return `${rows ? `<ul class="overview-faults">${rows}</ul>` : `<p class="overview-empty">${esc(tr("infra.faults.none", "暂无已确认离线设备"))}</p>`}
      ${down.length > maxFaults ? `<p class="overview-note"><a href="/ping">${esc(tr("infra.faults.moreDown", "查看其余离线设备"))}</a></p>` : ""}${other}`;
  }

  function gatewayMarkup(state) {
    if (!state.gatewayRows.length) return `<p class="overview-empty">${esc(tr("infra.gateways.empty", "暂无可用的网关探测目标。"))}</p>`;
    const groups = [
      [tr("infra.gateways.lanGroup", "内网 · 防火墙 / 核心"), false],
      [tr("infra.gateways.ispGroup", "外网 · ISP"), true]
    ].map(([label, external]) => {
      const rows = state.gatewayRows.filter(({ category }) => (category === "isp") === external);
      if (!rows.length) return "";
      return `<tbody><tr class="overview-gateway-group"><th scope="rowgroup" colspan="5">${esc(label)}</th></tr>
        ${rows.map((target) => `<tr data-gateway>
          <th scope="row">${targetLink(target)} <small>${esc(target.group)}</small></th>
          <td>${badge(target.status)}</td><td>${number(target.rtt)}</td><td>${number(target.stddev)}</td>
          <td>${target.loss.loss == null ? "N/A" : `${number(target.loss.loss, 1)}%`}</td>
        </tr>`).join("")}</tbody>`;
    }).join("");
    return `<p class="overview-note overview-table-hint" id="overviewGatewayScrollHint">${esc(tr("infra.gateways.scrollHint", "横向滑动或聚焦表格后按方向键，可查看全部列。"))}</p>
    <div class="overview-table-wrap" tabindex="0" role="region" aria-labelledby="overviewGatewayTitle"
      aria-describedby="overviewGatewayScrollHint"><table><thead><tr>
      <th scope="col">Name</th><th scope="col">Status</th><th scope="col">RTT <small>ms</small></th>
      <th scope="col">STDDEV <small>ms</small></th><th scope="col">Loss <small>%</small></th>
    </tr></thead>${groups}</table></div>
    ${state.moreGateways ? `<p class="overview-note">${esc(tr("infra.gateways.more", "另有 {n} 个网关探测目标见", { n: state.moreGateways }))} <a href="/ping">${esc(tr("infra.gateways.pingLink", "Ping 监控"))}</a>${i18n()?.isEnglish() ? "." : "。"}</p>` : ""}`;
  }

  function createOverviewView(root) {
    const select = (part) => root.querySelector(`[data-overview="${part}"]`);
    const rendered = new Map();
    root.addEventListener("click", (event) => {
      if (event.target.closest("a")) return;
      event.target.closest("tr[data-gateway]")?.querySelector("a")?.click();
    });
    function html(part, markup) {
      const element = select(part);
      if (rendered.get(part) === markup) return;
      const previousTable = element.querySelector(".overview-table-wrap");
      const tableScroll = previousTable && { left: previousTable.scrollLeft, top: previousTable.scrollTop };
      const active = document.activeElement;
      const focused = element.contains(active) ? active.getAttribute("href") : null;
      const tableFocused = previousTable && previousTable === active;
      element.innerHTML = markup;
      rendered.set(part, markup);
      const table = element.querySelector(".overview-table-wrap");
      if (tableScroll && table) {
        table.scrollTo(tableScroll);
        if (tableFocused) table.focus({ preventScroll: true });
      }
      if (focused) [...element.querySelectorAll("a")].find((link) => link.getAttribute("href") === focused)?.focus({ preventScroll: true });
    }
    return function render(state, meta) {
      const hLabels = healthLabels();
      const fLabels = faultLabels();
      const health = select("health");
      health.dataset.health = state.health;
      health.dataset.availability = state.availability;
      const healthText = state.health === "fault" && state.availability !== "ready"
        ? `${hLabels.fault} · ${hLabels[state.availability]}` : hLabels[state.health];
      health.textContent = meta.pingState === "loading" ? tr("infra.health.loading", "正在读取监控") : healthText;
      const infra = state.infraCounts;
      const isp = state.ispCounts;
      html("infra", tr("infra.countsSummary", "<b>{online} 在线</b> · <b>{down} 离线</b> · <b>{unknown} 未知</b>", {
        online: infra.UP + infra.DEGRADED,
        down: infra.DOWN,
        unknown: infra.UNKNOWN
      }));
      select("isp").textContent = tr("infra.ispOnline", "{online} / {total} 在线", {
        online: isp.UP + isp.DEGRADED,
        total: count(isp)
      });
      select("quality").textContent = String(infra.DEGRADED + isp.DEGRADED);
      select("updated").textContent = meta.lastProbe === null ? "—" : formatClockTime(new Date(meta.lastProbe * 1000));
      const coverage = [
        state.agedOut ? tr("infra.coverage.agedOut", "{n} 个目标已超出观察窗口", { n: state.agedOut }) : "",
        state.uncovered ? tr("infra.coverage.uncovered", "{n} 个 WAN 网关缺少探测覆盖", { n: state.uncovered }) : "",
        state.unconfigured ? tr("infra.coverage.unconfigured", "{n} 个 WAN 未提供网关，探测关联待核实", { n: state.unconfigured }) : "",
        state.ambiguous ? tr("infra.coverage.ambiguous", "{n} 个 WAN 探测关联有歧义", { n: state.ambiguous }) : "",
        state.missingGroups ? tr("infra.coverage.missingGroups", "Core 或 ISP 网关覆盖不足") : "",
        state.missingFirewallVips ? tr("infra.coverage.missingFwVip", "{n} 个已配置的 FW VIP 缺少探测覆盖", { n: state.missingFirewallVips }) : "",
        state.firewallConfigInvalid ? tr("infra.coverage.invalidFwVip", "FW VIP 探测配置无效") : "",
        state.incomplete ? tr("infra.coverage.incomplete", "部分关键目标 RTT 或 Loss 样本不足") : "",
        state.statsUnavailable ? tr("infra.coverage.statsUnavailable", "STDDEV 查询不可用") : "",
        state.wanUnavailable && meta.wanState !== "loading" ? tr("infra.coverage.wanUnavailable", "WAN 采集缺失或部分不可用") : ""
      ].filter(Boolean).join(" · ");
      select("coverage").textContent = coverage;
      select("wan-source").textContent = meta.wanState === "loading" ? tr("infra.wanSource.loading", "正在读取 WAN") :
        state.wanUnavailable ? tr("infra.wanSource.unavailable", "WAN 采集缺失或部分不可用") : tr("infra.wanSource.ready", "IF-MIB · 近 15 分钟");
      html("bandwidth", state.wans.length ? state.wans.map(bandwidthCard).join("") :
        `<p class="overview-empty">${esc(meta.wanState === "loading" ? tr("infra.wan.loading", "正在读取已发现 WAN 接口…") : tr("infra.wan.empty", "WAN 清单为空或暂不可用。"))}</p>`);
      if (business && select("bc-ob") && select("bc-vlan")) {
        html("bc-ob", business.render(meta.bcData?.remote_ob, meta.bcState, "remote_ob", meta.bcNow));
        html("bc-vlan", business.render(meta.bcData?.business_vlan, meta.bcState, "business_vlan", meta.bcNow));
      }
      html("fault-summary", Object.entries(fLabels).map(([status, label]) =>
        `<span class="overview-badge" data-status="${status}" data-count="${state.total[status]}">${esc(label)} ${state.total[status]}</span>`).join(""));
      html("faults", faultsMarkup(state));
      html("gateways", gatewayMarkup(state));
    };
  }

  window.BSOverviewView = { createOverviewView };
})();
