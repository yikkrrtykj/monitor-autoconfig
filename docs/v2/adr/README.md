# V2 架构决策

| ADR | 决策 | 状态 |
| --- | --- | --- |
| [001](001-go-runtime.md) | Go 自研核心 | 锁定 |
| [002](002-react-typescript.md) | React、TypeScript、Vite 与内嵌静态资源 | 锁定 |
| [003](003-sqlite-wal.md) | SQLite WAL 与 Prometheus 分工 | 架构锁定；驱动与目标负载结论按门禁 |
| [004](004-modular-monolith.md) | 模块化单体，复用采集生态 | 锁定 |

变更影响接口、存储、部署或安全语义时记录新 ADR，经 Owner 审查后替代旧决策。
