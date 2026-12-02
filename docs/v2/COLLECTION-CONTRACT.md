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

**开启与配置**：默认关闭（`collection_enabled=false`）。开启时必须给出绝对路径的 `collection_file`（JSON，未知字段拒绝，最大 4 MiB），只在 `serve` 模式运行；文件按 `collection_reload_interval`（默认 1 m）重读，解析失败保留当前计划。每个 Workspace 必须声明 `allowed_cidrs`，目标只能是其中的单播地址，单 Workspace 至多 2000 个目标，同一地址不得重复；同一地址也不得出现在多个 Workspace（重复配置、不同凭据或角色、范围重叠一律整份拒绝，B1-R）：一个采集器只把一个地址当作一个网络端点，B1 不跨 Workspace 共享轮询，因此同一物理目标不会被倍增轮询。凭据只能经 `community_env` 或 `community_file`（文件不得对组或其他用户可读）引用，配置文件、日志、错误与 API 从不包含 community；只接受 SNMP v2c，SNMPv3 为 UNVERIFIED。

**采集周期分级**：清单（`inventory`：system、IF-MIB、LAG、ENTITY、StackWise、LLDP、CDP）与 FDB 各自独立任务，默认 300 s，下限 60 s，上限 24 h。指标类高频数据（ICMP 1–5 s、接口计数器 10–30 s）继续由 Prometheus 抓取，不由 V2 轮询；V2 不对任何目标做 5 s / 15 s 一刀切轮询。

**调度器**：两个池。正常池受全局、每 Workspace、每来源预算约束；降级任务（上次失败，或上次成功但耗时超过槽位保持时间）只在降级池启动，降级池为全局预算的 25%。正常池中的运行最多占用槽位 `min(10 s, 截止时间/2)`：到时若降级池有空位则转入降级池继续，否则被舍弃（取消，记为失败类别 `shed`，不提交），任务退避后只在降级池重试。因此从未运行过、尚不知其慢的目标也不能长期占满槽位；在途运行总数不超过全局预算加降级池；每目标预算（默认 1）计入所有运行，同一目标从不重叠。识别慢目标的代价为每个慢目标首轮占用一次槽位保持时间。到期事件进入有界就绪队列（默认 4096），满则丢弃并计数；任务仍在运行或排队时到期记为 `skipped_overlap`。每次运行有截止时间（`min(周期/2, 2 m)`）；失败按 `周期×2^(n-1)` 退避（上限 30 m），成功即复位；首次运行按任务键散列错开。计划替换按任务版本比对，未变任务保持节奏，被移除或变更的运行中任务被取消；任务版本含凭据内容的进程内随机密钥 HMAC，同名凭据轮换即替换任务，摘要从不出现在日志、API 或事件中。网络等待从不发生在 SQLite 事务内：采集完成后才以独立超时（默认 10 s）调用接入。

**提交窗口与计划代际（B1-R04）**：运行在网络阶段结束后先打开提交窗口，之后的写入（观测、刷新、邻居、FDB 发布）都在窗口内。任务已被移除或替换、已被舍弃、调度器正在停止或运行已过期时，窗口被拒绝，运行不发布任何内容（`commit_refused`）；打开窗口的运行不会再被舍弃。`Apply` 先校验整份计划（含跨 Workspace 规则与 Workspace 状态），再一次性替换（`ReplaceAll`），并且只在所有被移除或变更任务的开放窗口结束后返回——这是线性化点：返回之后旧计划的任何内容（含邻居与 FDB 缓存）都不会再发布，随后才清理被移除目标的缓存。任何失败都保留整份旧计划，状态显示 `previous_kept`（`GET /api/v2/system/collection` 的 `plan`），不存在部分新、部分旧的计划。Workspace 在窗口打开后才被停用时，接入、刷新与链路写入在同一写事务内核对 Workspace 为 active 并拒绝。每目标预算按物理目标（来源 + 地址）跨 Workspace 计算。

**SNMP 边界**：每请求超时 2 s、重试 0、GETBULK 重复数 25（tooBig 时减半）、单 GET 至多 16 个 OID、单次 walk 至多 20000 行与 2000 步、单次运行至多 4000 个请求与 16 MiB 响应。OID 不递增、原地循环立即以协议错误终止；离开子树或 endOfMibView 正常结束。

**分节语义与接入质量**：每节独立给出 complete / empty / unsupported（探针标量不存在）/ truncated / timeout / error / parse_error。只有 IF-MIB 完整、非空且行数等于 ifNumber 时才声明 `complete_interfaces`；`complete_components` 在 B1 从不声明。任一节非完整时整次接入质量为 partial（系统 GET 失败则不提交）；超时或部分 walk 从不表示端口或部件消失。

**启动纪元**：sysUpTime 与上次观测比较：同一纪元、32 位回绕（497 天周期）、重启（推算启动时刻晚于上次所见减容差）或无法判断（纪元名带 `-u` 后缀）。进程重启后纪元基线只取地址持有者的 live 观测（且是本来源对本地址的观测）；live view 只随已接受观测前进，迟到、隔离（待审）与冲突记录不会覆盖基线，没有这样的观测就没有基线（首次判定，不报重启）。

**低写刷新（B1-R03）**：内容（除 `observed_at` 外的全部字段）与质量都未变的已识别设备观测，在 15 m 刷新间隔内走 `RefreshObservation`：同一写事务内重新核对 Workspace、基准观测、来源/地址/内容/质量/纪元、设备状态、基准之后无人工决定或冲突标记、地址持有与水位，然后只推进 `devices.last_seen_at` 与 live view 的 `last_success_at`、`refresh_count`（计数 `observations_refreshed`）；不写观测日志与证据，不推进状态 revision，迟到不回滚。任何一项无法证明即 `stale_base`，按原因计入 `refresh_stale` 并立即走完整接入。live view 分开四个时间：最近完整持久化观测、最近成功采集、内容最近变化、稳定身份最近确认。隔离（待审）观测不走刷新，只在刷新间隔内、且其依赖状态不变时抑制重复提交（`intake_unchanged_suppressed`），从不视为已确认：接入事务内记下状态令牌（审查状态与处理结果、地址持有者及每个候选设备的身份状态与生命周期），每次抑制前一次只读比对；人工决定、冲突标记、退役或持有者变化后令牌不同，立即完整提交（`isolation_changed`）。内存中的提交记录在进程重启后为空，重启后第一次运行做一次完整接入，数据库中的四个时间语义不变。纪元、接口、身份、部件或质量任何变化在下一次运行即完整提交。邻居证据只在变化或保持时间过半时重交。

**邻居与 FDB**：LLDP 本端端口按 ifIndex 与名称一致或唯一名称解析；远端只按设备自报且校验过的 MAC 型 chassis ID 解析，绝不按 IP 或名称合并身份；CDP 只作未验证证据。LLDP 与 CDP 同名去重，冲突显式标记。保持时间为 3 个清单周期，过期由 `ExpireLinks` 处理；迟到证据不回滚，单向邻居保持单向。FDB（B1-R02）只取状态列明确为 learned(3) 的条目；状态缺失或不可读（`fdb_status_missing`）及其他状态（`fdb_not_learned`）从不当作已学习 MAC。每次读取在提交窗口内从数据库归属：地址持有者为 verified、未退役，其 live 观测是本来源对本地址的观测，且本次读取的 sysObjectID、sysName 相同并延续同一启动纪元时为 confirmed（条目带设备、纪元与当前纪元下 ifIndex 对应的稳定端口；映射已冻结或结束则不给端口）；否则为 unconfirmed 的独立观测（不给设备与端口，不合并，计 `fdb_unconfirmed_attribution`）。归属变化（设备替换、纪元变化、人工决定或冲突）时旧条目全部丢弃，不跨物理设备继承；部分读取只在同一 confirmed 设备与纪元内合并；不晚于上次读取的读取忽略。条目带读取时刻，并逐条绑定读取时其 ifIndex 对应的稳定端口：合并时绑定与新读取映射不一致的旧条目（模块更换、ifIndex 复用、映射冻结或恢复）被丢弃并计 `entries_dropped_port_remap`，旧条目从不因部分读取被归到另一个物理端口。

**FDB 读取时核验（B1 收口）**：缓存只保存每次读取当时证明的内容；对外读取走 `Engine.LookupFDB`，在一个只读事务内重查 Workspace 是否 active，以及每条 confirmed 归属是否仍成立（同一持有者、verified、未退役、live 观测仍是本来源对本地址且同一纪元、ifIndex 仍映射到同一稳定端口）。身份变化（人工确认/拒绝/替换、冲突标记、退役、纪元变化）后以 unconfirmed 返回、不给设备与端口；仅端口映射变化时保留设备、不给端口；两者都把原归属放入 `historical`（`identity_changed` / `port_mapping_changed`），只作历史证据。Workspace 非 active 时不返回任何位置并清空该 Workspace 的条目，重新启用后只有新的读取才会再次提供。

**FDB 发布与 Workspace 停用（B1 收口）**：FDB 只在内存，无法与 Workspace 状态同事务；发布前、发布后各读一次 Workspace 状态。线性化：发布前检查之前提交的停用 → 不发布（`fdb_publish_refused_inactive`）；两次检查之间提交的停用 → 撤回刚发布的条目（`fdb_publish_withdrawn_inactive`）；第二次检查之后提交的停用 → 排在本次发布之后，由 `LookupFDB` 在自己的只读事务里看到并不再提供。观测与邻居写入继续由事务内 `RequireActive` 拒绝；提交窗口栅栏不变。

**FDB 归属的置信度**：confirmed 只表示“系统连续性”（`evidence: system_continuity`）：同一 sysName、sysObjectID，sysUpTime 延续该地址上 verified 设备已接受的启动纪元。FDB 读取不读序列号与 ENTITY，不构成新的物理强身份证据；名称、型号相同且 uptime 与纪元相容的设备更换，要到下一次清单运行才能发现（现场限制）。缓存按每设备（50000）、每 Workspace（250000，至多 2000 台设备；多个 Workspace 持有条目时降为全局上限的等分，超出份额的 Workspace 在下次完整读取时收缩，后到的 Workspace 不会被饿死）与全局（500000 条、4000 台，实测约 470 B/条，满载约 230 MB）有界，超限截断或拒绝并计数，按 MAC 建索引，查询的最长持锁时间可观测；理论上 2000×50000 不是资源目标，不使用外部缓存数据库。共享 FDB 保留；不做 AP 定位。

**硬件端口证据（B1-R05）**：清单读取 ENTITY 后再读 `entAliasMappingIdentifier`（端口实体 → ifIndex）。只有 ENTITY 与别名映射都完整读取、且端口实体沿包含关系到根恰好经过一个 StackWise 成员实体时，接口才标记 `Interface.Component`（该成员）；从不按 ifName 或堆叠号推断。包含链断裂、成环、超过深度上限、成员嵌套，同一 ifIndex 的别名指向不同成员或部分无法证明，以及映射缺失或未完整读取，都不放置接口并计入证据缺口（`port_containment_unproven`、`entity_alias_conflict`、`entity_alias_unavailable`、`entity_alias_incomplete`、`interface_component_unmapped`）；之后按 B0 规则处理（已绑定序列号的端口缺硬件证据即冻结，成员更换则旧端口退役、新端口新建，不继承历史）。模块部件在 B1 仍不上报（部件能力 Unknown）；SNMPv3、CDP 与真实型号仍为 UNVERIFIED/Unknown。

**Prometheus / Blackbox 模板（B1）**：模板按 job 绑定可信地址标签（由 relabel 从抓取目标写入的 `target_ip` 或 `instance`、SNMP 索引 `ifIndex`；`display_name`、file_sd 元数据从不作为身份）。

| 模板 | job | 地址标签 | 表达式 |
| --- | --- | --- | --- |
| `icmp_core` / `icmp_dist` / `icmp_fw` / `icmp_fw_unit` / `icmp_srv` | `infra-{core,dist,fw,fw-unit,srv}-ping` | `target_ip` | `probe_success`（ICMP 回复）、`probe_duration_seconds`、`up`（Exporter 抓取） |
| `switch_uptime_raw` | `infra-switch-snmp` | `target_ip` | 原始 `sysUpTime` |
| `switch_port_traffic` | `infra-switch-ifmib` | `target_ip` + `ifIndex` | 2 m rate ×8、原始计数器及其源样本时刻（`timestamp()`）；horizon 为 lookback |
| `firewall_interface_traffic` | `firewall-snmp` | `instance` + `ifIndex` | 1 m rate ×8 |

ICMP 模板只能绑定 Blackbox 模块为 icmp 的固定 job（静态校验），因此应用探测（http_2xx 等）失败永远不会读成 ICMP 丢包。Exporter 抓取失败时探测样本缺失，结果为 Unknown（no_data），从不补 0；`up=0` 说明原因。

**计数器语义**（`internal/ingest/counter`）：正常、32 位回绕（同一纪元且速率在上限内）、64 位下降即 reset（Counter64 不可能在轮询间回绕）、纪元不同即重启、间隔超过上限即 gap、其余下降为无法判断；只有正常与回绕给出增量。原始值与其采样时刻保留，速率按原始采样时刻计算，不用查询求值时刻；`prom.CounterSamples` 按 `timestamp()` 序列把原始值配对到源样本时刻，并去掉 lookback 重复的同一样本（否则缺样期间会伪造零增量）；Prometheus 以 float64 存储，超过 2^53 的计数器值视为失真。

**自监控**：`GET /api/v2/system/collection`（`audit.read`；关闭时返回 `{"enabled":false}`）给出调度快照（队列、在途、峰值、按来源/类别的状态、错误类别、请求数、字节数、耗时与延迟直方图）、证据缺口、纪元判定、接入质量与处置、FDB 缓存统计；`GET /api/v2/workspaces/{ws}/collection/targets` 给出该 Workspace 每个任务的状态。统计只按固定的来源、类别、状态与错误类别聚合（错误类别至多 32 种），从不以目标地址或设备 ID 作标签；没有数据的任务显示为从未运行，不推断为健康。统计在内存中，不写 SQLite。

## B2 基础设施监控（`internal/infra`）

**开启与配置**：默认关闭（`infra_enabled=false`）。开启时必须给出绝对路径的 `infra_file` 与 `prometheus_url`；`infra_refresh_interval` 10 s–10 m，默认 30 s。文件按 Workspace 给出 ISP 线路、HA 单元、Remote OB / 业务 VLAN 条目、网关、资源目标与无线配置；未知字段拒绝，文件上限 1 MiB，ISP 16 条、B/C 每域 8 项、单元 16、网关与资源各 256，只对 active Workspace 生效。AP 目标文件必须是干净的绝对路径，且不能是 V1 的 `/etc/prometheus/targets/topology/ap-ping-targets.json`。

**刷新与读取**：每 Workspace 串行刷新，查询集合固定且有界（50/200 台 12 个请求，1000 台 4 Workspace 每个 13 个），并发 4，每请求 5 s，整次 20 s。B2 使用独立的 Prometheus 客户端（`infra.ClientLimits()`：MaxSeries 20000、MaxSamples 1e6、64 MiB、5 s），不占用 B0 查询底座的预算。刷新完成后以原子指针发布不可变快照（完整版与脱敏版）；`GET /api/v2/workspaces/{ws}/infra`（`snapshot.read`）只读内存、只计算年龄，不发起任何 I/O；超过 3 × 刷新间隔为 Stale；关闭或尚未发布返回 503。没有 `inventory.identity_values` 的主体看到的 IPv4 与 MAC 一律替换为进程内 HMAC 令牌（`addr-…` / `mac-…`），同一地址在同一进程内令牌稳定，密钥不出进程。

**原始样本与速率**：所有速率都由 range-vector 原始样本经 `counter` 包分类计算，不使用 Prometheus `rate()` 的 reset 修复，不补 0。大于 2^53 的值、重复样本时刻视为无效；计数器下降、`ifCounterDiscontinuityTime` 变化或无效值所在窗口不给速率，而不是生成尖峰。趋势固定 15 min、30 s 步长。

**状态**：Healthy / Degraded / Down / Unknown / Stale / Pending / Unconfigured / Historical。缺样、查询失败与来源截断是 Unknown 或 Stale，不会显示为 0 或 Down。

| 域 | 来源（job / 地址标签） | 指标与方向 | 单位 | 窗口 / 新鲜度 | 规则 |
| --- | --- | --- | --- | --- | --- |
| WAN（B2-1/B2-2） | `firewall-snmp` / `instance` + `ifIndex` | `ifHCInOctets` = 下行，`ifHCOutOctets` = 上行 | bit/s（×8） | 1 m 窗口（与 V1 `rate(...[1m])*8` 同口径）；当前值 60 s 或 3 次抓取后过期 | 线路身份冻结为 metric_target + metric_ifindex；VIP / 单元视图去重，仅 logical 计入总和；容量按方向，任一方向缺失即总利用率不显示，绝不默认 1 Gbps |
| HA（B2-3） | `infra-fw-ha-snmp` / `target_ip` | `sysHAStatus`（4 master、3 backup…） | 枚举 | 180 s | 角色只来自 sysHAStatus，Ping 只作为附注（`unit_icmp_down_ha_fresh`、`vip_down_units_up`）；normal / standby_faulty / dual_active_suspected / no_active / mode_mismatch / single_unit / unknown |
| Remote OB（B2-4） | `firewall-snmp` / `instance` | 隧道接口 In/Out、`ifOperStatus`、`ifCounterDiscontinuityTime`、`up` | bit/s | 步进模式，回看 35 s；40 s 过期 | 接口、运行状态、流量、SA、出口 ISP 五项事实分开；SA 固定 `unverified`，出口 ISP `unknown` |
| 业务 VLAN SVI（B2-5） | `infra-switch-ifmib` / `target_ip` | SVI In/Out 等 | bit/s | 95 s 过期 | 只取 SVI 本身，不求 trunk 和；ifIndex 改变只取最新，名称多义报 `interface_name_ambiguous` |
| 网关 ICMP（B2-6） | Blackbox ICMP job / `target_ip` | `probe_success`、`probe_icmp_duration_seconds{phase="rtt"}` | 比率、ms | 60 s 窗口；15 s 过期 | 有效样本 = 同一时刻 `up==1` 的 probe；≥3 个有效样本才给丢包率；连续 3 次失败为 down |
| 资源（B2-6） | `infra-switch-resources`、`infra-switch-ifmib`、`infra-*-snmp` | Cisco `cpmCPUTotal5minRev`（取最大）、处理器内存池、`sysUpTime`÷100、错误/丢弃端口数 | %、字节、s、个 | 360 s / 1800 s / 5 m | 仅 V1 已有证据的厂商；其他为 Unsupported；堆叠为 `stack_capability_unproven` |
| 无线（B2-7） | `unifi` / `unpoller_device_info{type="uap"}`；AP ICMP `infra-ap-ping` | 控制器视角与 AP ICMP 分开 | — | 控制器信息 90 s | 合同为 `fixture_only_unverified`；AP 目标按 MAC/IP 去重、代际递增、原子发布；读取失败保留上一组、1 h 后过期；≥10 个目标下降 ≥50% 需两次连续确认 |

**WAN 清单（B2-1，迁移 0011）**：手工固定（target + ifIndex）、自动发现（与 V1 `discover-isp-targets.py` 一致的判定，附 V2 证据 `route_ifindex_wan_filter` 等）、两者合并与仅有名称的 `manual_unbound`。线路状态 current / stale（目标最近一次发现不完整、失败或过旧时保留最后已知良好）/ historical（端口变更、设备替换、移除，保留至 64 条）/ unbound。清单只在内容变化时写入（生成号 +1，并发变化拒绝而非覆盖），未变化的刷新只用读事务判定。WAN 发现结果只在采集提交窗口内、epoch 校验之后由采集引擎提交；端口只绑定已确认的归属。

**比 V1 更严格的规则（已标注）**：见 [V1 兼容矩阵](V1-COMPATIBILITY-MATRIX.md) 的 B2 对照表。
