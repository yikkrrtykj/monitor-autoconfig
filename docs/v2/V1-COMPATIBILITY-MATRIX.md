# V1 兼容矩阵

证据基线为 [V1 提交](https://github.com/yikkrrtykj/monitor-autoconfig/commit/3ec8ff1d8a50851431ae84414bbbf87c247c13a7)，Tree `a80814c65f9e078888053400fd07ed1da8b7af0f`，[CI 9/9](https://github.com/yikkrrtykj/monitor-autoconfig/actions/runs/45975413107)。源码路径相对 [V1 部署目录](../../librenms+grafana/)。BS 为 `bigscreen/`，API 为 `platform_api/`，测试位于 `tests/`。专项现场范围见[遗留验收](V1-LEGACY-ACCEPTANCE.md)。表中 Issue／PR 编号均为本仓库。

| 功能 | V1 实现、语义与追踪 | V1 测试证据 | V2 处置 |
| --- | --- | --- | --- |
| 01 网络总览 | BS `infra/`、`isp-carousel.js`、API `network_read.py`、`network_ha.py`、`traffic_bc.py` 与 `discover-isp-targets.py`。核心/VIP/物理成员独立，WAN 以 target+ifIndex 绑定，名称仅展示，缺网关保留 inventory；双向 Tunnel/SVI 来源、方向与出口分开，接口证据不证明 SA。#104/#110，PR #130/#155 | `test_isp_discovery.py`、`test_platform_network_ha.py`、`test_platform_traffic_bc.py`、`test_traffic_bc_browser.py`、`chromium_infra_overview.js` | 原生迁移 snapshot/web；WAN 定容、关联探测与 Inspector 增强；V1 已有映射导入保持开启；现场配置后出入方向及 HA 待专项 |
| 02 Ping | BS `ping/`、`metrics/ping-transform.js`、API `custom_ping*.py`；固定点、历史、对比/CSV、探测未知、目标发布、有限并发；IPv4 和 DNS A 代次与历史。#101/#109/#113/#118/#121/#146 | `test_platform_custom_ping.py`、`test_custom_ping_dns.py`、`test_bigscreen_ping_history.js`、`test_bigscreen_ping_monitor.js` | 原生迁移 ingest/prom + web/ping；受控 A→B→A、现场负载和恢复证据待补 |
| 03 延迟与选手 | `generate-player-targets.py`、`rescan-server.py`、BS `players.js`、`evidence/`；有线/无线目标、seat VLAN、ARP/FDB/别名/座位、历史断线与就绪统计。#101/#148/#152 | `test_player_targets.py`、`test_bigscreen_players.js`、`test_bigscreen_evidence_panel.js`、`test_platform_precheck.py` | 原生迁移 workspace/web/latency；选手机位与基础设施健康分开 |
| 04 赛事大屏 | BS `pages.js`、`app.js`、`tournament/tournament-panel.js`；首页赛制，5v5、6 队、64 人二层/233/332，团队机位、趋势与 ISP 分页。#81/#107/#110 | `test_bigscreen_team_layout.js`、`test_bigscreen_tournament_panel.js`、`test_bigscreen_isp_carousel.js` | 原生迁移；保留舞台物理位置，显示模式单独设计，V2 大屏 LIVE、聚焦和不手动分页 |
| 05 无线 | BS `wireless/`、`ap-*.js`，`ap_placement.py`、`ap_reachability.py`、`ap_topology.py`、Unpoller、Collector。#32/#93/#97/#103/#135–#141，PR #157 | `test_ap_ping.py`、`test_ap_reachability.py`、`test_ap_placement.py`、`test_bigscreen_wireless_panel.js` | 退役独立页面、AP 拓扑节点/FDB 定位/四级证据/定位影子；保留采集、Grafana、AP ICMP/告警/纳管、无线选手，见下文 |
| 06 飞书 | `alertmanager-feishu-bridge.py`、`feishu_bridge/`、`feishu-ws-client.py`；App/Webhook、恢复、MAC 去重、退役、巡检、端口/光功率/风暴。#13/#20/#23/#24/#34/#38/#83/#95 | `test_bridge_delivery.py`、`test_bridge_online_identity.py`、`test_bridge_recovery.py`、`test_inspection_pagination.py`、`test_feishu_ws_client.py` | V2.0 notify/incident 对等；V2.1 聚合、静默、本地 Ack、飞书回调独立验收 |
| 07 配置控制台 | BS `config/`、`control/`、`platform.js`；API `config_write.py`、`config_transaction.py`、`apply_runtime.py`、`precheck.py`；校验、导出、应用状态、只读复查、恢复配对文件及定向服务重建。#21/#78/#85/#149/#152，PR #156/#158 | `test_platform_transactions.py`、`test_scoped_apply_recovery.py`、`test_platform_apply_runtime.py`、`test_bigscreen_apply_recovery.js` | 原生迁移；atomic Revision、脱敏 Diff、Pending 和幂等；现网真实故障恢复以隔离证据为限 |
| 08 部署 | `deploy.sh`、`deployment-tasks.sh`、`deploy-check.sh`、`apply-env.sh`、`docker-compose.yml`、`prometheus-gen-config.sh`；安装、配置任务、configured、离线与恢复。#39/#40/#41/#125/#149 | `test_deploy_check.py`、`test_deploy_failure_policy.py`、`test_batch3_deployment_truthfulness.py` | V2.0 deploy/health；保留真就绪与四开关、双架构及归档恢复；#39 非阻塞 |
| 09 安全 | API `auth.py`、`storage.py`、`main.py`，Compose Nginx、BS auth；登录/过期、改密、读模式、静态 ACL、历史数据与保守删除。#13/#25/#26/#81/#85/#121/#138，PR #154 | `test_platform_auth.py`、`test_bigscreen_http_routes.py`、`test_bigscreen_prometheus_proxy.py`、`test_librenms_secret_logging.py`、`test_bridge_pending_delete_safety.py` | V2.0 Workspace RBAC、SSE、服务端只读、凭据和审计；保留 V1 安全红线 |
| 10 骨干拓扑/Inspector | `generate-topology-edges.py`、`lag_ownership.py`、`librenms_client.py`、BS `topology.js`、`charts/{topology-panel,port-panel}.js`、API `network_{inspector,ports,port_history}.py`。LLDP/CDP、聚合、换线、缓存、RRD 回退及 FDB 服务器归属。#27–#33/#50/#75/#103/#131 | `test_fixture_behaviors.py`、`test_topology_{edges,librenms,server_librenms}.py`、`test_platform_network_port_history.py` | V2.0 骨干对等、版本化与稳定布局；V2.1 深度下钻和三层拓扑；AP 图节点和定位正式退役 |
| 11 发现和生命周期 | `discover-switch-targets.py`、`discover-stackwise-targets.py`、Collector 和 Bridge；SNMP 身份、宽限、离线补偿、MAC 代次、retire／dry-run。#13/#83/#95/#131/#133/#150 | `test_switch_discovery.py`、`test_stackwise_discovery.py`、`test_bridge_device_identity.py`、`test_bridge_auto_delete.py` | V2.0 稳定 Device/Port 与自动纳管；V2.1 关联事件；实际 IP 复用和型号负载等待自然证据 |
| 12 事故库 | API `incidents.py`、BS `control/incident-registry.js`；存量事故、限制与审计，旧页 410。#22/#85/#107 | `test_platform_incidents.py`、`test_platform_write_api.py` | V2.0 无损导入，保持超限/损坏失败原子性；V2.1 新事件系统 |
| 13 DHCP | BS `dhcp/`、API `dhcp_{runtime,settings,telnet}.py`、`cisco_dhcp.py`；池/绑定、认证后刷新、有界连接。#85 | `test_platform_dhcp_runtime.py`、`test_platform_dhcp_telnet.py`、`test_bigscreen_dhcp_model.js` | Go 原生迁移（D-F01：Cisco IOS Telnet + Kea），保留工具、权限和失败语义 |
| 14 iPerf3 | BS `iperf.js`、`control/iperf-controller.js`、API `iperf{,_runtime}.py`；出口任务、约束目标、时间预算、停止与历史。#85 | `test_platform_iperf.py`、`test_platform_iperf_runtime.py`、`test_bigscreen_iperf_controller.js` | Go 原生迁移（D-F01）；保留授权与受控任务 |

## HTTP 入口

| 路由 | V1 行为与迁移 |
| --- | --- |
| 页面 | `/`、`/control`、`/infra`、`/ping`、`/dhcp`、`/latency`、`/topology`、`/wireless`、`/match-5v5`、`/tournament-6`、`/tournament-64-2layer`、`/tournament-64-233`、`/tournament-64-332`。V1 尾斜杠保留端口和查询。V2 `/wireless` 退役，替代入口 System Health 与无线诊断外链；保留 `/incident` 及子路径、`/incident.js` 既有 410。 |
| 代理/静态 | `/config.js`、`/topology/{edges.json,ap-attachments.json,isp_targets.json,isp-discovery-state.json}` 公共允许名单，私有状态拒绝；V2 退役 AP 位置静态项；ISP 发现状态保留现有消费语义，通过有界且按访问角色授权的投影交付。Prometheus 仅查询/query_range 读代理，V2 以核心有界查询替代；禁止暴露 admin。Player `/player-targets/status` 和 POST `/player-targets/rescan` 按既有投影/操作迁移。 |
| Platform GET | `/platform-api` 前缀，健康、版本、auth/status；network/{devices,topology,ap-placement,isp,overview,traffic-bc}；network/nodes/{node}/{inspector,ports}、ports/{port}/history；config、config/apply-status、config/download；incidents；network/iperf3/{status,history}；network/dhcp/{settings,bindings}、network/dhcp；network/retire/pending。V2 退役 AP placement，其他按兼容角色迁移。 |
| Platform 写入口 | POST auth/{login,change-password,logout}、config/{validate,save,apply,rollback}、incidents、test-alert、pre-check、network/iperf3[/stop]、network/retire/resolve、network/dhcp/{test,settings}；PATCH incidents/{id}；Custom Ping 的 GET/POST/PATCH/DELETE 位于 ping/targets，状态和历史子路径按目标协议验权、代次隔离。 |
| Bridge/诊断 | Bridge 内部 health、LibreNMS webhook、飞书分发、retire 管理、巡检及卡片回调。Grafana、Loki/rsyslog/promtail、LibreNMS 为独立诊断链；V2.1 接管结构化被动事件前保留可用接收链。 |

## V1 配置导入映射（F-06）

`internal/v1import/mapping.go` 是唯一映射表（`mapping_version` 版本化）。导入计划为 V1 配置中出现的每个路径给出且只给出一个状态，列表项按通用路径合并并计数：

| 状态 | 含义 |
| --- | --- |
| MIGRATED / TRANSFORMED | 已写入 V2 Workspace 设置或设备种子（种子只是弱证据，不建立身份） |
| DEFERRED | 由后续批次（V2.0-B/C/D/E、V2.1）接收；非敏感值原样保存在导入记录的 `deferred_values` |
| RETIRED | Owner 已批准退役 |
| SENSITIVE_EXCLUDED | 凭据或通知标识；值从不进入计划、导入记录或报告，需在 V2 中重新录入 |
| UNSUPPORTED | 不属于 V1 配置合同的键，需人工决定 |
| INVALID | 校验未通过的具体条目，附原因 |

解析器与 V1 `parse_simple_yaml` 保持一致（Python `splitlines` 的全部行分隔符、Unicode 空白与数字、无界整数），由 V1 自身生成的黄金结果校验。V1 `normalize_config` 的旧行为同样体现：缺少 `firewall_management_ranges` 时记录历史回退值；只有旧键 `switches` 时作为舞台交换机。

## 无线退役依赖审计

| 依赖链与源码 | 处置与回归 |
| --- | --- |
| Controller → Unpoller `unifi` Compose profile → Prometheus `unifi` → `grafana-provisioning/dashboard-json/unifi-ap.json` | 完整保留，独立验证 dashboard 的数据源和指标；独立外链不改变页面离线性 |
| Collector `generate-topology-edges.py` AP inventory → 同目录 `ap-ping-targets.json` → `prometheus-gen-config.sh` `infra-ap-ping` file_sd → Blackbox → Ping/AP 异常 | V2 移为独立轻量任务。MAC/IP 冲突拒绝借用、原子发布、过期标记；控制器在线与 ICMP 双态，未发布或查询失败有界降级。AP 与 player 都不在原基础设施统计分母，Bridge 独立处理 |
| Controller/Unpoller → `alertmanager-feishu-bridge.py` + `feishu_bridge/online_identity.py` → AP 自动 SNMP 纳管、部署/离线/恢复与持久去重 | 保持原身份/告警生命周期、配置管理、四开关。任何离线回放使用模拟投递 |
| Collector `collect_librenms_fdb_inventory`、`build_librenms_fdb_candidates`、共享 SNMP `lookup_fdb_ifindex`（服务器挂接与 AP 路径共用；`lookup_fdb_ifindex_result` 仅 AP 路径）及 `aps or (servers and server_source != "direct-snmp")` 共享清单门控，ARP/FDB 服务器端口与 BS `topology.js`/`app.js` 的 `source === "fdb"` 服务器挂接边，`generate-player-targets.py` BRIDGE/Q-BRIDGE 扫描；`discover-switch-targets.py` 仅为交换机准入依赖、不读 FDB。保留 `TOPOLOGY_LIBRENMS_FDB_MAX_AGE_SECONDS`、`PLAYER_REFRESH_FDB*`，仅随 AP 定位退役 `TOPOLOGY_AP_FDB_*`、`TOPOLOGY_AP_SHADOW_*` 与 AP 可达影子开关 | 仅移除 AP 端口推断专用调用者，保留共享基础解析、服务器持久位置、交换机识别和无线 seat 发现。交换机准入依赖 SNMP 身份，骨干消费者还需邻居、端口和必要 FDB，不把这些链写成单一 AP 注册步骤 |
| AP 公共 attachment、私有 placement/reachability shadow、BS Wireless、Topology AP 模型 | Owner 批准退役整套定位展示及影子。独立 AP ICMP 是保留链，旧深链接应具明确退役响应；保留历史时序/告警数据。现有定位走有界 GET，资源收益需实测 |

六条强制业务规则由 [Roadmap](MASTER-ROADMAP.md) 统一定义。

## B2 基础设施监控对照（V1 → V2）

B2 只新增 V2 代码，不修改 V1 运行时；V2 读取的 job、标签位置与 V1 相同（见 [采集源映射](COLLECTION-SOURCE-MATRIX.md)）。V2 尚未承接 V1 页面，V1 继续是生产口径；以下差异在 V2 视图中标注，不回写 V1。

| 功能 | V1 行为 | V2（B2）行为 | 关系 | 证据 |
| --- | --- | --- | --- | --- |
| ISP 发现判定 | `discover-isp-targets.py`：WAN 过滤、默认路由、公网地址、子网首主机网关 | 同一判定，另给证据枚举与网关来源 | 一致（V1 golden 对拍） | `gen_b2_isp_golden.py --check`、`wan_discovery_test.go` |
| 手工 ISP 元数据冲突 | 冲突时跳过覆盖并告警 | 同样跳过，线路保留原生身份并给冲突原因 | 一致 | ISP golden |
| WAN 速率 | `rate(ifHC*[1m])*8`，按 target + ifIndex；Prometheus 在窗口边界外推 | 同窗口同单位，用窗口内首末真实样本的差除以真实时间差，不外推；当前值在刷新时刻计算 | **不完全相同**：均匀抓取时数值相同（10 s 抓取、50 Mbit/s：两者都是 5e7）；断续、reset 处不同（见下几行）。外推本身随 Prometheus 版本变化：同一 reset 窗口 10:55:30 下 2.53.1 得 2.5e7、3.5.0 得 2.4e7，V2 为空 | 真实 Prometheus 2.53.1 / 3.5.0 测试的 V1-vs-V2 表；`TestRatesUseRealSampleTimes` |
| WAN reset / 断续 | `rate()` 自动修复 reset | 窗口内有下降、断续、无效值、重复样本或不可归属样本即不给速率；真实 0 保留 | **更严格** | `wan_traffic_test.go`、fixture `ifIndex 2` |
| WAN 重启后计数器更高 | `rate()` 视为增长：fixture `192.0.2.7` 在 10:57:30 得 1.32e11（2.53.1）/ 1.59e11（3.5.0）bit/s 尖峰 | `sysUpTime` 推出的新启动时刻断开序列，该点为空，之后 2e7 | **更严格** | 真实 Prometheus 测试 `reboot_higher` |
| WAN 归属 | 按 Prometheus 标签（地址 + ifIndex）直接取，不区分 Workspace 或设备更替 | 每条样本经 B0 的设备 / 端口 / ifIndex 窗口归属；另一 Workspace 同时持有的地址两边都不归属 | **更严格** | `binding_store_test.go`、真实 Prometheus fixture `192.0.2.8`（隔离违规 0） |
| WAN 缺样 | 曲线断开 | 不补 0，趋势点为空，当前值过期为 Stale | 一致（显式状态） | fixture `ifIndex 4` |
| WAN 容量 | `isp-bandwidth-resolver.py`：单一值或 `名称:下/上`，取两方向较大值；`*` 通配作为默认 | 按方向分别保存；`*` 通配标为 untrusted，不用于利用率；缺一方向不显示总利用率，绝不默认 1 Gbps | **更严格** | `isp_inventory_test.go` |
| HA 成员 WAN | 按目标展示 | 恰好一条逻辑线路使用该 WAN IP 时，成员视图去重且不计入总和；多条逻辑线路共用 WAN IP 为 `ambiguous`，总和标不完整 | **更严格** | fixture `192.0.2.11 ifIndex 5`、`TestInventoryDuplicateWANIPOnTwoLogicalTargets` |
| HA 角色 | `network_ha.py` 读 sysHAStatus | 同源，180 s 新鲜度；Ping 不推断角色 | 一致 | `ha_test.go` |
| Remote OB / 业务 VLAN | `traffic_bc.py`：40 s / 95 s 陈旧，不用 rate() 修复 | 同 job、同标签、同陈旧阈值；ifIndex 改变只取最新 | 一致；ifIndex 变更 **更严格** | `bc_test.go`、fixture OB 10:57 重建 |
| 网关 ICMP | `bigscreen/ping/model.js`：fresh = max(10, 3×间隔)；最新 probe 为 0 即 DOWN；丢包 ≥ 阈值或最新 RTT ≥ 阈值为 DEGRADED；覆盖率 0.8、RTT 样本 30；丢包为空时不判降级 | 同样的新鲜度、覆盖率、样本数与阈值（阈值来自配置，不假定）；可达性与质量分开；丢包为空时质量为 Unknown（不是正常） | 一致；丢包为空 **差异（更保守）** | `gateway_test.go`、`TestGatewayCounterexamples` |
| 资源 | Cisco CPU/内存、uptime | 同源；非 Cisco 为 Unsupported | 一致（范围受限） | `resource_test.go` |
| AP 目标发布 | Collector 原子写 `ap-ping-targets.json` | 受控目录内每 Workspace 一个文件；控制器 / 站点 / AP 网段限定；代际、去重；读取失败保留上一组，1 h 过期；大幅下降需两次相同集合确认；重启恢复为 stale | **更严格**；不得写 V1 文件或目录 | `wireless_test.go`、`TestTargetDirRejectsV1Overlap` |
| LibreNMS 驱动的发现 | V1 依赖 LibreNMS | 未迁移 | 差异（B3 之后评估） | — |
| 仅有名称的手工线路 | 显示名称 | `manual_unbound`，无流量归属 | **更严格** | `isp_inventory_test.go` |

## B3 监控域对照（V1 → V2）

B3 只新增 V2 代码，不修改 V1 运行时与双语补丁；V1 继续是生产口径。B3 运行时默认关闭（`monitor_enabled=false`），V2 自定义 Ping 目标文件默认不写（`publish=false`，V1 在切换前拥有 `custom-ping`）。

| 功能 | V1 行为 | V2（B3）行为 | 关系 | 证据 |
| --- | --- | --- | --- | --- |
| Ping 分组与排序 | `bigscreen/ping/model.js` jobOrder，custom-ping 最后；各 job 地址标签不同（player-ping 用 `instance`，custom-ping 用 `target_ip` + `instance=custom_id`） | 同 job、同顺序、同标签位置；ICMP 判定复用 B2 网关计算（最新抓取决定可达、抓取失败为 Unknown 而非丢包、丢包需 80 % 覆盖、均值/标准差需 30 个 RTT） | 一致；抓取失败 **更保守** | `internal/ping` 测试、真实 Prometheus 2.53.1 / 3.5.0（`B3 real Prometheus ping violations: 0`） |
| 基础设施分母 | AP 与 player 不计入基础设施统计（铁律 1/2） | 同 | 一致 | `compute_test.go`、`runtime_test.go` |
| 质量阈值 | `.env` 5 % / 50 ms；越界回退默认 | 未配置为 Unknown；越界值拒绝（不静默回退） | **更严格** | `runtime_test.go` |
| 自定义 Ping 存储 | `custom_ping_store`：最多 300 个、启用 100 个、私有网段 16、保留 7 d、分段 100 000、保留地址与重复地址拒绝 | 同界限与错误码；写入经授权守卫与审计、乐观修订号 | 一致；修订号 **更严格** | `custom_test.go`、`TestB3PingAndPlayersRoutes` |
| 自定义 Ping DNS | `custom_ping_dns.py`：仅 A 记录、不用缓存、最多 64 个应答、私有网段策略、成功刷新 max(30, min(300, ttl×0.8))、失败退避 30/60/120/300 s、票据摘要围栏 | 同规则；NXDOMAIN 与解析器错误分开；每次解析结果是新代次（generation），旧代次的应答不覆盖新状态 | 一致；代次 **更严格** | `dns_test.go`（回环 UDP DNS 服务器） |
| Ping 历史 | `model.js`：最多对比 4 个、原始 ≤ 1 h、最长 7 d、240 个桶 | 同界限；预设 5m–24h；原始模式给 P50/P95，聚合模式不给百分位（`unavailable`）；代次切换处分段，不继承旧代次失败；CSV 公式单元格中和 | 一致；分段 **更严格** | `history_test.go`、真实 Prometheus 测试 |
| Ping 历史边界 | — | Prometheus 2.x `*_over_time` 在桶边界两侧各算一次（3.x 左开），聚合计数在 2.x 可略高；第一个不完整的聚合桶省略 | 已知差异（标注） | 真实 Prometheus 2.53.1 / 3.5.0 对照 |
| 选手布局 | `pages.js` 五种布局与 team_order 置换规则 | 同五种布局与置换规则 | 一致（V1 golden 对拍） | `fixtures/v2/b3-players/layout-golden.json`（CI 重新生成比对） |
| 6 队布局（“6v6”） | V1 没有 `6v6` 布局；最接近的是 `tournament-6`（`bigscreen/pages.js:27`：6 队、每队 4 人、两排 3+3） | 保留同 ID 与两排 3+3 排布；按 Owner 确认改为 **6 队 × 3 人**（三人小队赛事）；Go `internal/players/layout.go` 与前端 `web/src/live/layouts.ts` 一致（D-F04） | 已知差异（Owner 决策） | `layout_test.go`（`v2TeamSize`）、E2E 布局截图 |
| 选手静态目标 | `parse_static_player_targets` / `dedupe_player_targets` | 同解析与去重语义 | 一致（V1 golden 对拍，8 例） | `fixtures/v2/b3-players/static-golden.json` |
| 选手发现 | `generate-player-targets.py`：舞台交换机端口描述（ifAlias）`team X-Y` 定座位，网关 ARP（IP→MAC）+ BRIDGE/Q-BRIDGE FDB（MAC→端口）关联，链路 down 的座位端口跳过（`require_link_up`） | 同一条链（B3-R04）：ifAlias 用 V1 `TEAM_RE` 解析（golden 对拍，另拒绝队号 > 999、座位 > 99），SNMP ARP + FDB 关联，链路 down 跳过并计数；静态目标仍可用且优先，ifAlias 端口不覆盖配置端口。采集运行时启用时 `discovery=arp_fdb`、`arp_source=true`，否则退回 `static_only` | 一致；ARP 新鲜度（默认 5 min）与 ARP/FDB 时间差（≤ 2 min）**更严格** | `seat_alias_golden_test.go`、`dynamic_golden_test.go`、`seats_test.go` |
| 座位位置 | FDB 命中即显示端口 | 只有 Confirmed 的边缘端口可确认位置；共享/LAG/上联口为 suspected；同一 MAC 在另一边缘口确认为 conflict；VLAN 范围外、陈旧、身份变化为 unknown/historical | **更严格** | `fdb_evidence_test.go`、`seats_test.go` |
| 赛事大屏投影 | 大屏读取选手状态 | Kiosk 只能读 `projections/tournament`（无地址、无 MAC） | **更严格** | `TestB3LiveSnapshotAndSSE` |
| 大屏 WAN 面板 | 大屏读取线路速率与趋势 | Kiosk 与登录大屏都读 `event_wan` 投影：当前逻辑线路的名称、角色、RX/TX、状态、15 分钟趋势；无线路键、地址、设备、端口、容量；未绑定线路只显示名称与 unknown（D-F01） | 一致；字段 **更严格** | `TestKioskWANProjection`、`TestB3LiveSnapshotAndSSE`、E2E Kiosk |
| WAN 历史流量 | Infra 历史面板：RX/TX 多线路对比、预设与自定义范围 | `GET /infra/wan/history`：≤ 4 条线路、预设 5m–24h 或 7 d 内自定义、≤ 240 点；每点只取同一线路代次（设备 + 端口）且无重叠段；计数器复位、不连续、缺样本、未归属都是断点（null），不插值、不当 0（D-F01） | 一致；复位处 **更严格**（V1 `rate()` 在复位点给出假值） | `wan_history_test.go`、`TestRealPrometheusWANHistory`（2.53.1 / 3.5.0）、`TestD1WANHistoryRoute` |
| Ping CSV 导出 | 对比面板导出 CSV | 对比面板「导出 CSV」：同一历史查询参数，`metrics.read`，公式单元格中和（D-F01） | 一致 | `b3_remediation_test.go`、E2E Ping |
| DHCP 地址池 | `/dhcp`：Cisco IOS Telnet 池/绑定/冲突、认证后刷新 | Go 原生：Cisco IOS（Telnet）与 Kea Control Agent；GET 读服务端缓存（每 30 s 最多一次设备会话），刷新/租约/登录测试需 `diagnostics.run`；输出与时长有界；未配置显示「未配置」，不显示模拟值（D-F01） | 一致；权限与上限 **更严格** | `internal/dhcp` 测试、`TestD1Diagnostics` |
| iPerf3 | 出口任务、约束目标、时间预算、停止与历史 | Go 原生：仅 Admin/Operator、服务器白名单（自定义与内网目标需显式允许）、参数白名单直接 argv（无 shell）、全实例单任务、总时长上限、可停止、审计、Workspace 隔离；从不自动运行（D-F01） | 一致；隔离 **更严格** | `internal/iperf` 测试、`TestD1Diagnostics` |
| 骨干拓扑 | Collector `generate-topology-edges.py` 每次全量生成 | 来自 B0/B1 已确认的链路与证据；排除 AP 与 retired 设备；变更日志 + 检查点（摘要校验）可回放任意时刻；Inspector 按节点 | **更严格**；AP 拓扑退役 | `topology_test.go`、`TestB3TopologyRoutes` |
| 实时更新 | 页面轮询 | 统一不可变快照 + SSE（单调 ID、`Last-Event-ID` 有界重放，超出则 resync；URL 不带令牌） | 新能力 | `live_test.go`、`sse_test.go` |
| AP 自动目标发布 | Collector 写 `ap-ping-targets.json` | 继续关闭；统一快照与选手模块不发布 AP 目标（`ap_target_publication_v2=false`） | 维持关闭 | System Health 能力项 |

## V2.0-E 终态账本

本节是 V2.0-E（[#182](https://github.com/yikkrrtykj/monitor-autoconfig/issues/182)）结束时的对照状态。“隔离验证”指本地与 CI 的合成 / 真实组件测试，不是现场证据；现场对等、72 小时影子运行与 Owner 验收均为 **PENDING**，生产保持 **PRODUCTION HOLD**。

| 功能 | V2.0 终态 | 隔离验证证据 | 现场 |
| --- | --- | --- | --- |
| 01 网络总览 | 已迁移：WAN/HA/Tunnel/SVI/Gateway 与 Infra 视图 | `internal/infra` 全部测试（真实 Prometheus 2.53.1 / 3.5.0）、E2E `d-views.spec.ts` | PENDING（#104、D1–D5） |
| 02 Ping | 已迁移：固定点、历史、对比 / CSV、DNS 代次 | `internal/ping`（含真实 Prometheus）、E2E `d-views.spec.ts` | PENDING |
| 03 延迟与选手 | 已迁移；V2 采样 profile（选手 2 s、计算 1 s、Live 500 ms）切换后显式应用，V1 默认 5 s 不变 | `internal/players`、`TestDeployLifecycle`（`scrape-profile.sh`） | PENDING |
| 04 赛事大屏 | 已迁移（Kiosk 双语、物理舞台顺序） | `TestPreflightStageLayoutAndTeamOrder`、E2E `readiness-stages.spec.ts` | PENDING |
| 05 无线 | 保留采集、AP ICMP、告警、无线选手；独立页面 / AP 拓扑节点 / FDB 定位退役；AP 自动目标发布保持关闭 | `TestVerdictAPsOutsideInfraDenominator`、`internal/infra/wireless_test.go` | PENDING |
| 06 飞书 | 已迁移（E3）：四类告警、持续 / 恢复、去重、退避重试、审计测试；影子模式只记录 | `internal/notify`、E2E `alerts.spec.ts` | PENDING；未向任何真实飞书群发送 |
| 07 配置控制台 | 已迁移（C）：草稿、Diff、预检、Apply、恢复 | `internal/wsconfig`、E2E `cr05.spec.ts` | PENDING |
| 08 部署 | 已迁移（E1/E2/E7）：离线包、安装、升级、分级回滚、安全卸载 | `deploy/v2/deploy_test.go`、CI 双架构离线包步骤 | PENDING（未部署） |
| 09 安全 | 已迁移：RBAC、服务端只读大屏、凭据剥离、审计 | `internal/auth`、`internal/httpapi` | PENDING（人工安全签署） |
| 10 骨干拓扑 / Inspector | 已迁移（骨干）；深度下钻与三层拓扑为 V2.1 | `internal/topology`（含 `inspector.go`） | PENDING |
| 11 发现和生命周期 | 已迁移：稳定 Device/Port、自动纳管、Workspace 生命周期与归档（E4），从不自动删除历史 | `internal/workspace`、`internal/archive` | PENDING |
| 12 事故库 | 已迁移（E6）：只读导入、整体校验、版本化幂等，不混入 V2 告警；新事件系统为 V2.1 | `TestImportIncidentsIdempotentVersioned`、`TestImportIncidentsRejectsInvalidStore` | PENDING |
| 13 DHCP | 已迁移（D-F01） | `internal/dhcp`、E2E `dhcp-ssh.spec.ts` | PENDING |
| 14 iPerf3 | 已迁移（D-F01） | `internal/iperf` | PENDING |
| Grafana | 只读外链（E5）：只接受 `enabled` 与 `url`，带凭据预检失败；不替代 V2 界面，不嵌入 | `TestE5ExternalLinks` | PENDING |

### 六条业务铁律（[路线图 5.2](MASTER-ROADMAP.md)）

| 铁律 | 代码位置 | 测试证据 | 状态 |
| --- | --- | --- | --- |
| 1 选手 Ping 不计入基础设施健康 | `internal/snapshot`、`internal/notify`（分类独立） | `TestStepCategoryIsolation`、`TestB3R2PlayersFromExpiredPingNotHealthy` | 隔离验证通过 |
| 2 AP 控制器在线与 ICMP 独立，AP 不改基础设施分母 | `internal/infra/projection.go`、`internal/notify` | `TestVerdictAPsOutsideInfraDenominator`、`TestAllUpIsNormalAndAPsArentInfra`、`TestStepCategoryIsolation` | 隔离验证通过 |
| 3 按批准退役，共享 FDB 与无线采集保留 | `internal/v1import/convert.go`（`retired`）、`internal/infra` | `TestImportKeepsConfiguredModulesAndReportsEverything`、`TestCloseout2WirelessLifecycleAndLabelGate` | 隔离验证通过 |
| 4 WAN / HA 成员流量不重复汇总；Tunnel 流量不证明 SA | `internal/infra` | `TestWANNoDoubleCountAndUtilization`、`TestInventoryHADedupAndCounting`、`TestBCNormalAndFiveFactsStayApart` | 隔离验证通过 |
| 5 Unknown / Stale 不计为正常 | `internal/snapshot`、`internal/notify` | `TestNoDataIsUnknownNotNormal`、`TestStaleAndFailedSourcesDegradeToUnknown`、`TestStepUnknownNeverRecoversOrFires`、`TestStepWithdrawIsNotRecovery` | 隔离验证通过 |
| 6 历史安全、DNS 代次、定向恢复、物理舞台顺序 | `internal/ping`、`internal/wsconfig`、`internal/archive` | `TestDNSGenerationsFenceAndHistory`、`TestDefiniteFailureRecoversAffectedModulesAsNewRevision`、`TestPreflightStageLayoutAndTeamOrder`、`TestRestoreDrillAndEligibility` | 隔离验证通过 |
