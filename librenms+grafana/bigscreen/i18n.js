;(function (root, factory) {
  const ns = factory();
  if (typeof module !== "undefined" && module.exports) {
    module.exports = ns;
  } else {
    root.BSI18n = ns;
  }
}(typeof window !== "undefined" ? window : globalThis, function () {
  "use strict";

  const STORAGE_KEY = "bigscreen.lang.v1";
  const DEFAULT_LOCALE = "zh-CN";
  const SUPPORTED = Object.freeze(["zh-CN", "en"]);

  const MESSAGES = {
    "zh-CN": {
      // Common & shell
      "app.title": "网络监控大屏",
      "app.titleWithEvent": "{event} 网络监控大屏",
      "app.homeAria": "返回首页",
      "app.navAria": "页面导航",
      "app.langSwitchAria": "语言切换",
      "app.noData": "暂无数据",
      "app.loading": "加载中",
      "app.refresh": "刷新",
      "app.close": "关闭",
      "app.save": "保存",
      "app.cancel": "取消",
      "app.delete": "删除",
      "app.edit": "编辑",
      "app.search": "搜索",
      "app.filter": "筛选",
      "app.queryFailed": "查询失败",
      "app.queryTimeout": "查询超时",
      "app.unknown": "未知",
      "app.unknownError": "未知错误",
      "app.unconfigured": "未配置",
      "app.stale": "数据过期",
      "app.online": "在线",
      "app.offline": "离线",
      "app.highLatency": "高延迟",
      "app.noDataShort": "无数据",
      "app.statusUnknown": "状态未知",
      "app.staleBanner": "⚠ 数据可能过期 · 上次更新 {time}",
      "app.justNow": "刚刚",

      // Units
      "unit.minute": "分钟",
      "unit.hour": "小时",
      "unit.day": "天",
      "unit.month": "月",
      "unit.year": "年",
      "unit.second": "秒",
      "unit.millisecond": "毫秒",
      "unit.minShort": "分",
      "unit.secAgo": "{n} 秒前",

      // Networks & seats
      "net.wired": "有线",
      "net.wireless": "无线",
      "net.all": "全部",
      "team.stageLeft": "舞台左",
      "team.stageRight": "舞台右",
      "team.numbered": "第 {n} 队",
      "player.default": "选手",
      "player.seatTag": "队 {team}",
      "player.seatNum": "座 {seat}",
      "player.status.offline": "离线",
      "player.status.noLatency": "暂无延迟",
      "player.status.highLatency": "高延迟",
      "player.status.minorJitter": "轻微抖动",
      "player.status.normal": "正常",

      // Pages (Home & Navigation)
      "page.home.label": "首页",
      "page.home.title": "选择比赛人数",
      "page.home.desc": "选择当前赛制和需要查看的网络页面",
      "page.control.label": "赛事控制台",
      "page.control.title": "赛事控制台",
      "page.control.desc": "基础配置、问题清单、拓扑诊断、配置巡检和报告导出",
      "page.infra.label": "网络总览",
      "page.infra.title": "网络总览",
      "page.infra.desc": "核心网络、丢包和 ISP 流量",
      "page.ping.label": "Ping 监控",
      "page.ping.title": "Ping 监控",
      "page.ping.desc": "设备状态、丢包、延迟历史和同轴对比",
      "page.dhcp.label": "DHCP",
      "page.dhcp.title": "DHCP 地址池",
      "page.dhcp.desc": "按需查看核心交换机地址池使用情况",
      "page.evidence.label": "延迟查询",
      "page.evidence.title": "延迟查询",
      "page.evidence.desc": "按队伍座位查询延迟和断线",
      "page.topology.label": "网络拓扑",
      "page.topology.title": "网络拓扑图",
      "page.topology.desc": "ISP → 防火墙 → 核心 → 接入交换机的实时状态拓扑",
      "page.wireless.label": "无线总览",
      "page.wireless.title": "无线异常总览",
      "page.wireless.desc": "查看当前 WiFi 连接和异常",
      "page.match-5v5.label": "5v5",
      "page.match-5v5.title": "5v5 对战",
      "page.match-5v5.desc": "舞台左 vs 舞台右",
      "page.tournament-6.label": "6队",
      "page.tournament-6.title": "6 队赛",
      "page.tournament-6.desc": "6 队上下两排布局",
      "page.tournament-64-2layer.label": "64人 2层",
      "page.tournament-64-2layer.title": "64 人二层",
      "page.tournament-64-2layer.desc": "16 队四人布局",
      "page.tournament-64-233.label": "64人 233",
      "page.tournament-64-233.title": "64 人三层 233",
      "page.tournament-64-233.desc": "16 队四人布局",
      "page.tournament-64-332.label": "64人 332",
      "page.tournament-64-332.title": "64 人三层 332",
      "page.tournament-64-332.desc": "16 队四人布局",
      "home.aria": "大屏选择",

      // Shared charts & legacy panels (used in tournament bigscreens)
      "panel.aria": "监控面板",
      "panel.ping": "Ping",
      "panel.networkDevices": "网络设备",
      "panel.servers": "服务器",
      "panel.uptime": "运行时长",
      "panel.pingTrend": "Ping 趋势",
      "panel.lossHeatmap": "丢包热力图",
      "chart.legend.name": "名称",
      "chart.calc.last": "最近",
      "chart.calc.max": "最高",
      "chart.calc.mean": "平均",
      "chart.calc.min": "最低",
      "chart.probeFailed": "{name} 探测失败 {time}",
      "chart.download": "下载",
      "chart.upload": "上传",
      "chart.heatmapNoData": "{time} 无数据",
      "chart.heatmapLoss": "{time} 丢包 {pct}%",
      "chart.ispPagerAria": "ISP 图表翻页",
      "chart.prevPage": "上一页",
      "chart.nextPage": "下一页",
      "api.fwMember": "防火墙成员{n}",
      "api.queryHttpFailed": "监控数据查询失败（HTTP {status}）",
      "api.queryRetry": "监控数据查询失败，请稍后再试。",
      "api.historyHttpFailed": "历史监控数据查询失败（HTTP {status}）",
      "api.historyRetry": "历史监控数据查询失败，请稍后再试。",
      "api.queryTooLong": "监控查询超出长度限制",
      "api.queryTimeout": "监控查询超时",
      "api.queryFailed": "监控数据查询失败",
      "api.dataUnavailable": "监控数据不可用",
      "api.serviceFailed": "服务请求失败（HTTP {status}）",
      "api.portHistoryIdUnavailable": "接口历史身份不可用",
      "api.portHistoryInvalid": "接口历史响应无效",
      "api.portHistoryFailed": "接口历史查询失败",

      // /infra Network Overview
      "infra.title": "网络总览",
      "infra.openPingHistory": "打开 Ping 历史 ↗",
      "infra.summaryAria": "采集摘要",
      "infra.healthLabel": "网络健康",
      "infra.infraTargetsLabel": "基础设施 · ICMP 目标",
      "infra.ispTargetsLabel": "ISP 网关 · ICMP",
      "infra.qualityAnomalyLabel": "关键目标质量异常",
      "infra.lastProbeLabel": "最后可信探测",
      "infra.faultTitle": "设备故障",
      "infra.wirelessLink": "无线总览 ↗",
      "infra.gatewayTitle": "网关状态",
      "infra.fullListLink": "完整列表 ↗",
      "infra.gatewayNote": "ISP 网关状态仅表示探针到网关的可达性。",
      "infra.wanTitle": "WAN 流量",
      "infra.capacityNote": "利用率按配置容量计算。",
      "infra.obTitle": "Remote OB · Tunnel RX/TX",
      "infra.obSubnote": "接口 ≠ SA",
      "infra.vlanTitle": "业务 VLAN · 三层网关接口",
      "infra.vlanSubnote": "SVI RX/TX",
      "infra.health.healthy": "All Good",
      "infra.health.fault": "检测到网络异常",
      "infra.health.partial": "监控部分不可用",
      "infra.health.unavailable": "监控不可用",
      "infra.health.loading": "正在读取监控",
      "infra.fault.DOWN": "已确认离线",
      "infra.fault.DEGRADED": "质量异常",
      "infra.fault.UNKNOWN": "探测未知",
      "infra.countsSummary": "<b>{online} 在线</b> · <b>{down} 离线</b> · <b>{unknown} 未知</b>",
      "infra.ispOnline": "{online} / {total} 在线",
      "infra.coverage.agedOut": "{n} 个目标已超出观察窗口",
      "infra.coverage.uncovered": "{n} 个 WAN 网关缺少探测覆盖",
      "infra.coverage.unconfigured": "{n} 个 WAN 未提供网关，探测关联待核实",
      "infra.coverage.ambiguous": "{n} 个 WAN 探测关联有歧义",
      "infra.coverage.missingGroups": "Core 或 ISP 网关覆盖不足",
      "infra.coverage.missingFwVip": "{n} 个已配置的 FW VIP 缺少探测覆盖",
      "infra.coverage.invalidFwVip": "FW VIP 探测配置无效",
      "infra.coverage.incomplete": "部分关键目标 RTT 或 Loss 样本不足",
      "infra.coverage.statsUnavailable": "STDDEV 查询不可用",
      "infra.coverage.wanUnavailable": "WAN 采集缺失或部分不可用",
      "infra.wanSource.loading": "正在读取 WAN",
      "infra.wanSource.unavailable": "WAN 采集缺失或部分不可用",
      "infra.wanSource.ready": "IF-MIB · 近 15 分钟",
      "infra.wan.loading": "正在读取已发现 WAN 接口…",
      "infra.wan.empty": "WAN 清单为空或暂不可用。",
      "infra.wan.noTrend": "近 15 分钟暂无数据",
      "infra.wan.sparklineAria": "最近 15 分钟 WAN 入站和出站趋势",
      "infra.wan.in": "入站 ↓",
      "infra.wan.out": "出站 ↑",
      "infra.wan.utilAria": "占配置容量 {pct}%",
      "infra.wan.capTitle": "配置容量 {cap} Mbps",
      "infra.wan.identityPending": "接口待核实",
      "infra.wan.ambiguousCap": "同名接口 · 容量待核实",
      "infra.wan.capPending": "容量待核实",
      "infra.wan.probeMatched": "探测已关联 · {status}",
      "infra.wan.probeMissing": "网关未匹配探测",
      "infra.wan.probeUnconfigured": "未提供网关 · 探测关联待核实",
      "infra.wan.probeAmbiguous": "探测关联有歧义",
      "infra.wan.reason.stale": "抓取失败、缺样或数据过期",
      "infra.wan.reason.counter": "速率样本不足、重复或计数异常",
      "infra.wan.reason.idConflict": "接口身份重复",
      "infra.wan.reason.metaConflict": "接口元数据冲突",
      "infra.wan.reason.idUnverified": "接口身份未核实",
      "infra.wan.reason.unavailable": "WAN 数据源不可用",
      "infra.wan.reason.expired": "数据过期",
      "infra.target.reason.expired": "数据过期",
      "infra.target.reason.queryFailed": "监控查询失败",
      "infra.faults.none": "暂无已确认离线设备",
      "infra.faults.moreDown": "查看其余离线设备",
      "infra.faults.otherTargets": "其余目标",
      "infra.gateways.empty": "暂无可用的网关探测目标。",
      "infra.gateways.lanGroup": "内网 · 防火墙 / 核心",
      "infra.gateways.ispGroup": "外网 · ISP",
      "infra.gateways.scrollHint": "横向滑动或聚焦表格后按方向键，可查看全部列。",
      "infra.gateways.more": "另有 {n} 个网关探测目标见",
      "infra.gateways.pingLink": "Ping 监控",
      "infra.bc.noSamples": "趋势无有效样本",
      "infra.bc.noCounters": "趋势暂无有效计数",
      "infra.bc.trendAria": "15分钟接口流量趋势，有断点的区间无数据",
      "infra.bc.obHint": "SA: UNKNOWN · 实际 ISP: UNKNOWN",
      "infra.bc.obConfiguredIsp": " · 配置出口: {isp}",
      "infra.bc.vlanHint": "仅 SVI 三层网关接口流量；不是 VLAN 互联网/全量二层流量",
      "infra.bc.valid": "计数连续",
      "infra.bc.invalid": "UNKNOWN · 缺样/重置/身份或采集异常",
      "infra.bc.updated": " · 更新: {time}",
      "infra.bc.loading": "正在读取业务接口…",
      "infra.bc.error": "UNKNOWN · 业务流量读取失败",
      "infra.bc.unconfigured": "未配置接口，不推断业务流量",
      "infra.bc.unverified": "UNKNOWN · 采集状态不可验证",

      // Tournament / Match Bigscreens
      "tournament.aria": "比赛面板",
      "tournament.refreshTitle": "刷新",
      "tournament.refreshAria": "手动刷新比赛面板",
      "tournament.trendTitle": "选手延迟趋势",
      "tournament.noTrend": "暂无趋势",
      "tournament.kpi.online": "在线",
      "tournament.kpi.offline": "离线",
      "tournament.kpi.high": "高延迟",
      "tournament.kpi.total": "总计",
      "tournament.seatEmpty": "未连接",
      "tournament.noPlayerData": "暂无选手数据",

      // /ping Ping Monitor & History
      "ping.title": "Ping 监控墙",
      "ping.addTarget": "+ 添加目标",
      "ping.manageCustom": "管理自定义目标",
      "ping.surfaceAria": "设备探测监控墙",
      "ping.category": "设备分组",
      "ping.cat.all": "所有设备",
      "ping.cat.lanGroup": "内网",
      "ping.cat.lanAll": "全部内网",
      "ping.cat.dist": "Dist / 交换机",
      "ping.cat.server": "服务器",
      "ping.cat.customAll": "全部自定义目标",
      "ping.status": "探测状态",
      "ping.status.all": "全部状态",
      "ping.status.abnormal": "全部异常",
      "ping.status.UP": "在线",
      "ping.status.DOWN": "离线",
      "ping.status.DEGRADED": "质量异常",
      "ping.status.UNKNOWN": "未知",
      "ping.searchPlaceholder": "名称或 IP",
      "ping.compareBtn": "查看历史 / 对比（{count}/{max}）",
      "ping.snapshotSummary": "历史目标快照",
      "ping.snapshotTime": "快照时间",
      "ping.snapshotApply": "查看快照",
      "ping.snapshotLive": "返回实时",
      "ping.snapshotInvalid": "请选择有效的历史快照时间。",
      "ping.legendAria": "小图图例",
      "ping.legend.rtt": "RTT · 共用刻度 0 / 25 / 100 / 500 / 2000 ms",
      "ping.legend.loss": "ICMP 丢包",
      "ping.legend.scrape": "抓取失败",
      "ping.legend.missing": "缺样",
      "ping.legend.clipped": "超过刻度",
      "ping.apNotePrefix": "AP 仅显示 ICMP，控制器在线状态见 ",
      "ping.apNoteLink": "无线总览",
      "ping.apNoteSuffix": "。",
      "ping.policySummary": "统计说明",
      "ping.policyText": "内置目标依据最近 {minutes} 分钟的抓取记录，超出窗口后移出列表。自定义目标来自已保存的启用清单。质量异常阈值为 Loss ≥ {loss}% 或当前 RTT ≥ {rtt} ms。统计覆盖至少 80%，P50 / P95 / STDDEV 至少 30 个有效 RTT。",
      "ping.empty.loading": "正在读取监控目标…",
      "ping.empty.unavailable": "Monitoring Unavailable · 监控数据不可用",
      "ping.empty.noMatch": "没有符合条件的目标",
      "ping.visibleCount": "显示 {visible} / {total} 个目标",
      "ping.mode.live": "实时监控",
      "ping.mode.snapshot": "历史快照 · {time}",
      "ping.source.loading": "正在读取",
      "ping.source.unavailable": "Monitoring Unavailable",
      "ping.source.partial": "{mode} · 部分不可用",
      "ping.customNoticePrefix": "自定义目标 · {sync}",
      "ping.coverage.invalidFw": "FW VIP 配置无法完整核对",
      "ping.coverage.missingFw": "已配置 FW VIP 缺少 {n} 个监控目标",
      "ping.coverage.agedOut": "{n} 个目标已超出 {minutes} 分钟观察窗口并移出列表，消失原因未知。",
      "ping.updated": "最后成功更新 {time}",
      "ping.monitorQueryError": "监控{err}",
      "ping.reason.missing": "数据缺失",
      "ping.reason.stale": "数据过期",
      "ping.reason.scrapeFailed": "Prometheus 抓取失败",
      "ping.reason.probeMissing": "探测结果缺失",
      "ping.apSubtitle": "ICMP · 在线状态见无线总览",
      "ping.wall.loadingSpark": "正在读取小图…",
      "ping.wall.last5m": "近 5 分钟",
      "ping.wall.noSample5m": "近 5 分钟无样本",
      "ping.wall.dnsCurrent": "当前解析：",
      "ping.wall.dnsPrevious": "上次解析：",
      "ping.wall.dnsLastOk": "最近成功解析：{time}",
      "ping.wall.lossTitle": "{minutes} 分钟 · {failed} 失败 / {total} 有效 · 覆盖 {coverage}%",
      "ping.wall.selected": "✓ 已选",
      "ping.wall.compare": "+ 对比",
      "ping.wall.removeAria": "移除 {name}",
      "ping.wall.compareAria": "对比 {name}",
      "ping.wall.windowEnd": "窗口结束 {time}",
      "ping.spark.aria": "最近 5 分钟 RTT，共用刻度",
      "ping.spark.emptyAria": "最近 5 分钟无样本",
      "ping.chart.insufficient": "样本不足，无法绘制分布带",
      "ping.chart.aria": "RTT 时间线（毫秒）",
      "ping.heat.title": "{time} · {loss} · {failed} 失败 / {total} 有效",

      // /ping History detail
      "ping.history.title": "Ping 历史",
      "ping.history.back": "返回监控墙",
      "ping.history.dnsSegments": "域名解析分段",
      "ping.history.quickRangesAria": "快捷时间范围",
      "ping.history.prevRange": "上一层",
      "ping.history.resetRange": "重置缩放",
      "ping.history.advancedSummary": "自定义时间 / 24h / 7d",
      "ping.history.longRangesAria": "长时间范围",
      "ping.history.rangeStart": "起点",
      "ping.history.rangeEnd": "终点",
      "ping.history.applyRange": "应用时间范围",
      "ping.history.moveWindowAria": "移动查询窗口",
      "ping.history.instructions": "悬停查样本，点击或 Enter 固定，拖选松开后放大。方向键浏览，Esc 解除。",
      "ping.history.lossTitle": "丢包热力图",
      "ping.history.heatLoss": "有丢包",
      "ping.history.rangeStatsTitle": "当前区间统计",
      "ping.history.cursorLabel": "查询时间点",
      "ping.history.locate": "定位",
      "ping.history.statsWindowLabel": "固定点原始窗口",
      "ping.history.win1m": "1 分钟",
      "ping.history.win5m": "5 分钟",
      "ping.history.win15m": "15 分钟",
      "ping.history.win1h": "1 小时",
      "ping.history.clearPin": "解除固定",
      "ping.history.exportCsv": "导出原始 CSV（UTC）",
      "ping.history.rawTimelineAria": "原始 RTT 时间线",
      "ping.history.drillStatsTitle": "固定点原始窗口统计",
      "ping.history.eventsSummary": "探测记录（最多 20 条）",
      "ping.history.failuresOnly": "仅失败或未知",
      "ping.history.colTime": "本地时间",
      "ping.history.colTarget": "目标",
      "ping.history.colResult": "结果",
      "ping.history.currentResolved": "现解析 {ip}",
      "ping.history.dnsSegCount": "{n} 个解析分段 · 未确认分段仅保留来源和原始记录",
      "ping.history.generation": "代次 {n}",
      "ping.history.current": "当前",
      "ping.history.unverifiedSample": "未确认采样",
      "ping.history.sampleAfter": "采样严格晚于 {time}",
      "ping.history.dnsTruncated": "显示最近 100 段。缩小范围可查看更早分段。",
      "ping.history.earlier": "← 前 {dur}",
      "ping.history.later": "后 {dur} →",
      "ping.history.modeAgg": "聚合 · RTT 为抽样趋势，丢包按完整探测分桶",
      "ping.history.modeRaw": "原始样本",
      "ping.history.caption": "当前查询（{dur}） {start} 至 {end} · {mode}",
      "ping.history.pinnedAgg": "已固定聚合桶 · {time}",
      "ping.history.pinnedRaw": "已固定 · {time}",
      "ping.history.aggBucket": "聚合桶 {from} — {to} · Loss {loss} · {failed}/{total} 失败",
      "ping.history.noAggBucket": "此处无聚合桶",
      "ping.history.statsLine": "{success} 成功 · {failed} 失败 · 采样覆盖 {coverage}（按 {dur}）",
      "ping.history.coverRange": "覆盖范围 {from} — {to}",
      "ping.history.zoomForRaw": "缩小至 1 小时内查看原始 RTT 统计",
      "ping.history.validRtt": "{n} 个有效 RTT 样本",
      "ping.history.noStats": "当前范围没有已确认的探测统计。",
      "ping.history.clipHistory": "历史查询边界",
      "ping.history.clipLoad": "下钻加载范围不足",
      "ping.history.clipPrefix": "（受限于{reasons}）",
      "ping.history.drillHeader": "固定点原始窗口统计 · 所选 {selected} · 实际 {actual}{limit} · {start} — {end}",
      "ping.history.noLoadedBeforePin": "固定点前没有已加载的统计区间。",
      "ping.history.noEvents": "该窗口没有探测记录",
      "ping.history.longRangeHint": "长区间仅显示聚合统计。固定一个聚合桶可下钻原始记录。",
      "ping.history.loadingRaw": "正在读取原始样本…",
      "ping.history.csvRangeNote": "UTC CSV 使用此原始窗口",
      "ping.history.unverifiedRecord": "未确认原始记录",
      "ping.history.selectValidPoint": "请选择当前图上的时间点。",
      "ping.history.noRawHere": "此处无原始样本。",
      "ping.history.loadingHistory": "正在读取历史数据…",
      "ping.history.loadFailed": "历史{err}。可使用刷新重试。",
      "ping.history.minZoomError": "拖选范围至少 30 秒。",
      "ping.history.invalidRange": "请输入有效的起止时间，范围最长 7 天，结束时间不能晚于当前时间。",
      "ping.history.invalidTargetLink": "无法识别链接中的设备身份。",
      "ping.history.selectFromWall": "请先在监控墙选择设备。",
      "ping.history.partialInvalidTargets": "链接中有无法识别的设备，已显示其余设备。",
      "ping.sample.none": "此处无原始样本",
      "ping.sample.scrapeFailed": "抓取失败",
      "ping.sample.loss": "ICMP 丢包（DOWN）",
      "ping.sample.up": "成功（UP）",
      "ping.sample.upNoRtt": "探测成功 · RTT 缺样",
      "ping.sample.missing": "缺样（UNKNOWN）",

      // /ping Custom Ping Dialog & DNS
      "ping.custom.title": "管理自定义目标",
      "ping.custom.adminUser": "管理员账号",
      "ping.custom.password": "密码",
      "ping.custom.login": "登录",
      "ping.custom.newTarget": "新建目标",
      "ping.custom.logout": "退出登录",
      "ping.custom.addTitle": "添加目标",
      "ping.custom.editTitle": "编辑目标",
      "ping.custom.friendlyName": "友好名称（可选）",
      "ping.custom.friendlyPlaceholder": "默认使用目标地址",
      "ping.custom.addressLabel": "目标地址（IPv4 或域名）",
      "ping.custom.privateSummary": "高级：授权域名解析到私网",
      "ping.custom.privateCidrs": "授权的私网 CIDR",
      "ping.custom.privateHelp": "仅在该域名需要探测私网时填写，例如 10.70.0.0/24。多项用逗号或空格分隔。",
      "ping.custom.group": "分组",
      "ping.custom.cancelEdit": "取消编辑",
      "ping.custom.cancelDelete": "取消删除",
      "ping.custom.confirmDelete": "确认删除",
      "ping.custom.reviewConflict": "核对并采用最新版本",
      "ping.custom.retry": "重试原请求",
      "ping.custom.dismiss": "放弃重试并刷新",
      "ping.custom.listAria": "自定义目标清单",
      "ping.custom.domainFallback": "域名目标",
      "ping.custom.dnsPrefix": "DNS：{state}",
      "ping.custom.dnsACount": " · {n} 个 A 记录",
      "ping.custom.dnsMonitoredOne": "，当前监控 1 个",
      "ping.custom.dns.DNS_PENDING": "等待解析",
      "ping.custom.dns.DNS_OK": "正常",
      "ping.custom.dns.DNS_ERROR": "解析失败",
      "ping.custom.dns.DNS_STALE": "解析已过期",
      "ping.custom.dns.DNS_POLICY_BLOCKED": "解析地址未获授权",
      "ping.custom.dns.unavailable": "暂不可用",
      "ping.custom.dnsTimeout": "DNS 查询超时",
      "ping.custom.sync.pendingPub": "待发布",
      "ping.custom.sync.pendingDisc": "待发现",
      "ping.custom.sync.discovered": "已发现",
      "ping.custom.sync.firstProbe": "待首次探测",
      "ping.custom.sync.withdrawOld": "等待停止旧探测",
      "ping.custom.sync.dnsPaused": "DNS 动态解析已暂停",
      "ping.custom.sync.autoRetry": "等待自动重试",
      "ping.custom.sync.waitSample": "等待新样本",
      "ping.custom.sync.waitAddr": "等待新地址发现",
      "ping.custom.sync.waitReResolve": "等待重新解析",
      "ping.custom.pubPendingDisc": "已发布 · 待发现",
      "ping.custom.loadingCatalog": "正在读取清单",
      "ping.custom.inventory": "{enabled} / 100 启用 · {total} / 300 总数 · {pub}",
      "ping.custom.disabled": "已停用",
      "ping.custom.actionEdit": "编辑",
      "ping.custom.actionDisable": "停用",
      "ping.custom.actionEnable": "恢复",
      "ping.custom.actionDelete": "删除",
      "ping.custom.loginHint": "登录管理员会话后可以修改目标。",
      "ping.custom.checkingSession": "正在检查会话…",
      "ping.custom.saved": "已保存。",
      "ping.custom.opFailed": "操作失败，请检查输入后重试。",
      "ping.custom.prepareFailed": "无法准备请求。",
      "ping.custom.loginFailed": "登录失败。",
      "ping.custom.logoutUncertain": "注销暂不可确认，请关闭窗口后重新检查会话。",
      "ping.custom.invalidHost": "请输入合法的 IPv4 或 DNS 主机名。",
      "ping.custom.invalidCidrs": "请输入有效的 RFC1918 私网 CIDR，最多 16 项。",
      "ping.custom.invalidName": "名称须为 1–80 个字符且最多 240 字节，不含控制字符。",
      "ping.custom.deleteConfirm": "删除 “{name}”（{addr}）？已采集的历史仍可通过原链接查看。",
      "ping.custom.conflictReviewed": "已采用最新版本，请核对清单和保留的草稿后再次操作。",
      "ping.custom.conflictRefresh": "请核对最新清单后重新选择操作。",
      "ping.custom.serviceUnavailable": "自定义目标服务暂不可用。",
      "ping.custom.notice.probeUnavailable": "自定义探测或发现暂不可用",
      "ping.custom.notice.catalogUnavailable": "自定义清单暂不可用",
      "ping.custom.notice.reread": "已确认保存，需重新读取权威清单",
      "ping.custom.err.custom_ping_auth_required": "会话已结束，请重新登录。",
      "ping.custom.err.custom_ping_auth_disabled": "平台鉴权已关闭，自定义目标为只读。",
      "ping.custom.err.custom_ping_auth_unavailable": "平台会话暂不可用。",
      "ping.custom.err.custom_ping_admin_required": "需要管理员会话。",
      "ping.custom.err.custom_ping_write_disabled": "平台已关闭自定义目标写入。",
      "ping.custom.err.custom_ping_csrf_rejected": "安全令牌已失效，请重新确认登录状态。",
      "ping.custom.err.custom_ping_ip_outside_allowed_cidrs": "IPv4 不在批准的地址范围内。",
      "ping.custom.err.custom_ping_invalid_ipv4": "请输入合法的单播 IPv4 地址。",
      "ping.custom.err.custom_ping_duplicate_ip": "该地址或域名已被监控目标占用。",
      "ping.custom.err.custom_ping_invalid_address": "服务端拒绝该域名或私网授权，请核对格式。",
      "ping.custom.err.custom_ping_capacity": "已达到目标数量上限。",
      "ping.custom.err.custom_ping_idempotency_conflict": "请求标识与原操作不一致，请刷新清单。",
      "ping.custom.err.custom_ping_not_found": "该目标已移除，请刷新清单。",
      "ping.custom.err.custom_ping_revision_conflict": "目标已被更新，确认最新版本后再提交。",
      "ping.custom.err.custom_ping_revision_required": "缺少目标版本，请重新查看目标。",
      "ping.custom.err.custom_ping_inventory_unavailable": "现有监控库存暂不可确认。",
      "ping.custom.err.custom_ping_commit_failed": "服务端保存失败，请核对后重试。",
      "ping.custom.err.random_unavailable": "浏览器无法生成安全请求标识。",
      "ping.custom.err.timeout": "请求超时，保存结果暂未确认。",
      "ping.custom.err.network": "请求中断，保存结果暂未确认。",
      "ping.custom.err.invalid_response": "服务端响应无效，保存结果暂未确认。",

      // /topology Network Topology & Port Panel
      "topo.aria": "网络拓扑",
      "topo.portPanelAria": "端口面板",
      "topo.legend.online": "在线",
      "topo.legend.highLatency": "高延迟",
      "topo.legend.offline": "离线",
      "topo.legend.noData": "无数据",
      "topo.ap.shown": "AP: 显示",
      "topo.ap.hidden": "AP: 隐藏",
      "topo.ap.located": "AP {located}/{total} 已定位",
      "topo.kind.isp": "ISP",
      "topo.kind.firewall": "防火墙",
      "topo.kind.core": "核心",
      "topo.kind.dist": "接入",
      "topo.kind.device": "设备 · 类型未确认",
      "topo.kind.ap": "AP",
      "topo.kind.server": "服务器",
      "topo.serverUnlocated": "服务器 · 未定位",
      "topo.apModelUnknown": "型号未知",
      "topo.apClients": "{model} · {clients} 客户端",
      "topo.detail.empty": "点击任意节点查看详情",
      "topo.detail.closeAria": "关闭详情",
      "topo.detail.latencyLink": "延迟",
      "topo.detail.loading": "节点详情读取中…",
      "topo.detail.unavailable": "节点详情暂不可用",
      "topo.detail.mgmtIp": "管理 IP",
      "topo.detail.model": "型号",
      "topo.detail.status": "状态",
      "topo.detail.latency": "延迟",
      "topo.detail.type": "类型",
      "topo.detail.uplinkPort": "上联端口",
      "topo.detail.placement": "定位",
      "topo.detail.clients": "客户端",
      "topo.detail.ports": "端口",
      "topo.detail.portsSummary": "在线 {up} / 离线 {down} / 未知 {unknown}",
      "topo.detail.connections": "连接摘要",
      "topo.detail.connectionsSummary": "邻接 {peers} 台 · 聚合链路 {aggregates} 组",
      "topo.detail.viewPorts": "查看端口",
      "topo.detail.viewInterfaces": "查看接口",
      "topo.detail.apObserved": "验证转发位置（物理直连未确认）",
      "topo.detail.apConfirmed": "人工确认核心直连",
      "topo.ha.role": "HA 角色",
      "topo.ha.peer": "HA 对端",
      "topo.ha.cluster": "HA 集群",
      "topo.ha.unknownNoSource": "未知（暂无可信数据源）",
      "topo.ha.vendorUnknown": "未知（厂商 slase / 5）",
      "topo.ha.unitFallback": "单元",
      "topo.status.bar": "刷新于 {time} · 拖动平移·滚轮缩放·双击复位{lldp}",
      "topo.status.lldpCount": " · LLDP {n} 条链路",
      "topo.status.lldpNone": " · LLDP 未发现邻居",
      "topo.error.unavailable": "拓扑数据暂不可用",
      "topo.error.fetchFailed": "拓扑数据拉取失败: {message}",
      "netRead.domain.devices": "设备",
      "netRead.domain.topology": "拓扑",
      "netRead.domain.isp": "ISP",
      "netRead.state.degraded": "数据降级",
      "netRead.state.stale": "快照陈旧",
      "netRead.state.unavailable": "不可用",
      "netRead.item": "{domain}{state}",

      // Port / Interface Panel
      "port.state.disabled": "管理关闭",
      "port.state.up": "在线",
      "port.state.down": "链路断开",
      "port.state.unknown": "未知",
      "port.counterAria": "存在非零累计计数",
      "port.member": "成员 {n}",
      "port.neighbors.unavailable": "邻接资料暂不可用",
      "port.neighbors.none": "当前快照未发现邻接",
      "port.neighbors.agg": "聚合 {port}",
      "port.neighbors.members": "成员 {ports}",
      "port.untagged": "（未标记）",
      "port.field.alias": "别名",
      "port.field.descr": "描述",
      "port.field.admin": "管理状态",
      "port.field.oper": "链路状态",
      "port.field.speed": "速率",
      "port.field.source": "指标来源",
      "port.field.rxUtil": "RX 利用率",
      "port.field.txUtil": "TX 利用率",
      "port.field.inErr": "输入错误（累计）",
      "port.field.outErr": "输出错误（累计）",
      "port.field.inDisc": "输入丢弃（累计）",
      "port.field.outDisc": "输出丢弃（累计）",
      "port.field.vlan": "VLAN 观测数据 / 非配置权威",
      "port.field.neighbors": "当前邻接",
      "port.field.gateway": "网关 {gw}",
      "port.panel.model": "型号 {model} · {ip}",
      "port.panel.closeInterfacesAria": "关闭接口面板",
      "port.panel.closePortsAria": "关闭端口面板",
      "port.panel.closeAria": "关闭面板",
      "port.panel.ifSummary": "接口 {total} · 在线 {up} · 离线 {down} · 未知 {unknown} · 管理关闭 {disabled}",
      "port.panel.ifLegend": "累计 errors/discards 非 0 是历史累计证据，不等于当前故障",
      "port.panel.otherIfs": "其他接口",
      "port.panel.allIfs": "接口",
      "port.panel.portsSummary": "接口 {total} · 物理可识别 {physical} · 其他 {other} · 运行在线 {up} · 运行离线 {down} · 运行未知 {unknown} · 管理关闭 {disabled}",
      "port.panel.legendAria": "端口状态图例",
      "port.panel.legendCounter": "累计 errors/discards 非 0（不等于当前故障）",
      "port.panel.otherIfsCount": "其他接口 ({n})",
      "port.panel.loadingTitlePort": "端口面板 · {ip}",
      "port.panel.loadingTitleIf": "接口面板 · {ip}",
      "port.panel.loadingPort": "正在读取端口…",
      "port.panel.loadingIf": "正在读取接口…",
      "port.panel.failTitle": "端口面板",
      "port.panel.failDefault": "端口资料暂不可用",
      "port.history.title": "最近 15 分钟 RX/TX · {source}",
      "port.history.loading": "正在读取历史…",
      "port.history.unavailable": "历史查询不可用",
      "port.history.noRrdCoverage": "Prometheus 与 LibreNMS RRD 均暂无该接口历史 RX/TX 覆盖",
      "port.history.ambiguous": "Prometheus 接口历史存在重复序列，无法确定覆盖",
      "port.history.pollerPrefix": "当前值来自 LibreNMS poller；",
      "port.history.noPromCoverage": "{prefix}Prometheus 暂无该接口历史 RX/TX 覆盖",
      "port.history.partialAmbiguous": "{dirs} 历史存在重复序列；未补零",
      "port.history.partialMissing": "{dirs} 历史暂无覆盖；未补零",
      "port.history.retry": "接口历史暂不可用，请稍后重新选择",

      // /wireless Wireless Overview & AP Placement (P1)
      "wireless.aria": "无线异常总览",
      "wireless.rescan": "立即重扫目标",
      "wireless.title": "无线异常总览",
      "wireless.subtitle": "只统计无线选手，用来确认是否有人连入 WiFi，以及是否出现高延迟或离线。",
      "wireless.noPlayers": "当前没有无线选手",
      "wireless.col.team": "队伍",
      "wireless.col.seat": "座位",
      "wireless.col.ip": "IP",
      "wireless.col.latency": "延迟",
      "wireless.col.status": "状态",
      "wireless.apStripHead": "无线 AP：{online} 台在线 / {total} 台 · {clients} 客户端",
      "wireless.apClients": "<b>{n}</b> 人",
      "wireless.kpi.targets": "无线目标",
      "wireless.kpi.targetsNote": "当前识别到的无线选手",
      "wireless.kpi.online": "在线",
      "wireless.kpi.onlineNote": "当前可达",
      "wireless.kpi.high": "高延迟",
      "wireless.kpi.gateway": "疑似网关",
      "wireless.kpi.maxLatency": "最高延迟",
      "wireless.inspector.uplink": "上联",
      "wireless.inspector.radio": "射频",
      "wireless.inspector.loginRequired": "登录后可查看 AP 详情",
      "wireless.inspector.unavailable": "AP 详情暂不可用",
      "apPlace.title": "AP 定位",
      "apPlace.hint": "P1 影子定位证据，不驱动拓扑连线；ICMP 可达性未接入（#140）。",
      "apPlace.searchPlaceholder": "AP 名称 / IP / 交换机 / 端口",
      "apPlace.levelLabel": "定位等级",
      "apPlace.levelAll": "全部等级",
      "apPlace.level.confirmed-direct": "已确认直连",
      "apPlace.level.observed-attachment": "已验证转发出口",
      "apPlace.level.ambiguous": "多候选或证据冲突",
      "apPlace.level.unresolved": "暂无可靠定位",
      "apPlace.levelFull.confirmed-direct": "已确认直连",
      "apPlace.levelFull.observed-attachment": "已验证转发出口，物理直连未确认",
      "apPlace.levelFull.ambiguous": "存在多个候选或证据冲突",
      "apPlace.levelFull.unresolved": "暂无可靠当前位置",
      "apPlace.online.online": "在线",
      "apPlace.online.offline": "离线",
      "apPlace.online.unknown": "未知（无可靠心跳）",
      "apPlace.cov.complete": "完整",
      "apPlace.cov.partial": "不完整",
      "apPlace.cov.unknown": "未知",
      "apPlace.unnamed": "未命名 AP",
      "apPlace.fact.switch": "交换机",
      "apPlace.fact.port": "端口",
      "apPlace.fact.online": "在线状态",
      "apPlace.fact.exactAge": "Exact 验证年龄",
      "apPlace.fact.fdbAge": "FDB 候选年龄",
      "apPlace.fact.coverage": "采集覆盖",
      "apPlace.fact.reason": "定位原因",
      "apPlace.evidenceSummary": "证据详情",
      "apPlace.ev.fdbStatus": "FDB 状态",
      "apPlace.ev.fdbCount": "FDB 候选数",
      "apPlace.ev.exactStatus": "Exact 状态",
      "apPlace.ev.exactAt": "Exact 验证时间",
      "apPlace.ev.lastObserved": "历史位置（非当前）",
      "apPlace.ev.age": "年龄 {age}",
      "apPlace.ev.ageUnknown": "年龄 —",
      "apPlace.empty": "没有匹配的 AP",
      "apPlace.chip.total": "台 AP",
      "apPlace.chip.ambiguous": "多候选/冲突",
      "apPlace.chip.onlineTriple": "在线/离线/未知",
      "apPlace.meta": "采集覆盖：{cov}{partial} · 数据时间：{time} · 文件年龄：{age}{warnings}",
      "apPlace.metaPartial": "（证据不完整）",
      "apPlace.metaWarnings": " · 警告 {n} 条",
      "apPlace.status.degraded": "数据已降级，存在 {n} 条警告。",
      "apPlace.status.updated": "已更新 · {time}",
      "apPlace.status.duplicates": "已忽略 {n} 个重复 AP 身份。",
      "apPlace.status.authExpired": "登录状态已失效，请重新登录后查看 AP 定位。",
      "apPlace.status.unavailableCode": "AP 定位数据不可用（{code}）。",
      "apPlace.status.failed": "AP 定位请求失败，请稍后重试。",
      "apPlace.status.staleReload": "数据已过期，正在重新读取…",
      "apPlace.status.loading": "正在读取 AP 定位…",

      // /latency Evidence Lookup (P1)
      "evidence.aria": "延迟查询",
      "evidence.team": "队伍",
      "evidence.seat": "座位",
      "evidence.network": "网络",
      "evidence.ipLabel": "IP（留空自动查询当前座位 IP；填写后按指定 IP 查询）",
      "evidence.ipTitle": "留空自动查询当前座位 IP；填写后按指定 IP 查询",
      "evidence.at": "查询时间",
      "evidence.window": "查询范围",
      "evidence.windowTitle": "以“查询时间”为中心的总时间窗",
      "evidence.win5": "5 分钟",
      "evidence.win10": "10 分钟",
      "evidence.win30": "30 分钟",
      "evidence.query": "查询",
      "evidence.export": "导出 CSV",
      "evidence.exportTitle": "把当前查询到的延迟/在线原始数据导出为 CSV",
      "evidence.latencyTitle": "延迟趋势",
      "evidence.successTitle": "在线状态",
      "evidence.noIp": "{player} 当前没有可查询的 IP",
      "evidence.noSeatAddr": "当前座位暂无可查询的监控地址。",
      "evidence.specificIpLabel": "{ip} · 指定 IP · {start}-{end}",
      "evidence.currentIpLabel": "{player} · 当前 IP {ip} · {start}-{end}",
      "evidence.verdict.noData": "没有查到数据",
      "evidence.verdict.disconnect": "存在断线/探测失败",
      "evidence.verdict.sustainedHigh": "持续高延迟",
      "evidence.verdict.spike": "有高延迟尖峰",
      "evidence.verdict.jitter": "有轻微抖动",
      "evidence.verdict.good": "未见明显网络异常",
      "evidence.kpi.avg": "平均延迟",
      "evidence.kpi.max": "最高延迟",
      "evidence.kpi.onlineRate": "在线率",
      "evidence.kpi.offlineTotal": "离线累计",

      // /dhcp DHCP Pools (P1)
      "dhcp.aria": "DHCP 地址池",
      "dhcp.title": "核心交换机 DHCP",
      "dhcp.waitConnection": "等待查询 DHCP 信息",
      "dhcp.waitBindings": "进入页面后自动查询租约与 ARP",
      "dhcp.refreshBindings": "刷新租约 / ARP",
      "dhcp.refreshBindingsTitle": "读取 DHCP 租约明细和 ARP 表，为每个地址格标记当前使用情况",
      "dhcp.refreshPools": "刷新地址池统计",
      "dhcp.refreshPoolsTitle": "刷新地址池容量、已租数量、剩余、排除和冲突统计",
      "dhcp.initialStatus": "打开页面后自动读取，离开页面即停止刷新。",
      "dhcp.searchLabel": "查找网段",
      "dhcp.searchPlaceholder": "输入名称、网段或任意 IP",
      "dhcp.filter.all": "全部网段",
      "dhcp.filter.active": "已有地址使用",
      "dhcp.filter.excluded": "包含排除地址",
      "dhcp.filter.attention": "需要关注",
      "dhcp.unnamedPool": "未命名地址池",
      "dhcp.noRangeReturned": "交换机未返回地址范围",
      "dhcp.noRangeShort": "无地址范围",
      "dhcp.pool.total": "总地址",
      "dhcp.pool.leased": "已租用",
      "dhcp.pool.available": "剩余",
      "dhcp.pool.excluded": "排除",
      "dhcp.poolCount": "显示 {visible} / {total} 个网段",
      "dhcp.poolCountZero": "0 个网段",
      "dhcp.noMatchingPools": "没有符合当前搜索或筛选条件的网段。",
      "dhcp.dirAria": "DHCP 网段目录",
      "dhcp.usedCount": "{n} 已用",
      "dhcp.noExpandableRange": "交换机未返回可展开的地址范围。",
      "dhcp.excludedList": "排除地址：{list}",
      "dhcp.excludedNoDetail": "交换机返回了排除数量，但未返回具体排除配置",
      "dhcp.excludedNone": "没有排除地址",
      "dhcp.addressMapAria": "{pool} IP 地址格",
      "dhcp.poolFallback": "地址池",
      "dhcp.legend.pool": "池内地址",
      "dhcp.legend.used": "已用",
      "dhcp.legend.excluded": "排除（未发现）",
      "dhcp.legend.reservedUsed": "排除且已发现",
      "dhcp.legend.conflict": "冲突",
      "dhcp.cell.conflict": "冲突",
      "dhcp.cell.reservedUsed": "排除地址已发现",
      "dhcp.cell.excluded": "排除地址（当前租约和 ARP 表均未发现）",
      "dhcp.cell.used": "已租用",
      "dhcp.cell.notInLease": "未在当前租约表中",
      "dhcp.cell.waitLease": "地址池内；等待租约信息，可点击“刷新租约 / ARP”。",
      "dhcp.connInfo": "{host} · 每 {sec} 秒更新",
      "dhcp.status.refreshing": "正在刷新，当前显示上次结果 · 采集于 {time}",
      "dhcp.status.cached": "当前显示 {age} 秒前的结果 · 更新时间 {time}",
      "dhcp.status.updated": "已更新 · 更新时间 {time}",
      "dhcp.status.loadingMore": "正在从核心交换机刷新…",
      "dhcp.status.loadingFirst": "正在连接核心交换机并读取 DHCP…",
      "dhcp.status.readFailed": "读取失败：{error}",
      "dhcp.card.pools": "地址池",
      "dhcp.card.coreSwitch": "核心交换机",
      "dhcp.card.allocatable": "可分配地址",
      "dhcp.card.excludedNote": "排除 {n}",
      "dhcp.card.leased": "已租用",
      "dhcp.card.activeAddr": "当前活动地址",
      "dhcp.card.available": "剩余",
      "dhcp.card.stillAvailable": "仍可分配",
      "dhcp.card.utilization": "总体使用率",
      "dhcp.card.thresholdNote": "80% 提醒 / 90% 告警",
      "dhcp.card.conflicts": "冲突地址",
      "dhcp.card.noConflicts": "未发现冲突",
      "dhcp.noPoolsReturned": "核心交换机当前没有返回 DHCP 地址池。",
      "dhcp.footnote": "地址池数量自动刷新；进入页面时读取租约与 ARP 表。排除地址未被发现不代表设备一定离线（设备可能不响应或 ARP 已老化）。",
      "dhcp.bindings.loading": "正在读取租约与 ARP 表…",
      "dhcp.bindings.noDetail": "交换机统计有 {n} 个已租地址，但暂时无法显示租约明细。",
      "dhcp.bindings.summary": "DHCP 租约（绿色）{returned} 个 · 排除且已发现（蓝色）{reserved} 个 · {time}",
      "dhcp.bindings.failed": "已用 IP 查询失败：{error}",
      "dhcp.failHint": "请检查核心 IP、Telnet 登录信息和交换机连通性。",
      "dhcp.goControl": "去赛事控制台配置",

      // /control Event Console (P2 shell)
      "control.aria": "赛事控制台",
      "control.loginTitle": "赛事控制台登录",
      "control.loginHint": "输入账号密码后继续",
      "control.username": "账号",
      "control.password": "密码",
      "control.login": "登录",
      "control.title": "赛事控制台",
      "control.subtitle": "基础配置、问题清单、事故和赛前工具",
      "control.rescan": "重扫",
      "control.rescanTitle": "立即重扫座位目标",
      "control.refreshTitle": "刷新控制台",
      "control.logout": "退出",
      "control.logoutTitle": "退出赛事控制台",
      "control.card.attention": "需要关注",
      "control.card.baseConfig": "基础配置",
      "control.card.configCenter": "配置中心",
      "control.card.topoDiag": "拓扑诊断",
      "control.card.incidentFlow": "事故流转",
      "control.card.incidentList": "事故库",
      "control.card.switchLint": "交换机配置巡检",
      "control.card.delivery": "赛前工具",
      "control.btn.validate": "验证",
      "control.btn.save": "保存",
      "control.btn.apply": "应用配置",
      "control.btn.rollback": "回滚",
      "control.btn.import": "导入配置",
      "control.btn.export": "导出配置",
      "control.btn.create": "创建",
      "control.incidentPlaceholder": "事故标题",
      "control.lint.core": "核心交换机",
      "control.lint.corePlaceholder": "粘贴核心 show run 片段",
      "control.lint.dist": "分线交换机",
      "control.lint.distPlaceholder": "粘贴当前分线 show run 片段，核对后换下一台",
      "control.empty.noIssues": "当前没有需要关注的问题",
      "control.empty.waitSnippet": "等待配置片段",
      "control.empty.noRisk": "未发现明显风险",
      "control.loadFailed": "控制台加载失败"
    },
    "en": {
      // Common & shell
      "app.title": "Network Monitor",
      "app.titleWithEvent": "{event} · Network Monitor",
      "app.homeAria": "Back to Home",
      "app.navAria": "Page Navigation",
      "app.langSwitchAria": "Language Switch",
      "app.noData": "No data",
      "app.loading": "Loading",
      "app.refresh": "Refresh",
      "app.close": "Close",
      "app.save": "Save",
      "app.cancel": "Cancel",
      "app.delete": "Delete",
      "app.edit": "Edit",
      "app.search": "Search",
      "app.filter": "Filter",
      "app.queryFailed": "Query failed",
      "app.queryTimeout": "Query timed out",
      "app.unknown": "Unknown",
      "app.unknownError": "Unknown error",
      "app.unconfigured": "Unconfigured",
      "app.stale": "Stale",
      "app.online": "Online",
      "app.offline": "Offline",
      "app.highLatency": "High Latency",
      "app.noDataShort": "No Data",
      "app.statusUnknown": "Status Unknown",
      "app.staleBanner": "⚠ Stale · Last update {time}",
      "app.justNow": "Just now",

      // Units
      "unit.minute": "m",
      "unit.hour": "h",
      "unit.day": "d",
      "unit.month": "mo",
      "unit.year": "y",
      "unit.second": "s",
      "unit.millisecond": "ms",
      "unit.minShort": "m",
      "unit.secAgo": "{n}s ago",

      // Networks & seats
      "net.wired": "Wired",
      "net.wireless": "Wireless",
      "net.all": "All",
      "team.stageLeft": "Stage Left",
      "team.stageRight": "Stage Right",
      "team.numbered": "Team {n}",
      "player.default": "Player",
      "player.seatTag": "Team {team}",
      "player.seatNum": "Seat {seat}",
      "player.status.offline": "Offline",
      "player.status.noLatency": "No RTT",
      "player.status.highLatency": "High Latency",
      "player.status.minorJitter": "Minor Jitter",
      "player.status.normal": "Normal",

      // Pages (Home & Navigation)
      "page.home.label": "Home",
      "page.home.title": "Select View",
      "page.home.desc": "Choose match layout or network monitoring page",
      "page.control.label": "Event Console",
      "page.control.title": "Event Console",
      "page.control.desc": "Base config, readiness checks, topology diagnostics, lint & reports",
      "page.infra.label": "Network Overview",
      "page.infra.title": "Network Overview",
      "page.infra.desc": "Core health, gateway status, packet loss & WAN traffic",
      "page.ping.label": "Ping Monitor",
      "page.ping.title": "Ping Monitor",
      "page.ping.desc": "Device status, packet loss, latency history & comparison",
      "page.dhcp.label": "DHCP",
      "page.dhcp.title": "DHCP Pools",
      "page.dhcp.desc": "Inspect core switch DHCP pools, leases & ARP on demand",
      "page.evidence.label": "Latency Lookup",
      "page.evidence.title": "Latency Lookup",
      "page.evidence.desc": "Query player latency and disconnects by team & seat",
      "page.topology.label": "Network Topology",
      "page.topology.title": "Network Topology",
      "page.topology.desc": "Live topology: ISP → Firewall → Core → Access switches",
      "page.wireless.label": "Wireless Overview",
      "page.wireless.title": "Wireless Overview",
      "page.wireless.desc": "Inspect WiFi player latency, AP status & placement",
      "page.match-5v5.label": "5v5",
      "page.match-5v5.title": "5v5 Match",
      "page.match-5v5.desc": "Stage Left vs Stage Right",
      "page.tournament-6.label": "6 Teams",
      "page.tournament-6.title": "6-Team Match",
      "page.tournament-6.desc": "6 teams × 2 rows",
      "page.tournament-64-2layer.label": "64P 2-Layer",
      "page.tournament-64-2layer.title": "64 Players (2-Layer)",
      "page.tournament-64-2layer.desc": "16 teams × 4 seats",
      "page.tournament-64-233.label": "64P 233",
      "page.tournament-64-233.title": "64 Players (3-Layer 233)",
      "page.tournament-64-233.desc": "16 teams × 4 seats",
      "page.tournament-64-332.label": "64P 332",
      "page.tournament-64-332.title": "64 Players (3-Layer 332)",
      "page.tournament-64-332.desc": "16 teams × 4 seats",
      "home.aria": "Dashboard Selection",

      // Shared charts & legacy panels (used in tournament bigscreens)
      "panel.aria": "Monitoring Panels",
      "panel.ping": "Ping",
      "panel.networkDevices": "Network Devices",
      "panel.servers": "Servers",
      "panel.uptime": "Uptime",
      "panel.pingTrend": "Ping Trend",
      "panel.lossHeatmap": "Packet Loss Heatmap",
      "chart.legend.name": "Name",
      "chart.calc.last": "Last",
      "chart.calc.max": "Max",
      "chart.calc.mean": "Avg",
      "chart.calc.min": "Min",
      "chart.probeFailed": "{name} probe failed at {time}",
      "chart.download": "Download",
      "chart.upload": "Upload",
      "chart.heatmapNoData": "{time} No data",
      "chart.heatmapLoss": "{time} Packet Loss {pct}%",
      "chart.ispPagerAria": "ISP Chart Pagination",
      "chart.prevPage": "Previous page",
      "chart.nextPage": "Next page",
      "api.fwMember": "Firewall Member {n}",
      "api.queryHttpFailed": "Monitoring query failed (HTTP {status})",
      "api.queryRetry": "Monitoring query failed. Please retry later.",
      "api.historyHttpFailed": "Historical query failed (HTTP {status})",
      "api.historyRetry": "Historical query failed. Please retry later.",
      "api.queryTooLong": "Monitoring query exceeded length limit",
      "api.queryTimeout": "Monitoring query timed out",
      "api.queryFailed": "Monitoring query failed",
      "api.dataUnavailable": "Monitoring data unavailable",
      "api.serviceFailed": "Service request failed (HTTP {status})",
      "api.portHistoryIdUnavailable": "Interface history identity unavailable",
      "api.portHistoryInvalid": "Invalid interface history response",
      "api.portHistoryFailed": "Interface history query failed",

      // /infra Network Overview
      "infra.title": "Network Overview",
      "infra.openPingHistory": "Open Ping History ↗",
      "infra.summaryAria": "Collection Summary",
      "infra.healthLabel": "Network Health",
      "infra.infraTargetsLabel": "Devices Online · ICMP",
      "infra.ispTargetsLabel": "ISP Gateways · ICMP",
      "infra.qualityAnomalyLabel": "Degraded Targets",
      "infra.lastProbeLabel": "Last Verified Probe",
      "infra.faultTitle": "Device Faults",
      "infra.wirelessLink": "Wireless Overview ↗",
      "infra.gatewayTitle": "Gateway Status",
      "infra.fullListLink": "Full List ↗",
      "infra.gatewayNote": "ISP Gateway Status reflects probe-to-gateway reachability only.",
      "infra.wanTitle": "WAN Traffic",
      "infra.capacityNote": "Utilization is calculated against configured capacity.",
      "infra.obTitle": "Remote OB Tunnel · RX/TX",
      "infra.obSubnote": "Interface ≠ SA",
      "infra.vlanTitle": "Business VLAN · L3 SVI",
      "infra.vlanSubnote": "SVI RX/TX",
      "infra.health.healthy": "All Good",
      "infra.health.fault": "Network Fault Detected",
      "infra.health.partial": "Partial Visibility",
      "infra.health.unavailable": "Monitoring Unavailable",
      "infra.health.loading": "Loading monitoring…",
      "infra.fault.DOWN": "Confirmed Down",
      "infra.fault.DEGRADED": "Degraded",
      "infra.fault.UNKNOWN": "Unknown",
      "infra.countsSummary": "<b>{online} Online</b> · <b>{down} Down</b> · <b>{unknown} Unknown</b>",
      "infra.ispOnline": "{online} / {total} Online",
      "infra.coverage.agedOut": "{n} targets aged out of observation window",
      "infra.coverage.uncovered": "{n} WAN gateways missing probe coverage",
      "infra.coverage.unconfigured": "{n} WANs missing gateway; probe binding unverified",
      "infra.coverage.ambiguous": "{n} WAN probe bindings ambiguous",
      "infra.coverage.missingGroups": "Core or ISP gateway coverage incomplete",
      "infra.coverage.missingFwVip": "{n} configured FW VIPs missing probe coverage",
      "infra.coverage.invalidFwVip": "Invalid FW VIP probe configuration",
      "infra.coverage.incomplete": "Insufficient RTT or Packet Loss samples on critical targets",
      "infra.coverage.statsUnavailable": "STDDEV query unavailable",
      "infra.coverage.wanUnavailable": "WAN telemetry missing or partially unavailable",
      "infra.wanSource.loading": "Loading WAN…",
      "infra.wanSource.unavailable": "WAN telemetry missing or partial",
      "infra.wanSource.ready": "IF-MIB · Last 15 min",
      "infra.wan.loading": "Loading discovered WAN interfaces…",
      "infra.wan.empty": "WAN inventory is empty or unavailable.",
      "infra.wan.noTrend": "No data in last 15 min",
      "infra.wan.sparklineAria": "WAN inbound and outbound trend over last 15 minutes",
      "infra.wan.in": "RX ↓",
      "infra.wan.out": "TX ↑",
      "infra.wan.utilAria": "{pct}% of configured capacity",
      "infra.wan.capTitle": "Configured capacity {cap} Mbps",
      "infra.wan.identityPending": "Interface unverified",
      "infra.wan.ambiguousCap": "Duplicate name · Capacity unverified",
      "infra.wan.capPending": "Capacity unverified",
      "infra.wan.probeMatched": "Probe linked · {status}",
      "infra.wan.probeMissing": "Gateway probe unmatched",
      "infra.wan.probeUnconfigured": "No gateway · Probe binding unverified",
      "infra.wan.probeAmbiguous": "Ambiguous probe binding",
      "infra.wan.reason.stale": "Scrape failed, missing samples, or Stale",
      "infra.wan.reason.counter": "Insufficient rate samples, duplicates, or counter reset",
      "infra.wan.reason.idConflict": "Duplicate interface identity",
      "infra.wan.reason.metaConflict": "Interface metadata conflict",
      "infra.wan.reason.idUnverified": "Interface identity unverified",
      "infra.wan.reason.unavailable": "WAN data source unavailable",
      "infra.wan.reason.expired": "Stale",
      "infra.target.reason.expired": "Stale",
      "infra.target.reason.queryFailed": "Monitoring query failed",
      "infra.faults.none": "No confirmed offline devices",
      "infra.faults.moreDown": "View remaining offline devices",
      "infra.faults.otherTargets": "Other targets",
      "infra.gateways.empty": "No gateway probe targets available.",
      "infra.gateways.lanGroup": "LAN · Firewall / Core",
      "infra.gateways.ispGroup": "WAN · ISP",
      "infra.gateways.scrollHint": "Swipe horizontally or focus table and use arrow keys to view all columns.",
      "infra.gateways.more": "{n} more gateway targets in",
      "infra.gateways.pingLink": "Ping Monitor",
      "infra.bc.noSamples": "No valid trend samples",
      "infra.bc.noCounters": "No valid trend counters",
      "infra.bc.trendAria": "15-minute interface traffic trend; gaps indicate missing data",
      "infra.bc.obHint": "SA: UNKNOWN · Actual ISP: UNKNOWN",
      "infra.bc.obConfiguredIsp": " · Configured ISP: {isp}",
      "infra.bc.vlanHint": "L3 SVI gateway traffic only; not total VLAN L2 or internet traffic",
      "infra.bc.valid": "Continuous counters",
      "infra.bc.invalid": "UNKNOWN · Missing/reset/identity or collection error",
      "infra.bc.updated": " · Updated: {time}",
      "infra.bc.loading": "Loading business interfaces…",
      "infra.bc.error": "UNKNOWN · Failed to load business traffic",
      "infra.bc.unconfigured": "Unconfigured — business traffic not inferred",
      "infra.bc.unverified": "UNKNOWN · Collection state unverified",

      // Tournament / Match Bigscreens
      "tournament.aria": "Match Panel",
      "tournament.refreshTitle": "Refresh",
      "tournament.refreshAria": "Refresh match panel",
      "tournament.trendTitle": "Player Latency Trend",
      "tournament.noTrend": "No trend",
      "tournament.kpi.online": "Online",
      "tournament.kpi.offline": "Offline",
      "tournament.kpi.high": "High RTT",
      "tournament.kpi.total": "Total",
      "tournament.seatEmpty": "Idle",
      "tournament.noPlayerData": "No player data",

      // /ping Ping Monitor & History
      "ping.title": "Ping Monitor Wall",
      "ping.addTarget": "+ Add Target",
      "ping.manageCustom": "Manage Custom",
      "ping.surfaceAria": "Device Probe Monitor Wall",
      "ping.category": "Group",
      "ping.cat.all": "All Devices",
      "ping.cat.lanGroup": "LAN",
      "ping.cat.lanAll": "All LAN",
      "ping.cat.dist": "Dist / Switch",
      "ping.cat.server": "Servers",
      "ping.cat.customAll": "All Custom Targets",
      "ping.status": "Probe Status",
      "ping.status.all": "All States",
      "ping.status.abnormal": "All Abnormal",
      "ping.status.UP": "Online",
      "ping.status.DOWN": "Offline",
      "ping.status.DEGRADED": "Degraded",
      "ping.status.UNKNOWN": "Unknown",
      "ping.searchPlaceholder": "Name or IP",
      "ping.compareBtn": "History / Compare ({count}/{max})",
      "ping.snapshotSummary": "Historical Target Snapshot",
      "ping.snapshotTime": "Snapshot Time",
      "ping.snapshotApply": "View Snapshot",
      "ping.snapshotLive": "Back to Live",
      "ping.snapshotInvalid": "Please select a valid historical snapshot time.",
      "ping.legendAria": "Sparkline Legend",
      "ping.legend.rtt": "RTT · Shared scale 0 / 25 / 100 / 500 / 2000 ms",
      "ping.legend.loss": "Packet Loss",
      "ping.legend.scrape": "Scrape Failed",
      "ping.legend.missing": "Missing",
      "ping.legend.clipped": "Above Scale",
      "ping.apNotePrefix": "AP cards show ICMP only; see controller online state in ",
      "ping.apNoteLink": "Wireless Overview",
      "ping.apNoteSuffix": ".",
      "ping.policySummary": "Metrics Policy",
      "ping.policyText": "Built-in targets reflect scrapes from the last {minutes} min and age out afterward. Custom targets come from the saved enabled catalog. Degraded threshold: Packet Loss ≥ {loss}% or current RTT ≥ {rtt} ms. Minimum coverage 80%; P50 / P95 / STDDEV require ≥ 30 valid RTT samples.",
      "ping.empty.loading": "Loading monitoring targets…",
      "ping.empty.unavailable": "Monitoring Unavailable",
      "ping.empty.noMatch": "No matching targets",
      "ping.visibleCount": "Showing {visible} / {total} targets",
      "ping.mode.live": "Live",
      "ping.mode.snapshot": "Snapshot · {time}",
      "ping.source.loading": "Loading",
      "ping.source.unavailable": "Monitoring Unavailable",
      "ping.source.partial": "{mode} · Partial",
      "ping.customNoticePrefix": "Custom · {sync}",
      "ping.coverage.invalidFw": "FW VIP config cannot be fully verified",
      "ping.coverage.missingFw": "{n} configured FW VIP targets missing",
      "ping.coverage.agedOut": "{n} targets aged out of {minutes}-min window (reason Unknown).",
      "ping.updated": "Last update {time}",
      "ping.monitorQueryError": "Monitor {err}",
      "ping.reason.missing": "Data missing",
      "ping.reason.stale": "Stale",
      "ping.reason.scrapeFailed": "Prometheus scrape failed",
      "ping.reason.probeMissing": "Probe result missing",
      "ping.apSubtitle": "ICMP · Controller state in Wireless Overview",
      "ping.wall.loadingSpark": "Loading sparkline…",
      "ping.wall.last5m": "Last 5 min",
      "ping.wall.noSample5m": "No samples in 5 min",
      "ping.wall.dnsCurrent": "Resolved: ",
      "ping.wall.dnsPrevious": "Last IP: ",
      "ping.wall.dnsLastOk": "Last resolved: {time}",
      "ping.wall.lossTitle": "{minutes} min · {failed} failed / {total} valid · Coverage {coverage}%",
      "ping.wall.selected": "✓ Selected",
      "ping.wall.compare": "+ Compare",
      "ping.wall.removeAria": "Remove {name}",
      "ping.wall.compareAria": "Compare {name}",
      "ping.wall.windowEnd": "Window end {time}",
      "ping.spark.aria": "Last 5 min RTT on shared scale",
      "ping.spark.emptyAria": "No samples in last 5 min",
      "ping.chart.insufficient": "Insufficient samples for distribution band",
      "ping.chart.aria": "RTT Timeline (ms)",
      "ping.heat.title": "{time} · {loss} · {failed} failed / {total} valid",

      // /ping History detail
      "ping.history.title": "Ping History",
      "ping.history.back": "Back to Wall",
      "ping.history.dnsSegments": "DNS Resolution Segments",
      "ping.history.quickRangesAria": "Quick Time Ranges",
      "ping.history.prevRange": "Back Zoom",
      "ping.history.resetRange": "Reset Zoom",
      "ping.history.advancedSummary": "Custom Range / 24h / 7d",
      "ping.history.longRangesAria": "Long Time Ranges",
      "ping.history.rangeStart": "Start",
      "ping.history.rangeEnd": "End",
      "ping.history.applyRange": "Apply Range",
      "ping.history.moveWindowAria": "Shift Query Window",
      "ping.history.instructions": "Hover to inspect samples, click or Enter to pin, drag to zoom. Arrow keys navigate, Esc clears.",
      "ping.history.lossTitle": "Packet Loss Heatmap",
      "ping.history.heatLoss": "Loss",
      "ping.history.rangeStatsTitle": "Window Statistics",
      "ping.history.cursorLabel": "Inspect Time",
      "ping.history.locate": "Locate",
      "ping.history.statsWindowLabel": "Pinned Raw Window",
      "ping.history.win1m": "1 min",
      "ping.history.win5m": "5 min",
      "ping.history.win15m": "15 min",
      "ping.history.win1h": "1 hour",
      "ping.history.clearPin": "Unpin",
      "ping.history.exportCsv": "Export Raw CSV (UTC)",
      "ping.history.rawTimelineAria": "Raw RTT Timeline",
      "ping.history.drillStatsTitle": "Pinned Raw Window Statistics",
      "ping.history.eventsSummary": "Probe Records (up to 20)",
      "ping.history.failuresOnly": "Failures or Unknown only",
      "ping.history.colTime": "Local Time",
      "ping.history.colTarget": "Target",
      "ping.history.colResult": "Result",
      "ping.history.currentResolved": "Resolved {ip}",
      "ping.history.dnsSegCount": "{n} DNS segments · Unverified segments retain source records only",
      "ping.history.generation": "Gen {n}",
      "ping.history.current": "Current",
      "ping.history.unverifiedSample": "Unverified sample",
      "ping.history.sampleAfter": "Samples strictly after {time}",
      "ping.history.dnsTruncated": "Showing latest 100 segments. Narrow the range for earlier entries.",
      "ping.history.earlier": "← Prev {dur}",
      "ping.history.later": "Next {dur} →",
      "ping.history.modeAgg": "Aggregated · Sampled RTT trend, full-probe Packet Loss buckets",
      "ping.history.modeRaw": "Raw samples",
      "ping.history.caption": "Range ({dur}) {start} to {end} · {mode}",
      "ping.history.pinnedAgg": "Pinned Bucket · {time}",
      "ping.history.pinnedRaw": "Pinned · {time}",
      "ping.history.aggBucket": "Bucket {from} — {to} · Loss {loss} · {failed}/{total} failed",
      "ping.history.noAggBucket": "No aggregated bucket here",
      "ping.history.statsLine": "{success} OK · {failed} Failed · Coverage {coverage} ({dur})",
      "ping.history.coverRange": "Coverage {from} — {to}",
      "ping.history.zoomForRaw": "Zoom within 1 hour for raw RTT statistics",
      "ping.history.validRtt": "{n} valid RTT samples",
      "ping.history.noStats": "No verified probe statistics in this range.",
      "ping.history.clipHistory": "query range boundary",
      "ping.history.clipLoad": "loaded drill range",
      "ping.history.clipPrefix": " (clipped by {reasons})",
      "ping.history.drillHeader": "Pinned Raw Stats · Selected {selected} · Actual {actual}{limit} · {start} — {end}",
      "ping.history.noLoadedBeforePin": "No loaded statistics window before pinned time.",
      "ping.history.noEvents": "No probe records in this window",
      "ping.history.longRangeHint": "Long ranges show aggregated metrics. Pin a bucket to drill into raw records.",
      "ping.history.loadingRaw": "Loading raw samples…",
      "ping.history.csvRangeNote": "UTC CSV uses this raw window",
      "ping.history.unverifiedRecord": "Unverified raw record",
      "ping.history.selectValidPoint": "Select a timestamp within the current chart range.",
      "ping.history.noRawHere": "No raw sample here.",
      "ping.history.loadingHistory": "Loading history data…",
      "ping.history.loadFailed": "History {err}. Click Refresh to retry.",
      "ping.history.minZoomError": "Drag selection must span at least 30 seconds.",
      "ping.history.invalidRange": "Enter valid start/end times (max 7 days, end not in the future).",
      "ping.history.invalidTargetLink": "Unrecognized device identity in URL.",
      "ping.history.selectFromWall": "Select a device from the Ping Monitor Wall first.",
      "ping.history.partialInvalidTargets": "Some targets in URL were unrecognized; showing remaining.",
      "ping.sample.none": "No raw sample here",
      "ping.sample.scrapeFailed": "Scrape failed",
      "ping.sample.loss": "Packet Loss (DOWN)",
      "ping.sample.up": "Success (UP)",
      "ping.sample.upNoRtt": "Probe OK · RTT missing",
      "ping.sample.missing": "Missing (UNKNOWN)",

      // /ping Custom Ping Dialog & DNS
      "ping.custom.title": "Manage Custom Targets",
      "ping.custom.adminUser": "Admin Username",
      "ping.custom.password": "Password",
      "ping.custom.login": "Sign In",
      "ping.custom.newTarget": "New Target",
      "ping.custom.logout": "Sign Out",
      "ping.custom.addTitle": "Add Target",
      "ping.custom.editTitle": "Edit Target",
      "ping.custom.friendlyName": "Display Name (optional)",
      "ping.custom.friendlyPlaceholder": "Defaults to target address",
      "ping.custom.addressLabel": "Target Address (IPv4 or Domain)",
      "ping.custom.privateSummary": "Advanced: Allow Private IP DNS Resolution",
      "ping.custom.privateCidrs": "Allowed Private CIDRs",
      "ping.custom.privateHelp": "Fill only if this domain probes private IPs (e.g. 10.70.0.0/24). Separate by comma or space.",
      "ping.custom.group": "Group",
      "ping.custom.cancelEdit": "Cancel Edit",
      "ping.custom.cancelDelete": "Cancel Delete",
      "ping.custom.confirmDelete": "Confirm Delete",
      "ping.custom.reviewConflict": "Review & Use Latest Version",
      "ping.custom.retry": "Retry Request",
      "ping.custom.dismiss": "Dismiss & Refresh",
      "ping.custom.listAria": "Custom Targets List",
      "ping.custom.domainFallback": "Domain Target",
      "ping.custom.dnsPrefix": "DNS: {state}",
      "ping.custom.dnsACount": " · {n} A records",
      "ping.custom.dnsMonitoredOne": ", 1 monitored",
      "ping.custom.dns.DNS_PENDING": "Resolving",
      "ping.custom.dns.DNS_OK": "OK",
      "ping.custom.dns.DNS_ERROR": "Lookup Failed",
      "ping.custom.dns.DNS_STALE": "Stale",
      "ping.custom.dns.DNS_POLICY_BLOCKED": "Blocked by Policy",
      "ping.custom.dns.unavailable": "Unavailable",
      "ping.custom.dnsTimeout": "DNS lookup timed out",
      "ping.custom.sync.pendingPub": "Pending publish",
      "ping.custom.sync.pendingDisc": "Pending discovery",
      "ping.custom.sync.discovered": "Discovered",
      "ping.custom.sync.firstProbe": "Awaiting first probe",
      "ping.custom.sync.withdrawOld": "Stopping old probe",
      "ping.custom.sync.dnsPaused": "DNS resolution paused",
      "ping.custom.sync.autoRetry": "Awaiting auto-retry",
      "ping.custom.sync.waitSample": "Awaiting new sample",
      "ping.custom.sync.waitAddr": "Awaiting address discovery",
      "ping.custom.sync.waitReResolve": "Awaiting re-resolution",
      "ping.custom.pubPendingDisc": "Published · Pending discovery",
      "ping.custom.loadingCatalog": "Loading catalog…",
      "ping.custom.inventory": "{enabled} / 100 enabled · {total} / 300 total · {pub}",
      "ping.custom.disabled": "Disabled",
      "ping.custom.actionEdit": "Edit",
      "ping.custom.actionDisable": "Disable",
      "ping.custom.actionEnable": "Enable",
      "ping.custom.actionDelete": "Delete",
      "ping.custom.loginHint": "Sign in as admin to modify custom targets.",
      "ping.custom.checkingSession": "Checking session…",
      "ping.custom.saved": "Saved.",
      "ping.custom.opFailed": "Operation failed. Check input and retry.",
      "ping.custom.prepareFailed": "Could not prepare request.",
      "ping.custom.loginFailed": "Sign in failed.",
      "ping.custom.logoutUncertain": "Sign out unconfirmed. Close dialog and re-check session.",
      "ping.custom.invalidHost": "Enter a valid IPv4 address or DNS hostname.",
      "ping.custom.invalidCidrs": "Enter valid RFC1918 private CIDRs (max 16).",
      "ping.custom.invalidName": "Name must be 1–80 chars, ≤ 240 bytes, without control characters.",
      "ping.custom.deleteConfirm": "Delete \"{name}\" ({addr})? Collected history remains accessible via its URL.",
      "ping.custom.conflictReviewed": "Adopted latest version. Review list and draft before retrying.",
      "ping.custom.conflictRefresh": "Review latest list and choose an action again.",
      "ping.custom.serviceUnavailable": "Custom target service unavailable.",
      "ping.custom.notice.probeUnavailable": "Custom probe or discovery unavailable",
      "ping.custom.notice.catalogUnavailable": "Custom catalog unavailable",
      "ping.custom.notice.reread": "Saved; re-reading authoritative catalog",
      "ping.custom.err.custom_ping_auth_required": "Session expired. Please sign in again.",
      "ping.custom.err.custom_ping_auth_disabled": "Auth disabled; custom targets are read-only.",
      "ping.custom.err.custom_ping_auth_unavailable": "Platform session unavailable.",
      "ping.custom.err.custom_ping_admin_required": "Admin session required.",
      "ping.custom.err.custom_ping_write_disabled": "Custom target writes are disabled.",
      "ping.custom.err.custom_ping_csrf_rejected": "Security token expired. Re-verify session.",
      "ping.custom.err.custom_ping_ip_outside_allowed_cidrs": "IPv4 is outside allowed CIDR ranges.",
      "ping.custom.err.custom_ping_invalid_ipv4": "Enter a valid unicast IPv4 address.",
      "ping.custom.err.custom_ping_duplicate_ip": "This IP or domain is already monitored.",
      "ping.custom.err.custom_ping_invalid_address": "Server rejected domain or private CIDR grant.",
      "ping.custom.err.custom_ping_capacity": "Target capacity limit reached.",
      "ping.custom.err.custom_ping_idempotency_conflict": "Request ID mismatch. Refresh list.",
      "ping.custom.err.custom_ping_not_found": "Target already removed. Refresh list.",
      "ping.custom.err.custom_ping_revision_conflict": "Target changed concurrently. Review latest version.",
      "ping.custom.err.custom_ping_revision_required": "Missing target revision. Reload target.",
      "ping.custom.err.custom_ping_inventory_unavailable": "Current monitoring inventory unconfirmed.",
      "ping.custom.err.custom_ping_commit_failed": "Server save failed. Verify and retry.",
      "ping.custom.err.random_unavailable": "Browser cannot generate secure request ID.",
      "ping.custom.err.timeout": "Request timed out; save outcome unconfirmed.",
      "ping.custom.err.network": "Network error; save outcome unconfirmed.",
      "ping.custom.err.invalid_response": "Invalid server response; save outcome unconfirmed.",

      // /topology Network Topology & Port Panel
      "topo.aria": "Network Topology",
      "topo.portPanelAria": "Port Panel",
      "topo.legend.online": "Online",
      "topo.legend.highLatency": "High Latency",
      "topo.legend.offline": "Offline",
      "topo.legend.noData": "No Data",
      "topo.ap.shown": "AP: Shown",
      "topo.ap.hidden": "AP: Hidden",
      "topo.ap.located": "AP {located}/{total} located",
      "topo.kind.isp": "ISP",
      "topo.kind.firewall": "Firewall",
      "topo.kind.core": "Core",
      "topo.kind.dist": "Access",
      "topo.kind.device": "Device · Type Unverified",
      "topo.kind.ap": "AP",
      "topo.kind.server": "Server",
      "topo.serverUnlocated": "Server · Unlocated",
      "topo.apModelUnknown": "Unknown Model",
      "topo.apClients": "{model} · {clients} clients",
      "topo.detail.empty": "Click any node to view details",
      "topo.detail.closeAria": "Close details",
      "topo.detail.latencyLink": "Latency",
      "topo.detail.loading": "Loading node details…",
      "topo.detail.unavailable": "Node details unavailable",
      "topo.detail.mgmtIp": "Mgmt IP",
      "topo.detail.model": "Model",
      "topo.detail.status": "Status",
      "topo.detail.latency": "Latency",
      "topo.detail.type": "Type",
      "topo.detail.uplinkPort": "Uplink Port",
      "topo.detail.placement": "Placement",
      "topo.detail.clients": "Clients",
      "topo.detail.ports": "Ports",
      "topo.detail.portsSummary": "Up {up} / Down {down} / Unknown {unknown}",
      "topo.detail.connections": "Connections",
      "topo.detail.connectionsSummary": "{peers} peers · {aggregates} aggregates",
      "topo.detail.viewPorts": "View Ports",
      "topo.detail.viewInterfaces": "View Interfaces",
      "topo.detail.apObserved": "Verified forwarding exit (direct link unconfirmed)",
      "topo.detail.apConfirmed": "Confirmed direct core link",
      "topo.ha.role": "HA Role",
      "topo.ha.peer": "HA Peer",
      "topo.ha.cluster": "HA Cluster",
      "topo.ha.unknownNoSource": "Unknown (no trusted source)",
      "topo.ha.vendorUnknown": "Unknown (vendor slase / 5)",
      "topo.ha.unitFallback": "Unit",
      "topo.status.bar": "Updated {time} · Drag pan · Scroll zoom · Double-click reset{lldp}",
      "topo.status.lldpCount": " · {n} LLDP links",
      "topo.status.lldpNone": " · No LLDP neighbors",
      "topo.error.unavailable": "Topology data unavailable",
      "topo.error.fetchFailed": "Failed to fetch topology: {message}",
      "netRead.domain.devices": "Devices",
      "netRead.domain.topology": "Topology",
      "netRead.domain.isp": "ISP",
      "netRead.state.degraded": "Degraded",
      "netRead.state.stale": "Stale",
      "netRead.state.unavailable": "Unavailable",
      "netRead.item": "{domain} {state}",

      // Port / Interface Panel
      "port.state.disabled": "Admin Down",
      "port.state.up": "Up",
      "port.state.down": "Link Down",
      "port.state.unknown": "Unknown",
      "port.counterAria": "Non-zero cumulative error/discard counter",
      "port.member": "Member {n}",
      "port.neighbors.unavailable": "Neighbor data unavailable",
      "port.neighbors.none": "No neighbors in current snapshot",
      "port.neighbors.agg": "LAG {port}",
      "port.neighbors.members": "Members {ports}",
      "port.untagged": " (untagged)",
      "port.field.alias": "Alias",
      "port.field.descr": "Description",
      "port.field.admin": "Admin Status",
      "port.field.oper": "Interface Status",
      "port.field.speed": "Speed",
      "port.field.source": "Metric Source",
      "port.field.rxUtil": "RX Utilization",
      "port.field.txUtil": "TX Utilization",
      "port.field.inErr": "In Errors (Total)",
      "port.field.outErr": "Out Errors (Total)",
      "port.field.inDisc": "In Discards (Total)",
      "port.field.outDisc": "Out Discards (Total)",
      "port.field.vlan": "Observed VLAN (Non-authoritative)",
      "port.field.neighbors": "Current Neighbors",
      "port.field.gateway": "Gateway {gw}",
      "port.panel.model": "Model {model} · {ip}",
      "port.panel.closeInterfacesAria": "Close interface panel",
      "port.panel.closePortsAria": "Close port panel",
      "port.panel.closeAria": "Close panel",
      "port.panel.ifSummary": "Interfaces {total} · Up {up} · Down {down} · Unknown {unknown} · Admin Down {disabled}",
      "port.panel.ifLegend": "Non-zero errors/discards are historical cumulative counters, not active faults",
      "port.panel.otherIfs": "Other Interfaces",
      "port.panel.allIfs": "Interfaces",
      "port.panel.portsSummary": "Interfaces {total} · Physical {physical} · Other {other} · Up {up} · Down {down} · Unknown {unknown} · Admin Down {disabled}",
      "port.panel.legendAria": "Interface Status Legend",
      "port.panel.legendCounter": "Non-zero cumulative errors/discards (historical only)",
      "port.panel.otherIfsCount": "Other Interfaces ({n})",
      "port.panel.loadingTitlePort": "Port Panel · {ip}",
      "port.panel.loadingTitleIf": "Interface Panel · {ip}",
      "port.panel.loadingPort": "Loading ports…",
      "port.panel.loadingIf": "Loading interfaces…",
      "port.panel.failTitle": "Port Panel",
      "port.panel.failDefault": "Port data unavailable",
      "port.history.title": "Last 15 min RX/TX · {source}",
      "port.history.loading": "Loading history…",
      "port.history.unavailable": "History query unavailable",
      "port.history.noRrdCoverage": "No RX/TX history in Prometheus or LibreNMS RRD for this interface",
      "port.history.ambiguous": "Duplicate Prometheus series for this interface; coverage undetermined",
      "port.history.pollerPrefix": "Current value from LibreNMS poller; ",
      "port.history.noPromCoverage": "{prefix}no Prometheus RX/TX history for this interface",
      "port.history.partialAmbiguous": "{dirs} history has duplicate series; not zero-filled",
      "port.history.partialMissing": "{dirs} history missing; not zero-filled",
      "port.history.retry": "Interface history unavailable; re-select to retry",

      // /wireless Wireless Overview & AP Placement (P1)
      "wireless.aria": "Wireless Overview",
      "wireless.rescan": "Rescan Targets Now",
      "wireless.title": "Wireless Overview",
      "wireless.subtitle": "Tracks wireless player seats to verify WiFi associations, high latency, and disconnects.",
      "wireless.noPlayers": "No wireless players currently detected",
      "wireless.col.team": "Team",
      "wireless.col.seat": "Seat",
      "wireless.col.ip": "IP",
      "wireless.col.latency": "Latency",
      "wireless.col.status": "Status",
      "wireless.apStripHead": "Wireless APs: {online} / {total} online · {clients} clients",
      "wireless.apClients": "<b>{n}</b> clients",
      "wireless.kpi.targets": "Wireless Targets",
      "wireless.kpi.targetsNote": "Detected wireless seats",
      "wireless.kpi.online": "Online",
      "wireless.kpi.onlineNote": "Reachable now",
      "wireless.kpi.high": "High Latency",
      "wireless.kpi.gateway": "Suspected GW",
      "wireless.kpi.maxLatency": "Max Latency",
      "wireless.inspector.uplink": "Uplink",
      "wireless.inspector.radio": "Radio",
      "wireless.inspector.loginRequired": "Sign in to view AP details",
      "wireless.inspector.unavailable": "AP details unavailable",
      "apPlace.title": "AP Placement",
      "apPlace.hint": "P1 shadow placement evidence only; does not drive topology links; ICMP reachability not attached (#140).",
      "apPlace.searchPlaceholder": "AP Name / IP / Switch / Port",
      "apPlace.levelLabel": "Confidence",
      "apPlace.levelAll": "All Levels",
      "apPlace.level.confirmed-direct": "Confirmed Direct",
      "apPlace.level.observed-attachment": "Observed Exit",
      "apPlace.level.ambiguous": "Ambiguous / Conflict",
      "apPlace.level.unresolved": "Unresolved",
      "apPlace.levelFull.confirmed-direct": "Confirmed direct link",
      "apPlace.levelFull.observed-attachment": "Verified forwarding exit (direct link unconfirmed)",
      "apPlace.levelFull.ambiguous": "Multiple candidates or conflicting evidence",
      "apPlace.levelFull.unresolved": "No reliable current placement",
      "apPlace.online.online": "Online",
      "apPlace.online.offline": "Offline",
      "apPlace.online.unknown": "Unknown (no trusted heartbeat)",
      "apPlace.cov.complete": "Complete",
      "apPlace.cov.partial": "Partial",
      "apPlace.cov.unknown": "Unknown",
      "apPlace.unnamed": "Unnamed AP",
      "apPlace.fact.switch": "Switch",
      "apPlace.fact.port": "Port",
      "apPlace.fact.online": "Online State",
      "apPlace.fact.exactAge": "Exact Age",
      "apPlace.fact.fdbAge": "FDB Candidate Age",
      "apPlace.fact.coverage": "Coverage",
      "apPlace.fact.reason": "Reason",
      "apPlace.evidenceSummary": "Evidence Details",
      "apPlace.ev.fdbStatus": "FDB Status",
      "apPlace.ev.fdbCount": "FDB Candidates",
      "apPlace.ev.exactStatus": "Exact Status",
      "apPlace.ev.exactAt": "Exact Verified At",
      "apPlace.ev.lastObserved": "Last Observed (Historical)",
      "apPlace.ev.age": "Age {age}",
      "apPlace.ev.ageUnknown": "Age —",
      "apPlace.empty": "No matching APs",
      "apPlace.chip.total": "APs",
      "apPlace.chip.ambiguous": "Ambiguous",
      "apPlace.chip.onlineTriple": "Online / Offline / Unknown",
      "apPlace.meta": "Coverage: {cov}{partial} · Generated: {time} · File age: {age}{warnings}",
      "apPlace.metaPartial": " (incomplete evidence)",
      "apPlace.metaWarnings": " · {n} warnings",
      "apPlace.status.degraded": "Degraded with {n} warnings.",
      "apPlace.status.updated": "Updated · {time}",
      "apPlace.status.duplicates": "Ignored {n} duplicate AP identities.",
      "apPlace.status.authExpired": "Session expired. Sign in again to view AP placement.",
      "apPlace.status.unavailableCode": "AP placement unavailable ({code}).",
      "apPlace.status.failed": "AP placement request failed. Retry later.",
      "apPlace.status.staleReload": "Stale; refreshing…",
      "apPlace.status.loading": "Loading AP placement…",

      // /latency Evidence Lookup (P1)
      "evidence.aria": "Latency Lookup",
      "evidence.team": "Team",
      "evidence.seat": "Seat",
      "evidence.network": "Network",
      "evidence.ipLabel": "IP (blank = auto seat IP)",
      "evidence.ipTitle": "Leave blank to query current seat IP; enter an IP to query directly",
      "evidence.at": "Query Time",
      "evidence.window": "Window",
      "evidence.windowTitle": "Total time window centered on Query Time",
      "evidence.win5": "5 min",
      "evidence.win10": "10 min",
      "evidence.win30": "30 min",
      "evidence.query": "Query",
      "evidence.export": "Export CSV",
      "evidence.exportTitle": "Export current raw latency and online series as CSV",
      "evidence.latencyTitle": "Latency Trend",
      "evidence.successTitle": "Online Status",
      "evidence.noIp": "{player} has no queryable IP currently",
      "evidence.noSeatAddr": "No monitored address currently available for this seat.",
      "evidence.specificIpLabel": "{ip} · Specific IP · {start}-{end}",
      "evidence.currentIpLabel": "{player} · IP {ip} · {start}-{end}",
      "evidence.verdict.noData": "No data found",
      "evidence.verdict.disconnect": "Disconnect / probe failure detected",
      "evidence.verdict.sustainedHigh": "Sustained high latency",
      "evidence.verdict.spike": "High latency spike detected",
      "evidence.verdict.jitter": "Minor jitter detected",
      "evidence.verdict.good": "No obvious network anomaly",
      "evidence.kpi.avg": "Avg Latency",
      "evidence.kpi.max": "Max Latency",
      "evidence.kpi.onlineRate": "Online Rate",
      "evidence.kpi.offlineTotal": "Offline Total",

      // /dhcp DHCP Pools (P1)
      "dhcp.aria": "DHCP Pools",
      "dhcp.title": "Core Switch DHCP",
      "dhcp.waitConnection": "Waiting for DHCP status",
      "dhcp.waitBindings": "Auto-loads leases & ARP on entry",
      "dhcp.refreshBindings": "Refresh Leases / ARP",
      "dhcp.refreshBindingsTitle": "Read DHCP leases and ARP table to annotate each address cell",
      "dhcp.refreshPools": "Refresh Pool Stats",
      "dhcp.refreshPoolsTitle": "Refresh pool capacity, leased, available, excluded & conflict counts",
      "dhcp.initialStatus": "Auto-loads when opened; pauses when leaving the page.",
      "dhcp.searchLabel": "Find Subnet",
      "dhcp.searchPlaceholder": "Name, subnet, or any IP",
      "dhcp.filter.all": "All Subnets",
      "dhcp.filter.active": "In Use",
      "dhcp.filter.excluded": "Has Exclusions",
      "dhcp.filter.attention": "Needs Attention",
      "dhcp.unnamedPool": "Unnamed Pool",
      "dhcp.noRangeReturned": "Switch returned no address range",
      "dhcp.noRangeShort": "No range",
      "dhcp.pool.total": "Total",
      "dhcp.pool.leased": "Leased",
      "dhcp.pool.available": "Available",
      "dhcp.pool.excluded": "Excluded",
      "dhcp.poolCount": "Showing {visible} / {total} subnets",
      "dhcp.poolCountZero": "0 subnets",
      "dhcp.noMatchingPools": "No subnets match current search or filter.",
      "dhcp.dirAria": "DHCP Subnet Directory",
      "dhcp.usedCount": "{n} used",
      "dhcp.noExpandableRange": "Switch returned no expandable address range.",
      "dhcp.excludedList": "Excluded: {list}",
      "dhcp.excludedNoDetail": "Excluded count reported without detailed ranges",
      "dhcp.excludedNone": "No excluded addresses",
      "dhcp.addressMapAria": "{pool} IP Address Grid",
      "dhcp.poolFallback": "Pool",
      "dhcp.legend.pool": "Pool",
      "dhcp.legend.used": "Leased",
      "dhcp.legend.excluded": "Excluded (Unseen)",
      "dhcp.legend.reservedUsed": "Excluded & Seen",
      "dhcp.legend.conflict": "Conflict",
      "dhcp.cell.conflict": "Conflict",
      "dhcp.cell.reservedUsed": "Excluded & Seen",
      "dhcp.cell.excluded": "Excluded (not in current lease or ARP table)",
      "dhcp.cell.used": "Leased",
      "dhcp.cell.notInLease": "Not in current lease table",
      "dhcp.cell.waitLease": "In pool; awaiting lease table (click Refresh Leases / ARP).",
      "dhcp.connInfo": "{host} · Every {sec}s",
      "dhcp.status.refreshing": "Refreshing (showing last snapshot) · Captured {time}",
      "dhcp.status.cached": "Cached {age}s ago · Updated {time}",
      "dhcp.status.updated": "Updated · {time}",
      "dhcp.status.loadingMore": "Refreshing from core switch…",
      "dhcp.status.loadingFirst": "Connecting to core switch for DHCP…",
      "dhcp.status.readFailed": "Read failed: {error}",
      "dhcp.card.pools": "Pools",
      "dhcp.card.coreSwitch": "Core Switch",
      "dhcp.card.allocatable": "Allocatable",
      "dhcp.card.excludedNote": "Excluded {n}",
      "dhcp.card.leased": "Leased",
      "dhcp.card.activeAddr": "Active leases",
      "dhcp.card.available": "Available",
      "dhcp.card.stillAvailable": "Free addresses",
      "dhcp.card.utilization": "Utilization",
      "dhcp.card.thresholdNote": "80% Warn / 90% Alert",
      "dhcp.card.conflicts": "Conflicts",
      "dhcp.card.noConflicts": "No conflicts",
      "dhcp.noPoolsReturned": "No DHCP pools returned by core switch.",
      "dhcp.footnote": "Pool counts auto-refresh; leases & ARP load on page entry. An unseen excluded address does not prove a host is offline (it may drop probes or age out of ARP).",
      "dhcp.bindings.loading": "Reading leases & ARP table…",
      "dhcp.bindings.noDetail": "Switch reports {n} leased addresses, but lease details are unavailable.",
      "dhcp.bindings.summary": "DHCP Leases (green) {returned} · Excluded & Seen (blue) {reserved} · {time}",
      "dhcp.bindings.failed": "Lease/ARP query failed: {error}",
      "dhcp.failHint": "Check core IP, Telnet credentials, and switch reachability.",
      "dhcp.goControl": "Open Event Console Config",

      // /control Event Console (P2 shell)
      "control.aria": "Event Console",
      "control.loginTitle": "Event Console Sign In",
      "control.loginHint": "Enter credentials to continue",
      "control.username": "Username",
      "control.password": "Password",
      "control.login": "Sign In",
      "control.title": "Event Console",
      "control.subtitle": "Base configuration, readiness checks, incidents & pre-event tools",
      "control.rescan": "Rescan",
      "control.rescanTitle": "Rescan player seat targets now",
      "control.refreshTitle": "Refresh console",
      "control.logout": "Sign Out",
      "control.logoutTitle": "Sign out of Event Console",
      "control.card.attention": "Needs Attention",
      "control.card.baseConfig": "Base Configuration",
      "control.card.configCenter": "Config Summary",
      "control.card.topoDiag": "Topology Diagnostics",
      "control.card.incidentFlow": "Readiness Flow",
      "control.card.incidentList": "Incidents",
      "control.card.switchLint": "Switch Config Lint",
      "control.card.delivery": "Pre-Event Tools",
      "control.btn.validate": "Validate",
      "control.btn.save": "Save",
      "control.btn.apply": "Apply Config",
      "control.btn.rollback": "Rollback",
      "control.btn.import": "Import",
      "control.btn.export": "Export",
      "control.btn.create": "Create",
      "control.incidentPlaceholder": "Incident title",
      "control.lint.core": "Core Switch",
      "control.lint.corePlaceholder": "Paste core switch show run snippet",
      "control.lint.dist": "Distribution / Access Switch",
      "control.lint.distPlaceholder": "Paste access switch show run snippet",
      "control.empty.noIssues": "No active issues requiring attention",
      "control.empty.waitSnippet": "Waiting for config snippet",
      "control.empty.noRisk": "No obvious risks detected",
      "control.loadFailed": "Failed to load console"
    }
  };

  // Closed enum translation maps for model-produced Chinese strings so pure
  // model return values stay 100% unchanged for default zh-CN unit tests while
  // view layers render clean English immediately upon locale switching.
  const ENUM_KEY_MAPS = Object.freeze({
    pingReason: Object.freeze({
      "数据缺失": "ping.reason.missing",
      "数据过期": "ping.reason.stale",
      "Prometheus 抓取失败": "ping.reason.scrapeFailed",
      "探测结果缺失": "ping.reason.probeMissing",
      "监控查询失败": "infra.target.reason.queryFailed",
      "查询超时": "app.queryTimeout",
      "查询失败": "app.queryFailed",
      "监控查询超时": "api.queryTimeout",
      "DNS 查询超时": "ping.custom.dnsTimeout"
    }),
    wanReason: Object.freeze({
      "抓取失败、缺样或数据过期": "infra.wan.reason.stale",
      "速率样本不足、重复或计数异常": "infra.wan.reason.counter",
      "接口身份重复": "infra.wan.reason.idConflict",
      "接口元数据冲突": "infra.wan.reason.metaConflict",
      "接口身份未核实": "infra.wan.reason.idUnverified",
      "WAN 数据源不可用": "infra.wan.reason.unavailable",
      "数据过期": "infra.wan.reason.expired",
      "监控查询失败": "infra.target.reason.queryFailed"
    }),
    customSync: Object.freeze({
      "待发布": "ping.custom.sync.pendingPub",
      "待发现": "ping.custom.sync.pendingDisc",
      "已发现": "ping.custom.sync.discovered",
      "待首次探测": "ping.custom.sync.firstProbe",
      "等待停止旧探测": "ping.custom.sync.withdrawOld",
      "DNS 动态解析已暂停": "ping.custom.sync.dnsPaused",
      "等待解析": "ping.custom.dns.DNS_PENDING",
      "等待自动重试": "ping.custom.sync.autoRetry",
      "等待新样本": "ping.custom.sync.waitSample",
      "等待新地址发现": "ping.custom.sync.waitAddr",
      "等待重新解析": "ping.custom.sync.waitReResolve"
    }),
    customNotice: Object.freeze({
      "自定义探测或发现暂不可用": "ping.custom.notice.probeUnavailable",
      "自定义清单暂不可用": "ping.custom.notice.catalogUnavailable",
      "已确认保存，需重新读取权威清单": "ping.custom.notice.reread"
    })
  });

  function buildFormatters(locale) {
    const isEn = locale === "en";
    const dateTag = isEn ? "en-US" : "zh-CN";
    const timeTag = isEn ? "en-GB" : "zh-CN";
    const timelineOpts = {
      year: "numeric", month: "2-digit", day: "2-digit",
      hour: "2-digit", minute: "2-digit", second: "2-digit",
      hourCycle: "h23", timeZoneName: "short"
    };
    const clockTime = new Intl.DateTimeFormat(timeTag, {
      hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false
    });
    return {
      clockDate: new Intl.DateTimeFormat(dateTag, isEn
        ? { year: "numeric", month: "short", day: "2-digit", weekday: "short" }
        : { year: "numeric", month: "2-digit", day: "2-digit", weekday: "short" }),
      clockTime,
      timeSec: clockTime,
      timeOnly: new Intl.DateTimeFormat(timeTag, {
        hour: "2-digit", minute: "2-digit", hour12: false
      }),
      shortDateTime: new Intl.DateTimeFormat(dateTag, isEn
        ? { month: "short", day: "2-digit", hour: "2-digit", minute: "2-digit", hour12: false }
        : { month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", hour12: false }),
      timelineLocal: new Intl.DateTimeFormat(timeTag, timelineOpts),
      timelinePrecise: new Intl.DateTimeFormat(timeTag, { ...timelineOpts, fractionalSecondDigits: 3 }),
      subMs: new Intl.NumberFormat(isEn ? "en-US" : "zh-CN", { maximumFractionDigits: 3 }),
      ms: new Intl.NumberFormat(isEn ? "en-US" : "zh-CN", { maximumFractionDigits: 2 })
    };
  }

  const FORMATTERS = {
    "zh-CN": buildFormatters("zh-CN"),
    "en": buildFormatters("en")
  };

  let currentLocale = DEFAULT_LOCALE;
  const listeners = new Set();

  function normalizeLocale(value) {
    if (typeof value !== "string") return null;
    const raw = value.trim().toLowerCase();
    if (!raw) return null;
    if (raw === "en" || raw.startsWith("en-")) return "en";
    if (raw === "zh" || raw === "zh-cn" || raw.startsWith("zh-")) return "zh-CN";
    return null;
  }

  function safeResolveStorage(options) {
    try {
      if (options && Object.prototype.hasOwnProperty.call(options, "storage") && options.storage !== undefined) {
        return options.storage;
      }
      const host = options && Object.prototype.hasOwnProperty.call(options, "window") && options.window !== undefined
        ? options.window
        : (typeof window !== "undefined" ? window : null);
      return host ? (host.localStorage || null) : null;
    } catch {
      return null;
    }
  }

  function safeStorageGet(storage) {
    try {
      return storage && typeof storage.getItem === "function" ? storage.getItem(STORAGE_KEY) : null;
    } catch {
      return null;
    }
  }

  function safeStorageSet(storage, value) {
    try {
      if (storage && typeof storage.setItem === "function") storage.setItem(STORAGE_KEY, value);
    } catch {
      // Ignore private-mode / quota / SecurityError; in-memory locale still applies.
    }
  }

  function localeFromSearch(search) {
    if (!search) return null;
    try {
      const params = new URLSearchParams(search);
      return normalizeLocale(params.get("lang"));
    } catch {
      return null;
    }
  }

  function resolveInitialLocale(options = {}) {
    const opts = options || {};
    const loc = opts.location !== undefined
      ? opts.location
      : (opts.window !== undefined ? (opts.window && opts.window.location) : (typeof window !== "undefined" ? window.location : null));
    const store = safeResolveStorage(opts);
    const fromUrl = localeFromSearch(loc && loc.search);
    if (fromUrl) {
      safeStorageSet(store, fromUrl);
      return fromUrl;
    }
    const stored = normalizeLocale(safeStorageGet(store));
    return stored || DEFAULT_LOCALE;
  }

  function interpolate(template, params) {
    if (!params) return template;
    return String(template).replace(/\{([a-zA-Z0-9_]+)\}/g, (match, name) => (
      Object.prototype.hasOwnProperty.call(params, name) && params[name] != null
        ? String(params[name])
        : match
    ));
  }

  function t(key, params) {
    const dict = MESSAGES[currentLocale] || MESSAGES[DEFAULT_LOCALE];
    const raw = Object.prototype.hasOwnProperty.call(dict, key)
      ? dict[key]
      : (Object.prototype.hasOwnProperty.call(MESSAGES[DEFAULT_LOCALE], key) ? MESSAGES[DEFAULT_LOCALE][key] : key);
    return interpolate(raw, params);
  }

  function translateEnum(group, value) {
    if (!value) return "";
    const map = ENUM_KEY_MAPS[group];
    const key = map && Object.prototype.hasOwnProperty.call(map, value) ? map[value] : null;
    return key ? t(key) : value;
  }

  function getLocale() {
    return currentLocale;
  }

  function isEnglish() {
    return currentLocale === "en";
  }

  function fmt() {
    return FORMATTERS[currentLocale] || FORMATTERS[DEFAULT_LOCALE];
  }

  function syncSwitcherDom(doc) {
    if (!doc) return;
    if (doc.documentElement) {
      doc.documentElement.lang = currentLocale;
    }
    const container = doc.getElementById ? doc.getElementById("langSwitch") : null;
    if (!container) return;
    container.querySelectorAll("[data-lang]").forEach((btn) => {
      const active = normalizeLocale(btn.dataset.lang) === currentLocale;
      btn.setAttribute("aria-pressed", String(active));
      btn.classList.toggle("is-active", active);
    });
  }

  function applyDom(rootNode) {
    const target = rootNode || (typeof document !== "undefined" ? document : null);
    if (!target || typeof target.querySelectorAll !== "function") return;
    target.querySelectorAll("[data-i18n]").forEach((el) => {
      const key = el.dataset.i18n;
      if (key) el.textContent = t(key);
    });
    target.querySelectorAll("[data-i18n-placeholder]").forEach((el) => {
      const key = el.dataset.i18nPlaceholder;
      if (key) el.setAttribute("placeholder", t(key));
    });
    target.querySelectorAll("[data-i18n-title]").forEach((el) => {
      const key = el.dataset.i18nTitle;
      if (key) el.setAttribute("title", t(key));
    });
    target.querySelectorAll("[data-i18n-aria-label]").forEach((el) => {
      const key = el.dataset.i18nAriaLabel;
      if (key) el.setAttribute("aria-label", t(key));
    });
    target.querySelectorAll("[data-i18n-label]").forEach((el) => {
      const key = el.dataset.i18nLabel;
      if (key) el.setAttribute("label", t(key));
    });
    syncSwitcherDom(target.nodeType === 9 ? target : target.ownerDocument);
  }

  function syncUrlLang(locale, env = {}) {
    const loc = env.location !== undefined ? env.location : (typeof window !== "undefined" ? window.location : null);
    const hist = env.history !== undefined ? env.history : (typeof window !== "undefined" ? window.history : null);
    if (!loc || !hist || typeof hist.replaceState !== "function") return;
    const params = new URLSearchParams(loc.search || "");
    if (!params.has("lang")) return;
    if (locale === "en") {
      if (params.get("lang") === "en") return;
      params.set("lang", "en");
    } else {
      // Default locale is zh-CN: remove lang param when manually switching back to Chinese.
      params.delete("lang");
    }
    const nextSearch = params.toString();
    const nextUrl = `${loc.pathname || "/"}${nextSearch ? `?${nextSearch}` : ""}${loc.hash || ""}`;
    try {
      hist.replaceState(hist.state, "", nextUrl);
    } catch {
      // Ignore restricted history contexts.
    }
  }

  function withLangParam(href, locOverride) {
    if (!href || currentLocale !== "en") return href;
    const loc = locOverride !== undefined ? locOverride : (typeof window !== "undefined" ? window.location : null);
    if (localeFromSearch(loc && loc.search) !== "en") return href;
    try {
      const hashIdx = href.indexOf("#");
      const hash = hashIdx >= 0 ? href.slice(hashIdx) : "";
      const base = hashIdx >= 0 ? href.slice(0, hashIdx) : href;
      const qIdx = base.indexOf("?");
      const pathPart = qIdx >= 0 ? base.slice(0, qIdx) : base;
      const params = new URLSearchParams(qIdx >= 0 ? base.slice(qIdx + 1) : "");
      if (!params.has("lang")) params.set("lang", "en");
      const qs = params.toString();
      return `${pathPart}${qs ? `?${qs}` : ""}${hash}`;
    } catch {
      return href;
    }
  }

  // Only translate explicitly provenance-tagged frontend synthetic fallback names.
  // Real device names (even if literally named "防火墙成员1") and legacy cache entries
  // lacking provenance pass through untouched.
  function formatFallbackName(name, meta) {
    if (typeof name !== "string" || !name) return name;
    if (!meta || typeof meta !== "object") return name;
    if (meta.key === "api.fwMember" && Number.isInteger(meta.params && meta.params.n) && meta.params.n > 0) {
      return t("api.fwMember", { n: meta.params.n });
    }
    return name;
  }

  // Strictly separate display-layer translation from raw backend diagnostic evidence:
  // only frontend-constructed errors carrying an explicit i18nKey (and not marked as
  // backend errors) are translated; backend payloads and plain strings pass through untouched.
  function formatError(errOrMsg) {
    if (!errOrMsg) return "";
    if (typeof errOrMsg === "object") {
      if (errOrMsg.isBackendError === true ||
          (errOrMsg.payload && typeof errOrMsg.payload.error === "string" && errOrMsg.payload.error)) {
        return typeof errOrMsg.message === "string" ? errOrMsg.message : errOrMsg.payload.error;
      }
      if (typeof errOrMsg.i18nKey === "string" && errOrMsg.i18nKey && hasKey(errOrMsg.i18nKey)) {
        return t(errOrMsg.i18nKey, errOrMsg.i18nParams);
      }
      return typeof errOrMsg.message === "string" ? errOrMsg.message : String(errOrMsg);
    }
    return String(errOrMsg);
  }

  function setLocale(next, options = {}) {
    const opts = options || {};
    const normalized = normalizeLocale(next);
    if (!normalized) return currentLocale;
    const changed = normalized !== currentLocale;
    currentLocale = normalized;
    if (opts.persist !== false) {
      const store = safeResolveStorage(opts);
      safeStorageSet(store, normalized);
    }
    if (opts.syncUrl !== false) {
      syncUrlLang(normalized, opts);
    }
    const doc = opts.document !== undefined ? opts.document : (typeof document !== "undefined" ? document : null);
    if (doc) {
      applyDom(doc);
    }
    if (changed || opts.forceNotify) {
      listeners.forEach((listener) => {
        try {
          listener(currentLocale);
        } catch (error) {
          if (typeof console !== "undefined" && console.error) {
            console.error("BSI18n listener failed:", error);
          }
        }
      });
    }
    return currentLocale;
  }

  function onChange(listener) {
    if (typeof listener !== "function") return () => {};
    listeners.add(listener);
    return () => listeners.delete(listener);
  }

  function bindSwitcher(doc) {
    const targetDoc = doc || (typeof document !== "undefined" ? document : null);
    if (!targetDoc || !targetDoc.getElementById) return;
    const container = targetDoc.getElementById("langSwitch");
    if (!container || container.dataset.bound === "1") return;
    container.dataset.bound = "1";
    container.addEventListener("click", (event) => {
      const btn = event.target && event.target.closest ? event.target.closest("[data-lang]") : null;
      if (!btn || !btn.dataset.lang) return;
      setLocale(btn.dataset.lang);
    });
    syncSwitcherDom(targetDoc);
  }

  function pageMeta(page) {
    if (!page || !page.id) return { label: "", title: "", description: "" };
    const prefix = `page.${page.id}`;
    return {
      label: hasKey(`${prefix}.label`) ? t(`${prefix}.label`) : (page.label || ""),
      title: hasKey(`${prefix}.title`) ? t(`${prefix}.title`) : (page.title || ""),
      description: hasKey(`${prefix}.desc`) ? t(`${prefix}.desc`) : (page.description || "")
    };
  }

  function hasKey(key) {
    return Object.prototype.hasOwnProperty.call(MESSAGES[DEFAULT_LOCALE], key);
  }

  function stripLangParam(search) {
    if (!search) return "";
    try {
      const params = new URLSearchParams(search);
      params.delete("lang");
      const text = params.toString();
      return text ? `?${text}` : "";
    } catch {
      return search;
    }
  }

  function init(options = {}) {
    currentLocale = resolveInitialLocale(options);
    const doc = options.document !== undefined ? options.document : (typeof document !== "undefined" ? document : null);
    if (doc) {
      applyDom(doc);
      bindSwitcher(doc);
    }
    return currentLocale;
  }

  if (typeof window !== "undefined" && typeof document !== "undefined") {
    currentLocale = resolveInitialLocale();
    if (document.documentElement) {
      document.documentElement.lang = currentLocale;
    }
  }

  return {
    STORAGE_KEY,
    DEFAULT_LOCALE,
    SUPPORTED,
    MESSAGES,
    ENUM_KEY_MAPS,
    normalizeLocale,
    localeFromSearch,
    resolveInitialLocale,
    init,
    getLocale,
    isEnglish,
    setLocale,
    onChange,
    t,
    hasKey,
    translateEnum,
    formatFallbackName,
    formatError,
    pageMeta,
    fmt,
    applyDom,
    bindSwitcher,
    stripLangParam,
    withLangParam
  };
}));
