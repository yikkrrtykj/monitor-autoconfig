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

  function portState(port) {
    if (port.adminState === 'down') return { key: 'disabled', label: tr('port.state.disabled', '管理关闭') };
    if (port.adminState === 'up' && port.operState === 'up') return { key: 'up', label: tr('port.state.up', '在线') };
    if (port.adminState === 'up' && port.operState === 'down') return { key: 'down', label: tr('port.state.down', '链路断开') };
    return { key: 'unknown', label: tr('port.state.unknown', '未知') };
  }

  function physicalParts(port) {
    const stacked = /^(Gi|Te|Fa|Hu|Fo|Twe|Eth)([1-9]\d?)\/(\d{1,2})\/([1-9]\d{0,2})$/.exec(port.ifName || '');
    if (stacked) {
      const member = Number(stacked[2]);
      const slot = Number(stacked[3]);
      const number = Number(stacked[4]);
      if (member !== port.stackMember || number !== port.portNumber ||
          member > 16 || number > 256) return null;
      return { family: stacked[1], member, slot, number };
    }

    const standalone = /^(Gi|Te|Fa|Hu|Fo|Twe|Eth)0\/([1-9]\d{0,2})$/.exec(port.ifName || '');
    if (!standalone) return null;
    const member = 1;
    const slot = 0;
    const number = Number(standalone[2]);
    if (member !== port.stackMember || number !== port.portNumber || number > 256) return null;
    return { family: standalone[1], member, slot, number };
  }

  function groupPorts(ports) {
    const groups = new Map();
    const other = [];
    (Array.isArray(ports) ? ports : []).forEach((port, index) => {
      const parts = physicalParts(port);
      if (!parts) {
        other.push({ port, index });
        return;
      }
      const key = `${parts.member}:${parts.family}:${parts.slot}`;
      if (!groups.has(key)) groups.set(key, { ...parts, items: [], seen: new Set() });
      const bank = groups.get(key);
      if (bank.seen.has(parts.number)) {
        other.push({ port, index });
        return;
      }
      bank.seen.add(parts.number);
      bank.items.push({ port, index });
    });
    const banks = [...groups.values()].sort((a, b) => a.member - b.member ||
      a.family.localeCompare(b.family) || a.slot - b.slot);
    banks.forEach((bank) => {
      bank.items.sort((a, b) => a.port.portNumber - b.port.portNumber || a.index - b.index);
      bank.twoRow = bank.items.length >= 24 && Math.max(...bank.items.map((item) => item.port.portNumber)) <= 48;
      if (bank.twoRow) {
        bank.top = bank.items.filter((item) => item.port.portNumber % 2 === 1);
        bank.bottom = bank.items.filter((item) => item.port.portNumber % 2 === 0);
      }
    });
    const memberGroups = new Map();
    banks.forEach((bank) => {
      if (!memberGroups.has(bank.member)) memberGroups.set(bank.member, { member: bank.member, banks: [] });
      memberGroups.get(bank.member).banks.push(bank);
    });
    return { members: [...memberGroups.values()], banks, other };
  }

  function createPortPanel({ document, window, escapeHtml, fetchPortHistory, fetchPortHistoryFallback, renderLineChart, formatBits, setTimeout: delay = setTimeout,
                             clearTimeout: cancel = clearTimeout }) {
    const element = () => document.getElementById('topologyPortPanel');
    let payload = null;
    let hoverTimer = null;
    let selectedIndex = null;
    let historyGeneration = 0;
    let panelState = 'closed';
    let loadingMeta = null;
    let failureCustomMessage = null;
    let lastHistoryState = null;
    let onClose = () => {};
    const safe = (value) => escapeHtml(value == null || value === '' ? '—' : String(value));
    const number = (value, digits = 1) => Number.isFinite(value) ? Number(value).toFixed(digits) : '—';
    const speed = (value) => !Number.isFinite(value) ? '—' : value >= 1e9
      ? `${Number((value / 1e9).toFixed(3))}G` : value >= 1e6 ? `${number(value / 1e6, 0)}M` : `${number(value / 1e3, 0)}K`;
    const rate = (value) => !Number.isFinite(value) ? '—' : value >= 1e9
      ? `${number(value / 1e9)} Gb/s` : value >= 1e6 ? `${number(value / 1e6)} Mb/s`
        : value >= 1e3 ? `${number(value / 1e3)} kb/s` : `${number(value, 0)} b/s`;
    const percent = (value) => Number.isFinite(value) ? `${number(value * 100)}%` : '—';
    const row = (label, value) => `<dt>${safe(label)}</dt><dd>${safe(value)}</dd>`;
    const cumulative = (port) => ['inputErrorsTotal', 'outputErrorsTotal', 'inputDiscardsTotal', 'outputDiscardsTotal']
      .some((field) => Number.isFinite(port[field]) && port[field] > 0);

    function face(item, physical = true) {
      const { port, index } = item;
      const state = portState(port);
      const counterAria = safe(tr('port.counterAria', '存在非零累计计数'));
      return `<button type="button" class="port-face port-state-${state.key}" data-port-index="${index}" aria-label="${safe(port.ifName)} ${safe(state.label)}">
        <span class="port-face-number">${safe(physical ? port.portNumber : port.ifName)}</span>
        <span class="port-face-speed">${speed(port.speedBps)}</span>
        ${cumulative(port) ? `<span class="port-face-counter" aria-label="${counterAria}">·</span>` : ''}
      </button>`;
    }

    function bankHtml(bank) {
      const heading = `${bank.family} ${bank.member}/${bank.slot}`;
      const columns = bank.twoRow ? Math.max(bank.top.length, bank.bottom.length) : bank.items.length;
      const rowHtml = (items) => `<div class="port-bank-row" style="--port-columns:${Math.max(1, columns)}">${items.map((item) => face(item)).join('')}</div>`;
      return `<div class="port-bank ${bank.twoRow ? 'port-bank-wide' : ''}"><h4>${safe(heading)}</h4><div class="port-bank-rows ${bank.twoRow ? 'port-bank-two-row' : 'port-bank-compact'}">
        ${bank.twoRow ? rowHtml(bank.top) + rowHtml(bank.bottom) : rowHtml(bank.items)}
      </div></div>`;
    }

    function memberHtml(group) {
      return `<section class="port-member"><h3>${safe(tr('port.member', '成员 {n}', { n: group.member }))}</h3><div class="port-member-banks">${group.banks.map(bankHtml).join('')}</div></section>`;
    }

    function neighborsText(neighbors) {
      if (neighbors == null) return tr('port.neighbors.unavailable', '邻接资料暂不可用');
      if (!Array.isArray(neighbors) || neighbors.length === 0) return tr('port.neighbors.none', '当前快照未发现邻接');
      const sep = getI18n()?.isEnglish?.() ? '; ' : '；';
      return neighbors.map((neighbor) => {
        const peer = [neighbor.peerName, neighbor.peerIp, neighbor.peerPort].filter(Boolean).join(' / ');
        const protocol = Array.isArray(neighbor.protocols) ? neighbor.protocols.join(', ') : '';
        const members = Array.isArray(neighbor.memberPorts) ? neighbor.memberPorts.join(', ') : '';
        return [
          peer,
          protocol,
          neighbor.aggregatePort ? tr('port.neighbors.agg', '聚合 {port}', { port: neighbor.aggregatePort }) : '',
          members ? tr('port.neighbors.members', '成员 {ports}', { ports: members }) : ''
        ].filter(Boolean).join(' · ');
      }).join(sep);
    }

    const sourceText = (port) => [
      port.metricSource || '—',
      Number.isFinite(port.metricAgeSeconds)
        ? tr('unit.secAgo', '{n} 秒前', { n: number(port.metricAgeSeconds, 0) })
        : ''
    ].filter(Boolean).join(' · ');

    function detailHtml(port) {
      const untagged = tr('port.untagged', '（未标记）');
      const vlan = port.vlanEvidence && Array.isArray(port.vlanEvidence.memberships)
        ? port.vlanEvidence.memberships.map((item) => `${item.vlanId}${item.untagged === true ? untagged : ''}`).join(', ') || '—'
        : '—';
      return `<div class="port-detail-content"><strong>${safe(port.ifName)}</strong><dl>
        ${row(tr('port.field.alias', '别名'), port.ifAlias)}${row(tr('port.field.descr', '描述'), port.ifDescr)}
        ${row(tr('port.field.admin', '管理状态'), port.adminState)}${row(tr('port.field.oper', '链路状态'), port.operState)}
        ${row(tr('port.field.speed', '速率'), speed(port.speedBps))}${row('RX', rate(port.rxBps))}${row('TX', rate(port.txBps))}
        ${row(tr('port.field.source', '指标来源'), sourceText(port))}${row(tr('port.field.rxUtil', 'RX 利用率'), percent(port.rxUtilization))}${row(tr('port.field.txUtil', 'TX 利用率'), percent(port.txUtilization))}
        ${row(tr('port.field.inErr', '输入错误（累计）'), port.inputErrorsTotal)}${row(tr('port.field.outErr', '输出错误（累计）'), port.outputErrorsTotal)}
        ${row(tr('port.field.inDisc', '输入丢弃（累计）'), port.inputDiscardsTotal)}${row(tr('port.field.outDisc', '输出丢弃（累计）'), port.outputDiscardsTotal)}
        ${row(tr('port.field.vlan', 'VLAN 观测数据 / 非配置权威'), vlan)}${row(tr('port.field.neighbors', '当前邻接'), neighborsText(port.neighbors))}
        ${port.wanEvidence ? row('WAN / ISP', [port.wanEvidence.name,
          port.wanEvidence.wanIp && `WAN IP ${port.wanEvidence.wanIp}`,
          port.wanEvidence.gateway && tr('port.field.gateway', '网关 {gw}', { gw: port.wanEvidence.gateway })].filter(Boolean).join(' · ')) : ''}
      </dl></div>`;
    }

    function interfaceTile(port, index) {
      const state = portState(port);
      const counterAria = safe(tr('port.counterAria', '存在非零累计计数'));
      return `<button type="button" class="port-face port-interface-tile port-state-${state.key}" data-port-index="${index}"
        aria-label="${safe(port.ifName)} ${safe(state.label)}">
        <span class="port-interface-name">${safe(port.ifName)}</span>
        <span class="port-interface-summary">${safe(state.label)}${Number.isFinite(port.speedBps) ? ` · ${speed(port.speedBps)}` : ''}</span>
        ${cumulative(port) ? `<span class="port-face-counter" aria-label="${counterAria}">·</span>` : ''}
      </button>`;
    }

    function interfaceSection(title, items) {
      return `<section class="port-interface-section"><h3>${safe(title)}</h3><div class="port-interface-list">${items.map(({ port, index }) => interfaceTile(port, index)).join('')}</div></section>`;
    }

    function openInterfaces(data, counts) {
      const wan = [];
      const other = [];
      data.ports.forEach((port, index) => (port.wanEvidence ? wan : other).push({ port, index }));
      const root = element();
      root.dataset.panelMode = 'interfaces';
      root.hidden = false;
      root.innerHTML = `<header><div><strong>${safe(data.name || data.ip)}</strong><p>${safe(tr('port.panel.model', '型号 {model} · {ip}', { model: data.model == null || data.model === '' ? '—' : data.model, ip: data.ip == null || data.ip === '' ? '—' : data.ip }))}</p></div><button class="port-panel-close" type="button" aria-label="${safe(tr('port.panel.closeInterfacesAria', '关闭接口面板'))}">×</button></header>
        <div class="port-panel-summary">${safe(tr('port.panel.ifSummary', '接口 {total} · 在线 {up} · 离线 {down} · 未知 {unknown} · 管理关闭 {disabled}', { total: data.ports.length, up: counts.up, down: counts.down, unknown: counts.unknown, disabled: counts.disabled }))}</div>
        <div class="port-panel-legend">${safe(tr('port.panel.ifLegend', '累计 errors/discards 非 0 是历史累计证据，不等于当前故障'))}</div>
        ${Array.isArray(data.warnings) && data.warnings.length ? `<div class="port-panel-warnings">${data.warnings.map((warning) => `<p>${safe(warning)}</p>`).join('')}</div>` : ''}
        <div class="port-panel-scroll">${wan.length ? interfaceSection('WAN / ISP', wan) : ''}${interfaceSection(wan.length ? tr('port.panel.otherIfs', '其他接口') : tr('port.panel.allIfs', '接口'), other)}</div>
        <aside class="port-pinned-detail" hidden></aside><div class="port-hover-card" hidden></div>`;
      installEvents();
    }

    function hideHover() {
      if (hoverTimer != null) cancel(hoverTimer);
      hoverTimer = null;
      const card = element().querySelector('.port-hover-card');
      if (card) card.hidden = true;
    }

    function showHover(button) {
      if (!payload) return;
      const index = Number(button.dataset.portIndex);
      const port = payload.ports[index];
      if (!port) return;
      const card = element().querySelector('.port-hover-card');
      if (!card) return;
      card.innerHTML = detailHtml(port);
      card.hidden = false;
      const rect = button.getBoundingClientRect();
      const width = 310;
      const height = Math.min(card.offsetHeight || 340, 500);
      card.style.left = `${Math.max(8, rect.right + width + 12 <= window.innerWidth ? rect.right + 8 : rect.left - width - 8)}px`;
      card.style.top = `${Math.max(8, Math.min(rect.top, window.innerHeight - height - 8))}px`;
    }

    function closePinned() {
      historyGeneration += 1;
      selectedIndex = null;
      lastHistoryState = null;
      const root = element();
      const detail = root.querySelector('.port-pinned-detail');
      if (detail) { detail.hidden = true; detail.innerHTML = ''; }
      root.querySelectorAll('.port-face').forEach((button) => button.setAttribute('aria-pressed', 'false'));
    }

    function pinnedHtml(port) {
      return `<button class="port-pinned-close" type="button" aria-label="${safe(tr('topo.detail.closeAria', '关闭详情'))}">×</button>` + detailHtml(port) +
        `<section class="port-history"><h4>${safe(tr('port.history.title', '最近 15 分钟 RX/TX · {source}', { source: 'Prometheus' }))}</h4><p class="port-history-status">${safe(tr('port.history.loading', '正在读取历史…'))}</p><div id="portHistoryChart" class="port-history-chart" hidden></div></section>`;
    }

    function renderHistoryResult(port, history) {
      const detail = element().querySelector('.port-pinned-detail');
      if (!detail) return;
      const status = detail.querySelector('.port-history-status');
      const title = detail.querySelector('.port-history h4');
      if (title) title.textContent = tr('port.history.title', '最近 15 分钟 RX/TX · {source}', { source: history.source || 'Prometheus' });
      const chart = detail.querySelector('.port-history-chart');
      const ambiguous = ['rx', 'tx'].filter((key) => history.coverage[key] === 'ambiguous');
      const missing = ['rx', 'tx'].filter((key) => !history[key].length);
      if (missing.length === 2) {
        status.textContent = history.source === 'LibreNMS RRD'
          ? tr('port.history.noRrdCoverage', 'Prometheus 与 LibreNMS RRD 均暂无该接口历史 RX/TX 覆盖')
          : ambiguous.length
            ? tr('port.history.ambiguous', 'Prometheus 接口历史存在重复序列，无法确定覆盖')
            : tr('port.history.noPromCoverage', '{prefix}Prometheus 暂无该接口历史 RX/TX 覆盖', {
                prefix: port.metricSource === 'LibreNMS poller' ? tr('port.history.pollerPrefix', '当前值来自 LibreNMS poller；') : ''
              });
        return;
      }
      const dirs = missing.map((key) => key.toUpperCase()).join('/');
      status.textContent = missing.length
        ? (ambiguous.length
          ? tr('port.history.partialAmbiguous', '{dirs} 历史存在重复序列；未补零', { dirs })
          : tr('port.history.partialMissing', '{dirs} 历史暂无覆盖；未补零', { dirs }))
        : '';
      chart.hidden = false;
      renderLineChart('portHistoryChart', [
        { name: 'RX', values: history.rx, color: '#60a5fa' },
        { name: 'TX', values: history.tx, color: '#34d399' }
      ], { legend: 'bottom', axisFormatter: formatBits, valueFormatter: formatBits,
        minHeight: 150, minWidth: 240, minMax: 1, calcs: ['last'] });
    }

    async function loadHistory(device, port, index) {
      const generation = ++historyGeneration;
      lastHistoryState = { status: 'loading', port, history: null };
      const active = () => generation === historyGeneration && payload === device && selectedIndex === index;
      try {
        if (!fetchPortHistory) throw new Error(tr('port.history.unavailable', '历史查询不可用'));
        let history;
        try {
          history = await fetchPortHistory(device, port);
        } catch (error) {
          if (!active()) return;
          if (!fetchPortHistoryFallback) throw error;
        }
        if (!active()) return;
        if ((!history || (!history.rx.length && !history.tx.length)) && fetchPortHistoryFallback) {
          history = await fetchPortHistoryFallback(device.ip, port.ifIndex);
        }
        if (!active()) return;
        lastHistoryState = { status: 'ready', port, history };
        renderHistoryResult(port, history);
      } catch (error) {
        if (!active()) return;
        lastHistoryState = { status: 'error', port, history: null };
        const status = element().querySelector('.port-pinned-detail').querySelector('.port-history-status');
        status.textContent = tr('port.history.retry', '接口历史暂不可用，请稍后重新选择');
      }
    }

    function installEvents() {
      const root = element();
      const portFace = (target) => target && typeof target.closest === 'function'
        ? target.closest('.port-face') : null;
      root.onclick = (event) => {
        if (event.target.closest('.port-pinned-close')) { closePinned(); return; }
        if (event.target.closest('.port-panel-close')) { onClose(); close(); return; }
        const button = event.target.closest('.port-face');
        if (!button || !payload) return;
        const index = Number(button.dataset.portIndex);
        if (!payload.ports[index]) return;
        if (selectedIndex === index) { closePinned(); return; }
        selectedIndex = index;
        const detail = root.querySelector('.port-pinned-detail');
        detail.innerHTML = pinnedHtml(payload.ports[selectedIndex]);
        detail.hidden = false;
        loadHistory(payload, payload.ports[index], index);
        root.querySelectorAll('.port-face').forEach((faceButton) => {
          faceButton.setAttribute('aria-pressed', String(faceButton === button));
        });
      };
      root.onkeydown = (event) => {
        if (event.key === 'Escape' && selectedIndex != null) {
          event.preventDefault();
          event.stopPropagation();
          closePinned();
          hideHover();
        }
      };
      root.onmouseover = (event) => {
        const button = portFace(event.target);
        if (!button || portFace(event.relatedTarget) === button) return;
        hideHover();
        hoverTimer = delay(() => { hoverTimer = null; showHover(button); }, 120);
      };
      root.onmouseout = (event) => {
        const button = portFace(event.target);
        if (button && portFace(event.relatedTarget) !== button) hideHover();
      };
      root.onfocusin = (event) => {
        const button = event.target.closest('.port-face');
        if (button) { hideHover(); showHover(button); }
      };
      root.onfocusout = (event) => {
        if (event.target.closest('.port-face')) hideHover();
      };
    }

    function renderLoading(ip, kind = 'cisco') {
      const root = element();
      root.dataset.panelMode = ['hillstone', 'generic-switch'].includes(kind) ? 'interfaces' : 'physical';
      root.hidden = false;
      const isIf = kind !== 'cisco';
      const title = isIf
        ? tr('port.panel.loadingTitleIf', '接口面板 · {ip}', { ip: ip == null || ip === '' ? '—' : ip })
        : tr('port.panel.loadingTitlePort', '端口面板 · {ip}', { ip: ip == null || ip === '' ? '—' : ip });
      const msg = isIf ? tr('port.panel.loadingIf', '正在读取接口…') : tr('port.panel.loadingPort', '正在读取端口…');
      root.innerHTML = `<header><strong>${safe(title)}</strong><button class="port-panel-close" type="button" aria-label="${safe(tr('port.panel.closeAria', '关闭面板'))}">×</button></header><p>${safe(msg)}</p>`;
      installEvents();
    }

    function loading(ip, kind = 'cisco') {
      close();
      panelState = 'loading';
      loadingMeta = { ip, kind };
      renderLoading(ip, kind);
    }

    function renderOpenPayload(data) {
      const counts = { up: 0, down: 0, unknown: 0, disabled: 0 };
      data.ports.forEach((port) => {
        const oper = port.operState;
        counts[oper === 'up' || oper === 'down' ? oper : 'unknown'] += 1;
        if (port.adminState === 'down') counts.disabled += 1;
      });
      if (['hillstone', 'generic-switch'].includes(data.kind)) { openInterfaces(data, counts); return; }
      const { members, banks, other } = groupPorts(data.ports);
      const physicalCount = banks.reduce((count, bank) => count + bank.items.length, 0);
      const root = element();
      root.dataset.panelMode = 'physical';
      root.hidden = false;
      root.innerHTML = `<header><div><strong>${safe(data.name || data.ip)}</strong><p>${safe(tr('port.panel.model', '型号 {model} · {ip}', { model: data.model == null || data.model === '' ? '—' : data.model, ip: data.ip == null || data.ip === '' ? '—' : data.ip }))}</p></div><button class="port-panel-close" type="button" aria-label="${safe(tr('port.panel.closePortsAria', '关闭端口面板'))}">×</button></header>
        <div class="port-panel-summary">${safe(tr('port.panel.portsSummary', '接口 {total} · 物理可识别 {physical} · 其他 {other} · 运行在线 {up} · 运行离线 {down} · 运行未知 {unknown} · 管理关闭 {disabled}', { total: data.ports.length, physical: physicalCount, other: other.length, up: counts.up, down: counts.down, unknown: counts.unknown, disabled: counts.disabled }))}</div>
        <div class="port-panel-legend" aria-label="${safe(tr('port.panel.legendAria', '端口状态图例'))}">
          <span><i class="port-legend-dot port-state-up"></i>${safe(tr('port.state.up', '在线'))}</span><span><i class="port-legend-dot port-state-down"></i>${safe(tr('port.state.down', '链路断开'))}</span>
          <span><i class="port-legend-dot port-state-disabled"></i>${safe(tr('port.state.disabled', '管理关闭'))}</span><span><i class="port-legend-dot port-state-unknown"></i>${safe(tr('port.state.unknown', '未知'))}</span>
          <span><i class="port-legend-counter"></i>${safe(tr('port.panel.legendCounter', '累计 errors/discards 非 0（不等于当前故障）'))}</span>
        </div>
        ${Array.isArray(data.warnings) && data.warnings.length ? `<div class="port-panel-warnings">${data.warnings.map((warning) => `<p>${safe(warning)}</p>`).join('')}</div>` : ''}
        <div class="port-panel-scroll">${members.map(memberHtml).join('')}
          <details class="port-other"><summary>${safe(tr('port.panel.otherIfsCount', '其他接口 ({n})', { n: other.length }))}</summary><div class="port-other-grid">${other.map((item) => face(item, false)).join('')}</div></details>
        </div><aside class="port-pinned-detail" hidden></aside><div class="port-hover-card" hidden></div>`;
      installEvents();
    }

    function open(data) {
      if (!data || !Array.isArray(data.ports)) { failure(); return; }
      hideHover();
      closePinned();
      payload = data;
      panelState = 'open';
      loadingMeta = null;
      failureCustomMessage = null;
      renderOpenPayload(data);
    }

    function renderFailure(customMsg) {
      const root = element();
      if (!root || root.hidden) return;
      const msg = customMsg || tr('port.panel.failDefault', '端口资料暂不可用');
      root.innerHTML = `<header><strong>${safe(tr('port.panel.failTitle', '端口面板'))}</strong><button class="port-panel-close" type="button" aria-label="${safe(tr('port.panel.closePortsAria', '关闭端口面板'))}">×</button></header><p class="port-panel-warnings">${safe(msg)}</p>`;
      installEvents();
    }

    function failure(message) {
      closePinned();
      hideHover();
      payload = null;
      panelState = 'failure';
      failureCustomMessage = message || null;
      renderFailure(failureCustomMessage);
    }

    function redraw() {
      if (!isOpen()) return;
      if (panelState === 'loading' && loadingMeta) {
        renderLoading(loadingMeta.ip, loadingMeta.kind);
        return;
      }
      if (panelState === 'failure') {
        renderFailure(failureCustomMessage);
        return;
      }
      if (panelState === 'open' && payload) {
        const root = element();
        const otherOpen = Boolean(root.querySelector('.port-other')?.open);
        const savedSelected = selectedIndex;
        const savedHistory = lastHistoryState;
        hideHover();
        renderOpenPayload(payload);
        if (otherOpen) {
          const details = root.querySelector('.port-other');
          if (details) details.open = true;
        }
        if (savedSelected != null && payload.ports[savedSelected]) {
          selectedIndex = savedSelected;
          lastHistoryState = savedHistory;
          const detail = root.querySelector('.port-pinned-detail');
          const port = payload.ports[savedSelected];
          detail.innerHTML = pinnedHtml(port);
          detail.hidden = false;
          root.querySelectorAll('.port-face').forEach((faceButton) => {
            faceButton.setAttribute('aria-pressed', String(Number(faceButton.dataset.portIndex) === savedSelected));
          });
          if (savedHistory?.status === 'ready' && savedHistory.history) {
            renderHistoryResult(port, savedHistory.history);
          } else if (savedHistory?.status === 'error') {
            const status = detail.querySelector('.port-history-status');
            if (status) status.textContent = tr('port.history.retry', '接口历史暂不可用，请稍后重新选择');
          }
        }
      }
    }

    function close() {
      if (element()) {
        hideHover();
        closePinned();
        const root = element();
        root.onclick = root.onkeydown = root.onmouseover = root.onmouseout = root.onfocusin = root.onfocusout = null;
        delete root.dataset.panelMode;
        element().hidden = true;
        element().innerHTML = '';
      }
      payload = null;
      selectedIndex = null;
      panelState = 'closed';
      loadingMeta = null;
      failureCustomMessage = null;
      lastHistoryState = null;
    }

    function setCloseHandler(handler) { onClose = handler; }
    function isOpen() { return Boolean(element() && !element().hidden); }
    return { loading, open, failure, close, isOpen, setCloseHandler, redraw };
  }

  const ns = { createPortPanel, groupPorts, portState };
  if (typeof module !== 'undefined' && module.exports) module.exports = ns;
  else window.BSPortPanel = ns;
}());
