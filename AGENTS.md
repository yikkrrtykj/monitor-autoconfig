# Agent 工作协议

本文件适用于整个 `monitor-autoconfig` 仓库。使用中文沟通和维护工程文档。
标准入口文件名为 `AGENTS.md`；不要另建 `agent.md` 或复制多份相互冲突的规则。

## 用户意图与边界

- 如果需求存在逻辑、根本性错误，或与原需求明显不同，先指出问题、影响和推荐方案；只有用户明确坚持原方案，才在允许范围内继续该方案。普通实现细节自行判断。
- 每批只处理明确范围；GitHub Issue 记录目标、TODO、验收条件和受影响模块，PR 记录改动与验证。不要因“还能优化”反复改动已验收模块。
- 以当前会话的明确指示为准；活跃任务以 GitHub Issue/PR、实际 Git 和 CI 为准，仓库文档保留稳定约束与操作手册。发现来源冲突时核实，不能默默把推测当结论。
- 默认由当前 Agent 串行实施、自查、提交。仅在用户明确要求时启用子 Agent；多人同时工作时也只能有一个 Git 写入者。

## 每次开始或恢复上下文

1. 阅读本文件、[项目约束](docs/PROJECT_CONTEXT.md)，查询 GitHub 上相关的开放 Issue、PR；旧 `todo.md`、STATUS 和迭代记录已迁入 [历史 Issue #16–#24](https://github.com/yikkrrtykj/monitor-autoconfig/issues?q=is%3Aissue+is%3Aclosed+%22%E5%8E%86%E5%8F%B2%E8%B5%84%E6%96%99%22)，不在仓库继续维护。
2. 按本次范围阅读相关的 [工程标准](docs/ENGINEERING.md)、[Git 规范](docs/GIT_WORKFLOW.md)、[文档规范](docs/DOCUMENTATION.md)、源码和专题文档，不把全部历史重新灌入上下文。
3. 检查实际分支、工作区、暂存区和近期提交；修改前记录基线。远端跟踪引用可能过期，不能据此声称 GitHub 已同步。
4. 有他人改动时保留原样，明确归属，只提交本轮文件；暂存区已有他人内容时先解决归属，不混入提交。
5. 从对应 Issue/PR 的未完成项继续。没有新故障或新证据，不重做已完成审计，不重审冻结 ISP。

## 工程与安全底线

- 遵守 [工程标准](docs/ENGINEERING.md)：小步修改、清晰模块边界、输入和资源有界、超时明确、失败可诊断、测试覆盖真实行为。
- Golden appliance 已冻结且故意移除 `.git`；禁止访问或修改 Golden。公司服务器由用户执行部署命令，Agent 不自动连接。
- 不制作 Linux 验证包或独立测试镜像。现有本地测试及 GitHub CI 保留，公司服务器承担部署和运行验收。
- ISP/HA 模型及凭据处理遵循 [项目约束](docs/PROJECT_CONTEXT.md)。真实生产故障以外不得重新审查或重构 ISP。
- 公司 Auto Delete 四开关必须保持 `true / true / true / false`，对应顺序见项目约束。未经用户明确批准，禁止将 `DEVICE_AUTO_DELETE_DRY_RUN` 改为 `false`。
- 不在生产执行真实设备 DELETE，不为测试主动发送飞书消息。不得删除、移动、提交服务器既有 `.env` 备份、日志、运行目录或未跟踪的 `VERSION`。
- 不打印或提交真实凭据、完整生产配置、原始事故内容。测试使用脱敏样例和临时目录。

## Monitor V2 合同

- 实施入口为 [V2 Master Roadmap](docs/v2/MASTER-ROADMAP.md) 和 [Release Gates](docs/v2/RELEASE-GATES.md)。Owner 授权前不得合并、启动 V2.0 或部署。V1 运行时与 UI 继续使用现有合同。
- [六视图 Prototype Gate](docs/v2/FRONTEND-CONTRACT.md) 经 Owner 确认后才可批量实施 UI；按 [V1 兼容矩阵](docs/v2/V1-COMPATIBILITY-MATRIX.md) 保护无线采集、独立 AP ICMP、告警、纳管和共享 FDB。仅在 V2 退役已经批准的定位和页面。
- CI 采用按变更范围分层门禁（详见 [Release Gates](docs/v2/RELEASE-GATES.md)）：各工作流通过常驻汇总检查（`V1 CI Gate`、`V2 CI Gate`、`Phase 0 CI Gate`）明确区分 `passed`、`failed`、`cancelled` 与 `not applicable`；**不再机械要求每个 V2 PR 运行全部 23 项检查，而是要求所有适用 CI 与汇总门禁通过**。不得降低 V2 安全与正确性门槛，不删 V1 源码；C/D 新增前端目录（如 `web/`）及 package 配置等新产品目录时，须同步纳入相应 CI scope，禁止新增产品目录默认全部跳过。里程碑及最终发布前须手动触发 `Full Compatibility Qualification` 完成全量对等验收。PR 并发仅可自动取消已被新提交替代的过时运行，不得取消最终 HEAD 或 `main` 推送验证。

## Git 协议

- 代码更新先有对应 GitHub Issue（可在本轮创建），再从已同步的 `main` 创建 `codex/` 分支并提交；普通 push 到同名远端分支后创建 PR，正文写 `Refs #编号`。代码里只有确需留在源码附近的待办才写 `TODO(#编号): ...`，不复制 Issue 清单。
- PR 承载改动、测试、CI、限制和部署说明；Issue 承载 TODO、审计、生产验收及收口状态。旧 `todo.md`、STATUS 和迭代记录的原文已转存 Issue；稳定行为说明、运维手册或安全约束确有变化时才修改相应文档。
- 不为单个批次新建计划、TODO、STATUS、交接、实现笔记、验收记录或部署 runbook Markdown；这类过程信息直接写对应 Issue/PR。现有长期文档仅在跨批次适用的行为、规则或操作确有变化时更新；新增 runbook 须具有可复用的长期操作价值，不能只为一次 PR 部署或验收而建。
- 不自行合并 PR；通过审查和 CI 后由获授权的人员合并。不能为已经直接进入 main 的旧提交补造 PR。
- 不 amend、rebase、force push、改写历史，不用 `reset --hard`、`clean` 或自动 stash 掩盖冲突。补丁使用追加 commit；分歧处理见 [Git 规范](docs/GIT_WORKFLOW.md)。
- 精确暂存本轮文件并审查暂存 diff；不得盲用 `git add .` / `git add -A`。

## 每轮结束必须执行（含文档迭代）

1. 完成范围内实现和自查；运行与风险匹配的验证。缺少 Linux Python 3.13、Node 20、ShellCheck 等环境时记录未验证项，不仅因缺工具阻止 push；已发现的真实阻断必须处理。
2. 将进度、关键决策、原因、证据、失败/未测项和下一步写到对应 Issue/PR；仅在稳定行为或操作变化时更新相应文档，不重复维护 `todo.md`、STATUS 或迭代记录。
3. 执行 `git diff --check`，检查文档链接、命令路径和敏感信息；审查精确暂存内容，普通提交并 push 工作分支，创建/更新 PR 并关联 Issue。验证远端分支包含目标提交；失败则记录实际状态，不声称成功。
4. 严格区分“本地验证”“已提交”“已推送”“CI 通过”“已部署”“生产验收通过”。生产验收只能据用户反馈或实际授权执行结果记录；待验收可结束本地交付，不能标记业务批次已收口。其中“CI 通过”指当轮全部适用 CI 与对应汇总门禁（`V1 CI Gate`、`V2 CI Gate`、`Phase 0 CI Gate`）均通过，并如实区分 `passed` 与 `not applicable`、首次失败与重跑。
5. 涉及运行行为/部署的交付，在 PR 或对应 Issue 中一次给齐 fetch/pull、部署、configured、源码/容器/HTTP 一致性、四开关和网页验收步骤；可链接必要的稳定操作手册。纯流程或文档迭代明确不需要重启服务，已有待部署事项继续保留。
6. **先把交接写到 Issue/PR 并提交本轮必要文件，再压缩上下文。** 若当前工具可调用上下文压缩则执行；否则明确报告“交接已持久化，未执行客户端压缩”。不得把普通摘要当作实际压缩。
7. 最终回复给出结果、提交/推送/PR/CI 状态、验证及限制、Issue/PR 链接与唯一下一步。恢复时按本文件开头顺序读取，不依赖长聊天历史。

## Code Review Rules

- 优先报告可复现的正确性、兼容性、权限、数据丢失、删除安全、凭据泄露和部署误报问题，指出触发条件、影响与代码位置。
- 核查异步旧响应是否能覆盖新状态，超时/异常是否被误判成功，存储失败是否改变既有数据，UNKNOWN 是否错误进入删除流程。
- 核查测试是否验证外部行为和失败分支；避免只匹配实现字符串。格式偏好不作为阻断，不扩大到冻结模块。
