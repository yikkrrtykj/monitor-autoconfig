# Monitor V2 Master Roadmap（Final Revision）

* **文档路径**：`docs/v2/MASTER-ROADMAP.md`
* **目标项目**：`monitor-autoconfig`
* **文档状态**：`OWNER-CONFIRMED ARCHITECTURE / V2.0-B EXIT APPROVED WITH DEFERRALS`（Phase 0 [#160](https://github.com/yikkrrtykj/monitor-autoconfig/issues/160)；V2.0-A #163 已合并；V2.0-B0 #165 / B1 #168,#171 / B2 #173 / B3 #175 已合并，详见 [Release Gates](RELEASE-GATES.md)）
* **架构基线**：Go 模块化单体 + React + TypeScript + SQLite（WAL）+ 现有 Prometheus 采集生态
* **范围锁定**：固定 30 项总体需求，外加 Owner 于 2026-12 明确新增的第 31 项（中英文双语前端），不再新增产品功能；本文件作为后续 AI 分阶段开发、独立审查与生产验收的总合同

---

## 一、产品定位与文档治理体系

### 1.1 产品定位

将现有赛事网络监控平台升级为：**电竞赛事网络可观测性、故障分析与智能运维平台**。核心目标不是重造监控开源生态，而是将自研核心运行时升级为高性能、强一致性、业务视角且支持真离线运行的赛事专用平台，覆盖未来三到五年的多场馆演进需求。

### 1.2 文档目录结构与渐进冻结策略

避免将全部工程规范塞入单一 `AGENTS.md`。AI 行为约束保持精简，技术合同拆分为独立文档并按阶段渐进冻结，防止前期陷入文档瘫痪：

```text
AGENTS.md                                # AI 行为规范、开发红线与禁止事项（立即冻结）
docs/v2/
├── MASTER-ROADMAP.md                    # 本文档：总体目标、架构边界与版本合同（立即冻结）
├── V1-COMPATIBILITY-MATRIX.md           # V1 14 项功能迁移矩阵与 6 条业务铁律（立即冻结）
├── DATA-MODEL.md                        # 设备身份生命周期、SQLite Schema 与归档格式（立即冻结）
├── adr/                                 # 已锁定的架构决策记录（随 Phase 0 归档）
│   ├── 001-go-runtime.md
│   ├── 002-react-typescript.md
│   ├── 003-sqlite-wal.md
│   └── 004-modular-monolith.md
├── COLLECTION-CONTRACT.md               # 采集边界、指标分级与设备能力矩阵（Phase 0 末期冻结）
├── PERFORMANCE-CONTRACT.md              # 四维延迟、数据新鲜度与 72h 资源预算（Phase 0 末期冻结）
├── UI-DESIGN-SYSTEM.md / FRONTEND-CONTRACT.md # 已批准视觉、交互与六视图门禁
├── SECURITY-CONTRACT.md                 # 认证、RBAC、大屏只读、脱敏与审计规范（V2.0 启动前冻结）
├── FIXTURE-CONTRACT.md                  # 脱敏赛事回放夹具格式与回归断言标准（Phase 0 末期冻结）
├── MIGRATION-ROLLBACK.md                # Shadow Mode、数据迁移与分级回滚规程（V2.0 上线前冻结）
└── RELEASE-GATES.md                     # CI 门禁、独立审查与 Owner 现场验收单（V2.0 上线前冻结）

```

---

## 二、锁定架构决策（ADR）与采集边界

以下四大技术选型与采集边界已经正式锁定，后续阶段不再重复进行多语言或跨栈选型讨论。

### 2.1 核心技术栈锁定

| 层次 | 锁定选型 | 架构职责与工程约束 |
| --- | --- | --- |
| **自研核心后端** | **Go（模块化单体）** | 负责统一调度、查询聚合、内存快照、SSE 推送、专项采集、拓扑计算、事件关联与业务分析。自研应用构建为 `amd64/arm64` 静态单二进制（**不包含** Prometheus 等外部依赖组件）。 |
| **前端控制台** | **React + TypeScript + Vite** | Tailwind、shadcn/ui、Radix、Lucide、TanStack Query/Table/Virtual、uPlot 时序和 Cytoscape.js 骨干拓扑；i18next + react-i18next 提供简体中文 / English 双语（同一套前端）。详细见 [UI Design System](UI-DESIGN-SYSTEM.md)。 |
| **配置与事件库** | **SQLite（WAL 模式）** | 存储 Workspace、设备身份与历史关系、端口-业务映射、拓扑变更与检查点、原始告警、故障事件、配置审计与报告产物。Phase 0 验证纯 Go 候选驱动 `modernc.org/sqlite`；通过目标负载、恢复和构建门禁后正式采用；一致性备份采用 SQLite 原生机制：实例备份在固定读快照内校验后按页（`sqlite_dbpage`）流式加密写出，磁盘与内存中都没有完整明文库（V2.0-A F-04：`VACUUM INTO` 必然写出明文文件，不满足“持久文件系统无明文”）；单 Workspace 归档接入时须满足同一无明文要求。通过 Repository 接口层降低未来中心端向 PostgreSQL 迁移的成本，但迁移时仍需完整的 SQL、事务与兼容测试。 |
| **时序指标库** | **保留 Prometheus** | 存储全量标准时序指标并通过 Recording Rules 预聚合；前端严禁直连 Prometheus 执行重查询。 |
| **实时状态层** | **Go 进程内存快照** | 周期性预计算与 Singleflight 重复查询合并；控制台优先读取已生成的内存快照并通过 SSE 增量更新。 |
| **远期专项引擎** | **Rust Sidecar + ClickHouse（按需）** | 仅在 V2.3+ 落地大规模 NetFlow / sFlow / IPFIX 且实测 Go 出现明确 CPU / GC 瓶颈时作为独立 Sidecar 引入，核心控制面保持纯 Go。 |

### 2.2 数据采集架构边界（严禁重复造轮子）

核心原则：**成熟采集组件负责标准采集，Go Core 负责自研业务能力与专项采集**。严禁重新开发整套标准 SNMP Exporter 或黑盒拨测系统。

| 组件 | 定位与处置 | 职责边界 |
| --- | --- | --- |
| **Prometheus** | 保留 | 时序存储、抓取调度、Recording Rules 预聚合与历史查询引擎。 |
| **SNMP Exporter** | 保留 | 负责标准接口流量、错包、CPU/内存等通用 SNMP 指标采集。 |
| **Blackbox Exporter** | 保留并扩展 | 负责 ICMP / TCP / HTTP / DNS 标准主动合成探测；Go Core 消费其指标并关联至业务路径。 |
| **Unpoller** | 保留 | 负责 UniFi 控制器与无线 AP 标准指标采集。 |
| **Grafana** | 保留 | 保留为现场网络工程师的底层专业排障工具，不与自研赛事控制台功能重叠。 |
| **LibreNMS** | 逐步解除强依赖 | 退化为可选辅助资产源，不得阻塞主监控链路与高频指标刷新。 |
| **Go SNMP Collector** | 轻量专项模块 | **仅负责**精准单点 GET、自动设备发现、厂商特殊 MIB、FDB 转发库与拓扑邻居采集，不替代 SNMP Exporter。 |
| **Go Monitor Core** | 核心自研运行时 | 统一调度、查询聚合、内存快照、SSE 推送、业务影响分析、异常关联、告警管理与自监控。 |

> **采集频率约束**：禁止一刀切采用 5–15 秒全局高频轮询。采集周期必须按设备型号与指标重要性分级配置，且必须在真实或同型号设备完成 CPU / SNMP Agent 负载验收后方可启用。

### 2.3 Go 工程与仓库骨架约束

```text
monitor-autoconfig/
├── AGENTS.md
├── docs/v2/
├── api/openapi/                 # OpenAPI 3.1 契约（仅当接口契约变化时更新）
├── cmd/monitor/                 # Go 单体主入口（引用 web 资源包）
├── web/                         # React + TypeScript + Vite 前端工程
│   ├── dist/                    # 100% 离线静态构建产物（含本地字体/图标/拓扑资源）
│   └── embed.go                 # 独立 Go 资源包：//go:embed dist/*（规避跨目录嵌入限制）
├── internal/
│   ├── config/                  # 配置加载与 Schema 校验
│   ├── workspace/               # 赛事工作空间、端口-业务映射、导入导出与归档引擎
│   ├── ingest/
│   │   ├── prom/                # Prometheus 查询封装、降采样与 TSDB 快照管理接口
│   │   ├── snmp/                # 轻量专项 SNMP（精确 GET / 发现 / 特殊 MIB / FDB / 拓扑）
│   │   ├── passive/             # V2.1：Syslog / SNMP Trap 接收、解析与限流
│   │   └── external/            # V2.2：跨项目只读接入（srt-cam / ipsec-hub / switch-manager）
│   ├── snapshot/                # 内存实时快照、版本号、Singleflight 与高可靠 SSE Hub
│   ├── topology/                # 物理/逻辑/业务拓扑计算与变更记录/检查点落盘
│   ├── incident/                # 异常关联、故障时间线、告警聚合、静默与影响分析
│   ├── notify/                  # 飞书通知、恢复更新、本地 Ack 与独立回调适配
│   ├── report/                  # 证据驱动 AI 报告与显式标注的确定性模板引擎
│   ├── health/                  # P0 监控系统自身健康采集、四维延迟与资源诊断
│   ├── auth/                    # 统一登录会话、RBAC、大屏受限只读模式与审计日志
│   └── storage/                 # SQLite WAL（Repository 层、Migration、加密在线备份）
├── deploy/                      # 离线安装包、Systemd / Compose、升级与分级回滚脚本
└── fixtures/                    # 脱敏真实赛事回放夹具与黄金断言集

```

* **静态资源内嵌规范**：由于 `go:embed` 不能跨目录嵌入上层路径，必须在 `web/` 目录下提供独立 Go 包（`web/embed.go`）嵌入 `dist/`，由 `cmd/monitor` 导入挂载。
* **CI 独立构建门禁**：Linux 下 Go 官方 Race Detector 依赖 CGO，因此 **`go test -race`（CGO 启用）** 与 **静态发布二进制构建（`amd64/arm64`）** 必须拆分为两个独立 CI Job，严禁混在同一个构建环境中互相冲突。

---

## 三、统一数据模型、设备身份与历史记录契约

### 3.1 核心实体身份生命周期（Phase 0 强制冻结）

严禁仅使用管理 IP 地址作为设备主键，严禁将设备重启后可能漂移的 `ifIndex` 当作永久物理端口身份。所有核心实体必须挂载于不可变的 `workspace_id` 下，并具备以下身份属性：

| 实体 | 必须具备的身份与生命周期字段 | 解决的现场痛点 |
| --- | --- | --- |
| **Workspace** | 不可变赛事 ID、名称、模式状态、配置版本号 | 隔离多场赛事资产与配置，支持安全切换。 |
| **Device** | 内部稳定 ID、硬件/系统身份指纹（如 Chassis ID / Serial / SysObjectID）、管理 IP 变更历史、生命周期状态 | 管理 IP 从旧交换机转移到备机时，防止备机继承旧设备的全部故障历史。 |
| **Port** | 所属 Device 稳定 ID、规范化接口身份（如 `ifName` / 槽位端口标识）、`ifIndex` 映射历史 | 交换机重启或插拔模块导致 `ifIndex` 变化时，保持端口监控与业务绑定连续。 |
| **Link** | 两端 Port 稳定身份、发现证据来源（LLDP / CDP / 手工绑定）、生效时间与有效期 | 设备换线后，过期证据自动失效，杜绝幽灵连线与拓扑错连。 |
| **BusinessService** | 独立业务 ID、业务类型（选手网/制作网/媒体网/远端 OB/SRT/ISP）、冗余模型 | 业务路径变更不影响底层物理设备身份。 |
| **Incident** | 独立事件 ID、根因置信度（已确认/疑似/未知）、关联证据列表、起止时间范围 | 区分独立故障与衍生告警，支持完整取证与复盘。 |
| **Snapshot** | 单调递增版本号、生成时间、数据源时间戳集合、有效期（TTL） | 支撑 SSE 断线增量同步与前端新鲜度判定。 |

### 3.2 历史数据记录与展示节奏（延迟展示 ≠ 延迟记录）

V2.2 才上线完整的历史回放交互界面，但底层历史状态记录必须在 **V2.0 启动即同步落盘**。拓扑历史采用变更日志（Change Log）+ 周期性完整检查点（Checkpoint）的混合机制，兼顾存储占用与精确回溯能力：

| 历史数据类别 | 开始落盘记录 | 完整界面展示 | 存储策略 |
| --- | --- | --- | --- |
| 设备上下线与身份变更 | **V2.0** | V2.1 | SQLite 变更事件表 |
| 拓扑边变化与周期检查点 | **V2.0** | V2.2 | SQLite 变更日志 + 定时快照 |
| 端口-业务绑定变化 | **V2.0** | V2.2 | SQLite 审计与版本表 |
| Workspace 配置版本 | **V2.0** | V2.2 | SQLite 版本化配置表 |
| 原始监控告警记录 | **V2.0** | V2.1 | SQLite 告警事件表 |
| Syslog / SNMP Trap 原始事件 | **V2.1** | V2.1 | SQLite 分级事件表（含限流丢弃计数） |
| 故障关联事件与时间线 | **V2.1** | V2.1 | SQLite Incident 与证据表 |
| AI / 确定性故障报告产物 | **V2.2** | V2.2 | SQLite 报告表及归档目录 |

### 3.3 赛事归档包结构与 Prometheus TSDB 集成

赛后归档**必须同时包含 SQLite 关系数据与 Prometheus 历史时序数据**，确保 V2.2 能够脱离在线库独立完成赛事复盘与历史回放。

```text
archive-<workspace_id>-<timestamp>/
├── manifest.json                # 归档类型、格式版本、赛事身份、时间窗、源版本元数据
├── workspace.db                 # 一致性单文件快照（生成方式须满足无明文落盘，见安全合同）
├── metrics/                     # 通过 Prometheus TSDB Snapshot 导出的完整时序块
├── topology/                    # 关键拓扑检查点与结构导出
├── reports/                     # 故障报告、事件时间线与复盘产物
├── config/                      # 脱敏后的 Workspace 配置、采集规则与指标定义
└── SHA256SUMS                   # 全文件完整性校验清单

```

* **三类归档产物明确区分**：
* **Template（复盘/复用模板）**：用于下一场赛事快速初始化，剥离全部历史数据、监控指标与明文凭据。
* **Backup（灾难恢复备份）**：用于升级前保护与异常回滚，包含完整运行时配置与状态。
* **Archive（赛后长期归档）**：用于赛后复盘与 V2.2 历史回放，包含仅属于目标 Workspace 并验证完整的 `workspace.db` 与 `metrics/`。共享实例完整快照是受限灾备；未证明隔离范围时禁止单场导出、恢复或清理。


* **Prometheus Admin API 安全与单场清理规程**：
* 调用 Prometheus `/api/v1/admin/tsdb/snapshot` 需启用 `--web.enable-admin-api`。为防止暴露删库风险，Prometheus **必须严格绑定 `127.0.0.1` 或仅内部隔离网络可达**，严禁直接暴露给场馆局域网，统一由 Go Core 鉴权后内部触发。
* 由于 TSDB Snapshot 打包当前在线实例全部 Block，已经证明确含单一 Workspace 的便携服务器切换赛事时遵循强制闭环：**单场赛事结束 → 生成 Archive 归档包 → 执行 `SHA256SUMS` 校验与隔离恢复演练 → 验证通过后才允许清理在线 TSDB 与工作库 → 开启下一场赛事**。


* **保留周期区分**：在线监控数据的默认保留策略可基于 30 天评估，但该策略**不等于**离线 Archive 归档包的过期时间。

---

## 四、运行时可靠性、实时性与被动事件设计

### 4.1 SSE 断线恢复与慢客户端保护

SSE 实时通道必须完整覆盖场馆浏览器断网、笔记本休眠唤醒、认证失效与多终端并发重连场景：

* **版本与序列机制**：每份快照携带单调递增 `snapshot_version`，每条 SSE 消息携带事件序列号 `id`，支持 `Last-Event-ID` 断点续传；当客户端落后超过窗口阈值时，强制下发完整快照重新同步指令。
* **连接保活与失效处理**：服务端定期发送心跳帧（Heartbeat）；会话或 Token 失效时下发显式认证失效事件并优雅关闭连接，前端引导重登或切换大屏只读态。
* **慢客户端隔离**：每个 SSE 连接分配独立的有界发送队列（Bounded Channel）。当某个浏览器消费过慢导致队列写满时，执行丢弃/降级全量重同步或主动断开该慢客户端，**绝对禁止单个慢客户端反压阻塞数据引擎或影响其他在线大屏**。

### 4.2 四维性能与数据新鲜度合同

API 响应快不等于数据实时。系统必须在自监控面板（P0）中**分别记录并暴露采集时间、查询时间、快照生成时间与推送时间**；V2.0 验收前三项，故障发现延迟 V2.1 验收：

| 性能指标 | 验收目标 | 度量含义 |
| --- | --- | --- |
| **API 响应延迟** | 实时快照 P95 ≤ 100 ms；常用历史查询 P95 ≤ 1 s | 读取已生成内存快照或历史降采样数据的接口耗时。 |
| **快照生成延迟** | Phase 0 基线后锁定上限 | 采集数据进入查询聚合直至生成新版本快照的处理耗时。 |
| **数据新鲜度** | 按设备与指标分级定义上限 | 当前时间减去底层数据源真实采集时间（超限自动标记 `Stale`）。 |
| **故障发现延迟** | V2.1 验收；V2.0 标明尚不支持 | 真实网络故障发生至监控系统识别并生成事件的总耗时。 |
| **前端加载与体验** | 局域网首页加载 ≤ 1.5 s；正常刷新闪烁 = 0 次 | 包含大列表虚拟化与全量离线静态资源加载。 |

* **72 小时稳定性资源预算**：取消笼统的“无内存泄漏”表述，改为在稳定负载下持续压测 ≥ 72 小时，并对 **RSS 内存、Go Heap 曲线、Goroutine 数量、内部有界队列深度** 设定明确增长上限（详见 `PERFORMANCE-CONTRACT.md`）。
* **SQLite WAL 可靠性测试**：明确配置 `busy_timeout`、单写连接池、`synchronous` 策略（关键持久记录以 `FULL` 为候选基线，`NORMAL` 的断电数据损失取舍见数据合同）与自动 WAL Checkpoint 阈值，并在验收中包含**磁盘满异常处理、意外断电重启与 WAL 崩溃恢复测试**。

### 4.3 被动事件流、主动探测与设备能力矩阵（V2.1）

* **被动事件（Syslog / SNMP Trap）核心约束**：
* **时间同步与双时间戳**：内置 NTP 同步状态与时钟偏差监控，防止多设备时间漂移破坏故障时间线顺序；每条事件同时保存**设备原始时间**与**监控接收时间**。
* **取证与抗风暴**：绑定事件来源稳定身份，保留原始日志用于排障取证；实施按源/全局事件风暴限流，并在自监控中暴露**事件丢弃计数与队列积压统计**。
* **UDP 丢包补偿**：所有被动事件结论必须与周期性主动轮询结果交叉验证，防止因 UDP 报文丢失导致状态永久卡死。


* **设备能力矩阵**：不同厂商（Cisco、Hillstone、UniFi、Huawei/H3C 等）事件格式与 MIB 能力差异极大，必须在 `COLLECTION-CONTRACT.md` 中维护设备能力矩阵，明确每项能力为 `Supported`、`Unsupported` 或 `Unknown`，不强求所有型号提供一致事件。
* **探测语义区分**：基于 Blackbox Exporter 的 **TCP / HTTP / DNS 探测失败率严禁直接等同于 ICMP 网络丢包率**，必须在数据模型与前端展示中明确区分网络层连通性与应用层可用性。

### 4.4 安全、离线与显式降级基线

* **基础安全要求**：统一登录与会话管理、按角色及 Workspace 隔离的 RBAC、大屏独立受限只读模式、全量 API 输入校验、凭据加密存储且禁止明文打入日志、远端节点独立身份认证、AI 调用数据脱敏与权限控制、关键操作完整审计。
* **数据异常显式表达**：采集超时、数据源断连或缓存超龄必须明确渲染为 `Unknown`、`Stale` 或 `Degraded`，严禁静默填 0 或伪装为正常。
* **真离线与 AI 降级**：前端资源 100% 本地内嵌，断外网零外部 CDN 请求；AI 服务不可用时页面不得报错白屏，自动回退至确定性规则模板生成报告，但**必须在页面与导出产物中明确标注“本报告由确定性规则模板生成（非 AI 分析）”**。

---

## 五、V1 完整功能迁移矩阵与核心业务铁律

完整逐项验收表见独立附件 `docs/v2/V1-COMPATIBILITY-MATRIX.md`。为防止 V2.0 范围失控，14 项现有 V1 功能按**处置策略**分层迁入，每项均须在 Phase 0 补齐现有实现路径、关联历史 Issue 与黄金测试用例：

### 5.1 V1 功能迁移总览（14 项）

| 序号 | V1 现有功能 | 处置策略 | V2 目标归属模块 | 关键验收要点 |
| --- | --- | --- | --- | --- |
| 01 | `/infra` 网络总览（ISP/HA/WAN/Tunnel/VLAN） | **V2.0 原生迁移** | `snapshot` + `web/infra` | 快照 P95 ≤ 100 ms，保留 ISP/HA 流量去重逻辑 |
| 02 | `/ping` 紧凑监控墙、自定义目标与历史对比 | **V2.0 原生迁移** | `ingest/prom` + `web/ping` | 对接 Blackbox Exporter，零刷新闪烁，全局时间联动 |
| 03 | `/latency` 选手机位及赛事延迟监控 | **V2.0 原生迁移** | `workspace` + `web/latency` | 严格隔离选手数据与基础设施健康度 |
| 04 | 赛事监控大屏（赛制/队伍/机位/实时态） | **V2.0 原生迁移** | `auth` + `web/bigscreen` | 独立受限只读模式，72h 连续运行无内存漂移 |
| 05 | 无线采集、ICMP 与告警 | **V2.0 原生迁移；独立无线页和 AP 拓扑/定位退役** | ingest/prom、独立 AP 目标、notify | 保留 Unpoller/Grafana、控制器状态和 ICMP、自动纳管、告警与无线选手扫描 |
| 06 | 飞书告警（通知/恢复/去重/设备上下线） | **V2.0 原生迁移** | `notify` + `incident` | V2.0 达 V1 对等；V2.1 增强聚合、静默与双向 Ack |
| 07 | `/control` 配置管理、应用配置与就绪检查 | **V2.0 原生迁移** | `workspace` + `config` + `health` | 统一 Schema 校验与审计日志，支持回滚 |
| 08 | 部署生命周期（安装/升级/诊断/回滚） | **V2.0 原生迁移** | `deploy/` + `health` | 离线包、分级数据回滚、`amd64/arm64` 构建 |
| 09 | 安全规则（历史 Issue 建立的全部约束） | **V2.0 原生迁移** | `auth` + 全模块 | 逐条对照历史 Issue 编写自动化安全回归测试 |
| 10 | 骨干拓扑与 Inspector | **V2.0 保底 → V2.1 三层拓扑增强** | topology、ingest/snmp | 稳定布局、端口下钻、边变更；AP 拓扑节点和定位模型退役 |
| 11 | 自动设备发现、准入纳管与生命周期 | **V2.0 对等保底 → V2.1 深度增强** | `ingest/snmp` + `workspace` | V2.0 落地稳定设备身份指纹；V2.1 联动事件流与影响面 |
| 12 | 事故库（现有事故记录与历史迁移） | **V2.0 数据迁移 → V2.1 新事件系统** | `storage` + `incident` | V2.0 无损导入历史事故记录；不恢复退役旧 `/incident` 页面，V2.1 挂载至新事件系统 |
| 13 | DHCP 页面（地址池与监控） | **V2.0 兼容薄封装 / 按需迁入** | `ingest/snmp` + `web/tools` | 保留可用性，不阻塞 V2.0 核心换核主路径 |
| 14 | iPerf3 出口测速能力 | **V2.0 兼容薄封装 / 按需迁入** | `web/tools` | 保持独立安全边界与权限控制，不阻塞主路径 |

### 5.2 必须 100% 保留的 6 条 V1 业务铁律

任何重构代码或 AI 提交若违反以下任意一条，直接判定 CI / 审查不通过：

1. **选手 Ping 不参与基础设施整体健康统计。**
2. **AP 控制器在线和 ICMP 独立；infra-ap-ping 不加入 DEVICE_DOWN_JOBS，AP 异常不改基础设施分母。**
3. **旧事故页、独立 Wireless、AP 拓扑节点、FDB 定位及影子按批准退役；共享 FDB 和无线采集继续保留。**
4. **WAN 和 HA 物理成员流量不重复汇总；Tunnel 接口有流量也不能证明 IPsec SA。**
5. **Unknown 和 Stale 不得计为正常；证据不足时网络健康可为 Unknown。**
6. **历史安全约束、DNS 探测代次、定向恢复与物理舞台顺序均保留。**

---

## 六、分阶段实施路线与发布门禁

采用大阶段 Goal 交付模式：按阶段推进、每个大阶段内部保持清晰模块边界与独立验收记录，达到门禁标准后方进入下一阶段。

### Phase 0：V1 收口、基线冻结与工程准备（Gate：`BASELINE FROZEN`）

* **进入与退出核心任务**：
1. **阻塞清单清零**：明确界定 V1 生产阻塞 Issue 清单并全部修复验收；非阻塞 Issue 允许登记延期，不无限期卡死 V2 启动。
2. **合同与矩阵冻结**：签字冻结 `V1-COMPATIBILITY-MATRIX.md` 与 `DATA-MODEL.md`（含稳定设备身份生命周期与 6 条业务铁律）。
3. **SQLite 驱动验证**：完成 `modernc.org/sqlite` 在 WAL 模式 + 单写连接池 + `VACUUM INTO` 场景下的单机并发写入与崩溃恢复压测。
4. **脱敏回放夹具录制**：基于真实赛场环境录制 `fixtures/`（SNMP Walk、Prometheus 历史切片、拓扑样本、典型故障剧本及黄金断言输出），完成 `FIXTURE-CONTRACT.md`。
5. **性能基线采样**：记录 V1 生产环境的 API 延迟、数据新鲜度、首页耗时与资源占用，完成 `COLLECTION-CONTRACT.md` 与 `PERFORMANCE-CONTRACT.md`。现场证据缺口按 [发布门禁](RELEASE-GATES.md) 单列，经 Owner 明确记录范围和补齐期限后方可临时放行隔离开发。



### Milestone V2.0：全面架构重构与离线单体基座（Gate：`V1 PARITY / PERFORMANCE PASS`）

* **交付目标**：替换 V1 生产运行时的核心换核版本，彻底解决查询慢、刷新闪、无自监控与历史无记录的问题。
* **核心交付范围**：
* Go 模块化单体运行时、SQLite WAL 持久化层、Repository 抽象与 V1 数据无损迁移工具。
* 对接现有 Prometheus / SNMP Exporter / Blackbox Exporter / Unpoller，剥离 LibreNMS 强依赖，上线轻量 Go 专项 SNMP 模块。
* 内存快照缓存、Singleflight 合并、高可靠 SSE 通道（版本号、断线重连、心跳、慢客户端隔离）与 System Health（P0，故障发现延迟归属 V2.1）。
* React + TypeScript + Vite 高密度离线前端（`web/embed.go` 内嵌）、大列表虚拟化、**全局时间选择器与多图表联动**、大屏只读模式、**简体中文 / English 双语（同一套前端，见 [Frontend Contract 4.4](FRONTEND-CONTRACT.md)）**。正式铺开前必须通过 [六视图 Prototype Gate](FRONTEND-CONTRACT.md)（中英文样板）。
* Workspace 管理、三类归档机制（含 Prometheus TSDB Snapshot + 无明文落盘的一致性 SQLite 快照 + 完整性校验）与 **V2.0 历史记录底层落盘**（设备上下线、拓扑边变化、端口绑定变更、配置版本、原始告警）。
* 完成 V1 兼容矩阵中全部“V2.0 原生迁移”及“保底”项（Owner 批准退役项除外），通过 72h Shadow Mode 与分级回滚演练。


* **V2.0 批次**（每批独立 Issue/PR、独立审查与 Owner 验收）：
  * V2.0-A：核心运行时、存储、身份与清单、快照发布、认证授权、备份、V1 导入映射。
  * V2.0-B：采集接入、ISP/WAN/HA、B/C 流量、Ping/DNS、选手。
    * 实施批次（不新增需求、不改变冻结范围）：B1 采集接入与调度底座（运行时、真实协议适配、数据接入、设备专项采集）；B2 基础设施监控（WAN、HA、Tunnel、SVI、Gateway、无线）；B3 Ping/DNS、选手、骨干拓扑投影、快照、SSE、System Health。
  * V2.0-B 前置门禁（启用真实采集前完成）：最小身份确认与拒绝能力、冲突处理入口、设备替换确认、防止未经授权的历史合并；F-12 WAL 维护；Stack 与模块序列号证据、同名端口模块更换；Prometheus 查询隔离合同（Recording Rules、Singleflight 与缓存授权边界）；角色撤销；F-09 真实采集接入。
  * V2.0-C：Workspace 配置写入、**身份待确认的完整管理 API/UI**（React 管理页面、冲突证据可视化）、V1 导入切换；**首次引入 React 管理界面时建立 i18n 基础**（i18next 版本锁定、类型化 Key、术语表、硬编码文案检查）。V2.0 出口前必须完成，不得延后到 V2.1。
  * V2.0-D：Prototype Gate 六视图与大屏，**六个核心视图与大屏的中英文完整覆盖**（含大屏独立语言）。
  * V2.0-E：通知、部署升级回滚、Grafana、72h 影子运行，**双语发布、离线安装与双语回归验收**。
  * 国际化阶段安排（第 31 项）：B0 冻结国际化合同；正式 B 保持 API 语义结构化、语言无关；C 建立 i18n 基础；D 完成六视图与大屏双语；E 完成双语发布与回归；V2.1 / V2.2 的新功能继续遵循同一国际化体系。

* **严禁范围（Non-Goals）**：不做 Syslog/Trap、不做复杂异常关联与故障时间线、不做 AI 报告、不做历史回放界面、不做跨项目集成、不做 NetFlow。

### Milestone V2.1：赛事现场排障闭环（Gate：`SITE QUALIFICATION PASS`）

* **交付目标**：建立从被动瞬时事件、主动探测到业务路径影响与故障时间线的完整赛场排障闭环。
* **核心交付范围**：
* **被动事件流**：Syslog / SNMP Trap 接收解析、NTP 时钟偏差监控、设备能力矩阵、风暴限流与主动轮询交叉验证。
* **主动探测整合**：将 Blackbox Exporter 探测指标深度挂接至业务路径拓扑，严格区分应用层探测失败与 ICMP 丢包。
* **拓扑与下钻升级**：物理 / 逻辑（VLAN/SVI/LACP/HA）/ 业务三层拓扑，链路（CRC/错包/丢弃包）与设备深度下钻。
* **业务路径与故障影响分析**：覆盖选手网、制作网、媒体网、远端 OB、SRT 与 ISP，精准判定正常、失冗余降级或中断。
* **异常关联与故障时间线**：将多维指标与被动事件收敛为统一 `Incident`，建立“开始 → 扩大 → 恢复”证据时间线。
* **智能告警与值班流**：风暴聚合去重（不吞并独立故障）、搭建期按区域/设备组维护静默；**本地 Ack 作为基础能力先行验收，飞书互动卡片双向回调作为独立项单独验收**。



### Milestone V2.2：智能化与跨项目生态联动（Gate：`MULTI-EVENT QUALIFICATION PASS`）

* **启动前提**：V2.1 至少稳定跑完 **2 场真实赛事**。
* **核心交付范围**：
* **跨项目只读联动**（保持各仓库独立，通过统一只读协议对接）：`srt-cam`、`event-ipsec-hub`、`install-singboxhysteria2` 及 `event-switch-manager`（配置变更审计叠加至故障时间线，严禁监控系统下发设备配置）。
* **AI 证据驱动故障报告**：仅基于已采集证据生成中/英/飞书简报/赛事复盘报告，严禁编造根因；离线或异常时自动切换并显式标注确定性规则模板。
* **历史网络状态与赛事回放**：基于 V2.0 起落盘的真实版本化拓扑快照与归档 TSDB 数据，回看比赛任意时刻网络与业务状态。
* **动态基线与赛事模式**：按搭建/测试/彩排/比赛/休息/收工切换基线与告警策略；数据充足后渐进引入轻量异常检测。
* **多赛事中心联动**：对接 Unified Monitor 远端节点认证与汇总视图（按需评估 PostgreSQL 后端）。



### Milestone V2.3+：专项高性能扩展（Gate：`DEMAND DRIVEN`）

* **NetFlow / sFlow / IPFIX 流量分析**：需先在真实赛场确认网络设备开启 Flow Export 的 CPU 与资源影响。
* **Rust Sidecar 与 ClickHouse**：仅当真实流量规模实测证明 Go 处理或现有存储遇到明确性能瓶颈时按需启动。

---

## 七、全量需求追踪总表（30 项锁定范围 + Owner 新增第 31 项）

| 编号 | 需求项 | 优先级 | 归属阶段 | 关键合同约束 |
| --- | --- | --- | --- | --- |
| 01 | 全仓架构重构与模块化单体边界 | P0 | V2.0 | Go 模块化单体，非微服务 |
| 02 | 核心运行时 Go 选型锁定 | P0 | V2.0 | 不做多语言原型压测，直接定 Go |
| 03 | 全站 UI/UX 重构和六视图 Prototype Gate | P0 | V2.0 | React/TS/Vite；固定夹具、分辨率截图、Owner 签字后批量实施 |
| 04 | 已审批完整 Design System | P0 | V2.0 | Dark Mode + Data Dense + Linear Style；Tailwind/shadcn/Radix/Lucide/TanStack；uPlot 与 Cytoscape |
| 05 | SQLite WAL 持久化与 Repository 隔离 | P0 | V2.0 | `modernc.org/sqlite`；固定读快照内按页流式加密备份，无明文落盘 |
| 06 | 统一数据模型、稳定身份与 OpenAPI 契约 | P0 | Phase 0 + V2.0 | 解耦 IP/`ifIndex`，仅契约变更时更新 |
| 07 | 内存快照、查询合并、降采样与高可靠 SSE | P0 | V2.0 | 含断线恢复、心跳与慢客户端隔离 |
| 08 | System Health 与四维延迟 | P0 | V2.0 + V2.1 | V2.0 API、快照生成、真实采样新鲜度；V2.1 故障发现延迟；指标按实际能力显示 |
| 09 | 离线部署、升级、分级回滚与双架构构建 | P0 | V2.0 | 独立 `race` CI Job，程序与数据回滚分离 |
| 10 | 统一认证、RBAC、大屏只读、脱敏与审计 | P0 | V2.0 | 严禁凭据入日志，覆盖历史安全约束 |
| 11 | 采集边界锁定与 LibreNMS 强依赖剥离 | P0 | V2.0 | 复用 Prom/Exporters，Go 仅做专项采集 |
| 12 | Workspace 生命周期、V1 迁移与全量归档 | P0 | Phase 0 + V2.0 | 含 TSDB Snapshot + `workspace.db` + 校验 |
| 13 | V1 对等、批准退役与确定性回放 | P0 | Phase 0 + V2.0 | 退役无线独立页、AP 拓扑与定位影子；保留无线采集、AP ICMP/告警/纳管与共享 FDB |
| 14 | 全局时间选择器与多图表光标/缩放联动 | P1 | V2.0 | 实时/历史显式区分，底层历史 V2.0 起落盘 |
| 15 | 被动事件流（Syslog / SNMP Trap） | P1 | V2.1 | 含 NTP 偏差监控、限流与设备能力矩阵 |
| 16 | 主动合成探测整合（Blackbox Exporter） | P1 | V2.1 | 复用 Blackbox，不混淆应用失败与 ICMP 丢包 |
| 17 | 物理 / 逻辑 / 业务三层骨干拓扑增强 | P1 | V2.1 | 变更日志和检查点；保护共享 FDB、设备下钻与骨干事件历史 |
| 18 | 设备与链路深度下钻（CRC/错包/影响面） | P1 | V2.1 | 基于稳定 Device/Port 身份关联历史 |
| 19 | 业务路径与故障影响分析 | P1 | V2.1 | 覆盖选手/制作/媒体/远端 OB/SRT/ISP |
| 20 | 异常指标关联与故障时间线 | P1 | V2.1 | 区分已确认/疑似/未知根因，保留原始证据 |
| 21 | 智能告警聚合、去重与风暴抑制 | P1 | V2.1 | 收敛衍生告警但不隐藏独立故障 |
| 22 | 搭建期静默、维护模式与双向值班流 | P1 | V2.1 | 本地 Ack 为基线，飞书回调独立验收 |
| 23 | 远端业务质量监控（跨项目只读联动） | P2 | V2.2 | 独立仓库接入 `srt-cam` / `ipsec-hub` 等 |
| 24 | 网络配置变更审计（`event-switch-manager`） | P2 | V2.2 | 严格只读，禁止监控系统修改网络配置 |
| 25 | AI 证据驱动故障报告 | P2 | V2.2 | 仅分析证据，模板回退需显式标注 |
| 26 | 历史网络状态与真实赛事回放 | P2 | V2.2 | 读取 V2.0+ 落盘快照与归档 TSDB |
| 27 | 动态基线与赛事阶段模式 | P2 | V2.2 | 按赛事六阶段切换策略，数据足后再上 ML |
| 28 | Unified Monitor 多赛事中心联动 | P2 | V2.2 | 独立节点认证，按需评估 PostgreSQL |
| 29 | NetFlow / sFlow / IPFIX 流量分析 | P3 | V2.3+ | 需先完成现场硬件 Flow Export 负载评估 |
| 30 | Rust 高性能数据引擎（按需 Sidecar） | P3 | V2.3+ | 仅凭实测瓶颈证据启动 |
| 31 | 中英文双语前端（zh-CN / en-US，Owner 2026-12 新增） | P0 | V2.0（B0 合同 → C 基础 → D 视图 → E 发布） | 同一套前端；i18next + react-i18next；类型化 Key 与术语表；离线资源；API 语言无关；大屏独立语言；Prototype Gate 与 Playwright 双语验收 |

---

## 八、生产迁移安全、影子运行与分级回滚协议

### 8.1 72 小时影子运行（Shadow Mode）硬性禁令

V2.0 切换为主监控前，必须与 V1 并行完成 ≥ 72 小时隔离影子运行。为保护老旧交换机与线上赛事安全，Shadow Mode 强制执行以下禁令：

1. **严禁双倍全量采集**：复用现有 Prometheus / Exporter 数据流；若需实测 Go 专项 SNMP 采集器，必须在批准的受控设备范围与独立采集频率预算内执行，严禁对老旧 Cisco 交换机发起双倍完整 SNMP Walk。
2. **严禁发送真实告警**：屏蔽全部生产飞书群通知，仅使用本地记录或隔离的模拟接收端。
3. **严禁触碰 V1 资产与配置**：不得自动添加/删除生产设备，不得写入 V1 数据库或修改 V1 配置文件。
4. **严禁操作真实网络设备**：禁止执行任何配置变更类操作。
5. **切换授权门禁**：跑满 72 小时且性能与语义比对通过后，**必须获得 Owner 明确签字授权**，方可正式切换生产入口。

### 8.2 程序与数据分离的分级回滚矩阵

回滚操作必须解耦“二进制版本”与“持久化数据”，并在上线前完成全流程演练（正式切换和演练见 [迁移回滚合同](MIGRATION-ROLLBACK.md)）：

| 故障场景 | 恢复与回滚策略 | 数据保全要求 |
| --- | --- | --- |
| **新版本程序启动失败 / 崩溃** | 立即切回上一稳定版本二进制与服务单元。 | 原 SQLite 与配置保持只读不动。 |
| **SQLite Migration 执行失败** | 终止启动，恢复升级前生成并校验的加密一致性 Backup。 | 零部分迁移脏状态残留。 |
| **V1 → V2 配置转换错误** | 回退至备份的 V1 原始配置与迁移映射记录，修正转换器后重试。 | 完整保留原始配置文件。 |
| **Prometheus 规则或抓取配置错误** | 恢复上一版本 `prometheus.yml` 与 Recording Rules 并 Reload。 | 既有 TSDB 数据不受损。 |
| **V2 上线运行一段时间后回滚至 V1** | 切回 V1 生产服务继续值守；**同时完整封存 V2 运行期间产生的 `workspace.db`、告警记录与配置变更日志**。 | 不要求 V1 反向解析所有 V2 新字段，但**严禁静默丢弃 V2 运行期产生的事件与审计数据**，必须可离线导出查阅。 |

---

## 九、AI 协同开发与独立审查执行规程

1. **大阶段 Goal 推进，模块边界清晰**：允许以完整里程碑或子系统作为单次大目标交付，但内部每个模块必须遵守 `internal/` 单向依赖方向与 `docs/v2/` 对应技术合同，严禁跨阶段顺手重构或悄悄引入 Non-Goals 功能。
2. **按需更新契约**：**仅当 API 接口或持久化存储结构发生变化时**，才同步更新 `api/openapi/` 与 SQLite Migration 文件，避免无意义变更噪音。
3. **强制 CI 门禁体系**（按变更范围分层执行适用 CI，并通过常驻汇总门禁 `V1 CI Gate`、`V2 CI Gate`、`Phase 0 CI Gate` 区分 `passed` / `failed` / `not applicable`；里程碑与最终发布前须手动运行 [full-qualification.yml](../../.github/workflows/full-qualification.yml) 完成全量对等验收）：
* **V2 Go 测试、竞态、静态构建与漏洞扫描 Jobs**：保留 `go test`、`go test -race ./...`（CGO 启用，与静态构建隔离）、`govulncheck`、真实 Prometheus（2.53.1/3.5.0）+ Blackbox、真实 SNMP 与 `amd64/arm64` 静态构建（`web/embed.go` 离线内嵌打包、loopback smoke 与 ENOSPC）。
* **前端与离线验收 Job**：执行 `tsc --noEmit`、Playwright 核心页面 0 闪烁与断外网零外部请求断言（D/E 阶段引入）。
* **合同与回放夹具语义回归 Jobs**：基于 `fixtures/` 自动验证 6 条 V1 业务铁律、V1→V2 Golden 对等与合同一致性；历史 V1 性能基准与已完成的 SQLite 原型测试仅在对应工具/目录变更或手动全量验收时运行。


4. **独立代码与安全审查**：每个大阶段合并前必须执行独立审查，重点核查凭据防泄露、大屏只读越界、SQLite 写锁竞争与 WAL 恢复、SSE 慢客户端隔离、Goroutine 泄漏及设备负载预算。

## 合同入口

- [UI Design System](UI-DESIGN-SYSTEM.md)与[Frontend Contract](FRONTEND-CONTRACT.md)
- [V1 兼容矩阵](V1-COMPATIBILITY-MATRIX.md)与[遗留验收](V1-LEGACY-ACCEPTANCE.md)
- [ADR](adr/README.md)、[数据模型](DATA-MODEL.md)与[采集合同](COLLECTION-CONTRACT.md)
- [性能](PERFORMANCE-CONTRACT.md)、[安全](SECURITY-CONTRACT.md)与[确定性夹具](FIXTURE-CONTRACT.md)
- [迁移回滚](MIGRATION-ROLLBACK.md)与[发布门禁](RELEASE-GATES.md)
- [主跟踪 #159](https://github.com/yikkrrtykj/monitor-autoconfig/issues/159) · [Phase 0 #160](https://github.com/yikkrrtykj/monitor-autoconfig/issues/160)
