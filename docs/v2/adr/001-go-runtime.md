# ADR 001 · Go 自研核心

状态：锁定。Go 取代自研 Python 运行时，按 [兼容矩阵](../V1-COMPATIBILITY-MATRIX.md) 迁移。跨平台静态构建对象为自研程序，外部采集组件仍由部署层组装。Linux amd64/arm64 使用 CGO=0 构建，竞态检测在支持的 CGO 环境独立运行。通过契约测试与影子对照判断性能和语义。

Rust sidecar 限 V2.3+ 有量化证据的专项瓶颈。Phase 0 可验证数据库候选驱动，任何可部署 Go 核心入口属于 V2.0。
