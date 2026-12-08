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

V2.0-B1 / B2 / B3 已全部合并（#171、#173、#175；B3 合并提交 `0fe406d`，[#174](https://github.com/yikkrrtykj/monitor-autoconfig/issues/174) 已以 `completed` 关闭）。ChatGPT B3-R3 最终定向复审结论为 **V2.0-B3 PASS WITH DEFERRALS / MERGE QUALIFIED**、**V2.0-B EXIT QUALIFIED WITH DEFERRALS**，Owner 授权合并并批准 B 阶段带延期退出：**V2.0-B3 MERGED / MAIN CI PASS / COMPLETE WITH DEFERRALS**、**V2.0-B EXIT APPROVED WITH DEFERRALS**、**V2.0-C READY FOR OWNER AUTHORIZATION**、**PRODUCTION HOLD**。B3 运行时生产默认关闭，V2 AP 自动目标发布保持关闭，D1–D5 保持 OPEN。

V2.0-C / V2.0-D 已合并：C（[#178](https://github.com/yikkrrtykj/monitor-autoconfig/issues/178)）经 PR #179 合并（`d7f22df`），D（[#180](https://github.com/yikkrrtykj/monitor-autoconfig/issues/180)）经 PR #181 合并（`8bfebde`）。V2.0-E（发布工程，[#182](https://github.com/yikkrrtykj/monitor-autoconfig/issues/182)）在 Draft PR #183 隔离实施，未合并、未部署，见下文 [V2.0-E 终态](#v20-e-终态)。

- **V2.0-C MERGED / EXIT COMPLETE**
- **V2.0-D MERGED / EXIT COMPLETE**
- **V2.0-E FINAL INDEPENDENT REVIEW PENDING**
- **V2.0-E MERGE HOLD**
- **V2.0 RC OWNER ACCEPTANCE PENDING**
- **PRODUCTION HOLD**

## 分层 CI 门禁与触发策略

仓库采用基于变更路径分类器（[ci_scope.py](../../tools/ci/ci_scope.py)）与汇总判定器（[ci_gate.py](../../tools/ci/ci_gate.py)）的三工作流分层门禁，不再要求普通 V2 修改每次重跑完整 V1 Python、Chromium 及 Phase 0 原型/历史基准测试，所有适用 CI 与对应常驻汇总门禁通过即构成有效 CI 证据：

| 工作流 | 常驻汇总检查 | 触发范围与隔离原则 | 并发取消 |
| --- | --- | --- | --- |
| [ci.yml](../../.github/workflows/ci.yml)（V1） | `V1 CI Gate` | 仅当 `librenms+grafana/**`（不含纯文档）、V1 pytest 直接依赖的根/文档文件（`VERSION`、`.gitignore`、`README.md`、`docs/{INSTALLATION,REFERENCE}.md`、`docs/runbooks/company-deployment.md`）、`tools/ci/**` 或 `ci.yml` 变更时按子域运行对应检查；其余场景标记 `not applicable` | 仅同一 PR 新提交自动取消过时运行；`main` 与手动触发不取消 |
| [v2.yml](../../.github/workflows/v2.yml)（V2） | `V2 CI Gate` | Go/API/部署/共享夹具、`web/` 及前端 package 配置，或 `v2.yml`/`tools/ci/**` 变更时运行全量 `V2 Go tests`、`V2 Go race detector`、独立 `V2 Go vulnerability scan`（`govulncheck`）、`V2 isolated Prometheus`（2.53.1/3.5.0 + Blackbox）、`V2 real SNMP agents`、`V2 static build`（`amd64/arm64` + smoke + ENOSPC）及 `V2 contracts, goldens and action pins`；V2 Golden 校验同时覆盖其 V1 直接源与实际间接依赖（`target_utils.py`、`librenms_client.py`、`version_info.py`、`platform_api/traffic_bc.py`）；仅 V2 文档或 Golden 源脚本变更按需触发对应验证 | 仅同一 PR 新提交自动取消过时运行 |
| [phase0.yml](../../.github/workflows/phase0.yml)（Phase 0） | `Phase 0 CI Gate` | 合同检查（`contracts`）、冻结 V1 回放（`replay`）、历史 V1 性能基准（`benchmark`）与已完成 SQLite 原型（`sqlite` / `sqlite-static` / `dependency-audit`）四域完全解耦；`sqlite*` 与 `benchmark` 仅在各自目录/工具变更、工作流变更或手动全量验收时运行 | 仅同一 PR 新提交自动取消过时运行 |
| [full-qualification.yml](../../.github/workflows/full-qualification.yml) | `Full Compatibility Qualification Gate` | 手动 `workflow_dispatch` 入口；强制 `force_all: true` 并行执行全部 V1、V2 与 Phase 0 套件，供里程碑退出、最终发布验收或跨栈疑难排查使用；单独修改 `full-qualification.yml` 本身亦保守触发全量验证 | 不取消 |

- **Branch Protection / Required Checks**：经核查，当前仓库未启用分支保护与 Rulesets；后续启用分支保护时，**只能将常驻汇总检查 `V1 CI Gate`、`V2 CI Gate`、`Phase 0 CI Gate` 设为 Required Checks**（不得将条件跳过子 Job 设为 Required Checks，避免路径跳过造成永久 Pending）。汇总门禁显式区分 `passed`、`failed`、`cancelled` 与 `not applicable`（任何预期运行却被跳过或取消的子 Job 一律判 `failed`，strict fail-closed）。
- **门禁不降级与新增目录 Fail-Closed 原则**：普通 V2 Go PR 仍完整执行全部 Go 单测、Race、govulncheck、真实 Prometheus/Blackbox、真实 SNMP、双架构静态构建（含 loopback smoke 与 ENOSPC）及全部 V1→V2 Golden 对等检查；Python 辅助测试工具按原样保留，V1 源码与测试零删除。`workflow_dispatch(mode=auto)` 在无法取得可信 `origin/main...HEAD` 比较基线（如直接在 `main` 上运行或缺少远端主干引用）时一律执行 full fallback；未知新增顶层产品目录一律保守全量触发，C/D 新增前端目录与 package 配置时须同步接入对应 CI scope 与前端构建/浏览器检查，严禁默认全部跳过。
- **合并后待补实测验证记录**：PR #177 本身修改了调度脚本与全部工作流，触发了 32/32 全量通过，**真实 GitHub Actions 跳过路径尚未取得实际运行回执**；合并后首个 V2.0-C PR 必须现场核验 V1/Phase 0 重型作业实际显示为 `skipped` / `not applicable`，且 `V1 CI Gate`、`V2 CI Gate`、`Phase 0 CI Gate` 全部正常完成。手动 `Full Compatibility Qualification` 的实跑验收安排在后续里程碑执行，不必在合并本优化后立即重复完整验收。

### V2.0-B 退出资格矩阵

本表记录 B 退出的证据位置与状态。“隔离验证”指本地与 CI 的合成 / 真实组件测试，不是现场证据；B 阶段整体已由 Owner 批准带延期退出。

| 项 | 证据 | 状态 |
| --- | --- | --- |
| B0 底座（身份、归属、WAL、观测接入） | #165；独立复审 PASS WITH DEFERRALS | 已合并 |
| B1 采集运行时 | #171；真实 SNMP agent、Prometheus / Blackbox 适配 | 已合并 |
| B2 基础设施（WAN、HA、Tunnel、SVI、Gateway、无线） | #173；真实 Prometheus 隔离测试 0 违规 | 已合并 |
| B3-R01 实时 / 历史归属 | 单元测试；真实 Prometheus 2.53.1 / 3.5.0 的 `TestRealPrometheusPing` 与 `TestRealPrometheusB3R01`（跨 Workspace 同 IP、未验证设备、他方持有、自定义 A→B→A、DNS A→B→A 晚到旧代次、退役设备），违规数 0；B2 条目历史链接 | 已合并（B3-R3 PASS WITH DEFERRALS） |
| B3-R02 DNS 与目标发布 | 配置代次与 Workspace 活动栅栏；文件生命周期含撤销失败与重试；发布状态分段 | 已合并（B3-R3 PASS WITH DEFERRALS） |
| B3-R03 历史聚合 | 原始与聚合同一有效性定义；块边界只计一次；百分位样本不足为 N/A；singleflight | 已合并（B3-R3 PASS WITH DEFERRALS） |
| B3-R04 动态选手发现 | ARP / FDB / ifAlias 有线与无线配对、座位绑定、发布；V1 golden（静态 8 例、布局、动态 ifAlias 与 ARP 关联，CI 由 V1 代码重新生成比对） | 已合并（B3-R3 PASS WITH DEFERRALS） |
| B3-R05 SSE | 每次发送重校验；事件 ID 绑定纪元 / Workspace / 代次；`lastSent` 为实际发送序号；域消失事件；连接与事件大小预算 | 已合并（残留风险已接受） |
| B3-R06 快照、拓扑、Inspector、System Health | 固定有效期不续期；环按条数与字节限界；记录器事务内栅栏；Inspector 全字段；System Health 指标矩阵 | 已合并（B3-R3 PASS WITH DEFERRALS） |
| B3-R2-1 选手发布与座位绑定 | 提交栅栏、跨域占用校验、撤销重试（含空目标集）、稳定 DeviceID / PortID、同名端口替换不改绑、ifAlias 候选分离、ARP / FDB 时差与冲突证据、静态与自动 link-down；均先在 `2fcf989` 复现 | 已合并（B3-R3 PASS WITH DEFERRALS） |
| B3-R2-2 自定义修订与归属失败 | 最终发布同时核对配置代次、自定义修订、Workspace 活动与归属；`Custom.Load` 后删除不被旧刷新发布；查询后归属失败降级；动态声明重查；DNS 新候选持有者校验。ABA 与 Prometheus 消费延迟为声明边界 | 已合并（B3-R3 PASS WITH DEFERRALS） |
| B3-R2-3 非设备目标历史 | 迁移 0015；可信窗口授权、`unattributed` 区间、读取前后窗口摘要重校验、开区间终点；真实 Prometheus 2.53.1 / 3.5.0 `TestRealPrometheusB3R2PlayerAddressReuse` 违规数 0；JSON / CSV / singleflight 同一合同 | 已合并（B3-R3 PASS WITH DEFERRALS） |
| B3-R2-4 Ping 实际有效期 | 结果与视图 `valid_until` 按真实样本时刻、FreshAge、绑定与 DNS TTL；重建不续期；Players / Topology / Live 不把过期 Ping 当作当前健康；GET 不查询、不重算 | 已合并（B3-R3 PASS WITH DEFERRALS） |
| B3-R3 授权窗口生命周期 | 非设备目标实时读取只用当前探测窗口；选手运行时按提供的目标集开关窗口（与物理座位 Pin 分离、不依赖样本）；Apply 与最终发布同一栅栏；真实运行时端到端 A→撤销→B 复用（无新样本 unknown，双方历史各按自身窗口）；均先在 `4f50f25` 复现 | 已合并（B3-R3 PASS WITH DEFERRALS） |
| 变异测试（R01–R06） | 23 个变异，22 个被测试杀死；存活：溢出 resync 后 `e.N <= lastSent` 改为 `<`（排水与快照之间的竞态窗口，无确定性注入手段） | 残留风险已记录 |
| 性能 | [性能合同](PERFORMANCE-CONTRACT.md) B3-R3 复测（启用窗口存储）：1000 设备 / WS 读取 P95 44.7–53.9 ms、历史 36.1–37.3 ms、Ping 刷新 300–322 ms，零错误零违规 | 合成数据已接受，非现场 |
| 现场证据 | D1–D5 | OPEN |

### V2.0-C 交接（待 Owner 授权启动）

- C 只消费已发布合同：统一快照 `/live`、SSE 事件 ID 与重放 / resync / revoked / close 语义、域 `available` 与 `expired`、历史键与 CSV、发布状态、Inspector 字段与 System Health 指标（见 [采集合同](COLLECTION-CONTRACT.md) B3 监控运行时）。
- C 阶段必须继承的既有配置与集成工程事项（不重开 B3 全面整改）：
  1. 完整 Workspace 生命周期与配置事务；
  2. 跨运行时授权窗口、动态 Claims、目标发布及快照失效统一提交边界；
  3. 窗口同步失败时 fail-closed，静态目标授权验证后才进入有效目标集合；
  4. 历史授权窗口超过查询预算时拒绝不完整结果，不得静默截断其他持有者的窗口；
  5. 完整配置代次与撤销重试；
  6. 任意端口当前状态、速率、错误及丢弃指标在 C/D 集成前补齐；
  7. 中英文国际化基础（[Frontend Contract 4.4](FRONTEND-CONTRACT.md)）。
- 字段为 `unknown` / N/A / null 时按“无可信来源”展示，不得以 0 或上一值填充。
- 不得使用 URL 令牌或查询参数打开 SSE；Kiosk 只消费 `tournament`；无身份值权限的读者只见脱敏令牌。
- 保留延期与约束：#104 现场证据；真实厂商、Stack、Module、SNMPv3、CDP 能力；真实采集标签及选手终端 RTT 对比；快速重启观测延迟、ABA、Prometheus 消费延迟；SSE 单个变异测试覆盖缺口；V2 AP 自动目标发布继续关闭；全局样本预算不等于进程内存硬上限；D1–D5 OPEN；WAL、备份容量、恢复目录、swap、core dump 等既有约束。
- C 入口前提：PR #175 已合并、B 阶段已批准带延期退出、CI 分层工程优化独立完成，**仍须 Owner 正式授权后方可启动 V2.0-C**。

### V2.0-E 终态

E 只做发布工程，不新增产品功能、不改 V2 界面设计。开发代理的自审不算独立审查。

| 项 | 实现与隔离验证证据 | 状态 |
| --- | --- | --- |
| E1 安装与服务 | 支持 `--mode standalone` 与 `--mode shadow`：`install.sh` 依据 `components.env` 内置 Prometheus 2.53.1（含 `promtool`）、Blackbox Exporter 0.25.0 与 SNMP Exporter 0.26.0，生成回环配置与 4 个加固 systemd 单元（`promtool` / exporter 静态校验 + `systemd-analyze verify`）；独立 AP 自动发布保持关闭；`notifications_enabled` 默认 `false`；V1 默认 5 s 不变 | 隔离验证（`TestStandaloneInstallScrapeProfileAndSystemdVerify`、CI） |
| E2 升级与回滚 | 排他 `.deploy.lock`（`flock`）；停服前严格只读 `monitor schema-check`、在线 `backup-create`/`backup-verify`、同文件系统隔离预恢复校验与真实 `effective_listen` `/readyz`；Schema 17→20 迁移实测；原库移入 `pre-rollback-<时间>/` 保留；`uninstall.sh` 默认保留数据，purge 需外置已校验备份 + 主机名确认并先导出 `.keys` | 隔离验证（`TestDeployLifecycle`、`TestCrossVersionUpgradeRollbackPreStopAndLock`） |
| E3 告警与飞书 | 迁移 0018；四类独立告警、`notifications_enabled` 控制、有界并发 + 原子 lease 认领 + 恢复；发前生命周期代数与 Webhook SHA-256 指纹双栅栏；发送歧义记为 `uncertain` 不盲目重发；影子模式无外发 | 隔离验证（`internal/notify -race`、E2E `alerts.spec.ts`）；未向真实飞书群发送 |
| E4 Workspace 归档 | 迁移 0019；单 Workspace 加密签名归档，Standalone 下隔离提取 Prometheus `/api/v1/admin/tsdb/snapshot` 打包 `tsdb.tar.gz.enc`（`completeness=complete`，`metrics_included=1`），并在恢复演练中拉起真实 Prometheus 校验；Shadow/缺 TSDB 记为 `partial` 保持 `DeleteEligibility` 阻断；无自动/物理删除 | 隔离验证（`internal/archive -race`、`TestRealPrometheusArchiveTSDB`） |
| E5 Grafana 与兼容账本 | Grafana 只读外链；[V1 兼容矩阵终态账本与六条铁律](V1-COMPATIBILITY-MATRIX.md#v20-e-终态账本) | 隔离验证 |
| E6 事故导入、隔离与稳定性 | 迁移 0020 不可变事故版本；影子模式硬禁令；加固版 `v2soak`（`-mode self-test\|standalone\|shadow`、`/proc/<pid>/stat` 重启检测、采样间隔/DB 读取错误计数、认证 `/live`+`/stream`+Prom+`-v1-parity-file` 探针，缺证直接返回非零 `incomplete_evidence`） | 72 h 现场运行未启动：**PENDING** |
| E7 发布包 | `tools/v2/build-release.sh`：amd64 / arm64 静态、内嵌前端、绑定三大上游组件、可复现 tar.gz 与 SHA256SUMS；[中英文安装运维手册](operations/INSTALL.zh-CN.md)；CI 两次构建比对、双模式离线安装验证与 30 天 RC 制品上传 | 隔离验证 |
| 保留延期 | #104 现场证据；真实厂商能力；D1–D5；`ap_target_publication_v2=false`；72 h 稳定性验收；现场对等与 Owner/安全签署 | OPEN |
