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

  function createEvidencePanel(dependencies) {
    const {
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
    } = dependencies;

    let evidenceSeq = 0;
    let lastEvidenceExport = null;
    let lastViewState = null;
    let active = false;

    function evidenceWindow() {
      const atInput = document.getElementById("evidenceAt");
      const windowInput = document.getElementById("evidenceWindow");
      const centerDate = atInput && atInput.value ? new Date(atInput.value) : new Date();
      const center = Number.isFinite(centerDate.getTime()) ? centerDate.getTime() / 1000 : Date.now() / 1000;
      // The dropdown value is the TOTAL window (minutes), centered on the query time.
      const minutes = Math.max(1, Number(windowInput && windowInput.value ? windowInput.value : 10));
      const half = (minutes * 60) / 2;
      const now = Math.floor(Date.now() / 1000);
      const end = Math.min(Math.floor(center + half), now);
      const start = Math.floor(center - half);
      return {
        start: start <= end ? start : Math.max(0, end - minutes * 60),
        end,
        // Evidence pages are used after a dispute, so keep short ISP flaps visible.
        step: 1
      };
    }

    function evidencePlayerSelector(team, seat, network) {
      const networkFilter = network === "all" ? 'network=~".*"' : `network="${escapeLabel(network)}"`;
      return `role="player",team="${escapeLabel(team)}",seat="${escapeLabel(seat)}",${networkFilter}`;
    }

    function evidenceIpMatchers(ips) {
      const values = (Array.isArray(ips) ? ips : [ips])
        .map((value) => String(value || "").trim())
        .filter(Boolean);
      if (!values.length) return null;
      if (values.length === 1) {
        const ip = escapeLabel(values[0]);
        return [`instance="${ip}"`, `target_ip="${ip}"`];
      }
      const regex = escapeLabel(`^(?:${values.map(escapeRegex).join("|")})$`);
      return [`instance=~"${regex}"`, `target_ip=~"${regex}"`];
    }

    function evidenceLatencyQuery(team, seat, network, ips) {
      const matchers = evidenceIpMatchers(ips);
      if (matchers) {
        return matchers.map((matcher) => `probe_icmp_duration_seconds{${matcher},phase="rtt"}`).join(" or ");
      }
      return `probe_icmp_duration_seconds{${evidencePlayerSelector(team, seat, network)},phase="rtt"}`;
    }

    function evidenceSuccessQuery(team, seat, network, ips) {
      const matchers = evidenceIpMatchers(ips);
      if (matchers) {
        return matchers.map((matcher) => `probe_success{${matcher}}`).join(" or ");
      }
      return `probe_success{${evidencePlayerSelector(team, seat, network)}}`;
    }

    async function resolveEvidenceCurrentIps(team, seat, network) {
      // An instant selector excludes Prometheus series made stale when the seat
      // moved to a new address. A look-back window here would briefly return
      // both the previous and current IP after target regeneration.
      const items = await prometheusInstant(`probe_success{${evidencePlayerSelector(team, seat, network)}}`);
      return [...new Set(items
        .map((item) => String(item.metric.target_ip || item.metric.instance || "").trim())
        .filter(Boolean))]
        .sort((left, right) => left.localeCompare(right, "zh-CN", { numeric: true }));
    }

    function evidenceSeriesName(metric) {
      const seat = metric.seat ? `S${metric.seat}` : "";
      const ip = metric.instance || "";
      const network = metric.network ? ` ${networkLabel(metric.network)}` : "";
      return `${seat} ${ip}${network}`.trim() || tr("player.default", "选手");
    }

    function localizedSeriesList(seriesList) {
      let changed = false;
      const next = seriesList.map((series) => {
        if (!series || !series.metric) return series;
        const name = evidenceSeriesName(series.metric);
        if (name === series.name) return series;
        changed = true;
        return { ...series, name };
      });
      return changed ? next : seriesList;
    }

    // CSV export for the operator query page (/latency) -- raw data to attach
    // to dispute reports alongside screenshots. Not wired to any TV-facing page.
    function downloadCsv(filename, rows) {
      const blob = new Blob([buildCsv(rows)], { type: "text/csv;charset=utf-8" });
      const url = URL.createObjectURL(blob);
      const link = document.createElement("a");
      link.href = url;
      link.download = filename;
      document.body.appendChild(link);
      link.click();
      link.remove();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
    }

    function csvStamp(timestamp) {
      return formatTimestampFull(timestamp).replace(/[: ]/g, "-");
    }

    function exportEvidenceCsv() {
      if (!lastEvidenceExport) return;
      const { latencySeries, successSeries, queryWindow, slug } = lastEvidenceExport;
      const rows = [["time", "series", "metric", "value"]];
      latencySeries.forEach((series) => {
        series.values.forEach((point) => {
          rows.push([formatTimestampFull(point.t), series.name, "latency_ms", (point.v * 1000).toFixed(2)]);
        });
      });
      successSeries.forEach((series) => {
        series.values.forEach((point) => {
          rows.push([formatTimestampFull(point.t), series.name, "online", String(point.v)]);
        });
      });
      downloadCsv(`latency_${slug}_${csvStamp(queryWindow.start)}_${csvStamp(queryWindow.end)}.csv`, rows);
    }

    function isCurrent(seq) {
      return active && seq === evidenceSeq;
    }

    function renderViewState(state) {
      if (!state) return;
      if (state.mode === "loading") {
        renderNoData(document.getElementById("evidenceLatencyChart"), tr("app.loading", "加载中"));
        renderNoData(document.getElementById("evidenceSuccessChart"), tr("app.loading", "加载中"));
        return;
      }
      if (state.mode === "no-ip") {
        const player = playerLabel(state.team, state.seat, state.network);
        renderNoData(
          document.getElementById("evidenceSummary"),
          tr("evidence.noIp", "{player} 当前没有可查询的 IP", { player })
        );
        renderNoData(document.getElementById("evidenceLatencyChart"), tr("evidence.noSeatAddr", "当前座位暂无可查询的监控地址。"));
        renderNoData(document.getElementById("evidenceSuccessChart"), tr("evidence.noSeatAddr", "当前座位暂无可查询的监控地址。"));
        return;
      }
      if (state.mode === "error") {
        renderNoData(document.getElementById("evidenceSummary"), tr("app.queryFailed", "查询失败"));
        renderNoData(document.getElementById("evidenceLatencyChart"));
        renderNoData(document.getElementById("evidenceSuccessChart"));
        return;
      }
      if (state.mode === "ready") {
        const sep = getI18n()?.isEnglish?.() ? ", " : "、";
        const ipLabel = state.currentIps.join(sep);
        const startStr = formatTime(state.queryWindow.start);
        const endStr = formatTime(state.queryWindow.end);
        const label = state.requestedIp
          ? tr("evidence.specificIpLabel", "{ip} · 指定 IP · {start}-{end}", { ip: ipLabel, start: startStr, end: endStr })
          : tr("evidence.currentIpLabel", "{player} · 当前 IP {ip} · {start}-{end}", {
              player: playerLabel(state.team, state.seat, state.network),
              ip: ipLabel,
              start: startStr,
              end: endStr
            });
        const latencySeries = localizedSeriesList(state.latencySeries);
        const successSeries = localizedSeriesList(state.successSeries);
        lastEvidenceExport = {
          latencySeries,
          successSeries,
          queryWindow: state.queryWindow,
          slug: state.requestedIp || `T${state.team}S${state.seat}`
        };
        renderEvidenceCharts({
          summaryContainerId: "evidenceSummary",
          latencyContainerId: "evidenceLatencyChart",
          successContainerId: "evidenceSuccessChart",
          context: { label },
          latencySeries,
          successSeries
        });
      }
    }

    async function queryEvidence() {
      const seq = ++evidenceSeq;
      const team = document.getElementById("evidenceTeam").value || "1";
      const seat = document.getElementById("evidenceSeat").value || "1";
      const network = document.getElementById("evidenceNetwork").value || "wired";
      const range = document.getElementById("evidenceWindow").value || "5";
      const at = document.getElementById("evidenceAt").value || "";
      const requestedIp = (document.getElementById("evidenceIp").value || "").trim();
      const queryWindow = evidenceWindow();
      const params = new URLSearchParams({ team, seat, network, range });
      if (at) params.set("at", at);
      if (requestedIp) params.set("ip", requestedIp);
      const url = `/latency?${params.toString()}`;
      window.history.replaceState({}, "", window.BSI18n?.withLangParam?.(url) ?? url);

      lastViewState = { mode: "loading" };
      renderViewState(lastViewState);

      try {
        const currentIps = requestedIp ? [requestedIp] : await resolveEvidenceCurrentIps(team, seat, network);
        if (!isCurrent(seq)) return;
        if (!currentIps.length) {
          lastEvidenceExport = null;
          lastViewState = { mode: "no-ip", team, seat, network };
          renderViewState(lastViewState);
          return;
        }
        const latencyQuery = evidenceLatencyQuery(team, seat, network, currentIps);
        const successQuery = evidenceSuccessQuery(team, seat, network, currentIps);
        const [latencySeries, successSeries] = await Promise.all([
          prometheusRangeFor(latencyQuery, queryWindow, evidenceSeriesName),
          prometheusRangeFor(successQuery, queryWindow, evidenceSeriesName)
        ]);
        if (!isCurrent(seq)) return;
        lastViewState = {
          mode: "ready",
          team,
          seat,
          network,
          requestedIp,
          currentIps,
          queryWindow,
          latencySeries,
          successSeries
        };
        renderViewState(lastViewState);
      } catch (error) {
        if (!isCurrent(seq)) return;
        lastViewState = { mode: "error" };
        renderViewState(lastViewState);
        console.error(error);
      }
    }

    function redraw() {
      if (!active || !lastViewState) return;
      renderViewState(lastViewState);
    }

    function bind() {
      const form = document.getElementById("evidenceForm");
      if (form && !form.dataset.bound) {
        form.addEventListener("submit", (event) => {
          event.preventDefault();
          queryEvidence();
        });
        // Re-run as soon as a control changes (range/time/network dropdowns, team/seat)
        // so picking a range applies immediately -- no need to focus IP and press Enter.
        form.addEventListener("change", (event) => {
          if (["evidenceTeam", "evidenceSeat", "evidenceNetwork"].includes(event.target && event.target.id)) {
            document.getElementById("evidenceIp").value = "";
          }
          queryEvidence();
        });
        form.dataset.bound = "1";
      }
      const exportBtn = document.getElementById("evidenceExport");
      if (exportBtn && !exportBtn.dataset.bound) {
        exportBtn.addEventListener("click", exportEvidenceCsv);
        exportBtn.dataset.bound = "1";
      }
    }

    function readUrlIntoForm() {
      const atInput = document.getElementById("evidenceAt");
      const params = new URLSearchParams(window.location.search);
      const team = params.get("team");
      const seat = params.get("seat");
      const network = params.get("network");
      const range = params.get("range") || params.get("window");
      const at = params.get("at");
      const ip = params.get("ip");
      if (team) document.getElementById("evidenceTeam").value = team;
      if (seat) document.getElementById("evidenceSeat").value = seat;
      if (["wired", "wireless", "all"].includes(network)) document.getElementById("evidenceNetwork").value = network;
      if (range) document.getElementById("evidenceWindow").value = range;
      document.getElementById("evidenceIp").value = ip || "";
      if (atInput && at) {
        atInput.value = at;
      } else if (atInput && !atInput.value) {
        atInput.value = dateTimeInputValue(new Date());
      }
    }

    function start() {
      active = true;
      readUrlIntoForm();
      bind();
      return queryEvidence();
    }

    function stop() {
      active = false;
      evidenceSeq += 1;
    }

    return { start, stop, redraw };
  }

  const ns = { createEvidencePanel };

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = ns;
  } else {
    window.BSEvidencePanel = ns;
  }
}());
