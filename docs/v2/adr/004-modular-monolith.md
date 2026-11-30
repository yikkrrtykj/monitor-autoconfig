# ADR 004 · 模块化单体与采集分工

状态：锁定。进程入口装配 auth、workspace、ingest、snapshot、topology、incident、notify、health、storage 等模块。领域通过接口依赖基础设施，HTTP/SSE 投影经过统一鉴权；存储与采集适配器不反向依赖编排层。统一二进制发布、自监控和失败边界。

继续使用 Prometheus、SNMP Exporter、Blackbox Exporter、Unpoller、Grafana。新增 Go 专项适配仅用于尚缺的精确读取和领域计算。保留 LibreNMS 兼容期，按数据源逐项退出核心路径。详见 [采集合同](../COLLECTION-CONTRACT.md)。
