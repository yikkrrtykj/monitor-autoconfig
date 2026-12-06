# 确定性回放合同

入口为 `python tools/phase0/replay.py`，运行环境为 V1 开发依赖、Node 与 POSIX sh。可用 `--group` 独立执行命名组。 [v1.0.1 manifest](../../fixtures/v1/v1.0.1/manifest.json)（取代 [v1.0.0](../../fixtures/v1/v1.0.0/manifest.json)，变更原因记录在 manifest 的 `changes` 中）指向冻结版本的 V1 行为断言；不会调用真实 SNMP、站点 DNS、飞书或生产服务。

| 来源类别 | 处理 |
| --- | --- |
| 真实数据 | 只保留有授权的原证据链接与场景，原始标识、配置、事故与指标样本不入库 |
| 脱敏真实 | 复用 V1 明确标记脱敏的 Cisco SNMP 和骨干拓扑夹具；以原来源和 SHA-256 为准 |
| 既有回归数据 | V1 服务器 FDB/ARP 测试使用，源场地可追溯性未验证；只证明固定用例 |
| 合成 | 固定时钟、地址段和黄金断言覆盖没有原始证据或无法安全重放的反例；包括舞台、IP 变化、物理边、AP/ISP/HA、DNS 代次、配置恢复与统计规则 |

增加样本时先在隔离区脱敏，使用保留地址、随机稳定代号与相对时间，移除凭据、名称/站点和业务标识；保存来源、版本、相对窗口和原样本范围。保持计数器宽度、采集顺序、相互关联及缺失语义，真实 0、reset、缺样、过期分别处理。可核查黄金结果独立于被测投影。更新固定版本内容需新版本与审查，导入的真实片段不能按合成结果填空。

B0 增加两组合成夹具：`fixtures/v2/b0-stack/`（Cisco Stack 与模块证据序列，含手写预期）与 `fixtures/v2/b0-prometheus/`（OpenMetrics 时序，由 `tools/v2/gen_prom_fixture.py` 确定性生成），均不代表现场证据。B1 增加 `fixtures/v2/b1-snmp/`（合成 Cisco 堆叠、接入与 Hillstone 的 snmprec，由 `tools/v2/gen_snmp_fixture.py` 确定性生成；sysObjectID `.65535`、文档 MAC 块与 TEST-NET 地址），供进程内代理与 snmpsim 1.1.7 逐项比对；隔离 Blackbox/Prometheus 测试的配置由 V1 生成器实时生成，不另存夹具。当前测试含 SNMP 身份和接口、骨干 LLDP/CDP/FDB、服务器换线、选手、AP ICMP 和告警、Unpoller/Grafana 配置接线、WAN/Hillstone HA/Tunnel/SVI、DNS 和配置恢复。V2 实现后使用同样输入验证退休路由不到达旧展示、独立 AP 生成任务、真实指标连续性以及跨代置换。实际站点数据缺口见[遗留验收](V1-LEGACY-ACCEPTANCE.md)及[只读测量方案](PERFORMANCE-CONTRACT.md)。

回放检查 manifest 所列夹具与 SHA-256 清单完全相符，拒绝空组与跳过的 Python 用例；每个被回放模块实际执行的用例数必须与 [replay-expected.json](../../tools/phase0/replay-expected.json) 完全一致，Node 入口数也一样。数量下降视为覆盖退化；合法的测试变更必须在同一个经审查的变更中更新该文件。SHA-256 只固定数据夹具；被回放的 V1 测试与源码取自当前工作树，因此 Phase 0 离线回放（`replay`）在 `fixtures/v1/**`、非文档 `librenms+grafana/**` 及回放工具变更或手动全量验收时运行，而历史 V1 性能基准（`benchmark`）与已完成的 SQLite 原型测试（`sqlite*`）已拆分隔离，不再由日常 V2 PR 重复触发。v1.0.0 不原地改哈希：V1 合法修改所固定夹具或被回放用例时，在同一 PR 新建 `fixtures/v1/<新版本>/` 并更新回放入口，经审查后合并。现场证据延期由 [发布门禁](RELEASE-GATES.md) 约束；兼容回放通过只证明已执行用例。
