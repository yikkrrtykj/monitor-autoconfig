# Monitor V2 术语表（zh-CN / en-US）

行为合同见 [Frontend Contract](FRONTEND-CONTRACT.md) 4.4，排版见 [UI Design System](UI-DESIGN-SYSTEM.md) 第 4 节。V2.0-C 建立；翻译资源位于 `web/src/i18n/locales/`，`zh-CN` 为源语言并定义类型化 Key，`en-US` 必须逐 Key 对应（`npm run check:i18n` 与 `tsc` 双重检查）。

## 固定术语

页面不得自行意译下列术语；新增术语先补本表，再加翻译 Key。

| 领域值 / 概念 | zh-CN | en-US | Key |
| --- | --- | --- | --- |
| `normal` | 正常 | Normal | `status.normal` |
| `degraded` | 降级 | Degraded | `status.degraded` |
| `critical` | 严重 | Critical | `status.critical` |
| `stale` | 过期 | Stale | `status.stale` |
| `unknown` | 未知 | Unknown | `status.unknown` |
| `unconfigured` | 未配置 | Unconfigured | `status.unconfigured` |
| Workspace | Workspace | Workspace | `common.workspace` |
| Inspector | Inspector | Inspector | （D 阶段视图） |
| Workspace 生命周期 `active` / `disabled` / `archived` / `template` / `deleted` | 启用 / 停用 / 已归档 / 模板 / 已删除 | Active / Disabled / Archived / Template / Deleted | `workspaceState.*` |
| 角色 `admin` / `operator` / `viewer` / `kiosk` | 管理员 / 运维 / 只读 / 大屏 | Admin / Operator / Viewer / Kiosk | `common.roles.*` |
| 配置草稿 / 预检 / 应用 / 变更对比 | 草稿 / 预检 / 应用 / 变更对比 | Draft / Pre-flight / Apply / Diff | `config.*` |
| 应用操作状态 `pending` → `applying` → `applied` / `failed` → `recovering` → `recovered` / `recovery_failed` | 待执行、应用中、已应用、失败、恢复中、已恢复、恢复失败 | Pending, Applying, Applied, Failed, Recovering, Recovered, Recovery failed | `config.opState.*` |
| 模块步骤 `done` / `pending` / `failed` / `not_applicable` | 完成 / 等待 / 失败 / 不适用 | Done / Waiting / Failed / Not applicable | `config.stepState.*` |
| 校验证据（C-R03） | 校验绑定修订、生命周期代次与模块加载代次（同一修订的周期性重载不改变加载时刻）；适用但无证据为 `pending`，`not_applicable` 只用于真正未配置的模块；关闭模块需确认目标、文件、窗口与缓存已撤销；托管配置读取失败（`managed_read_failed`）或修订无法解码（`managed_revision_undecodable`）时保持当前运行计划，绝不回退到文件配置；恢复操作的类型经 `pending` 保持，失败为最终的 `recovery_failed`（不递归恢复，人工入口为新的 Apply 或 Pending 时的复核）；重启后未完成操作先重新加载再校验 | Verification evidence | — |
| 身份决定 `confirmed_same` / `confirmed_replacement` / `kept_separate` / `evidence_rejected` | 确认为同一设备 / 确认为替换 / 保持独立 / 拒绝证据 | Confirm same device / Confirm replacement / Keep separate / Reject evidence | `identity.decision.*` |

## 规则

- API 只返回语言无关的值（状态、`error.code`、`error.reason`、`conflict_type`、`decision`、检查 `reason`）；界面按 Key 查表。错误 `message` 是英文诊断，不显示、不解析。
- 无翻译的稳定代码按原文以等宽字体显示（例如未知的 `error_reason`），不显示 Key 文本。
- 真实数据不翻译：设备名、接口名、IP、MAC、VLAN、型号、厂商、Hostname、配置路径与模块名（如 `/basics/event_name`、`projection`）、原始证据。
- 允许的非语言字面量仅限记号：版本前缀 `r`（如 `r3`）、分隔符 `·`、`→`、`—`、`✓`。其余 JSX 文本和 `aria-label` / `title` / `placeholder` / `alt` / `label` 字面量由 `scripts/check-i18n.mjs` 拒绝。
- 语言偏好存于服务器（`/api/v2/me/preferences`）；首访按浏览器语言 `zh*` → zh-CN、`en*` → en-US、其他 → zh-CN。赛事大屏语言是大屏配置 `bigscreen.language`，经大屏投影 `language` 下发，不跟随任何运维人员偏好。
