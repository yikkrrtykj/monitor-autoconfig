;(function () {
  'use strict';

  // P2-B B1: read-only AP placement list for the wireless page. Data comes only
  // from the authenticated /platform-api/network/ap-placement snapshot; this
  // module never reads the raw shadow file and never drives topology edges.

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

  const LEVELS = ['confirmed-direct', 'observed-attachment', 'ambiguous', 'unresolved'];
  const LEVEL_LABELS = {
    'confirmed-direct': '已确认直连',
    'observed-attachment': '已验证转发出口，物理直连未确认',
    'ambiguous': '存在多个候选或证据冲突',
    'unresolved': '暂无可靠当前位置'
  };
  const LEVEL_TONES = {
    'confirmed-direct': 'good',
    'observed-attachment': 'warn',
    'ambiguous': 'warn',
    'unresolved': 'bad'
  };
  const ONLINE_LABELS = {
    online: '在线',
    offline: '离线',
    unknown: '未知（无可靠心跳）'
  };
  const COVERAGE_LABELS = {
    complete: '完整',
    partial: '不完整',
    unknown: '未知'
  };
  const DEFAULT_INTERVAL_MS = 30000;
  const DEFAULT_STALE_AFTER_MS = 75000;
  const MAX_TEXT_LENGTH = 160;
  const MAX_DETAIL_LINES = 40;
  const MAX_SNAPSHOT_AGE_SECONDS = 86400;
  const MAX_PLACEMENT_ENTRIES = 512;

  function levelLabel(level) {
    if (!Object.prototype.hasOwnProperty.call(LEVEL_LABELS, level)) return level;
    return tr(`apPlace.levelFull.${level}`, LEVEL_LABELS[level]);
  }

  function onlineText(state) {
    const key = Object.prototype.hasOwnProperty.call(ONLINE_LABELS, state) ? state : 'unknown';
    return tr(`apPlace.online.${key}`, ONLINE_LABELS[key]);
  }

  function coverageTextFor(status) {
    const key = Object.prototype.hasOwnProperty.call(COVERAGE_LABELS, status) ? status : 'unknown';
    return tr(`apPlace.cov.${key}`, COVERAGE_LABELS[key]);
  }

  function invalidSnapshot(code) {
    const error = new Error('invalid ap placement snapshot');
    error.payload = { code };
    return error;
  }

  function validateSnapshot(payload) {
    // The API is authoritative for per-AP evidence. The UI still validates the
    // envelope so a malformed/expired 200 response can never look current.
    if (!payload || typeof payload !== 'object' || Array.isArray(payload)) {
      throw invalidSnapshot('invalid_snapshot');
    }
    if (payload.ok !== true || payload.valid !== true) {
      throw invalidSnapshot('invalid_snapshot');
    }
    if (payload.schema_version !== 1) {
      throw invalidSnapshot('schema_unsupported');
    }
    const generatedAt = payload.generated_at;
    const maxAge = payload.max_age_seconds;
    const fileAge = payload.file_age_seconds;
    if (typeof generatedAt !== 'number' || !Number.isFinite(generatedAt) || generatedAt <= 0) {
      throw invalidSnapshot('invalid_generated_at');
    }
    if (!Number.isInteger(maxAge) || maxAge <= 0 || maxAge > MAX_SNAPSHOT_AGE_SECONDS) {
      throw invalidSnapshot('invalid_max_age');
    }
    if (typeof fileAge !== 'number' || !Number.isFinite(fileAge) || fileAge < 0 || fileAge > maxAge) {
      throw invalidSnapshot('snapshot_stale');
    }
    if (!Array.isArray(payload.placements)
        || payload.placements.length > MAX_PLACEMENT_ENTRIES) {
      throw invalidSnapshot('invalid_placements');
    }
    if (!payload.counts || typeof payload.counts !== 'object' || Array.isArray(payload.counts)) {
      throw invalidSnapshot('invalid_counts');
    }
    return { maxAge, fileAge };
  }

  function isPlacementEnabled(value) {
    return ['1', 'true', 'yes', 'on'].includes(
      String(value == null ? '' : value).trim().toLowerCase()
    );
  }

  function normalizeMac(value) {
    const text = String(value == null ? '' : value).trim();
    if (!text) return '';
    const compact = text.replace(/[^0-9a-fA-F]/g, '').toLowerCase();
    if (compact.length !== 12) return '';
    return [
      compact.slice(0, 2), compact.slice(2, 4), compact.slice(4, 6),
      compact.slice(6, 8), compact.slice(8, 10), compact.slice(10, 12)
    ].join(':');
  }

  function formatAge(value) {
    if (value == null || value === '') return tr('app.unknown', '未知');
    const age = Number(value);
    if (!Number.isFinite(age) || age < 0) return tr('app.unknown', '未知');
    const total = Math.round(age);
    const secUnit = tr('unit.second', '秒');
    const minUnit = tr('unit.minShort', '分');
    const hrUnit = tr('unit.hour', '小时');
    if (total < 60) return `${total} ${secUnit}`;
    const minutes = Math.floor(total / 60);
    const seconds = total % 60;
    if (minutes < 60) return seconds ? `${minutes} ${minUnit} ${seconds} ${secUnit}` : `${minutes} ${minUnit}`;
    const hours = Math.floor(minutes / 60);
    const rest = minutes % 60;
    return rest ? `${hours} ${hrUnit} ${rest} ${minUnit}` : `${hours} ${hrUnit}`;
  }

  function formatClock(timestamp) {
    const seconds = Number(timestamp);
    if (!Number.isFinite(seconds) || seconds <= 0) return tr('app.unknown', '未知');
    try {
      const date = new Date(seconds * 1000);
      if (!Number.isFinite(date.getTime())) return tr('app.unknown', '未知');
      const mod = getI18n();
      if (mod && typeof mod.fmt === 'function') return mod.fmt().timeSec.format(date);
      return date.toLocaleTimeString('zh-CN', { hour12: false });
    } catch (error) {
      return tr('app.unknown', '未知');
    }
  }

  function safeErrorCode(value) {
    const text = String(value == null ? '' : value).trim();
    return /^[a-z0-9_]{1,64}$/.test(text) ? text : '';
  }

  function createApPlacementPanel(dependencies) {
    const doc = dependencies.document;
    const win = dependencies.window;
    const escapeHtml = dependencies.escapeHtml || ((value) => String(value == null ? '' : value));
    const fetchApPlacement = dependencies.fetchApPlacement;
    const canRead = dependencies.canRead || (() => Promise.resolve(false));
    const onAuthFailure = dependencies.onAuthFailure;
    const enabled = dependencies.enabled === true;
    const now = dependencies.now || (() => Date.now());
    const intervalMs = dependencies.intervalMs || DEFAULT_INTERVAL_MS;
    const staleAfterMs = dependencies.staleAfterMs || DEFAULT_STALE_AFTER_MS;

    let started = false;
    let timer = null;
    let lifecycle = 0;
    let sequence = 0;
    let inFlight = null;
    let lastSuccessAt = 0;
    let lastPayload = null;
    let lastStatusResolver = null;
    let lastStatusTone = '';
    let displayExpiresAt = 0;
    let searchText = '';
    let levelFilter = '';
    let bound = false;
    let visibilityBound = false;

    function getElements() {
      return {
        section: doc.getElementById('apPlacementSection'),
        status: doc.getElementById('apPlacementStatus'),
        summary: doc.getElementById('apPlacementSummary'),
        list: doc.getElementById('apPlacementList'),
        search: doc.getElementById('apPlacementSearch'),
        level: doc.getElementById('apPlacementLevelFilter'),
        refresh: doc.getElementById('apPlacementRefresh')
      };
    }

    function clipped(value) {
      const text = String(value == null ? '' : value);
      return text.length > MAX_TEXT_LENGTH ? `${text.slice(0, MAX_TEXT_LENGTH)}…` : text;
    }

    function escaped(value) {
      return escapeHtml(clipped(value));
    }

    function renderStatus() {
      const status = doc.getElementById('apPlacementStatus');
      if (!status) return;
      const text = typeof lastStatusResolver === 'function' ? lastStatusResolver() : (lastStatusResolver || '');
      status.textContent = text;
      status.dataset.tone = lastStatusTone || '';
    }

    function setStatus(messageOrResolver, tone) {
      lastStatusResolver = messageOrResolver == null ? '' : messageOrResolver;
      lastStatusTone = tone || '';
      renderStatus();
    }

    function showSection() {
      const section = doc.getElementById('apPlacementSection');
      if (section) section.hidden = false;
    }

    function hideSection() {
      const section = doc.getElementById('apPlacementSection');
      if (section) section.hidden = true;
    }

    function clearContent(messageOrResolver, tone) {
      const elements = getElements();
      if (elements.list) elements.list.innerHTML = '';
      if (elements.summary) elements.summary.innerHTML = '';
      lastPayload = null;
      lastSuccessAt = 0;
      displayExpiresAt = 0;
      if (messageOrResolver != null) setStatus(messageOrResolver, tone);
      else {
        lastStatusResolver = '';
        lastStatusTone = '';
      }
    }

    function clear() {
      lifecycle += 1;
      sequence += 1;
      inFlight = null;
      clearContent();
      hideSection();
    }

    function rowIdentity(row) {
      const mac = normalizeMac(row.ap_mac);
      if (mac) return `mac:${mac}`;
      const ip = String(row.ap_ip == null ? '' : row.ap_ip).trim();
      return ip ? `ip:${ip}` : '';
    }

    function buildRows(payload) {
      const placements = Array.isArray(payload.placements) ? payload.placements : [];
      const seen = new Set();
      const rows = [];
      let duplicates = 0;
      placements.forEach((item) => {
        if (!item || typeof item !== 'object') return;
        const identity = rowIdentity(item);
        if (identity && seen.has(identity)) {
          duplicates += 1;
          return;
        }
        if (identity) seen.add(identity);
        rows.push(item);
      });
      rows.sort((left, right) => {
        const leftLevel = LEVELS.indexOf(left.level);
        const rightLevel = LEVELS.indexOf(right.level);
        const levelOrder = (leftLevel < 0 ? LEVELS.length : leftLevel)
          - (rightLevel < 0 ? LEVELS.length : rightLevel);
        if (levelOrder) return levelOrder;
        return String(left.ap_name || left.ap_ip || '')
          .localeCompare(String(right.ap_name || right.ap_ip || ''), 'zh-CN');
      });
      return { rows, duplicates };
    }

    function countChip(label, value, tone) {
      return `<span class="ap-placement-chip ${tone || ''}"><b>${escaped(value)}</b>${escaped(label)}</span>`;
    }

    function coverageLabel(row) {
      return coverageTextFor(String(row.coverage_status || 'unknown'));
    }

    function onlineLabel(row) {
      return onlineText(row.online);
    }

    function evidenceLines(row) {
      const evidence = row.evidence && typeof row.evidence === 'object' ? row.evidence : {};
      const fdb = evidence.fdb && typeof evidence.fdb === 'object' ? evidence.fdb : {};
      const exact = evidence.exact_snmp && typeof evidence.exact_snmp === 'object'
        ? evidence.exact_snmp : {};
      const manual = evidence.manual_confirmation && typeof evidence.manual_confirmation === 'object'
        ? evidence.manual_confirmation : {};
      const direct = evidence.direct_neighbor && typeof evidence.direct_neighbor === 'object'
        ? evidence.direct_neighbor : {};
      const online = evidence.online && typeof evidence.online === 'object' ? evidence.online : {};
      const coverage = evidence.coverage && typeof evidence.coverage === 'object'
        ? evidence.coverage : {};
      const sep = getI18n()?.isEnglish?.() ? '; ' : '；';
      const lines = [
        ['AP MAC', row.ap_mac || '—'],
        [tr('apPlace.ev.fdbStatus', 'FDB 状态'), fdb.status || '—'],
        [tr('apPlace.fact.fdbAge', 'FDB 候选年龄'), fdb.candidate_age_seconds == null ? '—' : formatAge(fdb.candidate_age_seconds)],
        [tr('apPlace.ev.fdbCount', 'FDB 候选数'), fdb.raw_candidates == null ? '—' : fdb.raw_candidates],
        [tr('apPlace.ev.exactStatus', 'Exact 状态'), exact.status || '—'],
        [tr('apPlace.ev.exactAt', 'Exact 验证时间'), formatClock(exact.validated_at)],
        [tr('apPlace.fact.exactAge', 'Exact 验证年龄'), exact.validation_age_seconds == null ? '—' : formatAge(exact.validation_age_seconds)],
        ['Manual Confirmation', manual.status || '—'],
        ['Direct Neighbor', `${direct.status || '—'}${direct.source ? ` · ${direct.source}` : ''}`],
        ['Online evidence', `${online.status || '—'}${online.source ? ` · ${online.source}` : ''}`],
        ['Coverage', `${coverageTextFor(coverage.status)}`
          + (Array.isArray(coverage.reasons) && coverage.reasons.length
            ? ` · ${coverage.reasons.join(sep)}` : '')]
      ];
      if (Array.isArray(row.warnings) && row.warnings.length) {
        lines.push(['Warnings', row.warnings.join(sep)]);
      }
      const last = row.last_observed && typeof row.last_observed === 'object' ? row.last_observed : null;
      if (last) {
        lines.push([tr('apPlace.ev.lastObserved', '历史位置（非当前）'), [
          last.switch_ip || '—',
          last.switch_port || '—',
          last.vlan == null ? 'VLAN —' : `VLAN ${last.vlan}`,
          last.evidence_age_seconds == null
            ? tr('apPlace.ev.ageUnknown', '年龄 —')
            : tr('apPlace.ev.age', '年龄 {age}', { age: formatAge(last.evidence_age_seconds) })
        ].join(' · ')]);
      }
      return lines.slice(0, MAX_DETAIL_LINES);
    }

    function fact(label, value) {
      return `<div><dt>${escaped(label)}</dt><dd>${escaped(value)}</dd></div>`;
    }

    function rowHtml(row) {
      const level = LEVELS.includes(row.level) ? row.level : 'unresolved';
      const tone = LEVEL_TONES[level] || 'warn';
      const details = evidenceLines(row)
        .map(([label, value]) => fact(label, value))
        .join('');
      const reason = row.reason ? row.reason : '—';
      return `<article class="ap-placement-row level-${escaped(level)} ${tone}" data-mac="${escaped(normalizeMac(row.ap_mac))}">
  <div class="ap-placement-row-head">
    <div class="ap-placement-identity">
      <strong>${escaped(row.ap_name || tr('apPlace.unnamed', '未命名 AP'))}</strong>
      <span>${escaped(row.ap_ip || '—')}</span>
    </div>
    <span class="ap-placement-level ${tone}">${escaped(levelLabel(level))}</span>
  </div>
  <dl class="ap-placement-facts">
    ${fact(tr('apPlace.fact.switch', '交换机'), row.switch_ip || '—')}
    ${fact(tr('apPlace.fact.port', '端口'), row.switch_port || '—')}
    ${fact('VLAN', row.vlan == null ? '—' : row.vlan)}
    ${fact(tr('apPlace.fact.online', '在线状态'), onlineLabel(row))}
    ${fact(tr('apPlace.fact.exactAge', 'Exact 验证年龄'), row.evidence_age_seconds == null ? '—' : formatAge(row.evidence_age_seconds))}
    ${fact(tr('apPlace.fact.fdbAge', 'FDB 候选年龄'), row.evidence && row.evidence.fdb
      && row.evidence.fdb.candidate_age_seconds != null
      ? formatAge(row.evidence.fdb.candidate_age_seconds) : '—')}
    ${fact(tr('apPlace.fact.coverage', '采集覆盖'), coverageLabel(row))}
    ${fact(tr('apPlace.fact.reason', '定位原因'), reason)}
  </dl>
  <details class="ap-placement-evidence">
    <summary>${escaped(tr('apPlace.evidenceSummary', '证据详情'))}</summary>
    <dl class="ap-placement-detail">${details}</dl>
  </details>
</article>`;
    }

    function captureListState(list) {
      const state = { expanded: [], focusedMac: '' };
      if (!list || typeof list.querySelectorAll !== 'function') return state;
      Array.from(list.querySelectorAll('.ap-placement-row')).forEach((row) => {
        const details = row.querySelector && row.querySelector('.ap-placement-evidence');
        if (details && details.open && row.dataset && row.dataset.mac) {
          state.expanded.push(row.dataset.mac);
        }
      });
      const active = doc.activeElement;
      if (active && typeof active.closest === 'function') {
        const focusedRow = active.closest('.ap-placement-row');
        if (focusedRow && focusedRow.dataset && focusedRow.dataset.mac) {
          state.focusedMac = focusedRow.dataset.mac;
        }
      }
      return state;
    }

    function restoreListState(list, state) {
      if (!list || typeof list.querySelectorAll !== 'function') return;
      const rows = Array.from(list.querySelectorAll('.ap-placement-row'));
      rows.forEach((row) => {
        if (!state.expanded.includes(row.dataset.mac)) return;
        const details = row.querySelector && row.querySelector('.ap-placement-evidence');
        if (details) details.open = true;
      });
      if (!state.focusedMac) return;
      const focusedRow = rows.find((row) => row.dataset.mac === state.focusedMac);
      if (!focusedRow) return;
      const summary = focusedRow.querySelector && focusedRow.querySelector('summary');
      if (summary && typeof summary.focus === 'function') summary.focus();
    }

    function renderRows() {
      const list = doc.getElementById('apPlacementList');
      if (!list) return;
      const prior = captureListState(list);
      if (!lastPayload) {
        list.innerHTML = '';
        return;
      }
      const { rows } = buildRows(lastPayload);
      const needle = searchText.trim().toLowerCase();
      const filtered = rows.filter((row) => {
        if (levelFilter && row.level !== levelFilter) return false;
        if (!needle) return true;
        const haystack = [
          row.ap_name, row.ap_ip, row.switch_ip, row.switch_port, row.vlan, row.reason
        ].map((value) => String(value == null ? '' : value).toLowerCase()).join(' ');
        return haystack.includes(needle);
      });
      if (!filtered.length) {
        list.innerHTML = `<div class="ap-placement-empty">${escaped(tr('apPlace.empty', '没有匹配的 AP'))}</div>`;
        return;
      }
      list.innerHTML = filtered.map(rowHtml).join('');
      restoreListState(list, prior);
    }

    function renderSummary(payload) {
      const summary = doc.getElementById('apPlacementSummary');
      if (!summary) return;
      const counts = payload.counts && typeof payload.counts === 'object' ? payload.counts : {};
      const coverage = payload.coverage && typeof payload.coverage === 'object' ? payload.coverage : {};
      const coverageText = coverageTextFor(coverage.status);
      const warnings = Array.isArray(payload.warnings) ? payload.warnings : [];
      const metaText = tr(
        'apPlace.meta',
        '采集覆盖：{cov}{partial} · 数据时间：{time} · 文件年龄：{age}{warnings}',
        {
          cov: coverageText,
          partial: coverage.status === 'partial' ? tr('apPlace.metaPartial', '（证据不完整）') : '',
          time: formatClock(payload.generated_at),
          age: formatAge(payload.file_age_seconds),
          warnings: warnings.length ? tr('apPlace.metaWarnings', ' · 警告 {n} 条', { n: warnings.length }) : ''
        }
      );
      summary.innerHTML = `
        <div class="ap-placement-chips">
          ${countChip(tr('apPlace.chip.total', '台 AP'), counts.total == null ? 0 : counts.total, '')}
          ${countChip(tr('apPlace.level.confirmed-direct', '已确认直连'), counts.confirmed_direct == null ? 0 : counts.confirmed_direct, 'good')}
          ${countChip(tr('apPlace.level.observed-attachment', '已验证转发出口'), counts.observed_attachment == null ? 0 : counts.observed_attachment, 'warn')}
          ${countChip(tr('apPlace.chip.ambiguous', '多候选/冲突'), counts.ambiguous == null ? 0 : counts.ambiguous, 'warn')}
          ${countChip(tr('apPlace.level.unresolved', '暂无可靠定位'), counts.unresolved == null ? 0 : counts.unresolved, 'bad')}
          ${countChip(tr('apPlace.chip.onlineTriple', '在线/离线/未知'), `${counts.online == null ? 0 : counts.online} / ${counts.offline == null ? 0 : counts.offline} / ${counts.unknown == null ? 0 : counts.unknown}`, '')}
        </div>
        <p class="ap-placement-meta">${escaped(metaText)}</p>`;
    }

    function render(payload, meta) {
      lastPayload = payload;
      lastSuccessAt = now();
      displayExpiresAt = lastSuccessAt
        + Math.max(0, (meta.maxAge - meta.fileAge) * 1000);
      showSection();
      const duplicates = buildRows(payload).duplicates;
      renderSummary(payload);
      renderRows();
      const warnings = Array.isArray(payload.warnings) ? payload.warnings : [];
      setStatus(() => {
        const parts = [warnings.length
          ? tr('apPlace.status.degraded', '数据已降级，存在 {n} 条警告。', { n: warnings.length })
          : tr('apPlace.status.updated', '已更新 · {time}', { time: formatClock(payload.generated_at) })];
        if (duplicates) parts.push(tr('apPlace.status.duplicates', '已忽略 {n} 个重复 AP 身份。', { n: duplicates }));
        return parts.join(' ');
      }, warnings.length ? 'warn' : '');
    }

    function failureMessage(error) {
      if (error && (error.status === 401 || error.status === 403)) {
        return {
          message: () => tr('apPlace.status.authExpired', '登录状态已失效，请重新登录后查看 AP 定位。'),
          tone: 'bad',
          auth: true
        };
      }
      const code = safeErrorCode(error && error.payload && error.payload.code);
      if (code) {
        return {
          message: () => tr('apPlace.status.unavailableCode', 'AP 定位数据不可用（{code}）。', { code }),
          tone: 'bad',
          auth: false
        };
      }
      return {
        message: () => tr('apPlace.status.failed', 'AP 定位请求失败，请稍后重试。'),
        tone: 'bad',
        auth: false
      };
    }

    async function refresh() {
      if (!enabled || !started) return;
      if (inFlight && inFlight.lifecycle === lifecycle) return;
      const elements = getElements();
      if (!elements.section) return;
      const requestLifecycle = lifecycle;
      if (lastPayload && displayExpiresAt && now() > displayExpiresAt) {
        clearContent(() => tr('apPlace.status.staleReload', '数据已过期，正在重新读取…'), 'loading');
      }
      const token = ++sequence;
      inFlight = { lifecycle: requestLifecycle, token };
      const isCurrent = () => started && lifecycle === requestLifecycle && token === sequence;
      try {
        let authenticated = false;
        try {
          authenticated = (await canRead()) === true;
        } catch (error) {
          authenticated = false;
        }
        if (!isCurrent()) return;
        if (!authenticated) {
          clearContent();
          hideSection();
          return;
        }
        showSection();
        if (!lastPayload) setStatus(() => tr('apPlace.status.loading', '正在读取 AP 定位…'), 'loading');
        const payload = await fetchApPlacement();
        if (!isCurrent()) return;
        const meta = validateSnapshot(payload);
        render(payload, meta);
      } catch (error) {
        if (!isCurrent()) return;
        clearContent();
        const failure = failureMessage(error);
        showSection();
        setStatus(failure.message, failure.tone);
        if (failure.auth && typeof onAuthFailure === 'function') onAuthFailure();
      } finally {
        if (inFlight && inFlight.lifecycle === requestLifecycle && inFlight.token === token) {
          inFlight = null;
        }
      }
    }

    function clearTimer() {
      if (timer) {
        win.clearInterval(timer);
        timer = null;
      }
    }

    function onVisibilityChange() {
      if (!started) return;
      if (doc.hidden) {
        clearTimer();
        return;
      }
      if (lastSuccessAt && now() - lastSuccessAt > staleAfterMs) {
        clearContent(() => tr('apPlace.status.staleReload', '数据已过期，正在重新读取…'), 'loading');
      } else if (lastPayload && displayExpiresAt && now() > displayExpiresAt) {
        clearContent(() => tr('apPlace.status.staleReload', '数据已过期，正在重新读取…'), 'loading');
      }
      refresh();
      if (!timer) timer = win.setInterval(refresh, intervalMs);
    }

    function bindOnce(elements) {
      if (bound) return;
      bound = true;
      if (elements.search) {
        elements.search.addEventListener('input', () => {
          searchText = String(elements.search.value || '');
          renderRows();
        });
      }
      if (elements.level) {
        elements.level.addEventListener('change', () => {
          levelFilter = String(elements.level.value || '');
          renderRows();
        });
      }
      if (elements.refresh) {
        elements.refresh.addEventListener('click', () => {
          refresh();
        });
      }
    }

    function redraw() {
      if (!enabled) return;
      const elements = getElements();
      if (!elements.section || elements.section.hidden) return;
      if (lastPayload) {
        renderSummary(lastPayload);
        renderRows();
      }
      renderStatus();
    }

    function start() {
      if (!enabled) return;
      const elements = getElements();
      if (!elements.section) return;
      bindOnce(elements);
      if (started) {
        refresh();
        return;
      }
      started = true;
      if (!visibilityBound) {
        doc.addEventListener('visibilitychange', onVisibilityChange);
        visibilityBound = true;
      }
      refresh();
      clearTimer();
      timer = win.setInterval(refresh, intervalMs);
    }

    function stop() {
      started = false;
      lifecycle += 1;
      sequence += 1;
      inFlight = null;
      clearTimer();
      if (visibilityBound) {
        doc.removeEventListener('visibilitychange', onVisibilityChange);
        visibilityBound = false;
      }
      clearContent();
      hideSection();
    }

    return {
      start,
      stop,
      refresh,
      clear,
      redraw,
      hasScheduledRefresh: () => Boolean(timer)
    };
  }

  const ns = { createApPlacementPanel, isPlacementEnabled, normalizeMac, formatAge };

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = ns;
  } else {
    window.BSApPlacement = ns;
  }
}());
