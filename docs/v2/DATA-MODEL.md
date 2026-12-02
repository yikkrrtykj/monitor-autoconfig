# V2 数据模型

所有事务实体以不可变 `workspace_id` 分区。跨实体主外键纳入 Workspace，所有查询和变更使用鉴权后的 Workspace；模板复制创建新 ID。时间存 UTC，设备时间、观测时间和接收时间独立，顺序由事务内事件序列解决。标识不得从可重用的网络地址推导。

| 实体 | 所需字段和约束 |
| --- | --- |
| Workspace / workspace_config | 不可变 ID、名称、模式、状态；单调配置版本、schema 版本、来源与审计；一次事务更新活动配置版本和审计 |
| Device / device_identity / management_address | 内部 ID、类型、生命周期；Chassis ID/序列号/系统类型等证据保留出处、置信度、有效窗；管理地址带起止时间；IP 复用新建身份或记待确认 |
| Port / port_index | 设备内稳定 Port ID、规范化接口标识、历史名称及映射 ifIndex 的时段/设备启动代；多义映射保持未知 |
| Link / link_evidence | 两端稳定端口及类型；来源、出现时间、过期时间、观测代；缺证据、端点换线、互斥或冲突不延续错误边；FDB 可达证据单独存 |
| BusinessService / port_binding | 独立业务 ID、角色、冗余、端口映射、来源和有效窗；变更保留旧绑定 |
| Incident / event / incident_evidence | 稳定 ID、时间范围、等级、已确认/疑似/未知根因、来源证据引用；保留原始去重键与时间戳，恢复只关联有效事件 |
| Snapshot / topology_checkpoint | Workspace 与代次、单调版本、生成时间、源水位、TTL、有界增量序列；断点由同一 Workspace/代次的快照恢复 |
| audit_log / report | 主体、作用域、操作、时间、结果、安全变更摘要；报告附数据范围、证据引用、模板或 AI 来源 |

V2.0 开始写上下线/身份、拓扑边、端口绑定、Workspace 配置与原始告警。拓扑按变更日志加周期检查点，重放选择目标时刻前最新一致检查点再应用同序列变更。V2.1 开始写原始 Syslog/Trap 及关联事件，V2.2 开始写报告。关系状态和回放水位同事务更新，查询用稳定 ID 与 `workspace_id + time/sequence` 索引。Prometheus 序列与历史身份映射独立，查询历史以当时映射归属。

## SQLite 持久性

设置 `journal_mode=WAL`，写连接池上限 1、可取消的写预算、每连接 `foreign_keys=ON`、有界 `busy_timeout`。重要配置、审计和事件默认以 `synchronous=FULL` 作为持久性验证档，`NORMAL` 对照用于评估吞吐与可接受的断电数据损失。开发入口使用本地文件系统，短读取事务，记录 WAL 体积、checkpoint 阻塞和剩余磁盘，磁盘满时明确失败并保留既有事务。迁移按 schema 版本和事务运行，未知新版本停写。备份在一个固定读快照内校验后按页流式加密写出，任何时刻磁盘和内存中都没有完整明文库；写后流式认证校验，结果持久化后才登记可用（V2.0-A F-04 实际架构，详见[安全合同](SECURITY-CONTRACT.md)）。WAL 长期维护见下文“WAL 维护（B0-2）”。稳定合同与最终基准阈值分开登记。 [SQLite PRAGMA](https://sqlite.org/pragma.html)

Template 剥离历史及凭据；Backup 包含恢复所需状态并严格加密保护；Archive 的每个组件均须验证仅含授权 Workspace。单场归档保有 workspace.db、metrics/、topology/、reports/、config/、manifest.json 和 SHA256SUMS。详见[恢复与归档](MIGRATION-ROLLBACK.md)。

## Workspace、健康与配置事务补充

Workspace 持久化 remote_ob.enabled 与 Business VLAN 显示策略。新建默认和 V1 导入采用不同分支，已有映射与明确启用状态不得静默消失。保留启用无有效映射的 Unconfigured。

Network Health 为 Normal、Degraded、Critical 或 Unknown；Coverage 另存必要来源、每源采集时间、Fresh/Stale/Unknown 和缺失原因。网络故障与覆盖盲区可同在。AP Controller 状态与 ICMP 分列，AP 和选手分母与基础设施隔离。

在同一 SQLite 写事务中，使用 workspace_id 与 expected_revision 条件更新候选，检查受影响行数，生成一致快照并提交 operation 和审计。差异冲突返回可复核的脱敏 Diff，失败不覆盖活动配置。operation 有界复查，区分 Pending 和明确失败，恢复结果独立保存；任务幂等并可按 ID 续查。见 [Frontend Contract](FRONTEND-CONTRACT.md)。

## 稳定身份规则（V2.0-A，Owner 已确认原则，实现不得放宽）

| 证据 | 强度 | 用途 |
| --- | --- | --- |
| 机箱序列号（限定厂商作用域，排除空值、占位值和重复字符） | 强 | 认定同一设备 |
| 经过验证的 LLDP 本机 Chassis ID（排除全零、广播、组播） | 强 | 认定同一设备；解析链路对端 |
| sysObjectID | 弱 | 型号一致性校验 |
| 管理 IP、Hostname、单一 ifIndex、未验证 MAC | 弱 | 仅作历史与展示，不能合并历史 |

1. 强证据唯一命中一个设备时归属该设备。命中多个设备、同类强证据值冲突、型号不一致或该设备处于冲突状态时，一律进入待确认，不改动任何设备。
2. 无强命中而带新的强证据时：地址由一台已验证设备持有，视为设备更换或地址复用，新建设备并把地址从旧设备迁出，不继承历史；地址由临时设备持有，进入待确认。
3. 只有弱证据：命中已有地址或 Hostname 时进入待确认；都不命中时新建临时设备（provisional）。相同的待确认请求去重，不重复创建。
4. 管理地址、Hostname 和证据各按有效窗保存。同一活动地址、同一活动强证据只能属于一台设备，由唯一索引强制。
5. 端口身份 = 设备 + 规范化接口名：Cisco 缩写只在其后紧跟数字时展开，并区分 LAG、物理和逻辑接口。
   - ifIndex 只是按启动代际有效的映射。重启后 ifIndex 改变时保持端口身份；同一 ifIndex 被其他端口占用时先释放旧映射。
   - 名称改变或模块更换不按 ifIndex 合并：完整接口表中缺失的端口标为 absent，从不删除，名称恢复时复用原身份。
   - 同一次采集中出现重名，或同名但类型改变，两者都不映射并进入待确认。
6. 链路只连接两端均已解析的稳定端口，对端以强 Chassis ID 唯一解析，否则进入待确认。端口改接到其他对端时，旧链路立即过期。证据超时后链路标为过期，不延续、不删除。
7. Unknown、临时、冲突或待确认的身份不得进入任何自动删除或退役流程（`RetirementEligible` 仅对 verified 且不可达的设备成立）。
8. 设备更换后的历史归属、模块更换后的端口对应等仍有实质歧义的情形，一律 fail-closed 进入待确认，由 Owner 在独立审查中确认规则后再扩展。
9. Owner 已确认的四条策略：
   - 临时设备上出现新的强证据：进入待确认，不自动升级为 verified。
   - Chassis ID 相同而序列号改变：进入待确认，并把设备标为冲突。
   - 模块更换导致接口改名：按新端口建立身份，旧端口在完整接口表中标为 absent。
   - 管理地址被另一台持有有效序列号的设备复用：视为设备更换，新建设备并迁出地址；同时出现强证据冲突时进入待确认。
10. 厂商作用域（F-05）：序列号作用域取规范厂商名，来源依次为 sysObjectID 企业号、精确别名表（`VendorRegistryVersion` 版本化）。原始厂商文本始终保留在观测记录中。两种来源矛盾时进入待确认；无法识别厂商的序列号只作弱历史（scope `unscoped`），不同未知厂商永不合并。Chassis ID 只有 LLDP 子类型为 MAC 且已验证时才是强证据。
11. 观测与实时视图（F-09 / R-03）：实时观测与稳定身份、稳定端口及其历史分离。
    - 每次观测写入 `device_observations`：处理结果（created / attached / provisional_refresh / isolated / late）、连续性、启动代际、是否完整遍历，以及完整接口明细（名称、ifIndex、类型、LAG 父口）。0004 之前的记录只有接口数量，标为 `legacy_count_only`，不重建、不删除。
    - `device_live_view` 保存每台设备最新一次被接受的观测，经设备详情的 `live_observation` 提供。
    - 弱连续条件（临时设备、无强证据、Hostname 相同且唯一、sysObjectID 相同）下只更新 `last_seen_at` 和实时视图，连续性标为 `weak_consistent`。它不是物理连续性的证明：外观相同的替换设备也只会改变实时视图。弱证据从不创建或修改稳定端口、ifIndex 映射及其历史，不改身份证据和地址。
    - 稳定端口只在设备首次被创建时，或在强身份（attach）下维护。
    - 待确认期间的观测记为 isolated，不挂到任何设备，也不进入实时视图；迟到观测记为 late，不回退实时视图。
    - 迟到观测的水位（R-09）：除目标设备自身的 `last_seen_at` 外，还核对地址与链路的历史，而不仅是当前状态。

      地址水位取以下两者中较晚者：其他设备在该地址上每一段已结束窗口的结束时间，以及当前持有者的 `last_seen_at`。链路水位取以下两者：两个端口上其他任何状态链路的 `last_seen`；同一对端口只剩已过期链路时，取其 `last_seen`。时间相等时以已记录状态为准。水位只依赖按变化记录的历史行，不保留原始高频观测；迁移 0006 增加的索引把查询限定在一个地址或两个端口的历史内。

      若观测不晚于地址水位：
      - 附着或刷新记为 late，保留证据但不改变任何状态；
      - 新身份照常创建，但不取得该地址（事件 `late_address_not_applied`）。

      待确认记录总会保存证据，但只有当观测不早于设备最近一次被接受的观测时，才把该设备标为冲突。邻居观测若不晚于链路水位，则不改接、不过期新链路，也不复活已过期的链路（事件 `link_observation_late`）。更新的观测仍可重新启用已释放的地址，或以新的链路窗口重新启用已过期的链路。
    - 观测记录按行数（50 000）、时长（7 天）和每 Workspace 字节预算（256 MiB）三重上限保留；实时视图不随之删除。含 200 个接口的一行约 9.7 KB。
12. 待确认生命周期（F-08）：每条记录带 `conflict_type`、`evidence_key`（相同证据去重并累计 `occurrences`、`first_seen`、`last_seen`）、`resolution`（confirmed_same / confirmed_replacement / kept_separate / evidence_rejected / superseded）、处理人、处理时间和审计序号。已处理记录由触发器冻结。待确认总数有上限 `MaxPendingReviews`，超出的计数记入 `workspace_state.review_overflow`，不静默丢弃。分阶段（Owner 决定）：
    - A（本批）：数据合同、生命周期、冲突记录、状态隔离、证据保留、权限与审计合同。
    - B 前置（B0-1 已实现，见下文“身份确认工作流”）：最小身份确认与拒绝能力、冲突处理入口、设备替换确认、防止未经授权的历史合并；启用真实采集前必须具备。
    - C：完整管理 API/UI、React 管理页面、冲突证据可视化。

## 正式 Schema（V2.0-A）

迁移位于 `internal/storage/migrations/`，按版本号连续编号，每个迁移连同登记行和 `user_version` 在一个事务内完成。已应用迁移的校验和变化即判定完整性失败。遇到未知的更高版本，以只读方式打开并停止写入。

- `0001_core`：
  - Workspace 与配置修订。
  - 设备、证据、管理地址、端口、ifIndex 映射、端口名、LAG 成员、链路与证据。
  - 业务服务与端口绑定、待确认队列、变更日志、采集水位与目标状态、快照。
  - 主体、角色绑定、大屏凭据、会话、审计、备份登记。
- `0002_v1_import`：导入记录与 DNS 探测代次历史。
- `0003_remediation`：
  - `workspace_state`：每个改变 Workspace 状态的写事务递增 `revision`，快照据此排序。
  - 快照的 `state_revision`、设备的 `last_seen_at`、`device_observations`。
  - 待确认生命周期字段、去重唯一索引与一致性触发器。
  - `audit_anchors` 与带锚点的审计保留规则。
  - 既有证据按厂商注册表重新确定作用域；未知厂商降为弱证据；规范化后发生碰撞的记为 `migration_collision` 待确认，并把相关设备标为冲突；缺少强证据的设备退回 provisional。
- `0004_observation_detail`：观测接口明细、启动代际与完整遍历标志，`device_live_view`。
- `0005_time_order`：把所有存储时间改写为统一的定宽形式（见下），时刻不变。只追加、带哈希链的 `audit_log`、`audit_anchors` 保持原样，其按时长保留时用 `julianday()` 比较。
- `0006_history_watermarks`：地址与链路历史水位的索引。
- `0009_duplicate_ifindex`（B0-R11）：按 0007 的方式重建 `identity_reviews`，增加冲突类型 `duplicate_if_index`，逐行原样复制并保留 revision。`identity_decisions` 先复制保存、删除，再以相同定义与触发器重建并复制回来，任何时刻都没有缺父行的子行。
- `0010_observation_refresh`（B1-R03）：`device_live_view` 追加 `last_success_at`、`content_fingerprint`、`content_changed_at`、`identity_confirmed_at`、`refresh_count`，并以既有 `observed_at` 回填前两个时间。四个时间分别表示：最近完整持久化观测（`observed_at` 与 `observation_seq`）、最近成功采集（完整观测或低写刷新）、内容最近变化、稳定身份最近确认。低写刷新只推进 `devices.last_seen_at` 与 `last_success_at`/`refresh_count`，不写观测日志、证据、地址、端口或身份状态，也不推进 Workspace 状态 revision；每次刷新在同一写事务内重新核对 Workspace 为 active、基准观测仍是该设备的 live 观测、来源/地址/内容/质量/epoch 一致、设备未退役未冲突、基准之后没有人工决定或冲突标记（`devices.updated_at`）、地址仍由该设备持有且晚于地址水位，任何一项不成立即返回 `stale_base` 由调用方走完整 intake；不晚于最近成功时间的刷新返回 `late`，不写入、不回滚。
- `0011_infra_wan_inventory`（B2-1）：每个 Workspace 一行 ISP / WAN 清单文档（线路冻结身份 metric_target + metric_ifindex、稳定的设备/端口绑定、generation、valid_from、证据，以及每个发现目标的状态与最近一次完整成功时间）。内容不变不写；变化时 generation +1，基准 generation 不一致即拒绝（不覆盖并发修改）；重启后保留最后已知良好清单及真实的最近成功时间，绝不从文件时间推断。结束的线路保留为 historical 条目（上限 64）。文档上限 1 MiB，`json_valid` 约束；Workspace 删除级联。纯新增，不修改既有表。
- `0008_binding_history`（B0-R05）：管理地址与 ifIndex 历史按时间的索引（有界读取），以及地址的时间索引（排他检查）。
- `0007_b0_readiness`：
  - 重建 `identity_reviews`（逐行原样复制）：增加 `revision` 与 Stack/组件冲突类型，0003/0005 的索引和生命周期触发器原样重建；
  - `identity_decisions`：决定记录，只追加，`(workspace_id, request_key)` 与 `(workspace_id, review_id)` 唯一；
  - `device_components`、`port_components`：Stack 成员、模块及端口所在硬件的有效窗；
  - `principals.authz_version`；
  - `device_observations` 增加 `fingerprint`、`collector`、`quality`（既有行为空/`unspecified`，不重建）。

## 时间表示（R-08）

所有存储与对外时间均为 UTC 的 RFC 3339，小数秒固定 9 位（`2006-01-02T15:04:05.000000000Z`），长度一致，因此 SQL 中的文本比较、排序和 CHECK 约束都与时间先后一致。解析同时接受 schema 5 之前省略末尾 0 的形式。

迁移只由 `serve`（启动时）或 `migrate` 执行，且须先取得独占的 schema 锁；其他命令要求库已是当前 schema，从不创建或迁移数据库（见[安全合同](SECURITY-CONTRACT.md)“数据目录所有权”）。

## 快照发布（F-01）

快照由每个 Workspace 唯一的生成器产生：数据变更通知或定时复查触发，在一个读事务中读取 `workspace_state.revision` 与全部输入。内容变化时先持久化新版本、再以原子指针发布；内容不变只更新 `checked_at`，不写库。旧的计算结果永远不会覆盖修订号更新的快照。持久化失败时保留已发布版本并报告错误。`GET` 只读已发布的快照，不计算、不写库、不创建版本；首次发布前返回 503。重启后先发布最后一个持久化版本（标记 `restored`），再重新计算。

读取时按当前时间判断发布是否过期（R-05）：超过 `expires_at` 仍未成功复查时，返回 `freshness: stale`，`network_health` 为 `unknown`，原计算值保留在 `last_known_network_health` 供诊断。这表示监控系统本身的状况，不是网络故障。刷新失败期间带 `refresh_failed` 与 `refresh_failing_since`。已发布对象本身不可变，读取从不写库；重启恢复的快照同样适用。快照正文中的来源新鲜度等字段反映 `checked_at` 时的状态。Workspace 名称属于发布正文，大屏不再单独查询。

## 列表分页（F-07）

所有列表按唯一稳定键做 keyset 分页：默认 100、最大 500。游标由服务端 HMAC 签名，绑定 Workspace、列表和过滤条件，篡改或换用即返回 400；签名密钥按进程生成，重启后游标失效，客户端从第一页重新开始。历史与证据按整页批量查询。

所有表均为 STRICT。跨实体外键都包含 `workspace_id`。配置更新以 `expected_revision` 条件写入：修订号与配置行在同一事务内提交，冲突返回 409，不覆盖活动配置。

## 身份确认工作流（B0-1，F-08 B 前置）

- 入口：`GET /api/v2/workspaces/{ws}/identity-reviews/{id}`（结构化证据与候选设备摘要，需 `inventory.reviews.read` 与 `inventory.identity_values`）、`POST …/identity-reviews/{id}/decisions`（`inventory.reviews.resolve`，Operator 本 WS 与 Admin），以及 CLI `review-list`、`review-show`、`review-resolve -actor <用户>`。不提供 React 页面（V2.0-C）。
- 决定：`confirmed_same`（把待确认观测归入一台候选设备）、`confirmed_replacement`（新建设备，被替换设备交出地址与本观测证明的证据窗口，历史留在原设备）、`kept_separate`、`evidence_rejected`（均不应用任何变化）。组件类待确认与迁移碰撞只接受后两者；端口类型冲突接受 `confirmed_same`（采用新类型）与拒绝。
- 一个写事务内完成：在事务中按当前权限重新授权、核对 `revision`（每次新出现同一冲突都递增）、应用、写审计并取得序号、冻结待确认记录、写入 `identity_decisions`、记录变更事件、递增 Workspace 修订。
- 幂等：`request_key` 相同且参数相同返回已记录结果（仍需授权）；相同键不同参数、已处理记录上的第二个决定、过期 revision 均返回 409。
- 禁止未经授权合并：观测中的任何强证据或 Stack 成员序列号仍由另一台设备持有时，`confirmed_same` 被拒绝；替换只能释放被替换设备自己的证据。确认不得回退状态：证据早于目标设备最新已接受观测或地址水位时拒绝确认，只能拒绝或保留。冲突标记只在没有其他待确认记录指向该设备时解除。已拒绝的证据与决定永久保留。端口类待确认处理后，只有在没有其他待确认记录指向该端口时才解除端口冻结（B0-R08）。人工确认经同一套部件与端口规则应用观测，不能绕过硬件证据缺失的冻结。

## Stack 与模块身份（B0-3）

- 观测可带 `components`（`stack_member` 或 `module`，槽位、序列号、型号、Stack 角色）与 `complete_components`，接口以 `component` 引用所在部件。
- 设备身份：只有 Stack 成员序列号与机箱序列号参与，模块序列号不参与（备件可在设备间移动）。主设备切换（机箱序列号或 Stack MAC 变化）只在下列条件同时成立时视为同一 Stack：观测列出成员、设备已有活动成员、新的主设备序列号是已知成员、至少一半已知成员仍在、没有成员序列号属于其他设备。否则进入 `stack_continuity_unproven`；独立设备上报另一 Stack 的成员序列号进入 `stack_member_conflict`；成员序列号分属多台设备时进入待确认并标记冲突。
- 部件有效窗：同一序列号换槽位为移动或成员编号变化（事件 `stack_member_renumbered`/`component_moved`），同一槽位换序列号为替换，只有完整部件清单才关闭未上报的部件。同一观测中槽位重复或序列号重复、同序列号不同型号、序列号已在另一设备活动，均进入 `component_conflict`，不应用该部件。已知序列号不再上报（证据缺失）时保留原窗口、冻结其端口并进入 `component_evidence_missing`。
- 硬件证据缺失（B0-R04）：已绑定硬件序列号的端口，在本次观测中缺少硬件证据时被冻结。缺失的情形包括：接口没有部件引用、只有接口表、已知模块不在不完整的部件清单中、完整部件清单为空（空清单不关闭任何部件）、所在部件序列号缺失或矛盾。冻结时：
  - 不改端口的硬件身份；
  - 结束其当前 ifIndex 映射窗口（事件 `ifindex_unverified`），冻结期间的指标不归属该端口，其他接口占用该 ifIndex 也不需要释放任何映射；
  - 保留其 LAG 成员关系（完整遍历不会因无法解析冻结端口而结束成员关系）；
  - 设备的实时观测照常记录，端口进入 `component_evidence_missing` 待确认；
  - 同一硬件序列号重新出现时，端口以新的映射窗口恢复，历史中保留冻结间隙。
- 同一次遍历中的 ifIndex 歧义（B0-R11）：
  - 一个 ifIndex 被同一次观测中的多个接口报告时，不建立任何映射，相关端口当前的映射窗口结束，保留观测证据，并为每个 ifIndex 开出一条 `duplicate_if_index` 待确认。
  - 接口按名称键的固定顺序处理，来源的遍历顺序不决定任何结果（映射、事件与待确认相同）。
  - 处于 conflict 状态的端口与冻结端口相同：进入或保持 conflict 时结束其映射窗口，不提供指标归属，保留 LAG 成员关系；待确认处理后以新的映射窗口恢复。
- 端口硬件：端口记录所在部件的序列号。同名接口出现在不同序列号上即为不同硬件：旧端口变为 absent、释放名称键（保留全部历史与名称）、结束 ifIndex 映射、LAG 成员与活动链路，再建立新端口身份；业务绑定留在旧端口上，迁移属于配置决定。没有旧证据的端口首次取得部件证据时直接绑定（缺少旧证据不等于发生变化）。成员编号变化导致接口改名时按名称规则建立新端口，不按序列号合并。
- 夹具与能力边界见 `fixtures/v2/b0-stack/` 与[采集合同](COLLECTION-CONTRACT.md)。

## WAL 维护（B0-2，F-12）

- 写连接 `wal_autocheckpoint=0`：任何提交都不在请求路径执行 checkpoint。`journal_size_limit` 默认 64 MiB。
- 唯一的 checkpoint 执行者是 `serve` 内的后台维护（`wal_checkpoint_interval`，默认 10 s），使用独立的 `query_only` 连接：WAL 有帧时执行 PASSIVE（`busy_timeout=0`，从不等待，也不阻塞读写）。
- WAL 超过 `wal_truncate_bytes`（64 MiB）时升级为 TRUNCATE，即使 PASSIVE 因读事务持续重叠而无法到达日志末尾（checkpoint 饥饿）。TRUNCATE 只等待已打开的读事务，最长 `wal_truncate_wait`（默认 50 ms，上限 2 s）：日志完全回填后新开始的读事务读取数据库文件，不再占用日志。等待期间写入最多被推迟这么久；超时记为 busy，下一周期再试，不循环。B0 的 1000 台隔离运行中未加升级时峰值 WAL 达 856 MiB，即由此问题导致（见[性能合同](PERFORMANCE-CONTRACT.md)）。
- 状态机（B0-R07）：PASSIVE 或 TRUNCATE 任一出错即为 failing 并退避，只有无错误的一轮才是 ok；`risk` 用一句话说明非 ok 的原因，System Health、CLI 与日志使用同一文本。`wal_hard_limit_bytes` 是告警阈值（critical），不是容量上限，不会拒绝写入；磁盘容量仍为独立的生产门禁。
- PASSIVE 未到达日志末尾即“被阻塞”：记录活动读事务数、最老读事务的时长与类别（`read`、`backup`），超过 `wal_blocked_warn` 告警一次。错误（含磁盘满）记录时间与内容，按 2 的幂退避至 `wal_max_backoff`；超过 `wal_hard_limit_bytes`（1 GiB）为 critical。
- 状态（level、WAL/DB 大小与峰值、最近一次及最近一次 TRUNCATE 结果、计数、退避、阻塞起点、读事务）经 `GET /api/v2/system/storage` 与 CLI `wal-status` 提供。退出时尝试一次 TRUNCATE。

## 观测接入合同（B0-6）

真实采集器只能经 `internal/ingest/intake` 交付观测（CLI `observe` 用于冒烟）：来源须在允许名单内；带 Workspace、采集器标识与质量（complete、partial、timeout、error）；`observed_at` 不得超前接收时钟 2 分钟以上、不得早于 24 小时；编码后不超过 1 MiB。质量不是 complete 时撤销完整遍历声明，因此不会把端口或部件标为缺失。内容指纹在同一写事务内去重：重复交付不改变任何状态，返回原记录序号。之后的处理完全由清单规则决定（强弱证据、迟到水位、待确认、端口历史），接入层无法绕过。
