# 版本退出门禁

| 门禁 | 本阶段验收证据 | 未满足处置 |
| --- | --- | --- |
| 固定 V1 | 远端 commit/tree、main CI、最新生产回执和缺口矩阵；#39 长期非阻塞 | 入口状态与 V1 阻断需先处置 |
| 冻结合同 | 31 项主表（30 项锁定 + Owner 新增双语前端）、兼容审计、ADR、文档链接、无线依赖/退役和六视图规格 | 解决冲突后重新审阅 |
| fixture | 绑定版本、分类与哈希；确定性离线回放成功；现场缺口明确来源和等级 | 报告失败或现场待补 |
| 性能基线 | 可重复 V1 工具、日志与样本窗口；已有现场缺证为 PENDING | 缺生产基准不能声称现场达标 |
| SQLite 候选 | WAL/单写池、竞争、FULL/NORMAL、checkpoint、备份、崩溃、磁盘不足、双架构静态与独立 race | 任何失败保留候选，未验场景单独列证据；当前仅验证进程退出恢复，物理掉电/撕裂写与 arm64 原生运行为 UNVERIFIED，于目标硬件补证 |
| Phase 0 交付 | 只含合同、回放和隔离工具；精确 Draft PR、适用 CI、独立代码/安全审查和 Owner 决定 | 完整证据才可写 PASS；其余为 PARTIAL_PASS |

## 现场证据延期

Phase 0 现场证据缺失时默认保持 PENDING。真实赛事期间可提议延期至 V2.0 性能对照前，至少在生产验收和切换前补齐。须由 Owner 在关联 Issue 明确批准，记录缺失样本、延期原因、隔离措施、风险、最晚补齐阶段和负责人。唯有获准的范围可在 Phase 0 退出时标为批准延期；其值仍属 PENDING。

经过单独授权的隔离开发使用脱敏回放和合成数据，不连接生产、不提升采集负载，也不把隔离结果用于证明现场对等。V1 API 和页面延迟、真实数据新鲜度、进程及宿主机资源记录缺失时，现场性能对照及生产切换保持阻塞。合并许可、隔离实施授权和生产切换各自批准。

## V2.0 及以后

1. Phase 0 Owner 授权后，六视图 [Prototype Gate](FRONTEND-CONTRACT.md) 先做交互样板、固定夹具和多分辨率截图，由 Owner 签字后再批量实现页面。设备/存储适配、共享 FDB 和 AP 目标解耦按各自验收，保留任何无线采集、告警、历史数据和其他领域依赖。
2. V2.0 上线前通过 V1 对等（仅批准退役项除外）、72h 影子比对、性能、旧数据导入与分级回滚、双架构和独立竞态任务、离线零外部请求、台前电视墙可读性及大屏服务端权限，以及**中英文双语验收**：
   * Prototype Gate 提供中英文样板；
   * Playwright 覆盖双语切换、语言持久化、大屏独立语言、翻译 Key 完整性与多分辨率布局；
   * 1080p / 1440p / 4K 大屏及移动端双语验收；
   * 离线零外部翻译与字体请求；
   * 不存在遗漏的产品界面翻译（[Frontend Contract 4.4](FRONTEND-CONTRACT.md)）。生产切换须获单独授权。
3. V2.1 完成现场排障闭环与发现延迟实测；V2.2 启动前 V2.1 至少稳定运行两场真实赛事；V2.3+ 以实际容量证据启动。

## 当前状态

Phase 0：Owner 已批准 **PHASE 0 EXIT APPROVED WITH DEFERRALS**，PR #161 已合并（`5a809c2`）。历史验收结果保留 PARTIAL_PASS，批准延期 D1–D5 见 [#160 决定记录](https://github.com/yikkrrtykj/monitor-autoconfig/issues/160#issuecomment-7290640663)。这些延期只解除隔离开发的阻塞，V2.0 性能对照、相关现场对等验收和生产切换门禁维持原状。人工安全签署须在生产发布前完成。

V2.0-A：**COMPLETE WITH DEFERRALS**，PR #163 已合并（`9393d43`），审查与整改记录见 [#162](https://github.com/yikkrrtykj/monitor-autoconfig/issues/162)。

V2.0-B0（B 入口资格与底座加固，[#164](https://github.com/yikkrrtykj/monitor-autoconfig/issues/164)）已合并（#165，独立复审 PASS WITH DEFERRALS）：**V2.0-B0 MERGED / B ENTRY QUALIFIED WITH DEFERRALS**。B0 关闭了 [路线图](MASTER-ROADMAP.md) 所列 B 前置门禁；延期项（Stack/模块现场能力 Unknown、真实采集标签核验、观测归属时间差、ABA 边界）保留。正式 B 第一批次 B1（采集运行时与真实协议接入，[#167](https://github.com/yikkrrtykj/monitor-autoconfig/issues/167)）已授权隔离开发：**V2.0-B1 MERGE HOLD / V2.0-B2 IMPLEMENTATION HOLD / PRODUCTION HOLD**。生产门禁（恢复目录安全约束、swap、core dump、备份容量预警）与 D1–D5 维持原状。开发代理的自审不算独立审查。Owner 于 2026-12 将中英文双语前端（zh-CN / en-US）列为 V2.0 正式需求：B0 冻结国际化合同（[Frontend Contract 4.4](FRONTEND-CONTRACT.md)），C 建立基础，D 覆盖六视图与大屏，E 双语发布验收；B0 不开发 React 页面。

V2.0-B1 / B2 已按各自 PR 合并（#171、#173）。V2.0-B3（Ping/DNS、历史、FDB 证据、选手与赛事、骨干拓扑、统一快照、SSE、System Health，[#174](https://github.com/yikkrrtykj/monitor-autoconfig/issues/174)，Draft PR #175）在隔离环境开发；独立复审结论 PARTIAL_PASS，R01–R06 整改已在 PR #175 交付；定向复审的四项收口（B3-R2-1…4）及授权窗口生命周期收口（B3-R3）以追加提交交付，待 CI 与独立复审：**V2.0-B3 MERGE HOLD / V2.0-B EXIT QUALIFICATION HOLD / V2.0-C IMPLEMENTATION HOLD / PRODUCTION HOLD**。B3 运行时生产默认关闭，V2 AP 自动目标发布保持关闭，D1–D5 保持 OPEN。

### V2.0-B 退出资格矩阵

本表记录 B 退出的证据位置与状态，不代替独立复审与 Owner 决定。“隔离验证”指本地与 CI 的合成 / 真实组件测试，不是现场证据。

| 项 | 证据 | 状态 |
| --- | --- | --- |
| B0 底座（身份、归属、WAL、观测接入） | #165；独立复审 PASS WITH DEFERRALS | 已合并 |
| B1 采集运行时 | #171；真实 SNMP agent、Prometheus / Blackbox 适配 | 已合并 |
| B2 基础设施（WAN、HA、Tunnel、SVI、Gateway、无线） | #173；真实 Prometheus 隔离测试 0 违规 | 已合并 |
| B3-R01 实时 / 历史归属 | 单元测试；真实 Prometheus 2.53.1 / 3.5.0 的 `TestRealPrometheusPing` 与 `TestRealPrometheusB3R01`（跨 Workspace 同 IP、未验证设备、他方持有、自定义 A→B→A、DNS A→B→A 晚到旧代次、退役设备），违规数 0；B2 条目历史链接 | 隔离验证；待复审 |
| B3-R02 DNS 与目标发布 | 配置代次与 Workspace 活动栅栏；文件生命周期含撤销失败与重试；发布状态分段 | 隔离验证；待复审 |
| B3-R03 历史聚合 | 原始与聚合同一有效性定义；块边界只计一次；百分位样本不足为 N/A；singleflight | 隔离验证；待复审 |
| B3-R04 动态选手发现 | ARP / FDB / ifAlias 有线与无线配对、座位绑定、发布；V1 golden（静态 8 例、布局、动态 ifAlias 与 ARP 关联，CI 由 V1 代码重新生成比对） | 隔离验证；待复审 |
| B3-R05 SSE | 每次发送重校验；事件 ID 绑定纪元 / Workspace / 代次；`lastSent` 为实际发送序号；域消失事件；连接与事件大小预算 | 隔离验证；残留见下 |
| B3-R06 快照、拓扑、Inspector、System Health | 固定有效期不续期；环按条数与字节限界；记录器事务内栅栏；Inspector 全字段；System Health 指标矩阵 | 隔离验证；待复审 |
| B3-R2-1 选手发布与座位绑定 | 提交栅栏、跨域占用校验、撤销重试（含空目标集）、稳定 DeviceID / PortID、同名端口替换不改绑、ifAlias 候选分离、ARP / FDB 时差与冲突证据、静态与自动 link-down；均先在 `2fcf989` 复现 | 隔离验证；待复审 |
| B3-R2-2 自定义修订与归属失败 | 最终发布同时核对配置代次、自定义修订、Workspace 活动与归属；`Custom.Load` 后删除不被旧刷新发布；查询后归属失败降级；动态声明重查；DNS 新候选持有者校验。ABA 与 Prometheus 消费延迟为声明边界 | 隔离验证；待复审 |
| B3-R2-3 非设备目标历史 | 迁移 0015；可信窗口授权、`unattributed` 区间、读取前后窗口摘要重校验、开区间终点；真实 Prometheus 2.53.1 / 3.5.0 `TestRealPrometheusB3R2PlayerAddressReuse` 违规数 0；JSON / CSV / singleflight 同一合同 | 隔离验证；待复审 |
| B3-R2-4 Ping 实际有效期 | 结果与视图 `valid_until` 按真实样本时刻、FreshAge、绑定与 DNS TTL；重建不续期；Players / Topology / Live 不把过期 Ping 当作当前健康；GET 不查询、不重算 | 隔离验证；待复审 |
| B3-R3 授权窗口生命周期 | 非设备目标实时读取只用当前探测窗口；选手运行时按提供的目标集开关窗口（与物理座位 Pin 分离、不依赖样本）；Apply 与最终发布同一栅栏；真实运行时端到端 A→撤销→B 复用（无新样本 unknown，双方历史各按自身窗口）；均先在 `4f50f25` 复现 | 隔离验证；待复审 |
| 变异测试（R01–R06） | 23 个变异，22 个被测试杀死；存活：溢出 resync 后 `e.N <= lastSent` 改为 `<`（排水与快照之间的竞态窗口，无确定性注入手段） | 残留风险已记录 |
| 性能 | [性能合同](PERFORMANCE-CONTRACT.md) B3-R3 复测（启用窗口存储）：1000 设备 / WS 读取 P95 44.7–53.9 ms、历史 36.1–37.3 ms、Ping 刷新 300–322 ms，零错误零违规 | 合成数据，非现场 |
| 现场证据 | D1–D5 | OPEN |

### V2.0-C 交接（实施仍 HOLD）

- C 只消费已发布合同：统一快照 `/live`、SSE 事件 ID 与重放 / resync / revoked / close 语义、域 `available` 与 `expired`、历史键与 CSV、发布状态、Inspector 字段与 System Health 指标（见 [采集合同](COLLECTION-CONTRACT.md) B3 监控运行时）。
- 字段为 `unknown` / N/A / null 时按“无可信来源”展示，不得以 0 或上一值填充；任意端口的当前运行值（状态、速率、错误、丢弃）B3 不发布，只有历史路径与 SVI / Tunnel 的 B2 接口状态；这些不是完整的实时字段。任意端口当前速率、错误与丢弃是 C/D 集成前的必做项，不阻塞 B 后端基础资格。
- 不得使用 URL 令牌或查询参数打开 SSE；Kiosk 只消费 `tournament`；无身份值权限的读者只见脱敏令牌。
- 延期与限制：D1–D5；SNMPv3 UNVERIFIED；无线选手不做 AP 定位，V2 AP 自动目标发布关闭；上表 SSE 变异残留；性能均为合成数据。
- C 入口前提：PR #175 经独立复审并由授权人员合并、B 退出资格由 Owner 决定；在此之前不启动 C 或 D 实施。
