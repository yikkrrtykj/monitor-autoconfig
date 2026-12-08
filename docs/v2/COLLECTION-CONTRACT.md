# V2 采集合同

| 来源 | 职责 | 降级与预算 |
| --- | --- | --- |
| Prometheus | 抓取、时序、recording rules、历史查询 | 外部超时和空结果区分；重复查询合并，有界范围、步长、series 和标签 |
| SNMP Exporter | 标准 IF-MIB、接口流量/错误和资源 | 复用抓取配置；按型号和指标分档，改周期前验证设备负载 |
| Blackbox Exporter | ICMP/TCP/HTTP/DNS 标准探测 | `probe_success` 按协议解释；应用失败率独立于 ICMP 丢包 |
| Unpoller | AP 控制器在线、客户端数、控制器观测 | 独立于 AP ICMP；缺样或陈旧产生 Unknown/Stale |
| Go 专项 | 指定 GET、身份和厂商 MIB、LLDP/CDP/FDB | 限目标、轮次、并发、请求与返回规模；按源保留证据，不无限 walk |
| LibreNMS / Grafana | 可选资产与历史 RRD / 工程师排障 | 按兼容矩阵逐步解绑；保留 authenticated Inspector 的退化语义 |

指标记录源身份、采集时间、可辨别的查询成功/失败、单位及质量。Counter64 流量使用同一身份、同一 epoch 的有效样本；下降触发 reset/重基线，缺样不补 0。WAN 冻结键保持目标+ifIndex，在 V2 内部另用稳定 Port ID 映射；VIP/物理成员不能重复汇总。Tunnel 按 per-tunnel IF-MIB 来源及 SA/重协商窗口检验，SVI 明确计数方向且不与 WAN/Tunnel 相加。禁重复抓取生产目标。阶段0只审计已合入的 ISP 输入输出契约。

| 设备族 | 已实现且有 V1 证据 | 待验能力 |
| --- | --- | --- |
| Cisco Catalyst（含相关 2960X/3850/C1000 夹具） | Supported：标准身份、端口与已有逐型 Inspector；两段 ifName 与聚合证据按测试处理 | 不同 IOS/IOS XE Syslog/Trap 格式、同步精度与型号负载预算 Unknown |
| Hillstone HA | Supported：VIP 出口、成员可达/健康、指定 Tunnel/SVI 证据见 #104 | 具体固件 Trap/故障切换完整实证 Unknown |
| UniFi | Supported：Unpoller 控制器指标与 AP ICMP 分开 | 控制器实际能力及未来专项负载按场地验证 |
| Huawei/H3C 等 | 测试覆盖部分厂商交换机识别分类 | 生产专项 MIB、被动事件、拓扑覆盖 Unknown |

Stack 与模块证据（B0-3）。夹具均为合成（`fixtures/v2/b0-stack/`），只证明处理规则，不证明设备能力：

| 设备族 | Stack 成员序列号 | Stack 角色 | 模块序列号 | 接口所属部件 | Stack MAC 保持 |
| --- | --- | --- | --- | --- | --- |
| Catalyst 2960X | Unknown | Unknown | Unknown | Unknown | Unknown |
| Catalyst 3850 | Unknown | Unknown | Unknown | Unknown | Unknown |
| Catalyst 9300 | Unknown | Unknown | Unknown | Unknown | Unknown |
| Catalyst 9200 | Unknown | Unknown | Unknown | Unknown | Unknown |
| Catalyst C1000 | Unknown | Unknown | Unknown | Unknown | Unknown |

获得脱敏现场样本前全部保持 Unknown；Unsupported 同样需要明确证据。各型号证据缺失、矛盾、陈旧时的处理一律按 [数据模型](DATA-MODEL.md)“Stack 与模块身份”失败关闭。

Supported 必须按型号/固件/配置绑定可核查证据；Unsupported 需要明确证据，不以缺测代替。被动事件自 V2.1 采集，保留设备原始时间与入库接收时间、来源身份及受控原文；记录 NTP 状态/偏差、按源及全局限流、队列积压与丢弃。用轮询交叉验证 UDP 事件；校时不可靠时显式标记排序置信度。

## 无线与 FDB

先独立迁移 infra-ap-ping 目标生成，保留去重、原子发布、陈旧降级和 System Health。AP 控制器在线/ICMP 各有来源与时刻，AP 不计入原基础设施分母。退役 AP 定位及影子之前，逐项验证 Unpoller、Grafana、告警、AP 纳管、选手机位及非 AP 的 FDB 消费者。证据和处置见 [V1 兼容矩阵](V1-COMPATIBILITY-MATRIX.md)。

## Prometheus 查询底座（B0-4）

- 只有服务端模板：B0 代表性模板 `interface_traffic`、`interface_errors`、`device_scrape_up`、`interface_traffic_recorded`；B1 V1 合同模板见下文“B1 采集运行时”（WAN、HA、Tunnel、SVI、DNS 与选手业务属 B2/B3）。请求只能指定模板、本 Workspace 的设备或端口、时间范围与步长；任何 PromQL、匹配器或额外参数一律拒绝。
- 指标允许名单固定在代码中；选择器只用精确匹配，标签名来自合同（`prometheus_target_label`，默认 `instance`；`prometheus_ifindex_label`，默认 `ifIndex`；模板固定标签，如 `job="snmp"`），值来自已校验的地址与 ifIndex，并按 PromQL 字符串规则转义。
- 绑定：按查询时间范围读取该设备管理地址与该端口 ifIndex 的有效窗，形成若干段，每段单独查询。每段记录真实绑定起点 `binding_from`（不随查询范围裁剪），据此判定数据归属（B0-R01）：
  - 一个求值时刻 t 的点只有在其全部源样本都属于本绑定时才返回，即 t − horizon ≥ binding_from（Prometheus 窗口与 lookback 都是左开区间）；
  - horizon 的取值：原始 rate 为 rate 窗口；原始瞬时选择器（gauge 或原始计数器）为 lookback；Recording Rule 为 lookback 加规则窗口，无论规则在何时求值都成立；
  - 一个模板含多条表达式时，模板 horizon 取各表达式 horizon 的最大值（B1-R01）：归属起点、其他持有者拒绝、绑定读取范围与缓存键对同一模板的所有序列一致，混合 rate 与原始选择器的模板按较长的 lookback 判定；
  - Prometheus 2.x 的窗口左闭（[t − W, t]），3.x 左开；持有窗口为 [valid_from, valid_to)，重叠判定对两种语义都保守，两版本最多在同一持有者内部多返回一个边界时刻；
  - lookback 取 `prometheus_lookback_delta`（默认 5 分钟），并随每个请求以 `lookback_delta` 参数发给 Prometheus（B0-R09）：Prometheus 实际使用的 lookback 就是归属规则假定的值，与其 `--query.lookback-delta` 配置无关，不依赖手工同步。已在 Prometheus 3.5.0 上验证该参数生效；
  - 已结束的窗口为左闭右开，结束时刻属于下一持有者；
  - 查询范围按步长向内对齐，从不扩大；查询时间按毫秒精度传给 Prometheus，返回的点再按同一区间复核；
  - 这条规则对任何查询范围都生效，不只是包含绑定起点的范围；
  - 每段的 `first_point` 给出第一个可归属的时刻，没有可归属时刻的段不查询；
  - 指纹包含 binding_from、裁剪后的起止、是否结束、目标与 ifIndex。
- 其他持有者（B0-R09）：解析绑定时，同时有界读取同一地址在每段可达源窗口 [From − reach, To] 内被其他设备（任何 Workspace）持有的窗口。reach 取 horizon 与 lookback 中较大者。
  - 任一返回点的完整源窗口 (first_point − horizon, last_point] 与其他持有者重叠时，整个查询拒绝（409），在缓存与 Prometheus 请求之前判定。查询范围本身不重叠也同样拒绝。
  - 新鲜度探测的 lookback 窗口与其他持有者重叠时，新鲜度为 `unknown`。
  - 其他持有者窗口计入绑定指纹。
  - 一段返回多条序列视为选择器有歧义，该段失败、不合并。
- 绑定一致性（B0-R02）：Prometheus 返回后，在新的短读事务中重新解析绑定；指纹变化即丢弃结果、不缓存，返回 409（调用方重试）。不在 Prometheus 请求期间持有 SQLite 事务。
  - 实际保证（线性化边界）：返回的结果所依据的绑定，在第一次读取与第二次读取这两个时刻的已提交状态完全相同，结果按第二次读取时刻的已提交绑定线性化。
  - 不保证两次读取之间每一时刻都一致：先改变、又在第二次读取前恢复成完全相同窗口的修正（ABA）检测不到。绑定历史只追加窗口、极少回改，这种情形要求两次反向修正恰好落在一次查询之内。
  - Prometheus 数据是请求时 Prometheus 给出的内容（迟到的抓取可能在之后改变），不宣称更强的实时一致性。
- 入口预算（B0-R10）：每个指标请求在做任何事之前（读取绑定、缓存、Flight）先取得入口名额（`metrics_max_requests`，默认 128），名额满即 503，不读数据库；缓存命中同样需要名额；调用方取消或返回即释放。
- 资源预算前置（B0-R05）：地址与 ifIndex 历史按 `valid_from` 有序、带行数上限读取（索引范围扫描，迁移 0008），超过段数上限即拒绝，不加载全部历史；两份有序窗口线性合并。最多 `metrics_max_flights`（16）个不同查询同时执行，每个查询最多 `metrics_max_waiters`（64）个等待者，超出立即返回 503，不排队；调用方取消即离开，执行方受总预算约束并在结束后释放。
- 预算（可配置）：范围 ≤ 7 天，步长 ≥ 15 s 且为整秒，每序列 ≤ 1440 点，每次响应 ≤ 8 条序列与 8 MiB，每次查询 ≤ 20 000 个样本、≤ 32 段；单请求超时 2 s，单次查询总预算 3 倍超时，全局并发 4。
- 新鲜度（B0-R06）：`query_range` 的点时刻是求值时刻，不是采集时刻，Prometheus 在抓取停止后仍会在 lookback 内重复旧值。因此在参考时刻（服务范围终点，`freshness_at`）对**当前绑定**（在服务范围终点仍有效的最后一个绑定窗口）另查 `timestamp(<原始指标>{选择器})`，得到本持有者最新原始样本的时间 `source_sample_at`：
  - 不晚于 `metrics_source_max_age`（默认 2 分钟）为 `fresh`，更早为 `stale`；
  - lookback 内没有样本但有点为 `stale`；
  - 最新样本属于前一持有者为 `unknown`。
  - Recording Rule 另查规则最新求值时间 `rule_evaluated_at`：规则停止更新即为 `stale`，即使原始计数器仍在更新。该求值读取的完整源样本窗口 (rule_evaluated_at − 规则窗口, rule_evaluated_at] 与其他持有者相交时为 `unknown`（B0-R12），不论探针自身的 lookback 是否到达。
  - 历史与当前（B0-R10）：最后一个绑定窗口在服务范围终点之前结束（地址已释放、端口 ifIndex 窗口已结束或已冻结）时，`binding_current` 为 false。此时序列的质量为 `historical`、新鲜度为 `ended`：保留最后的历史值，但从不作为当前健康的 fresh 数据。已结束的绑定不做新鲜度探针。
  - 当前绑定尚无可归属数据（B0-R12）：地址切换、ifIndex 切换、冻结后恢复、Recording Rule 等待窗口（lookback + 规则窗口）期间，当前绑定在服务范围内还没有可归属的求值时刻时，`binding_current` 为 true，`current_from` 给出当前绑定首个可归属时刻；不对旧绑定做新鲜度探针，序列的质量为 `historical`、新鲜度为 `pending`，保留旧绑定的历史值。当前绑定已可归属但其序列没有任何点时，同样为 `historical`；新鲜度取当前绑定探针结果，探针为 fresh 时改为 `pending`。旧绑定的新鲜度从不用于当前指标。
- 质量：`ok`（有点且新鲜）、`stale`、`unknown`、`historical`、`no_data`（查询成功但无样本，即 Unknown，从不补 0）、`error`（超时、不可用、被拒绝、过大、歧义）。`latest_point_at` 只表示最后一个点的求值时刻。真实 0 原样返回，NaN 与无穷丢弃并计数。只缓存完整结果，且只在绑定复查通过后缓存。
- 合并与缓存（B0-R03）：按安全合同，缓存与 Singleflight 以（主体，授权版本，Workspace）隔离，另含合同版本、模板所需权限类别、模板、对象、对齐后的时间范围与步长、绑定指纹、lookback 与新鲜度上限。合并只发生在同一主体、同一授权版本的重复查询之间（如同一页面的多个组件、周期刷新），跨主体不共享结果；Prometheus 负载由全局并发与 Flight 预算约束。每次返回前（缓存、本次查询或合并查询）都核对原会话，见[安全合同](SECURITY-CONTRACT.md)。
- Recording Rules：`deploy/v2/prometheus/monitor-v2.rules.yml`，命名 `monitor_v2:<对象>_<量>:<运算><窗口>`，保留输入的身份标签；名称须在允许名单内并由测试核对。
- Prometheus 地址必须是回环地址（配置校验）。验证使用隔离的 Prometheus 3.5.0（CI 下载时校验 SHA-256）、合成 TSDB 夹具 `fixtures/v2/b0-prometheus/`（`tools/v2/gen_prom_fixture.py` 生成）与 promtool 回填规则：`tools/v2/prometheus_isolated.sh`。

## 观测接入（B0-6）

见 [数据模型](DATA-MODEL.md)“观测接入合同”。B1 的真实 SNMP 采集器只经此接入写入清单。

## B1 采集运行时

**开启与配置**：默认关闭（`infra_enabled=false`）。开启时必须给出绝对路径的 `infra_file` 与 `prometheus_url`。`infra_refresh_interval` 是调度节拍，1–30 s，默认 5 s；各域按自己的节奏刷新（网关 5 s，WAN / Remote OB 10 s，业务 VLAN / HA / 资源 / 无线 30 s），不会每个节拍都重查 15 min 趋势。`infra_ap_target_dir` 是 AP 目标文件的受控目录，必须是绝对路径，且不能与 V1 目录 `/etc/prometheus/targets/topology` 重叠（含符号链接解析后）。

文件按 Workspace 给出以下内容：ISP 线路、HA 单元、Remote OB / 业务 VLAN 条目、网关、资源目标、`icmp` 和 `wireless`。约束如下：
- 未知字段拒绝，文件上限 1 MiB。
- 数量上限：ISP 16 条，B/C 每域 8 项，单元 16，网关与资源各 256。
- 只对 active Workspace 生效。
- `icmp`：`loss_pct`（0–100]、`rtt_ms`（0–60000]，对应 V1 的 `BIGSCREEN_PING_QUALITY_LOSS_PCT` / `_RTT_MS`；V1 `.env.example` 为 5 / 50。未配置时质量为 Unknown，从不假定阈值。`intervals` 可覆盖 V1 的 job 间隔（ISP 1 s、AP 5 s、其他 2 s），整秒 1 s–1 m。
- `wireless`：控制器（unifi job 的 `instance`）、1–16 个站点、1–32 个 AP 网段（IPv4，/8 或更长，主机位为 0）为必填。一个（控制器，站点）只属于一个 Workspace；冲突时两边都为 `scope_conflict`。
- 配置中不能给出 AP 目标路径。每个 Workspace 的文件固定为 `ap-targets-<sha256(ws) 前 8 字节>.json`。

**归属（B2-R01）**：所有设备指标在使用前绑定到 B0 的 Device / Port。
- `StoreAttributor` 在一个读事务中读取 `management_addresses` × `devices`（verified 且未 retired）、`port_index_map`（ifIndex 窗口，排除 conflict 端口）、`port_names`（隧道 / SVI 按名称）以及物理端口替换状态。
- 每条样本只在它所在时刻的（设备，端口，ifIndex，boot epoch）窗口内归属。另一 Workspace 或另一设备持有该地址的时段一律不归属；计算速率时检查完整样本区间 `[s0, s1]` 及 `[last, end]`，区间内存在任何其他持有者短时占用（即使该段无样本）也一律断开、不跨段计算。
- WAN、Tunnel/SVI（含 `InterfaceStatus`）、HA 与资源的**当前值**只使用当前有效连续段内的样本；当当前段尚无足够样本时返回 unknown/pending（如 `current_segment_pending` / `not_current`），同时保留有效历史段趋势点。
- 同名物理端口硬件替换（含 `#retired:` 旧端口）与单稳定端口的正常 ifIndex 变化分开处理：未完成 `port_bindings` 显式迁移前返回 `port_replaced`，绝不静默继承旧业务绑定。
- 结果状态：同名多端口为 `ambiguous`；物理替换未迁移为 `port_replaced`；provisional / retired 为 `untrusted`；无端口为 `no_port`；窗口超过 64 为 `fragmented`；非 active Workspace 为 `inactive_ws`。
- 发起 Prometheus 请求前后各读一次绑定与非设备目标 scope：指纹变化的主体标为 `changed`，不作为当前值发布，计入 `runtime.binding_changes`；期间 Workspace 失效或非设备目标 scope 变化同样在查询后拦截，不以旧态发布。不跨 Prometheus 请求持有 SQLite 事务。
- 非设备目标（ICMP、AP）的 scope：同一 job+地址或与他 Workspace 声明目标碰撞为 `target_scope_conflict`；地址由其他 Workspace 的设备持有或溢出截断为 `held_by_other_workspace`；未查询持有者集合按 fail-closed 判为 `holder_unverified`（区分“已查询无他方持有”与“未查询”）；非 active 为 `workspace_inactive`。三种异常都不作为当前有效目标发布。

**刷新与读取**：
- 各 Workspace 并发刷新；同一 Workspace 正在运行时跳过本次，不排队。全局并发 8，每 Workspace 并发 4，每请求 5 s，整次 20 s。慢 Workspace 不阻塞其他 Workspace。
- B2 使用独立的 Prometheus 客户端（`infra.ClientLimits()`：MaxSeries 20000、MaxSamples 1e6、64 MiB、5 s）。保留样本同时受单 Workspace 上限（默认 `1e6`）与进程级全局总预算（`MaxGlobalRetainedSamples`，默认 `2e6`）约束；Workspace 移除即释放占用，超出任一上限报 `budget_exceeded`。WAN / B-C 只增量查询新样本，每 5 min 全量重取一次。
- 统一提交围栏：配置变更或 Workspace 移除通过 `Apply` 与每次 `Store.Save`、`AP Publish/Retire`、快照原子发布串行线性化，旧配置代次绝不越过提交边界；`Apply` 后 `Get` 立即拒绝返回旧代次快照。
- WAN 报告在以下情况丢弃并按原因计入 `runtime.dropped_reports`：目标不再需要（`not_wanted` / `not_wanted_at_fold`）、不新于待处理报告（`older_than_pending`）、不新于最近一次尝试（`not_newer_than_last_attempt`）、队列已满（`queue_full`）。
- 刷新完成后以原子指针发布不可变快照（完整版与脱敏版）。`GET /api/v2/workspaces/{ws}/infra`（`snapshot.read`）只读内存，不发起 I/O。
- 各域 `valid_until` 取适用最早失效时刻：数据源查询时刻 + `3 × 域节奏`、关键真实样本时刻 + `MaxAge`（含网关 / HA VIP ICMP `FreshAge`、WAN/BC/资源/无线最大年龄）、当前绑定有效终止边界、发现状态 `DiscoveryMaxAge` 及活跃态约束；成功构建新快照不会为旧样本重新续期。读取时按 `valid_until` 重新得出总判定 `state` / `all_good` / `monitoring_confidence`、`expired_domains` 和 `last_known_state`。关闭或尚未发布返回 503。
- 没有 `inventory.identity_values` 的主体看到的地址一律替换为进程内 HMAC 令牌（`addr-…` / `mac-…`）。覆盖范围：IPv4（含前导零，归一后同令牌）、IPv6、MAC（冒号、连字符、点分、12 位十六进制；`*_id` 字段除外），map 键也替换。

**原始样本与速率（B2-R02）**：
- 所有速率由 range-vector 原始样本经 `counter` 包分类计算，不使用 Prometheus `rate()` 的 reset 修复，不补 0。
- 大于 2^53 的值、同一时刻的重复样本（两者都丢弃，并在此处断开）、不可归属或区间存在其他持有者的样本都会使序列断开。计数器下降、`ifCounterDiscontinuityTime` 变化、`sysUpTime` 推出的启动时刻变化（含重启后计数器从更高值重新开始）、无效值，所在窗口都不给速率，而不是生成尖峰。真实的 0 保留为 0。
- 当前值在刷新时刻计算，不落在 30 s 网格上，且要求完整样本对及中间步骤均属于当前连续段。趋势固定 15 min、30 s 步长。
- WAN 与 Tunnel/SVI 当前值、趋势和总和使用同一归属、连续性与 `sysUpTime` 启动纪元证据。`continuity`：样本处同时有 discontinuity time、`up==1` 和已知启动时刻才为 `confirmed`，否则明确为 `unverified`，并降低置信度。保留 B0 已接受的抓取间隔内重启观测延迟与 ABA 边界。
- 与 V1 `rate([1m])*8` 的差异见 [V1 兼容矩阵](V1-COMPATIBILITY-MATRIX.md)，两者并非处处相同。

**WAN 发现顺序（B2-R03）**：
- 采集引擎在本轮身份 intake 决定之后才交付 WAN 证据。只有 intake 接受、且数据库显示 verified / 未 retired 的持有者延续本次 boot 时，报告才为 confirmed 并带上设备。
- isolated、late、intake 失败、provisional 的报告记为 unconfirmed，单独保存在 `unconfirmed_lines`，不计数。
- 发现水位单调：`At` 不新于上次尝试的报告被拒绝。
- 手工线路通过可信绑定解析设备与端口。线路代际在（设备，端口）获得、丢失或改变时 +1，原因为 `binding_gained`、`binding_lost`、`device_replaced`、`port_changed`。
- HA 去重需要证据：配置单元上的成员视图只有在恰好一条逻辑线路使用该 WAN IP 时才去重；多条逻辑线路共用一个 WAN IP 时为 `ambiguous`（`wan_ip_shared_by_lines`），总和标为不完整。

**健康与置信度（B2-R04）**：
- 每个域分别给出 `state` 与 `confidence`（complete / partial / none），以及 `unverified` 字段。只有全部 key 域健康、置信度 complete 且未过期时才 `all_good`。
- 网关 ICMP：
  - 可达性由最新一次抓取决定。抓取失败为 `scrape_failed`；抓取成功但无 probe 为 `probe_missing_at_scrape`；最新 probe 为 0 为 down。
  - 质量：覆盖率 ≥0.8 才给丢包率，≥30 个 RTT 才给均值 / STDDEV（否则 N/A）。最新 RTT 必须有效。达到阈值即为 degraded。
  - 连续失败计数遇到空洞（或间隔超过 1.5 倍）即停止，不跨空洞累计。
- HA：
  - VIP 不可达为 Down，不被单元状态掩盖。
  - standby 未知不算冗余。
  - dual-active 为 Degraded，不自动视为 Down。
- 未绑定的 key 线路不会得出 All Good；隧道 up 不等于 SA 建立（SA 固定 `unverified`）。
- AP 与选手不计入基础设施分母。

**无线（B2-7 / B2-R05）**：
- `unpoller_device_info` 按控制器 `instance`、`site_name` 和 `type="uap"` 限定。
- 发布前批量提取全部 AP 候选地址进入 B0 `Holders`、配置网关与自动发现 ISP 网关碰撞及跨 Workspace/多站点 scope 检查；任何新增候选或已发布目标在冲突（含非无线轮询周期、大量下降暂留、Workspace 移除、无线 `scope_conflict` 或重启恢复失效）时立即剔除并撤销目标文件，不残留在有效探测文件。同 MAC 多 IP 或多站点亦剔除。
- `publish_targets` 与 `label_contract_verified` 默认关闭：未经显式标签验证前仅以 `unverified_candidate` 明确标注候选证据、`unverified` 包含 `unpoller_label_contract`、无线置信度不高于 partial 且绝不写出或保留 AP 探测文件（同时不修改 V1 抓取配置）。
- 大量下降（≥10 个目标下降 ≥50%）需要两次读到同一集合摘要才确认（暂留集同步剔除新增冲突目标）。
- 目标文件的写入顺序：临时文件 → fsync → rename → 目录 fsync。路径必须是受控目录内的普通文件（Lstat）。结果为 done / not_written / unconfirmed。
- 重启后从文件恢复为 stale（`recovered_after_restart`），1 h 后或未获发布授权/冲突时立即清空失效；过期或撤销的列表绝不作为当前列表。

**状态**：Healthy / Degraded / Down / Unknown / Stale / Pending / Unconfigured / Historical。缺样、查询失败与来源截断是 Unknown 或 Stale，不会显示为 0 或 Down。

| 域 | 来源（job / 地址标签） | 指标与方向 | 单位 | 窗口 / 新鲜度 | 规则 |
| --- | --- | --- | --- | --- | --- |
| WAN（B2-1/B2-2） | `firewall-snmp` / `instance` + `ifIndex`；`infra-fw-snmp` / `target_ip`（`sysUpTime`） | `ifHCInOctets` = 下行，`ifHCOutOctets` = 上行；`ifCounterDiscontinuityTime`、`up`、`sysUpTime` 作连续性证据 | bit/s（×8） | 1 m 窗口（与 V1 `rate(...[1m])*8` 的取样区间相同，但不外推、按归属与连续性断开）；当前值 60 s 或 3 次抓取后过期 | 线路身份冻结为 metric_target + metric_ifindex，归属来自 B0；VIP / 单元视图需要证据才去重，仅 logical 计入总和；容量按方向，任一方向缺失即总利用率不显示，绝不默认 1 Gbps；不与 Tunnel / SVI 相加 |
| HA（B2-3） | `infra-fw-ha-snmp` / `target_ip` | `sysHAStatus`（4 master、3 backup…） | 枚举 | 180 s | 角色只来自 sysHAStatus 与当前有效设备绑定；VIP 不可达单独判 Down（`vip_unreachable`）；normal / standby_faulty / dual_active_suspected / no_active / mode_mismatch / single_unit / unknown |
| Remote OB（B2-4） | `firewall-snmp` / `instance`；`infra-fw-snmp` / `target_ip`（`sysUpTime`） | 隧道接口 In/Out、`ifOperStatus`、`ifCounterDiscontinuityTime`、`up`、`sysUpTime` | bit/s | 步进模式，回看 35 s；40 s 过期 | 接口按名称经 B0 `port_names` 绑定；完整当前段与 `sysUpTime` 连续性核验与 WAN 对齐；接口、运行状态、流量、SA、出口 ISP 五项事实分开；SA 固定 `unverified`，出口 ISP `unknown` |
| 业务 VLAN SVI（B2-5） | `infra-switch-ifmib` / `target_ip`；`infra-switch-snmp` / `target_ip`（`sysUpTime`） | SVI In/Out 等及 `sysUpTime` | bit/s | 95 s 过期 | 只取 SVI 本身，不求 trunk 和；ifIndex 改变时样本按各自时刻的绑定合并；当前值与 `InterfaceStatus` 限当前有效段；名称多义为 `binding_ambiguous`，物理替换未迁移为 `port_replaced` |
| 网关 ICMP（B2-6） | Blackbox ICMP job / `target_ip` | `probe_success`、`probe_icmp_duration_seconds{phase="rtt"}`、`up` | 比率、ms | 60 s 窗口（AP 300 s）；新鲜度 max(10 s, 3 × 间隔) | 可达性与质量分开（见上）；超出 scope 的目标不查询 |
| 资源（B2-6） | `infra-switch-resources`、`infra-switch-ifmib`、`infra-*-snmp` | Cisco `cpmCPUTotal5minRev`（取最大）、处理器内存池、`sysUpTime`÷100、错误/丢弃端口数 | %、字节、s、个 | 360 s / 1800 s / 5 m | 只用当前有效归属段样本；仅 V1 已有证据的厂商，其他为 Unsupported；堆叠为 `stack_capability_unproven` |
| 无线（B2-7） | `unifi` / `instance` + `site_name` + `type="uap"`；AP ICMP `infra-ap-ping` | 控制器视角与 AP ICMP 分开 | — | 控制器信息 90 s | 合同为 `fixture_only_unverified`；需 `publish_targets` 与 `label_contract_verified` 双门禁才可写文件；规则见上 |

**WAN 清单（B2-1，迁移 0011）**：
- 线路来源：手工固定（target + ifIndex）；自动发现（判定与 V1 `discover-isp-targets.py` 一致，附 V2 证据 `route_ifindex_wan_filter` 等）；两者合并；仅有名称的 `manual_unbound`。
- 线路状态：current；stale（目标最近一次发现不完整、失败或过旧时，保留最后已知良好）；historical（端口变更、设备替换、移除，保留至 64 条）；unbound。
- 写入：清单只在内容变化时写入，生成号 +1；并发变化被拒绝，不覆盖。未变化的刷新只用读事务判定。

**比 V1 更严格的规则（已标注）**：见 [V1 兼容矩阵](V1-COMPATIBILITY-MATRIX.md) 的 B2 对照表。

## B3 监控运行时

**开启与配置**：默认关闭（`monitor_enabled=false`）。开启时必须给出绝对路径的 `monitor_file` 与 `prometheus_url`。

| 键 | 默认 | 范围 | 说明 |
| --- | --- | --- | --- |
| `monitor_enabled` | false | — | B3 运行时总开关；生产保持关闭或受既有显式门禁控制 |
| `monitor_file` | — | 绝对路径 | 每个 Workspace 的 Ping / 选手 / 拓扑配置 |
| `monitor_refresh_interval` | 1 s | 1–30 s | Ping 与 Players 计算节拍（V2.0-D F02；V2.0-C 及以前为 2 s） |
| `monitor_custom_target_dir` | 空（从不写） | 绝对路径；不得与 V1 目标目录重叠 | V2 自定义 Ping file_sd 目录；还需该 Workspace `custom.publish=true` |
| `monitor_player_target_dir` | 空（从不写） | 绝对路径；不得与自定义 Ping、`infra_ap_target_dir` 或 V1 目标目录重叠 | 选手 Ping file_sd 目录（B3-R04）；只写 `player-ping` 目标（静态、有线 ARP+FDB、无线 ARP），从不写 AP 目标；无线选手不做 AP 定位，B2 无线 / AP 目标发布门禁不变 |
| `sse_max_connections` | 256 | 1–10000 | 进程级 SSE 连接上限（超出 429） |
| `sse_max_per_principal` | 8 | 1–max | 每主体 SSE 连接上限 |
| `sse_max_per_workspace` | 64 | 1–4096 | 每 Workspace SSE 连接上限（超出 429，B3-R05） |
| `sse_max_event_bytes` | 2 MiB | 4 KiB–16 MiB | 单个事件编码上限；超出只发 `resync`（`event_too_large`），不发截断数据 |
| `sse_heartbeat` | 15 s | 1 s–1 m | 心跳注释 |
| `sse_revalidate_interval` | 5 s | 1 s–1 m | 重新校验会话与权限；登出或权限变化发送 `revoked` 并断开 |

**实时节拍（V2.0-D F02 / F03 / D-R06）**：

| 环节 | 默认 | 来源与 V1 隔离说明 |
| --- | --- | --- |
| ISP Ping 探测 | 1 s | Prometheus `ISP_PING_SCRAPE_INTERVAL` |
| Infra / Custom Ping 探测 | 2 s | `INFRA_PING_SCRAPE_INTERVAL`、`custom-ping` job |
| V2 Player Ping 探测 | 2 s | V2 新部署通过 [deploy/v2/prometheus/v2-scrape.env.example](../../deploy/v2/prometheus/v2-scrape.env.example) 显式启用 `PLAYER_PING_SCRAPE_INTERVAL=2s`；**V1 栈（`librenms+grafana/`）继续默认保持 `5s`**；显式 `5s` 配置继续兼容，切换衔接移交 V2.0-E |
| AP Ping 探测 | 5 s | `infra-ap-ping` job（AP 自动发布仍关闭） |
| Ping 计算 / Players 计算 | 1 s | `monitor_refresh_interval` |
| 统一快照合成 | 500 ms | 只比较已发布版本 |
| 拓扑结构 | 15 s | Workspace `topology.refresh_seconds` |
| 拓扑节点健康 | 跟随每个 Ping 版本 | 仅叠加：结构、`seq`、`computed_at` 与变更日志不变，`version` 与 `ping_version` 递增；期间若结构已刷新或配置变化，基于旧结构的叠加被丢弃 |

- 覆盖率按有效探测实际覆盖的时间计算：`MaxProbeGap` 为当前配置或默认节拍的 `1.5x`（默认 `player-ping` 2 s 与 `Infra 2 s` 均为 3 s，`ISP 1 s` 为 1.5 s，`AP 5 s` 或显式配置 `5 s` 为 7.5 s）。V1 5 s 与 V2 2 s 混合窗口仅当相邻连续多条（≥ 3 个间隔）稳定落在 5 s 节拍区间内时按 5 s 计算该局域段；稳定 2 s 下出现单个 4 s/6 s 或更长缺样时仅按 2 s 计数，剩余空洞、失败抓取（`up != 1`）及超过 `MaxProbeGap` 的间距均不得计入有效覆盖，也不跨空洞累计 `ConsecutiveFailures`。
- 加速不延长任何有效期：Ping 结果有效期仍为 `max(10 s, 3 x 间隔)`，过期即 stale / expired，不靠更长的 TTL 掩盖。

`monitor_file` 每个 Workspace 的段：
- `targets`：最多 1000 个（job、地址、名称）；`stage_terms`（≤ 16）；`loss_pct` / `rtt_ms` 阈值（未配置为 Unknown）与 `intervals` 同 B2。
- `custom`：`enabled`、`publish`（默认 false）、`allowed_cidrs` / `reserved_cidrs`（各 ≤ 64）、`nameservers`（≤ 4）。
- `players`：`enabled`、`layout`（默认 `tournament-64-2layer`）、`team_order`、`static`、`static_network`、`wired_cidrs` / `wireless_cidrs`、`macs`（IP→MAC）、`seat_ports`、`fdb_ids`、`fdb_max_age_seconds`（30–3600，默认 300）、`arp_max_age_seconds`（30–3600，默认 300）；静态条目最多 1024。
- `topology`：`enabled`、`refresh_seconds`（5–300，默认 15）。

**发布与读取**：
- 每个域（inventory、infra、ping、players、tournament、event_wan、topology、system_health）发布不可变视图，带 `version`、`config_generation`、`computed_at` 与发布时固定的 `valid_until`；GET 不做任何 Prometheus / DNS / SQLite 业务读取，也不续期。
- Ping 有效期（B3-R2-4）：每个结果带 `valid_until` = 最新样本时刻 + 该目标 `FreshAge`、B0 绑定有效终止、自定义 DNS TTL 与视图上限中的最早者；视图 `valid_until` 取仍有效结果的最早限期。没有新样本的重建不续期旧样本；配置代次变化时视图被撤下。Players 消费过期视图或过期结果时座位条目降为 `stale`（`ping_expired`）；拓扑节点状态忽略过期 Ping 并给出 `status_valid_until`，过此时刻拓扑视图整体 `expired`；统一快照在域跨过 `valid_until` 时发出一条 `expired=true` 的域事件。
- 无身份值权限的读者拿到按视图密钥脱敏的地址/MAC 令牌；历史读取复用同一令牌。
- `GET /workspaces/{ws}/live` 为统一快照；`GET /workspaces/{ws}/stream` 为 SSE：事件 ID `<epoch>-<wsDigest8>-<wsGen>-<seq>`（进程纪元、Workspace 摘要、Workspace 生命周期代次与单调序号）；`Last-Event-ID` 仅在纪元、Workspace 与代次一致且仍在环内时按域合并重放，否则 `resync`。环按条数（1024）与负载字节（每 Workspace 32 MiB，完整 + 脱敏）双重限界，最旧事件先淘汰、最新事件始终保留。每连接有界队列（64），溢出即 resync 并以实际发送的快照序号作为 `lastSent`；每次发送前重新校验会话与权限（失败发 `revoked` 并断开）；单事件超过 `sse_max_event_bytes` 只发 `resync`（`event_too_large`）；Workspace 移出合成集合（停用或删除）或服务停止时发 `close`。拒绝任何查询参数（不接受 URL 令牌）；Kiosk 只收 `tournament` 与 `event_wan`（V2.0-D F01：大屏 WAN 受限投影，仅计入汇总的逻辑线路名、角色、RX/TX、状态与 15 分钟趋势；不含线路键、地址、MAC、设备、端口、容量来源或诊断，正文再经地址脱敏）。域事件携带该域当前状态，客户端按 `version` 幂等处理；域消失以 `available=false` 事件告知。
- 生命周期线性化边界（C-R02）：生命周期事务提交（DB）后、下一次变更提交前，`withdrawLifecycle` 依次对 Collection、Infra、Ping/Players/Topology 重新 Apply（运行时锁），Live 移除并重建 Workspace（新代次）。各运行时的任务在提交点检查自身配置代次：Collection/Infra/Topology 在运行时锁内比对代次；Ping 与 Custom DNS 在 `CommitWithFence` 的 DB 事务内比对代次与策略摘要；Players 在 `commit` 段内比对代次后才写窗口（DB）、提供目标、写文件（文件系统，先窗口后文件）；Live 在读取域状态前记录代次，提交时不一致即丢弃。故停用后旧任务完成、停用后重新启用、停用后他方复用地址时，旧任务不提供目标、不写文件、不重开窗口，也不把旧域恢复进新代次。Players 窗口写入失败时不提供任何新目标（静态目标同样先经占用校验和窗口写入），只保留仍被验证的旧目标，`player_window_sync_pending` 置位并每次刷新重试；撤销失败计入 `player_pending_revokes` 并重试；重启后由首次 Apply 重新推导（撤销孤儿文件、关闭遗留窗口）。
- 拓扑：变更日志单条 ≤ 4 KiB、检查点 ≤ 8 MiB 且带 sha256；每 500 条变更或 1 h 一个检查点；保留 7 d（保留最新检查点及其覆盖的变更）；回放校验摘要与序号缺口。
- System Health 每 10 s 在后台重算（`RefreshHealth`），读取只编码内存结果；四个时延分开：`source_lag_ms`、`compute_ms`、`publication_age_ms`、SSE 投递。能力项只报告实际具备的：B1 采集运行时开启时 `player_discovery=arp_fdb`、`arp_source=true`、`fdb_evidence=true`，否则 `static_only` / `false`；`player_target_publication` 仅在配置选手目标目录时为 true；`ap_target_publication_v2` 恒为 false。指标见下文“System Health 指标”。

**归属与有效窗口（B3-R01）**：实时与历史共用同一合同，JSON 与 CSV 相同。
- 基础设施目标只归属到已验证、活动、地址窗口覆盖样本时刻的 B0 设备；未验证设备、被其他 Workspace 持有（含 AP / ISP / 动态声明）的地址返回 `unknown` 且不带趋势。
- 刷新在 Prometheus 读取后重新校验 B0 绑定与 Workspace 活动状态；期间绑定变化记为 `binding_changed`，Workspace 停用则撤下视图。
- 历史键：`<job>|<addr>`（当前目标）、`custom:<id>`（全部端点修订）、`custom:<id>:r<N>`（单一修订）、`device:<id>:<job>`（含已退役设备）。每个窗口扣除其他 Workspace 持有同一地址的时段；DNS 每代次带 `sample_not_before`，晚到的旧代次样本不计入。目标删除后的时段返回 404；超过保留期不报告历史目标。
- 提交栅栏（B3-R2-2）：刷新的最终发布与快照提交在同一临界区内核对配置代次、自定义目标修订（`Custom.Load` 后的增删改由每 Workspace 修订门禁串行化）、Workspace 活动状态与查询后归属；修订不一致则本次不发布，由下次刷新发布当前状态。查询后归属读取失败时全部结果降级（`attribution_unavailable`），不发布任何未确认的自定义目标；其他 Workspace 的动态声明在提交前重查。DNS 新解析候选地址先查 B0 持有者，被其他 Workspace 持有的答案不提交。ABA（删除后以相同内容重建）与 Prometheus 消费延迟仍为已声明边界，不消除；发布、消费与采样分别报告。
- 非设备目标历史（B3-R2-3 / B3-R3，迁移 0015）：选手、非设备服务器、ISP 网关与 AP 目标只在探测授权窗口（`ping_target_windows`）内返回历史，再扣除其他 Workspace 同一地址的窗口。配置目标的窗口在配置应用时同步；选手目标的窗口由选手运行时按其实际提供给 Ping 的目标集打开与关闭（禁用、移除、Workspace 停用、地址更换即关闭；失败重试并在 System Health `player_window_sync_pending` 报告）。物理座位绑定（`player_seat_bindings`）不是授权，窗口也不依赖已有样本。已移除目标仍可按其窗口查询历史。无法证明归属的时段在 JSON 与 CSV 中以 `unattributed` 区间报告，不返回数据。读取前后各计算一次实际窗口摘要，不一致则拒绝（singleflight 等待者同样校验）。普通与设备路径的请求终点均为开区间。
- 非设备目标实时读取（B3-R3）：只读取当前打开窗口内的样本（窗口开始前、或其他 Workspace 同一地址窗口结束前的样本不计入 RTT、丢包与趋势）；没有打开窗口为 `authorization_pending`，其他 Workspace 窗口仍打开为 `held_by_other_workspace`，新目标在本窗口有效样本到达前为 unknown。最终提交段再次核对窗口，变化则降级 `authorization_changed`。
- Apply 与最终发布同一栅栏（B3-R3）：Ping 配置应用时持有各 Workspace 的提交段；已通过栅栏的刷新先完成发布，Apply 返回后不会再有旧配置的文件或视图写入（publish 保持开启、仅阈值或策略变化时同样适用）。
- 原始与聚合使用同一有效性定义（`up=1` 且 `probe_success∈{0,1}`；RTT 0 ms 有效）；聚合按 ≤ 15000 个探测分块读取原始样本，块边界样本只计一次；P95 需 ≥ 20 个 RTT 样本、P99 需 ≥ 100 个，否则为 N/A。相同（Workspace、配置代次、自定义修订、请求）的并发历史读取合并为一次（singleflight，等待者有上限）。

**动态选手发现（B3-R04）**：仅当 B1 采集运行时开启时运行。有线：网关 IP-MIB ARP（已确认、完整、非未来、不超过 `arp_max_age_seconds`）→ MAC → FDB 证据（确认 / 疑似，按观测时刻判定身份与端口角色）→ ifAlias `team X-Y` 座位端口；同一 MAC 多个有线 IP、同一 IP 多个 MAC、多个确认座位均告警且不发现；已知非 up 的座位端口跳过。无线：`wireless_cidrs` 内的 ARP 只与已确认座位（静态或有线确认）的 MAC 配对，位置为 `declared`，从不做 AP 定位。静态条目优先；座位端口与静态配置冲突只告警不覆盖。座位绑定写入 `player_seat_bindings`（变化时关闭旧窗口）。视图有效期取 ARP / FDB 证据最早过期时刻。

**选手发布与座位绑定栅栏（B3-R2-1）**：
- 目标文件与绑定写入在同一提交锁内核对配置代次；旧刷新不重生成文件、不写绑定。发布前校验 Workspace 活动状态与跨域占用：同 Workspace 配置 / 自定义目标、其他 Workspace 的选手目标与动态声明、B0 设备持有者（原因 `occupied_by_configured_target` / `occupied_by_custom_target` / `held_by_other_workspace` / `occupied_by_device` / `holder_unverified`）；被占用地址不发布，条目显示 `player_target_<原因>`；校验失败则不写新文件。
- 撤销失败（含目标集为空、Workspace 移除、孤儿文件）保留待重试并在 System Health `player_pending_revokes` 报告。
- 座位匹配使用稳定的 DeviceID / PortID；同名端口被替换（同一座位、新 PortID）不静默改绑，旧绑定保留并告警 `seat_port_replaced`；ifAlias 推断的座位端口与已确认配置分开标注（`origin`）。ARP 与 FDB 观测时刻相差超过 2 min、或存在指向其他座位端口的冲突证据时不提升为已确认。静态与自动座位端口同样适用 link-down 规则。

**目标文件发布状态（B3-R02）**：自定义 Ping 与选手 Ping 目标文件各自报告 `publication`：

| 字段 | 含义 |
| --- | --- |
| `state` | `published` / `revoked` / `revoke_failed` / `not_written`（旧文件完好）/ `durability_unconfirmed`（已改名或删除但目录 sync 失败）/ `disabled` / `fenced`（被更新配置取代） |
| `resolution_accepted` | 至少一个目标已有可用地址（DNS 提交通过 Workspace 活动与配置代次栅栏） |
| `file_published` / `durability_confirmed` | 文件已原子替换 / 目录已 sync |
| `prometheus_consumed` | `confirmed`（全部目标出现新样本）/ `pending` / `unknown`（外部发布）/ `disabled` |
| `new_generation_sampled` | 新代次已有有效样本 |
| `retry_pending` | 发布或撤销失败，下一刷新重试；撤销遇到非普通文件即 `revoke_failed`，不删除该路径 |

**Inspector 字段（B3-R06）**：刷新时在同一读事务内载入，读取只序列化；无可信来源的字段写 `unknown` 与原因，不推测。

| 范围 | 字段 | 来源 |
| --- | --- | --- |
| 端口 | `members`（LAG 成员）、`if_index`（ifIndex、boot_epoch、since）、`component`（堆叠成员 / 模块）、`bindings`（业务服务、角色、来源） | `port_index_map`、`port_components`、`port_bindings` + `business_services`（仅当前窗口） |
| 端口 | `operational`（状态、采样时刻、速率、错误、丢弃） | SVI / Tunnel 端口取 B2 接口状态（`b2_interface_state`）；其他端口为 `unknown`（`port_operational_values_not_published_by_b3`），历史见 `history` |
| 端口 | `live`（V2.0-C C9 / C-R01：`status`、`sampled_at`、`in_bps`/`out_bps`、`in_errors_per_s`/`out_errors_per_s`、`in_discards_per_s`/`out_discards_per_s`、`capacity_bps`、`in_utilization`/`out_utilization`、`field_sampled_at`、`valid_until`、`validity`、`continuity`、`binding`、`if_index`、`boot_epoch`、`reasons`） | 拓扑刷新时以 Workspace + 稳定 DeviceID/PortID 为主体，先按 B0/B2 归因（地址窗口、ifIndex 映射窗口、boot epoch、其他持有者窗口）解析绑定，只对当前绑定可信的端口按 `target_ip` 与当前段 ifIndex 发 3 个有界批量请求（计数器/状态/ifHighSpeed 180s、`up`、`sysUpTime`），请求后再次解析绑定，指纹变化为 `binding_changed`。速率只取当前段样本（B2-R02 规则）：地址被其他 Workspace/事件复用、同一 ifIndex 换成另一端口、快速重启（仅 sysUpTime 可见）均不借用旧绑定样本；清零 `reset`、键变化 `discontinuity`、缺样 `gap`、当前段不足 `current_segment_pending`，均给 `null` 与原因。`continuity=confirmed` 需要不连续时间、抓取状态与启动证据，缺任一为 `unverified`。容量取当前段 ifHighSpeed，缺失为 `capacity_unknown`，利用率随之为 `null`。`valid_until`=min(样本+95s, 绑定有效期)。每次刷新最多 2048 端口，超出按键稳定选择并以 `reasons.budget=port_budget_exceeded` 标明；绑定读取失败为 `binding_read_failed`、查询失败为 `query_failed`，已测端口一律 `unknown`，不保留旧速率；源未返回的已测端口为 `not_measured`；无管理地址或 ifIndex 的端口 `live=null`。其他来源未给状态的端口取计数器状态（`operational.reason=port_metrics`）。GET 只序列化已发布值，不查询 Prometheus、不触发 SNMP walk，不新增全端口高频采集 |
| 端口 | `history` | 服务端模板 `interface_traffic`、`interface_errors` 的只读查询路径（仍需 `metrics.read`） |
| 设备 | `components`（类别、槽位、型号、角色、序列号、来源、since） | `device_components`；无身份值权限时序列号置空 |
| 设备 | `freshness`（来源、观测时刻、最近成功、boot_epoch、连续性、接口完整） | `device_live_view` |
| 设备 | `infra`（资源、WAN 线路、Tunnel、SVI） | 内存中的 B2 快照，值与状态同 `/infra`；B2 关闭时 `available=false` |
| 设备 | `infra.history`（WAN 线路、Tunnel、SVI 各自的接口历史） | 有端口的条目链接服务端模板：WAN / Tunnel 为 `firewall_interface_traffic`、`firewall_interface_raw`，SVI 为 `switch_port_traffic`、`switch_port_health`；无端口不给链接；读取时由指标 API 校验归属与权限 |
| 设备 | `history` | `device_scrape_up` 与每个 Ping 目标的 `/ping/history` 路径 |

**System Health 指标（B3-R06）**：

| 组 | 指标 | 无数据时 |
| --- | --- | --- |
| 域 | 每域 `source_lag_ms`、`compute_ms`、`publication_age_ms`、`expired`、`available`；`component_states`：`ok` / `stale` / `degraded` / `unknown`（`not_yet_published`）/ `disabled` | `unknown` / null，不写 0 |
| HTTP | 每路由请求数、错误、最大时延与 P50 / P95 / P99（固定桶直方图，取桶上界并以观测最大值封顶；流式路由不计） | 无请求时 null |
| 进程 | heap、heap_sys、GC 次数、goroutines、RSS（`/proc/self/status`）、用户 / 系统 CPU 秒、CPU%（两次采样之差） | 不可读项列入 `unavailable`；首次采样 CPU% 为 null |
| SQLite | 文件大小、WAL 字节 / 峰值 / 级别与风险说明、最近检查点与截断、提交 / 失败写入计数 | WAL 超阈值时 `sqlite=degraded` |
| 缓存 / 预算 | Prometheus 查询计数、Ping 历史（singleflight 合并、等待者）、SNMP 调度、FDB / ARP 缓存、composer（事件、溢出、环条数 / 字节 / 淘汰）、SSE（打开、拒绝、撤销、resync、超大、慢客户端） | 组件未启用时不出现 |
| 发布 | 自定义 Ping 与选手目标文件 `publication`（见上表） | `disabled` |

**迁移 0015（B3-R2）**：`ping_target_windows`（配置目标与选手目标的探测授权窗口；选手键为 `player-ping|<地址>`）及 `player_seat_bindings` 地址索引。回滚使用迁移前一致性备份；旧版本不读取该表。

**迁移 0014（B3-R）**：`custom_ping_endpoint_windows`（自定义目标端点修订窗口，按现有目标回填一条窗口）与 `player_seat_bindings`（选手座位绑定，按 Workspace、座位与端口索引）。回滚使用迁移前一致性备份；旧版本不读取这两张表。
