# Monitor V2 安装与运维手册（简体中文）

[English](INSTALL.en-US.md)

本手册适用于 V2.0 离线发布包（`monitor-v2-<版本>-linux-<amd64|arm64>.tar.gz`）。V1（`librenms+grafana/`）的安装与公司部署手册不在此处，V2 的任何脚本都不修改 V1 文件、V1 数据库或 V1 Auto Delete 四开关（保持 `true / true / true / false`）。

> 发布状态：V2.0 RC 仍需 Owner 验收；72 小时影子运行与现场验收是 RC/生产门禁，未完成前保持 **PRODUCTION HOLD**，不得切换生产入口。

## 1. 前提

- Linux amd64 或 arm64，systemd，`bash`、`sha256sum`、`runuser`、`useradd`；`curl` 用于就绪检查（缺失时只跳过检查）。
- 不需要外网：程序为静态二进制，前端已内嵌，安装不下载任何内容。
- V2 只监听回环地址（默认 `127.0.0.1:8080`），浏览器经 SSH 隧道或经批准的本机反向代理访问。
- Prometheus 与 V1 共用时，`prometheus_url` 必须是回环地址。

## 2. 校验与安装

```bash
sha256sum -c SHA256SUMS-<版本>
tar -xzf monitor-v2-<版本>-linux-amd64.tar.gz
cd monitor-v2-<版本>-linux-amd64
sudo ./deploy/install.sh
```

安装脚本会：

1. 按包内 `SHA256SUMS` 校验每个文件，失败即停止；
2. 创建系统用户 `monitor-v2`，目录 `/opt/monitor-v2/releases/<版本>`（程序）、`/etc/monitor-v2`（配置，0750）、`/var/lib/monitor-v2`（数据，0700）；
3. 仅当配置不存在时写入 `/etc/monitor-v2/config.json`：**影子模式开启**、回环监听、Ping/Players 计算周期 1 s；
4. 安装 V2 采样配置 `/etc/monitor-v2/v2-scrape.env`（选手 Ping 2 s），**此时不生效**，见第 7 节；
5. 执行数据库迁移，安装并启动 `monitor-v2.service`，等待 `/readyz`。

重复执行安装是幂等的：已有配置、数据和同版本程序保持不变。已安装其他版本时会提示改用 `upgrade.sh`。常用参数：`--prefix`、`--etc`、`--data`、`--listen`、`--dry-run`（只打印动作）。

创建首个管理员（密码从标准输入读取）：

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor user-create -config /etc/monitor-v2/config.json -username admin
```

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor user-grant -config /etc/monitor-v2/config.json -username admin -role admin
```

## 3. 配置要点

`/etc/monitor-v2/config.json` 为单个 JSON 对象，未知字段被拒绝。常用字段：

| 字段 | 说明 |
| --- | --- |
| `shadow_mode` | 默认 `true`。影子模式硬禁令：飞书通知只记录为 `suppressed_shadow`，进程内没有 HTTP 发送器；目标/数据目录不得位于 V1 位置（`/etc/prometheus/targets`、`/var/lib/docker/volumes`、`librenms+grafana`）；`collection_enabled` 需要 `shadow_collection_approved`（Owner 批准的采集范围）。不能通过环境变量关闭。 |
| `prometheus_url` | 回环地址的 Prometheus。 |
| `monitor_enabled` / `infra_enabled` / `collection_enabled` | 各运行时开关，默认关闭。 |
| `monitor_refresh_interval` | Ping/Players 计算周期，默认 1 s。 |
| `notify_interval`、`notify_send_timeout`、`alert_max_rows` | 告警评估与投递节拍、单次发送超时、历史上限。 |

Workspace 级配置（飞书、Grafana 外链等）在网页「配置」中以草稿 → 预检 → 应用完成。Grafana 只作为只读外链（只填 `enabled` 与 `url`，带用户名/令牌/密码会预检失败）。

## 4. 从 V1 导入

两项导入都只读 V1 文件，不回写：

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor import-v1 -config /etc/monitor-v2/config.json -workspace <ID> -name <名称> -event-config <V1 event-config.yml>
```

```bash
sudo -u monitor-v2 /opt/monitor-v2/current/bin/monitor import-v1-incidents -config /etc/monitor-v2/config.json -workspace <ID> -file <V1 事故存储 JSON>
```

事故导入整体校验（≤1000 条、单条 ≤64 KiB、处理记录 ≤200、文件 ≤16 MiB），有一条无效则一条都不写；重复导入不变的事故为空操作，已变化的事故新增版本，不覆盖旧版本，也不混入 V2 告警事件。

## 5. 告警与飞书

- 分类相互独立：基础设施、选手 Ping（默认不通知，需显式开启）、AP ICMP、AP 控制器。选手 Ping 不影响基础设施健康；AP ICMP 与控制器状态互不代表。
- 问题持续 `sustain` 秒才告警，恢复需持续 `recover` 秒正常；Unknown/Stale 期间不计入恢复，长期 Unknown 记为撤回而非恢复；同一问题只通知一次，重启后不重复。
- 失败按退避重试（上限 5 次、10 分钟）；所有测试通知都有审计。**不要用生产飞书群做测试**；影子模式下测试只会记录为 `suppressed_shadow`。
- Webhook 只接受飞书/Lark 官方域名的 https 地址或令牌，日志与界面不显示令牌。

## 6. 备份、归档与恢复

- 实例备份（加密、认证）：`monitor backup-create`；校验：`monitor backup-verify -dir <目录>`；恢复到隔离路径：`monitor backup-restore -dir <目录> -target <新路径>`。
- 备份依赖 `/var/lib/monitor-v2/keys`。异机保存备份时必须同时安全保存密钥目录。
- 单 Workspace 归档（仅非 active）：`archive-create -workspace <ID>`，然后 `archive-verify -id <归档ID>` 与 `archive-restore-drill -id <归档ID> -target <新路径>`。归档只含该 Workspace 的行，凭据被剥离，加密并签名；Prometheus 时序数据为共享范围，不在归档内（manifest 中注明原因）。只有经校验且隔离恢复演练通过、且属于当前生命周期代次的归档才解除删除资格中的 `archive_missing`；V2 从不自动删除历史。

## 7. 采样配置（切换后）

V1 默认选手 Ping 采样保持 5 s。V2 的 2 s 采样只在 Owner 签字切换后显式应用：

```bash
sudo /opt/monitor-v2/current/deploy/scrape-profile.sh plan --v1-dir <V1 目录>
```

```bash
sudo /opt/monitor-v2/current/deploy/scrape-profile.sh apply --v1-dir <V1 目录> --confirm-cutover
```

`apply` 在影子模式下被拒绝；它只通过 `--env-file` 在 V1 `.env` 之后加载 V2 配置并重建 Prometheus 与 Bigscreen 服务，不修改 V1 文件。`revert` 恢复 V1 取值。

## 8. 升级与分级回滚

升级（在新版本解压目录执行）：

```bash
sudo ./deploy/upgrade.sh
```

流程：校验包 → 用旧版本在线创建认证备份 → 安装新版本（旧版本保留为 `previous`）→ 停止 → 迁移 → 启动 → 就绪检查。新版本在改变 schema 之前失败时自动回滚程序；改变 schema 之后失败时服务保持停止，并打印数据回滚命令，由 Owner 决定。

```bash
sudo /opt/monitor-v2/current/deploy/rollback.sh --level program
```

```bash
sudo /opt/monitor-v2/current/deploy/rollback.sh --level data --backup <备份目录> --with-program
```

程序回滚在上一版本无法打开当前 schema 时拒绝；数据回滚先校验备份，恢复到隔离路径，再把当前数据库移到 `pre-rollback-<时间>/`（保留，不删除）后替换。所有动作记录在 `/var/lib/monitor-v2/deploy.log`。

## 9. 卸载

```bash
sudo /opt/monitor-v2/current/deploy/uninstall.sh
```

默认只删除服务与程序，保留配置、数据库、密钥、备份、归档和日志。彻底清除需要 `--purge-data --backup <数据目录外且可校验的备份> --confirm-host <主机名>`，并会先把密钥复制到备份旁。

## 10. 72 小时稳定性验收

```bash
/opt/monitor-v2/current/bin/v2soak -url http://127.0.0.1:8080 -pid "$(systemctl show -p MainPID --value monitor-v2)" -data-dir /var/lib/monitor-v2 -duration 72h -out <新目录>
```

工具只读采样 `/readyz`、进程内存/线程/文件句柄、数据库与 WAL 大小及已发送通知数，输出 `samples.jsonl` 与 `report.json`。只有实际采样满 72 小时且全部阈值通过才为 `passed_72h`；更短的运行只会是 `short_run_passed`，不能代替 72 小时门禁。影子模式下任何已发送通知都判失败。

## 11. 排障

- 服务日志：`journalctl -u monitor-v2`；就绪：`curl -s http://127.0.0.1:8080/readyz`。
- 未完成的恢复操作：`monitor recovery-status`。
- WAL 状态：`monitor wal-status`。
