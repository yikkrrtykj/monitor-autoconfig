# V2 采集合同

| 来源 | 职责 | 降级与预算 |
| --- | --- | --- |
| Prometheus | 抓取、时序、recording rules、历史查询 | 外部超时和空结果区分；重复查询合并，有界范围、步长、series 和标签 |
| SNMP Exporter | 标准 IF-MIB、接口流量/错误和资源 | 复用抓取配置；按型号和指标分档，改周期前验证设备负载 |
| Blackbox Exporter | ICMP/TCP/HTTP/DNS 标准探测 | `probe_success` 按协议解释；应用失败率独立于 ICMP 丢包 |
| Unpoller | AP 控制器在线、客户端数、控制器观测 | 独立于 AP ICMP；缺样或陈旧产生 Unknown/Stale |
| Go 专项 | 指定 GET、身份和厂商 MIB、LLDP/CDP/FDB | 限目标、轮次、并发、请求与返回规模；按源保留证据，不无限 walk |
| LibreNMS / Grafana | 可选资产与历史 RRD / 工程师排障 | 按兼容矩阵逐步解绑；保留 authenticated Inspector 的退化语义 |

指标记录源身份、采集时间、可辨别的查询成功/失败、单位及质量。Counter64 流量使用同一身份、同一 epoch 的有效样本；下降触发 reset/重基线，缺样不补 0。WAN 冻结键保持目标+ifIndex，在 V2 内部另用稳定 Port ID 映射；VIP/物理成员不能重复汇总。Tunnel 按 per-tunnel IF-MIB 来源及 SA/重协商窗口检验，SVI 明确计数方向且不与 WAN/Tunnel 相加。禁重复抓取生产目标。阶段0只审计已合入的 ISP 输入输出契约。

| 设备族 | 已实现且有 V1 证据 | 待验能力 |
| --- | --- | --- |
| Cisco Catalyst（含相关 2960X/3850/C1000 夹具） | Supported：标准身份、端口与已有逐型 Inspector；两段 ifName 与聚合证据按测试处理 | 不同 IOS/IOS XE Syslog/Trap 格式、同步精度与型号负载预算 Unknown |
| Hillstone HA | Supported：VIP 出口、成员可达/健康、指定 Tunnel/SVI 证据见 #104 | 具体固件 Trap/故障切换完整实证 Unknown |
| UniFi | Supported：Unpoller 控制器指标与 AP ICMP 分开 | 控制器实际能力及未来专项负载按场地验证 |
| Huawei/H3C 等 | 测试覆盖部分厂商交换机识别分类 | 生产专项 MIB、被动事件、拓扑覆盖 Unknown |

Supported 必须按型号/固件/配置绑定可核查证据；Unsupported 需要明确证据，不以缺测代替。被动事件自 V2.1 采集，保留设备原始时间与入库接收时间、来源身份及受控原文；记录 NTP 状态/偏差、按源及全局限流、队列积压与丢弃。用轮询交叉验证 UDP 事件；校时不可靠时显式标记排序置信度。

## 无线与 FDB

先独立迁移 infra-ap-ping 目标生成，保留去重、原子发布、陈旧降级和 System Health。AP 控制器在线/ICMP 各有来源与时刻，AP 不计入原基础设施分母。退役 AP 定位及影子之前，逐项验证 Unpoller、Grafana、告警、AP 纳管、选手机位及非 AP 的 FDB 消费者。证据和处置见 [V1 兼容矩阵](V1-COMPATIBILITY-MATRIX.md)。
