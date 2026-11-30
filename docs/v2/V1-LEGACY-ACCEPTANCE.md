# V1 遗留验收矩阵

生产交接以 [#149](https://github.com/yikkrrtykj/monitor-autoconfig/issues/149) 场地回执为准，发布到冻结 SHA，`RELEASE_OK`、configured 39/39。闭单理由与已取得证据分别看待。

| 来源 | 已取得证据 | 未覆盖场景及等级 |
| --- | --- | --- |
| [#39](https://github.com/yikkrrtykj/monitor-autoconfig/issues/39)、[#40](https://github.com/yikkrrtykj/monitor-autoconfig/issues/40) | #39 开放；#40 OVA 模式取消 | 干净部署、离线安装、运行数据备份重装均为 V1 遗留非阻塞；V2 回滚另设门禁 |
| [#35](https://github.com/yikkrrtykj/monitor-autoconfig/issues/35)、[#36](https://github.com/yikkrrtykj/monitor-autoconfig/issues/36)、[#37](https://github.com/yikkrrtykj/monitor-autoconfig/issues/37) | not planned；代码及回放可审计 | 实物单机掉线、型号切换、SNMP 中断/恢复无本场专项证明，V1 非阻塞，V2 影子及现场继续 |
| [#13](https://github.com/yikkrrtykj/monitor-autoconfig/issues/13#issuecomment-5874074183)、[#34](https://github.com/yikkrrtykj/monitor-autoconfig/issues/34)、[#38](https://github.com/yikkrrtykj/monitor-autoconfig/issues/38) | 生产 MAC 热修、App 卡片、退役及告警恢复证据，部分历史场景由 Owner 确认 | 自然 DHCP/改名/新 MAC 与新一场真实条件保留证据上限，无需重复注入 |
| [#104](https://github.com/yikkrrtykj/monitor-autoconfig/issues/104)、[B0/C0](https://github.com/yikkrrtykj/monitor-autoconfig/issues/104#issuecomment-7157279330) | 生产 B/C 空态通过；历史 IF-MIB 有限记录 | 已配置接口的生产 UI/指标对照、真实 SA、出口 ISP、HA/重启代际与 ASIC 覆盖未验证；启用相关 Workspace 时补证 |
| [#109](https://github.com/yikkrrtykj/monitor-autoconfig/issues/109)、[#118](https://github.com/yikkrrtykj/monitor-autoconfig/issues/118)、[#121](https://github.com/yikkrrtykj/monitor-autoconfig/issues/121) | 自定义 IPv4/DNS/Multi-A 与历史已抽查，换址具隔离证据 | 生产换址、跨代次 CSV、满量性能、真实恢复/回退待证；性能采样单列 |
| [#131](https://github.com/yikkrrtykj/monitor-autoconfig/issues/131)、[#133](https://github.com/yikkrrtykj/monitor-autoconfig/issues/133) | 换线、身份及边缓存隔离回归，#133 发布记录 | 实际跨设备代次与 IP 复用缺逐项证明，等自然事件 |
| [#139](https://github.com/yikkrrtykj/monitor-autoconfig/issues/139)、[#140](https://github.com/yikkrrtykj/monitor-autoconfig/issues/140)、[#141](https://github.com/yikkrrtykj/monitor-autoconfig/issues/141) | B1 产品回执；P3-A 原私有功能隔离验证、生产默认关；P3-B Controller 返回 401 | B2、原 AP 直连确证及定位影子覆盖保留历史缺口；批准退役，不再作为 V2 功能门禁，AP 冲突和 ICMP 独立能力仍验 |
| [#148](https://github.com/yikkrrtykj/monitor-autoconfig/issues/148)、[#150](https://github.com/yikkrrtykj/monitor-autoconfig/issues/150)、[#152](https://github.com/yikkrrtykj/monitor-autoconfig/issues/152) | 有线来源恢复、就绪无线分拆；#150 not planned | 测试交换机保留及瞬时抓取异常计数局限；逐赛事核对机位 |
| [#149](https://github.com/yikkrrtykj/monitor-autoconfig/issues/149)、[PR #158](https://github.com/yikkrrtykj/monitor-autoconfig/pull/158) | 正常应用生产回执，定向恢复及不动其他容器有隔离 Docker 证据 | 真实生产失败及恢复耗时保留 UNKNOWN |
| [#42](https://github.com/yikkrrtykj/monitor-autoconfig/issues/42)、[#43](https://github.com/yikkrrtykj/monitor-autoconfig/issues/43) | 应用/树莓派状态与组播未排期 | 专项需求重新授权，老设备负载待测 |

原始现场标识与数据留在现有授权范围。
