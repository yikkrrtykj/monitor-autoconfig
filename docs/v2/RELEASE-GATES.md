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

V2.0-B1 / B2 已按各自 PR 合并（#171、#173）。V2.0-B3（Ping/DNS、历史、FDB 证据、选手与赛事、骨干拓扑、统一快照、SSE、System Health，[#174](https://github.com/yikkrrtykj/monitor-autoconfig/issues/174)，Draft PR #175）在隔离环境开发：**V2.0-B3 MERGE HOLD / V2.0-C IMPLEMENTATION HOLD / PRODUCTION HOLD**。B3 运行时生产默认关闭，V2 AP 自动目标发布保持关闭，D1–D5 保持 OPEN。
