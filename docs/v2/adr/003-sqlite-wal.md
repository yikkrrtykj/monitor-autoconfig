# ADR 003 · SQLite WAL 与 Prometheus

状态：SQLite WAL、单写入连接锁定；一致性备份使用 SQLite 原生机制。V2.0-A 整改（F-04）将实例备份从 `VACUUM INTO` 改为在固定读快照内校验并按页（`sqlite_dbpage`）流式加密输出，因为 `VACUUM INTO` 只能写出明文文件。Owner 已接受该方向，实现经 V2.0-A 独立复审后合并（#163）；技术栈不变。B0-2 增加长期 WAL 维护：提交不执行 checkpoint，后台独立连接 PASSIVE/TRUNCATE（见数据模型）。`modernc.org/sqlite` 为纯 Go 候选。采用条件见 [数据模型](../DATA-MODEL.md) 与 [门禁](../RELEASE-GATES.md)。

SQLite 持有事务实体与事件，Prometheus 持有时序指标。Repository 隔离调用者，未来 PostgreSQL 采用独立 SQL、事务与兼容性验收。设备与端口永久身份及有效期必须在 V2.0 之前冻结。
