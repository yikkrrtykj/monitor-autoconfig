;(function () {
  'use strict';

  function createIspChartRenderer(dependencies) {
    const { renderLineChart, formatBits, ispChartMaxBps } = dependencies;

    return function renderIspChart(input) {
      const { containerId, result, compactTournamentChart } = input;
      const mod = (typeof window !== "undefined" && window.BSI18n) || (typeof globalThis !== "undefined" && globalThis.BSI18n);
      const t = (key, fallback) => (mod && typeof mod.t === "function" ? mod.t(key) : fallback);
      const localizeSeries = (series, role, key, fallback) => {
        if (!series || !(series.role === role || series.name === fallback)) return series;
        const nextName = t(key, fallback);
        return nextName === series.name ? series : { ...series, name: nextName };
      };
      const download = localizeSeries(result.download, "download", "chart.download", "下载");
      const upload = localizeSeries(result.upload, "upload", "chart.upload", "上传");
      renderLineChart(containerId, [download, upload], {
        axisFormatter: formatBits,
        valueFormatter: formatBits,
        minWidth: compactTournamentChart ? 120 : 320,
        axisPadLeft: compactTournamentChart ? 76 : 92,
        axisPadRight: compactTournamentChart ? 12 : 38,
        axisPadTop: compactTournamentChart ? 6 : 12,
        axisPadBottom: compactTournamentChart ? 20 : undefined,
        fill: true,
        legend: "bottom",
        maxY: ispChartMaxBps(result.name, !result.metadataConflict),
        minMax: 1,
        calcs: ["last", "max"]
      });
    };
  }

  const ns = { createIspChartRenderer };

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = ns;
  } else {
    window.BSIspChart = ns;
  }
}());
