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

设置 `journal_mode=WAL`，写连接池上限 1、可取消的写预算、每连接 `foreign_keys=ON`、有界 `busy_timeout`。重要配置、审计和事件默认以 `synchronous=FULL` 作为持久性验证档，`NORMAL` 对照用于评估吞吐与可接受的断电数据损失。开发入口使用本地文件系统，短读取事务，记录 WAL 体积、checkpoint 阻塞和剩余磁盘，磁盘满时明确失败并保留既有事务。迁移按 schema 版本和事务运行，未知新版本停写。备份用 `VACUUM INTO` 输出到新路径并校验恢复，校验结果持久化后才登记可用。稳定合同与最终基准阈值分开登记。 [SQLite PRAGMA](https://sqlite.org/pragma.html)

Template 剥离历史及凭据；Backup 包含恢复所需状态并严格加密保护；Archive 的每个组件均须验证仅含授权 Workspace。单场归档保有 workspace.db、metrics/、topology/、reports/、config/、manifest.json 和 SHA256SUMS。详见[恢复与归档](MIGRATION-ROLLBACK.md)。

## Workspace、健康与配置事务补充

Workspace 持久化 remote_ob.enabled 与 Business VLAN 显示策略。新建默认和 V1 导入采用不同分支，已有映射与明确启用状态不得静默消失。保留启用无有效映射的 Unconfigured。

Network Health 为 Normal、Degraded、Critical 或 Unknown；Coverage 另存必要来源、每源采集时间、Fresh/Stale/Unknown 和缺失原因。网络故障与覆盖盲区可同在。AP Controller 状态与 ICMP 分列，AP 和选手分母与基础设施隔离。

在同一 SQLite 写事务中，使用 workspace_id 与 expected_revision 条件更新候选，检查受影响行数，生成一致快照并提交 operation 和审计。差异冲突返回可复核的脱敏 Diff，失败不覆盖活动配置。operation 有界复查，区分 Pending 和明确失败，恢复结果独立保存；任务幂等并可按 ID 续查。见 [Frontend Contract](FRONTEND-CONTRACT.md)。
