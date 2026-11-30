# ADR 003 · SQLite WAL 与 Prometheus

状态：SQLite WAL、单写入连接与 `VACUUM INTO` 锁定；`modernc.org/sqlite` 为纯 Go 候选。采用条件见 [数据模型](../DATA-MODEL.md) 与 [门禁](../RELEASE-GATES.md)。

SQLite 持有事务实体与事件，Prometheus 持有时序指标。Repository 隔离调用者，未来 PostgreSQL 采用独立 SQL、事务与兼容性验收。设备与端口永久身份及有效期必须在 V2.0 之前冻结。
