# Phase 0 迁移、影子与回滚合同

## 导入与配置事务

以 V1 清单、配置、环境、事故、身份、配置版本和活动 TSDB 创建只读输入清单，记录来源 SHA、schema、映射及计数。导入在独立候选 Workspace 和事务中完成，校验引用、差异和文件完整性后再候选切换，失败保留原始数据。

V1 → Schema 2 转换（V2.0-C C-R04）：输入为 V1 `event-config.yml`，可选 `.env`、`custom-ping.json` 与 `custom-ping-dns.json`，全部只读；`.env` 敏感值在解析时即丢弃。转换生成 collection / infra / monitor（Ping、Custom 策略、Player、Topology）完整段，并为每个 V1 来源（配置路径、`.env` 键、Custom 目标）给出唯一状态：`converted`、`needs_manual_input`、`sensitive_not_imported`、`retired`、`not_applicable`、`conflict_unsupported`。导入创建禁用候选（revision 1 仅含基础/大屏/Remote OB/Business VLAN），完整聚合作为导入管理员的草稿，必须经脱敏 Diff、预检和 Apply 才生效。V1 无 HA 模式和凭据值：HA 模式留空、凭据只写环境变量引用，预检在管理员补齐前失败。启用门禁绑定导入草稿本身（无论有无关键行）：仅当最新导入记录所链接的导入草稿经预检并 Apply 到 Applied 后才允许启用；无关 Apply、已被替换的旧导入草稿、进行中 / 失败 / 已恢复的导入操作都不解除（`import_review_required`，`review` 为 `draft_missing` / `not_applied` / `operation_<state>`）。草稿创建失败、草稿被删除、导入 Apply 失败或 CLI 导入时，管理员以 `POST /api/v2/workspaces/{ws}/imports/v1/draft` 从已存储的导入计划在当前 revision 上重建导入草稿，新草稿取代旧链接。冲突项不写入聚合。Custom Ping 目标一律禁用导入，启用即新的探测授权；V1 DNS generation 只作历史，导入时关闭仍开放的 generation，不生成端点授权窗口，新 generation 编号接续导入最大值。模板只复制剥离凭据的配置，不含导入记录、DNS 历史、Custom 目标或任何授权窗口。

新 Workspace 的 Remote OB 默认关。V1 若已设置 Tunnel/Business VLAN 接口映射，导入按已配置分别开启，显式源开关优先；配置冲突或不完整需进入迁移报告供 Owner 决策，禁止静默丢弃。Enabled 且没有可用映射显示 Unconfigured。禁用隐藏展示。保存模块配置和来源证据。

Config Revision 比较、快照、operation 唯一键与状态写入按 [数据合同](DATA-MODEL.md)；Pending 有界复查，确定失败定向恢复，恢复失败提示人工介入。旧 V1 数据中的事故保留原始历史与超限保护。

预检证据（V2.0-C C-R05）只在预检读事务内读数据库，不做网络 I/O：其他启用 Workspace 的已应用配置（采集目标、防火墙/VIP/WAN 发现与固定 WAN 地址、静态选手地址）与运行时持有（活动管理地址、开放 Ping 授权窗口、开放选手绑定、启用的 Custom 目标与开放 DNS generation、动态 ISP 线路的 WAN IP / 指标目标），以及本 Workspace 的动态状态（Custom revision 与 generation、开放 DNS generation、Device/Port 与选手绑定、开放授权窗口、WAN 清单 generation、运行时加载 revision）。任何证据源读取失败或超出上限（`MaxClaims`）都以 `evidence_unavailable` 判预检失败，不当作“无冲突”。采集、基础设施和选手地址与他方持有冲突为失败，Ping 目标与他方持有重叠为警告。Apply 在写事务内重新授权并重算证据摘要，摘要、草稿、base revision 或生命周期 generation 任一变化即 `preflight_stale` / 对应冲突。存在未结束配置操作时 Custom Ping 增删改一律拒绝（`config_operation_in_progress`），其 revision 变化同样使旧预检失效。

## 归档与切换

Template 剥离历史及凭据；Backup 包含恢复所需状态，保护所需秘密；Archive 保有 SQLite 一致性备份、TSDB 块、拓扑、报告、脱敏配置、窗口与 SHA256SUMS。TSDB Snapshot 的管理端只允许内部隔离调用；包含所需 head 时段，恢复试读确认完整性。原生完整 TSDB 快照限实例级灾备权限。只有证明确含单一已授权 Workspace 的隔离实例才可直接用于 Workspace Archive；共享实例必须生成并复核仅含目标 Workspace 的 SQLite 与时序导出。范围无法证明时阻断导出、跨 Workspace 恢复、清理。通过校验与隔离恢复演练才可归档后清理对应范围。在线保留按 30 天评估，另定归档生命周期。

影子期至少 72 小时，复用原抓取，V2 只读 V1 且模拟通知。隔离输出与 V1 运行目录，比较对等、资源、告警和快照；仅 Owner 可授权流量切换。需要专项采集的设备范围和预算单独审核。

| 故障 | 处理 | 验收 |
| --- | --- | --- |
| 启动或程序退化 | 回退程序/服务单元，旧版无法读取新 schema 时用对应数据备份 | 管理、读路径和告警所有权恢复 |
| SQLite/迁移失败 | 保留失败输入，使用同代一致性备份；验证事务完整性再恢复 | 计数、参照、历史时间段核对 |
| 配置或规则错误 | 回退匹配 revision 和规则快照，复查后定向恢复受影响模块 | 操作状态明确，健康服务保持身份 |
| 已切 V2 后回退 V1 | 停 V2 写入，封存其 DB/告警/审计增量及 TSDB；恢复 V1 投影和告警所有权 | 双向保全时间窗，无重复通知与静默数据丢失 |

V2.0-E 实现（[#182](https://github.com/yikkrrtykj/monitor-autoconfig/issues/182)）：单 Workspace 归档见 `internal/archive`，命令为 `archive-create`、`archive-verify`、`archive-restore-drill`。共享 Prometheus 无法证明单一 Workspace 范围，因此时序数据不导出，在 manifest 中记录为排除，不解除任何时序清理。程序和数据的分级回滚见 `deploy/v2/{upgrade,rollback,uninstall}.sh`，操作步骤见 [安装运维手册](operations/INSTALL.zh-CN.md)。

[Prometheus TSDB API](https://prometheus.io/docs/prometheus/latest/querying/api/#tsdb-admin-apis)
