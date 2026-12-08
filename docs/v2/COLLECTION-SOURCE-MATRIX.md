# V1 → V2 采集源映射矩阵（B1-1）

依据：V1 源码（[V1 部署目录](../../librenms+grafana/)，下文路径相对该目录）在 main `c33d491` 的实际内容。只记录源码中能核查的事实；现场配置、真实标签值与设备实际 MIB 支持凡未见证据的，一律记为**待证**，不据路线图推测。

状态列含义：

* **B1 实现**：本批次已有 V2 适配器，并有测试或隔离真实组件证据（见“证据”列）。
* **B1 映射**：B1 已确定 V2 适配器的输入合同（job、标签、单位、语义），业务计算属 B2/B3。
* **B2 实现**：WAN（`firewall-snmp`）、HA（`infra-fw-ha-snmp`）、Remote OB / 业务 VLAN（`traffic_bc.py` 同口径）、网关 ICMP、Cisco 资源与无线（`unifi` `unpoller_device_info`、`infra-ap-ping`）已由 `internal/infra` 只读实现，规则见 [采集合同 B2 节](COLLECTION-CONTRACT.md)。下表“状态”列保留 B1 时的映射记录；无线 Unpoller 标签仍只有合成 fixture（`fixture_only_unverified`），待现场样本。
* **待证**：缺少现场配置、真实标签或设备能力证据。

## 1. Prometheus 抓取（`prometheus-gen-config.sh`，镜像 `prom/prometheus:v2.53.1`）

全局 `scrape_interval` 默认 10 s（`PROMETHEUS_SCRAPE_INTERVAL`），保留 15 天。所有 ICMP job 走 Blackbox（`module: [icmp]`），所有 SNMP job 走 SNMP Exporter（`auth: [${SNMP_AUTH}]`）。

**标签合同（关键）**：除下表注明者外，V1 的 relabel 把 `instance` 改写为**显示名**（`display_name`，无显示名时为地址），真实地址放在 `target_ip`。因此 V2 适配器按 job 选择可信地址标签，不能统一用 `instance`。

| job | 组件 / 模块 | 周期（默认） | 目标来源 | 地址标签 | 指标与类型 | V2 适配器 | 状态 |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `infra-isp-ping` | Blackbox icmp | 1 s（`ISP_PING_SCRAPE_INTERVAL`） | `ISP_PING` + `isp_targets.json`（file_sd，ISP 发现） | `target_ip` | `probe_success` gauge 0/1，`probe_duration_seconds`，`probe_icmp_duration_seconds{phase}` | ICMP 模板族（job 已列入 ICMP 白名单） | B1 映射；ISP 模板与业务 B2 |
| `infra-core-ping` | Blackbox icmp | 2 s（`INFRA_PING_SCRAPE_INTERVAL`） | `CORE_SWITCH_PING` | `target_ip` | 同上 | `icmp_core` | B1 实现（隔离 Blackbox，`TestRealBlackbox`） |
| `infra-dist-ping` | Blackbox icmp | 2 s | `DIST_SWITCH_PING` + `switch_targets.json` | `target_ip` | 同上 | `icmp_dist` | B1 实现（模板单测） |
| `infra-fw-ping` | Blackbox icmp | 2 s | `FIREWALL_PING`（VIP） | `target_ip` | 同上 | `icmp_fw` | B1 实现（隔离 Blackbox；真实丢包仅 CI runner 可验证） |
| `infra-fw-unit-ping` | Blackbox icmp | 2 s | `FIREWALL_UNIT_SNMP_TARGETS`（物理单元） | `target_ip` | 同上 | `icmp_fw_unit`（HA 单元归属 B2） | B1 实现（模板单测） |
| `infra-srv-ping` | Blackbox icmp | 2 s | `SERVER_PING` | `target_ip` | 同上 | `icmp_srv` | B1 实现（隔离 Blackbox：Exporter 不可达 = Unknown） |
| `infra-ap-ping` | Blackbox icmp | 5 s | `ap-ping-targets.json`（Collector 原子发布） | `target_ip` | 同上 | AP ICMP 独立任务（B2 无线） | B1 映射 |
| `infra-switch-snmp` | SNMP Exporter `system_uptime`（GET sysUpTime、sysName） | 600 s | 核心 + 分布 + `switch_targets.json` | `target_ip` | `sysUpTime` gauge（百分之一秒，TimeTicks 32 位），`sysName` info | `switch_uptime_raw`（原始值，不换算） | B1 实现（模板单测；真实标签待证） |
| `infra-fw-snmp` / `infra-fw-unit-snmp` | `system_uptime` | 600 s | 防火墙 VIP / 单元 | `target_ip` | 同上 | 防火墙 uptime 模板（VIP 与单元区分） | B1 映射；模板 B2 |
| `infra-fw-ha-snmp` | `hillstone_ha`（GET 1.3.6.1.4.1.28557.2.2.1.8.0） | 60 s | 防火墙物理单元 | `target_ip` | `sysHAStatus` gauge（0 none…4 master，6 AA） | HA 状态模板 | B1 映射；模板与 HA 判定 B2 |
| `infra-switch-ifmib` | `if_mib, if_stack` | 30 s | `INTERCONNECT_SNMP_TARGETS`（默认核心） | `target_ip` | IF-MIB 计数器（`ifHCInOctets` 等 counter）、`ifOperStatus`、`ifStackStatus`、`pagpGroupIfIndex`、`dot3adAgg*` | `switch_port_traffic`（2 m rate + 原始计数器） | B1 实现（模板单测）；B/C 流量 B2 |
| `infra-switch-stackwise` | `cisco_stackwise` | 60 s | 仅 `stackwise_targets.json`（成员数 > 1 的已确认堆叠） | `target_ip` | `cswSwitchNumCurrent`、`cswSwitchRole`、`cswSwitchState`（索引 entPhysicalIndex）、`cswRingRedundant` | 专项 SNMP `stackwise` 证据 | B1 实现（专项采集）；现场能力待证 |
| `infra-switch-resources` | `cisco_resources` | 120 s | 核心 + 分布 + 发现 | `target_ip` | `cpmCPUTotal5min(Rev)`、`ciscoMemoryPool{Used,Free}` gauge | B2 资源模板 | B1 映射 |
| `firewall-snmp` | `if_mib` | 全局 10 s | `FIREWALL_SNMP_TARGETS` | **`instance`（= 地址，无 `target_ip`）** | IF-MIB 计数器 | `firewall_interface_traffic`（instance + ifIndex，1 m rate） | B1 实现（模板单测）；WAN 定容 B2 |
| `player-ping` | Blackbox icmp | V1 默认 5 s / V2 部署默认 2 s（`PLAYER_PING_SCRAPE_INTERVAL`，V2 通过 `deploy/v2/prometheus/v2-scrape.env.example` 覆盖） | `player_targets.json`（选手目标生成） | **`instance`（= 地址）**，另 `ip_last`、file_sd 标签 `team`/`seat`/`network`/`switch` | `probe_success` 等 | 选手模板 | B1 映射（B3 / V1 隔离） |
| `custom-ping` | Blackbox icmp | 2 s，超时 2 s | `custom_targets.json`（Platform 原子发布） | **`target_ip`**；`instance` = `custom_id` | `up`、`probe_success`、`probe_icmp_duration_seconds` | Ping 模板 | B1 映射（B3） |
| `unifi` | Unpoller `v2.15.3` | 5 s（`UNIFI_SCRAPE_INTERVAL`） | 控制器 | 控制器名、AP 名/MAC（非设备绑定） | `unifi_device_*` 等 | 无线适配 | 待证（真实标签需现场样本）；B2 |
| `blackbox-exporter` / `prometheus` | 自监控 | 全局 | 固定 | — | `up` 等 | System Health 外部组件 | B1 映射 |

SNMP Exporter（`prom/snmp-exporter:v0.26.0`）：`snmp.yml` 只定义 `if_mib`（ifTable、ifXTable，`max_repetitions` 25，`retries` 0，`timeout` 2 s）；`system_uptime`、`hillstone_ha`、`if_stack`、`cisco_stackwise`、`cisco_resources` 由 `docker-compose.yml` 在容器启动时写出。认证为 **SNMP v2c community**（`SNMP_COMMUNITY`），源码中没有 SNMPv3 的使用证据。

Blackbox（`prom/blackbox-exporter:v0.25.0`）：模块只有 `icmp`（`BLACKBOX_ICMP_TIMEOUT` 默认 1 s，ip4）与 `http_2xx`（未被任何 job 使用）。**没有 DNS 探测模块**：V1 的 “DNS” 指 Platform 按 A 记录解析域名后，以 ICMP 探测解析结果（见第 3 节）。

## 2. 专项 SNMP（Collector 与发现脚本，net-snmp 命令行 v2c）

共同点：`snmpwalk`/`snmpget` 子进程，`-v2c`，默认超时 2 s、重试 0（`TOPOLOGY_SNMP_TIMEOUT`/`_RETRIES`），每次请求后间隔 500 ms（`TOPOLOGY_SNMP_DELAY_MS`），并发 1（`TOPOLOGY_POLL_WORKERS`，上限 32）。失败返回空输出，错误只记类型。

| V1 源码 | 用途 | OID / MIB | 周期 | V2 适配器 | 状态 |
| --- | --- | --- | --- | --- | --- |
| `discover-switch-targets.py` | 交换机准入：身份与分类 | sysDescr、sysObjectID、sysName、sysServices（GET） | 发现循环；保留期 24 h | `snmp` 身份采集（`system`） | B1 实现 |
| `discover-stackwise-targets.py` | 确认多成员堆叠 | `cswSwitchNumCurrent` walk，超时 1 s，重试 0 | 10 分钟发现循环 | `snmp` `stackwise` | B1 实现；现场能力待证 |
| `generate-topology-edges.py` | 骨干邻居 | LLDP：lldpLocPortDesc、lldpRemSysName、lldpRemPortId、lldpRemPortDesc；CDP：cdpCacheAddress、DeviceId、DevicePort；ifName、ifOperStatus、sysName | Collector 循环 | `snmp` `lldp` / `cdp` → 邻居证据 | B1 实现 |
| 同上 | LAG 归属（`lag_ownership.py`） | ifStackStatus、pagpGroupIfIndex、dot3adAggPortAttachedAggID、dot3adAgg(Port)ActorAdminKey | 同上 | `snmp` `ifmib` LAG 关系 → `Interface.LagParent` | B1 实现 |
| 同上 | 服务器挂接（共享 FDB） | ipNetToMediaPhysAddress（网关 ARP）、dot1qTpFdbPort、dot1dTpFdbPort、dot1dBasePortIfIndex | 同上；LibreNMS FDB 最大陈旧 900 s | `snmp` `fdb` → 有界 FDB 缓存 | B1 实现（底座）；服务器挂接 B3 |
| `generate-player-targets.py` | 选手机位 | ifAlias、ifOperStatus、ipNetToMedia(IfIndex/NetAddress/PhysAddress)、BRIDGE/Q-BRIDGE FDB、dot1qVlanFdbId | 全量扫描 21600 s；FDB 刷新（`PLAYER_REFRESH_FDB*`） | FDB 缓存 + B3 选手投影 | B1 映射 |
| `discover-isp-targets.py` | ISP 网关发现 | ifDescr、ifName、ifAlias、ipAdEntIfIndex/NetMask、ipCidrRoute 默认路由下一跳/ifIndex、ipRoute 回退 | 发现循环 | B2 WAN 发现 | B1 映射 |
| `generate-topology-edges.py` AP 路径 | AP 定位 | FDB 查找 AP | — | 不迁移（Owner 已批准退役 AP 定位与影子） | 退役 |

V1 **没有**读取 ENTITY-MIB。Stack 只来自 CISCO-STACKWISE-MIB；成员序列号、模块序列号、接口所属部件在 V1 中没有证据来源。B1 实现 ENTITY-MIB 读取接口，但所有型号的能力保持 **Unknown**（见设备能力矩阵）。

## 3. 其他数据源

| V1 源码 | 来源 | 语义 | V2 处置 | 状态 |
| --- | --- | --- | --- | --- |
| `platform_api/custom_ping_dns.py` | dnspython A 记录（不用缓存，最多 64 个应答，私有网段策略，并发 8） | 解析结果按代次发布为 ICMP 目标；NXDOMAIN 与解析器错误分开 | B3 Ping/DNS | B1 映射 |
| `platform_api/network_ha.py` | `sysHAStatus{job="infra-fw-ha-snmp",target_ip=~…}` | 单元 HA 角色 | B2 HA | B1 映射 |
| `platform_api/traffic_bc.py` | remote_ob：`firewall-snmp` + `instance`，最大陈旧 40 s；business_vlan：`infra-switch-ifmib` + `target_ip`，95 s | 原始计数器 query_range，**不使用 rate() 的 reset 自愈** | B2 B/C 流量，消费 `counter` 包的显式 reset/回绕/重启判定 | B1 实现（计数器语义）；业务 B2 |
| `bigscreen/api.js` WAN | `rate(ifHC*{job="firewall-snmp",instance,ifIndex}[1m])*8` | WAN 速率按目标 + ifIndex | B2 WAN | B1 映射 |
| `platform_api/network_ports.py` | `rate(…[5m])*8` | 端口面板 | `interface_traffic` | B0 已实现 |
| `librenms_client.py` | LibreNMS API（devices、ports、ip、fdb、vlans） | 可选资产与 FDB；陈旧上限 600 s / 8 h / 900 s | 按兼容矩阵逐步解绑；B1 不调用 | B1 映射 |
| Unpoller → `alertmanager-feishu-bridge.py` | `unifi_*` | AP 在线身份、纳管 | B2 无线 | 待证 |

## 4. 身份、时间与缺样语义（V1 事实 → V2 规则）

| 方面 | V1 实际 | V2 规则 |
| --- | --- | --- |
| 设备身份 | 显示名来自配置或 sysName；地址为键 | 只经 B0 Observation Intake 与身份确认；名称不建立身份 |
| 时间 | Prometheus 抓取时刻；Collector 以运行时刻写文件 | `observed_at` 为该次采集完成时刻；`received_at` 由 Intake 写入；查询求值时刻与样本时刻分开（B0） |
| 重启 | 未建模（sysUpTime 只展示） | sysUpTime 回退区分重启、32 位回绕与无法判断（`snmp` epoch 判定，见采集合同） |
| 缺样 | 子进程失败返回空 | 超时、部分 walk、空表、不支持、解析错误分别表示；超时或部分 walk 从不表示端口消失 |
| 计数器 | Prometheus rate；B/C 原始计数器 | `counter` 包显式区分正常、reset、回绕（仅 32 位）与重启，缺样不补 0 |

## 5. 待证清单（现场证据缺口）

* 各现场 `display_name`、`target_ip`、`job` 的真实取值（含发现文件 file_sd 的实际内容）。
* 各型号对 LLDP/CDP/Q-BRIDGE/ENTITY/StackWise 的实际支持、行数与响应时间；GETBULK 的实际负载。
* SNMPv3：V1 无证据，B1 不启用。
* Unpoller 指标与 AP 身份的真实标签。
* Hillstone 固件的 HA 状态枚举实际取值。

## 6. 设备 / MIB 能力矩阵

B1 的 SNMP 采集按能力分节（`system`、`ifmib`、`lag`、`entity`、`stackwise`、`lldp`、`cdp`、`fdb`），每节独立给出 complete / empty / unsupported / truncated / timeout / error / parse_error。下表只记录**已有证据**；没有现场证据的一律 Unknown，不由型号名推断。

| 设备 / 来源 | system | ifmib | lag | entity | stackwise | lldp | cdp | fdb | 证据 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 合成 Cisco 堆叠（`fixtures/v2/b1-snmp/synthetic-cisco-stack`） | 支持 | 支持 | 支持 | 支持 | 支持 | 支持 | 支持 | 支持 | snmpsim 1.1.7 与进程内代理逐项一致（`TestRealSNMPSim`） |
| 合成 Cisco 接入（`synthetic-cisco-access`） | 支持 | 支持 | 支持 | 支持 | 无（unsupported） | 支持 | 支持 | 支持 | 同上 |
| 合成 Hillstone（`synthetic-hillstone`） | 支持 | 支持 | — | — | 无 | 无 | 无 | — | 同上 |
| net-snmp snmpd（Linux 主机 MIB） | 支持 | 支持 | — | — | unsupported | unsupported | unsupported | — | `TestRealSnmpd` |
| V1 去标识 Cisco 2960X / 3850 / C1000 walk | 无样本 | 部分列 | 2960X：PAgP / LACP 父口可解析（ifType 为测试补充） | 无样本 | 无样本 | 仅 3850 有片段 | 仅 3850 有片段 | 仅 3850 有片段 | V1 `tests/fixtures/snmp` 文本 walk；只证明字段形状，不证明设备能力 |
| 任何真实现场型号 | Unknown | Unknown | Unknown | Unknown | Unknown | Unknown | Unknown | Unknown | 待证（D1 现场证据） |

SNMPv3：UNVERIFIED，B1 配置只接受 v2c。合成夹具使用 sysObjectID `.65535`、文档 MAC 块 `00:00:5e:00:53:xx` 与 TEST-NET 地址，不代表任何真实设备。

## 7. B3 监控域来源对照

| V1 源码 | V2 消费者 | 读取方式 | 状态 |
| --- | --- | --- | --- |
| Blackbox ICMP job（`infra-*-ping`、`infra-ap-ping`、`player-ping`、`custom-ping`） | `internal/ping`（B3-1） | 每个 job 一次原始样本读取（按地址正则集合，服务端模板），结果按 job 的地址标签归属 | B3 实现 |
| `platform_api/custom_ping_store.py` + `custom_ping_dns.py` | `internal/ping` 自定义目标与 DNS 代次（B3-2，迁移 0012；端点修订窗口迁移 0014） | SQLite 保存目标与解析窗口；DNS 直接查询配置的解析器 | B3 实现 |
| `bigscreen/ping/model.js` 历史 | `ping.Historian`（B3-3） | 原始与聚合均读原始样本 `QueryRawSamples`（聚合按 ≤ 15000 个探测分块，同一有效性定义，B3-R03），模板绑定 job + 地址 | B3 实现 |
| 共享 FDB 缓存（B1） | `inventory.ClassifyFDB`（B3-4） | 一次读事务按观测时刻判定身份、ifIndex 窗口、端口角色、VLAN、连续性强度 | B3 实现 |
| `generate-player-targets.py`、`bigscreen/pages.js` | `internal/players`（B3-5） | 静态目标 + IP-MIB ARP（有线：IP→MAC→FDB 证据→ifAlias `team X-Y` 座位端口；无线：ARP 与有线 MAC 配对，不做 AP 定位）+ `player-ping` 结果；座位绑定迁移 0014。ifAlias 与 V1 `TEAM_RE` 同为任意位置匹配（V2 另限 team 1–999、seat 1–99）；已知非 up 的座位端口跳过（V1 `require_link_up`）；V1 golden：`fixtures/v2/b3-players/dynamic-golden.json` | B3 实现（B3-R04 `arp_fdb`；B1 采集关闭时 `static_only`） |
| `generate-topology-edges.py` | `internal/topology`（B3-6，迁移 0013） | SQLite `links` / `link_evidence`；变更日志与检查点 | B3 实现（骨干；AP 退役） |
