# Monitor V2 安装与运维手册（简体中文）

[English](INSTALL.en-US.md)

本手册适用于 V2.0 离线发布包（`monitor-v2-<版本>-linux-<amd64|arm64>.tar.gz`）。V1（`librenms+grafana/`）的安装与公司部署手册不在此处；V2 任何脚本均不修改 V1 文件、V1 数据库或 V1 Auto Delete 四开关（公司环境必须保持 `true / true / true / false`）。

> 发布状态：当前处于 **V2.0 RC OWNER ACCEPTANCE PENDING** 与 **PRODUCTION HOLD**；72 小时稳定性验收与 Owner 现场验收完成前，不得切换生产入口。

## 1. 部署模式与离线组件

V2 支持两种明确部署模式：

- **Standalone（`--mode standalone`，推荐新装）**：面向空白主机独立运行，不依赖 V1 目录或 Docker。发布包已内置全部固定版本与 SHA-256 校验的离线组件：
  - `monitor`、`v2soak`（CGO_ENABLED=0 静态二进制，已内嵌前端）
  - Prometheus `2.53.1`（含 `promtool`，监听回环并启用 `--web.enable-lifecycle` 与 `--web.enable-admin-api`）
  - Blackbox Exporter `0.25.0`（含 ICMP `CAP_NET_RAW` systemd 权限配置）
  - SNMP Exporter `0.26.0`（加载随包附带的 `snmp/upstream.yml`、`snmp/modules.yml` 与 `snmp/auth.yml`）
- **Shadow（默认 / `--mode shadow`）**：与 V1 并行观察时使用，复用 V1 回环 Prometheus 只读数据源，禁止写回 V1 目录或 V1 目标位置，也不运行独立 V2 Exporter 堆栈。

## 2. 前提条件

- Linux `amd64` 或 `arm64`，`systemd`、`bash`、`sha256sum`、`flock`、`runuser`、`useradd`、`curl`；可选 `iperf3`（缺失时仅按需诊断提示不可用，不阻塞服务安装或启动）。
- 安装阶段完全离线，不访问外网。
- V2 与 Standalone 组件全部只绑定回环地址（默认：Monitor `127.0.0.1:8080`，Prometheus `127.0.0.1:19090`，Blackbox `127.0.0.1:19115`，SNMP Exporter `127.0.0.1:19116`）；浏览器通过 SSH 隧道或受控本机反向代理访问。

## 3. 校验与安装

```bash
sha256sum -c SHA256SUMS-<版本>
tar -xzf monitor-v2-<版本>-linux-amd64.tar.gz
cd monitor-v2-<版本>-linux-amd64

# 独立完整部署（推荐空白主机）：
sudo ./deploy/install.sh --mode standalone

# 并行影子部署（仅监测/只读对比）：
# sudo ./deploy/install.sh --mode shadow
```

安装脚本执行流程：

1. 检查包内 `SHA256SUMS` 并防路径穿越，校验不通过立即中止。
2. 在 `/var/lib/monitor-v2/.deploy.lock` 上获取排他 `flock`，防止并发安装/升级/回滚冲突。
3. Standalone 模式下强制校验 Prometheus / Blackbox Exporter / SNMP Exporter 二进制均存在（缺件即阻断）。
4. 创建 `monitor-v2` 系统用户及目录：`/opt/monitor-v2/releases/<版本>`、`/etc/monitor-v2`（0750）、`/var/lib/monitor-v2`（0700）。
5. 仅当配置不存在时生成初始配置：
   - **Standalone**：`/etc/monitor-v2/config.json`（`deploy_mode: "standalone"`, `shadow_mode: false`, `notifications_enabled: false`, 回环 Prometheus `http://127.0.0.1:19090` 与独立 target 目录 `/var/lib/monitor-v2/targets/{custom,players,infra,snmp}`，**AP 自动发布保持关闭**）；同时生成 `monitor.json`、`infra.json`、`prometheus/prometheus.yml`、`prometheus/monitor-v2.rules.yml`、`blackbox/config.yml`、`snmp/{upstream.yml,modules.yml,auth.yml}`（`auth.yml` 权限 `0600`），并用 `promtool check rules/config`、`blackbox_exporter --config.check`、`snmp_exporter --dry-run` 做静态校验。
   - **Shadow**：`/etc/monitor-v2/config.json`（`deploy_mode: "shadow"`, `shadow_mode: true`, `notifications_enabled: false`）与 `/etc/monitor-v2/v2-scrape.env`。
6. 在服务停止状态下执行数据库迁移与只读 `monitor schema-check`，安装 systemd 单元（Standalone 含 4 个单元），确认回环就绪，并记录至 `/var/lib/monitor-v2/deploy.log`。

> 注意：Standalone 新装默认使用占位 SNMP community（`/etc/monitor-v2/snmp/auth.yml` 中的 `CHANGE_ME_SNMP_COMMUNITY`）且 `notifications_enabled` 为 `false`；启用真实设备 SNMP 采集或飞书外发前必须按需完成修改。

常用选项：`--mode standalone|shadow`、`--prefix`、`--etc`、`--data`、`--listen`、`--prom-listen`、`--blackbox-listen`、`--snmp-listen`、`--dry-run`。

创建首个管理员（密码从标准输入读取）：

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor user-create -config /etc/monitor-v2/config.json -username admin
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor user-grant -config /etc/monitor-v2/config.json -username admin -role admin
```

## 4. 配置要点

`/etc/monitor-v2/config.json` 为单个 JSON 对象，严格拒绝未知字段：

| 字段 | 说明 |
| --- | --- |
| `deploy_mode` | `"shadow"` 或 `"standalone"`。必须与 `shadow_mode` 一致；`shadow` 要求 `shadow_mode: true`，`standalone` 要求 `shadow_mode: false`。 |
| `shadow_mode` | Shadow 硬禁令：通知仅记录为 `suppressed_shadow`，进程不执行外部飞书发送，禁止写入 V1 目标目录，且关闭 Standalone 目标发布目录。 |
| `notifications_enabled` | 默认 `false`。即使在 Standalone 模式下，未显式设为 `true` 前不会真实外发飞书消息（投递记录为 `suppressed_disabled`）。 |
| `prometheus_url` | 回环地址的 Prometheus URL。 |
| `monitor_infra_target_dir` / `infra_snmp_target_dir` | Standalone 基础设施 ICMP 与 SNMP `file_sd` 输出目录（必须互不重叠且不与 V1 重叠）。 |
| `infra_ap_target_dir` | 独立 AP 目标发布开关保持关闭（`ap_target_publication_v2: false`）；默认不配置该字段，AP 采集维持手工/既定只读边界。 |
| `monitor_enabled` / `infra_enabled` / `collection_enabled` | 采集与计算运行时开关，Shadow 下保持保守或经批准后开启。 |

## 5. 从 V1 导入（只读）

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor import-v1 -config /etc/monitor-v2/config.json -workspace <ID> -name <名称> -event-config <V1 event-config.yml>
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor import-v1-incidents -config /etc/monitor-v2/config.json -workspace <ID> -file <V1 事故存储 JSON>
```

两项导入均只读 V1 源文件，整体校验（≤1000 条、单条 ≤64 KiB、处理记录 ≤200、文件 ≤16 MiB），不覆盖旧版且不混入 V2 告警事件。

## 6. 告警、飞书外发边界与不确定态处理

- 分类独立：基础设施、选手 Ping（默认关闭外发）、AP ICMP、AP 控制器状态互不混同。
- 持续 `sustain` 触发、`recover` 恢复，Unknown/Stale 不计入恢复并在超限后撤回；Webhook 仅限官方飞书/Lark HTTPS 域名，脱敏展示与审计。
- **发送前栅栏与租约调度**：投递调度受并发上限、原子 lease 认领及恢复机制保护；每次真实 HTTP 外发前再次核验 Workspace 生命周期状态/代数（否则标记 `suppressed_lifecycle`）与目标 Webhook SHA-256 指纹（变更则标记 `suppressed_target_changed`）。
- **不确定投递（`uncertain`）**：发生发送超时、中断取消或 HTTP 200 响应格式异常等已写出请求但回执不明场景时，系统记录为 `uncertain`，**绝不盲目自动重试导致重复告警**；恢复持久化内置脱离式短暂重试与降级钩子。

## 7. 备份、Workspace 归档与删除资格边界

- **实例全库备份（认证+加密）**：
  - 创建：`monitor backup-create -config ...`
  - 校验：`monitor backup-verify -config ... -dir <目录>`
  - 隔离恢复：`monitor backup-restore -config ... -dir <目录> -target <新路径>`
  - 密钥位于 `/var/lib/monitor-v2/keys`，异机保存备份必须同时安全备份密钥目录。
- **单 Workspace 归档（仅非 active 状态）**：
  - **Complete 完整归档（Standalone）**：当提供 `-prom-data-dir /var/lib/monitor-v2/prometheus` 且单 Workspace TSDB 数据可完整隔离并生成 `/api/v1/admin/tsdb/snapshot` + `tsdb.tar.gz.enc` + `SHA256SUMS` 时，记为 `completeness: complete`、`metrics_included: 1`。可通过 `monitor archive-restore-drill -config ... -id <ID> -target <新库> -prom-bin /opt/monitor-v2/current/bin/prometheus` 拉起临时只读 Prometheus 验证还原后的时序数据。
  - **Partial 部分归档（Shadow / 无独立 TSDB）**：共享 Prometheus 或缺少独立 TSDB 证明时仅生成数据库归档，明确标为 `completeness: partial`、`metrics_included: 0`。
- **删除资格保护（`DeleteEligibility`）**：只有在 Workspace 已 tombstone、存在已通过校验（`verified_at`）且还原演练通过（`drill_outcome=passed`）、代数匹配且为 **Complete** 归档时才解除阻断条件；**V2 绝不自动删除历史数据**。

## 8. 采样与采集配置

- **Standalone**：直接管理 `/etc/monitor-v2/prometheus/prometheus.yml`（ISP 1s、其他 Ping 2s、AP 5s、SNMP 10s–600s），无需 `--v1-dir` 或 Docker：
  ```bash
  sudo /opt/monitor-v2/current/deploy/scrape-profile.sh plan
  sudo /opt/monitor-v2/current/deploy/scrape-profile.sh apply
  ```
  `apply` 先执行 `promtool check rules/config`，再调用回环 Prometheus `/ -/reload` 热加载；`revert` 仅适用于 V1 compose 覆盖场景，Standalone 下会拒绝。
- **Shadow**：保持 `--v1-dir <V1目录>` 流程，`apply`/`revert` 必须带 `--confirm-cutover` 且在 `shadow_mode: false` 后方可生效。

## 9. 升级、预停机校验与分级回滚

所有升级与回滚脚本均持有 `.deploy.lock`，在调用 `systemctl stop` **之前**完成严格校验与隔离预恢复：

```bash
# 在新包解压目录执行升级：
sudo ./deploy/upgrade.sh
```

1. **停服前只读校验与在线备份**：用新版二进制只读运行 `monitor schema-check` 验证可兼容（绝不提前建库、WAL 或 SHM），接着在线创建并校验加密备份。任何失败均不停止运行中的服务。
2. 停止服务（Standalone 按先 Prometheus 后 Exporter 顺序），迁移数据库并校验新 schema 与规则，更新单元并按配置中真实的 `effective_listen` 轮询 `/readyz`。

分级回滚：

```bash
# 仅回滚程序（同 schema 或向后兼容时）：
sudo /opt/monitor-v2/current/deploy/rollback.sh --level program

# 回滚数据并可附带回退至上一程序版本：
sudo /opt/monitor-v2/current/deploy/rollback.sh --level data --backup <备份目录> --with-program
```

- `--level program` 在**停服前**先对现有库执行只读 `schema-check`，若当前 schema 高于目标版本则当场拒绝而不中断在服进程。
- `--level data` 在**停服前**完成 `backup-verify`、向同文件系统兄弟临时目录隔离 `backup-restore` 以及 `schema-check`；全部通过后才停服，并将现用 `monitor.db*` 完整移入 `/var/lib/monitor-v2/pre-rollback-<时间>/`（绝不删除）后再切换。

## 10. 卸载

```bash
# 默认仅移除程序与全部 4 个 systemd 单元，保留配置、数据库、密钥与归档：
sudo /opt/monitor-v2/current/deploy/uninstall.sh

# 彻底清除（必须全部满足：外部已校验备份 + 本机主机名确认，并先导出 .keys 旁路副本）：
sudo /opt/monitor-v2/current/deploy/uninstall.sh --purge-data --backup <数据目录外的备份> --confirm-host "$(hostname)"
```

## 11. 稳定性验收（`v2soak`）

`v2soak` 默认 **fail-closed**：一旦 `-mode` 所需监控端/Prometheus/认证凭据或对比证据缺失、采样中断或出现未解释重启，将输出 `incomplete_evidence` 并返回**非零退出码**。

```bash
# Standalone 示例（推荐从环境变量/文件提供监控口令以同时核验 /live、SSE /stream 与 Prometheus）：
MONITOR_SOAK_PASS='...' /opt/monitor-v2/current/bin/v2soak \
  -mode standalone \
  -url http://127.0.0.1:8080 \
  -prom-url http://127.0.0.1:19090 \
  -config /etc/monitor-v2/config.json \
  -data-dir /var/lib/monitor-v2 \
  -workspace <WorkspaceID> \
  -username admin \
  -password-env MONITOR_SOAK_PASS \
  -pid "$(systemctl show -p MainPID --value monitor-v2)" \
  -duration 72h \
  -out <新输出目录>
```

关键核验项：

- 通过 `/proc/<pid>/stat` 启动时间与命令行检测进程重启（`pid_restarts`）；
- 记录最大采样间隔（`max_sample_gap_seconds`）及显式 SQLite 读取错误（`db_read_errors`）；
- Shadow 模式额外可传入 `-v1-parity-file` 进行基线对等比较，若出现外部通知外发即判失败；
- 只有连续采样满 72 小时且全指标无违例才输出 `passed_72h`；自测使用 `-mode self-test`。

## 12. 排障常用命令

- 只读 schema 检查（不触碰 WAL/SHM）：`/opt/monitor-v2/current/bin/monitor schema-check -config /etc/monitor-v2/config.json`
- 服务状态与日志：`journalctl -u monitor-v2 -u monitor-v2-prometheus -u monitor-v2-blackbox -u monitor-v2-snmp-exporter`
- 本地就绪检查：`curl -s http://127.0.0.1:8080/readyz`
- 恢复与 WAL：`monitor recovery-status` / `monitor wal-status` / `/var/lib/monitor-v2/deploy.log`
