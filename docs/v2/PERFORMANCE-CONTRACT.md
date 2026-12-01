# 性能与只读采样合同

## 四维度量

| 维度 | 口径与目标 |
| --- | --- |
| API | 分接口和窗口保留成功/失败、请求数、P50/P95/P99；V2 快照 P95 ≤100ms，常用历史 P95 ≤1s |
| 快照生成 | 查询开始到快照发布，另记生成时刻、向客户端推送及快照年龄；不同于源数据年龄 |
| 数据新鲜度 | 观察时刻减真实采集时刻；按源/指标/设备报告覆盖与超龄，查询时刻不是采集时刻。失败和缺样使用 Unknown/Stale |
| 发现延迟 | V2.1 以确认的故障发生到识别事件计算；V2.0 显示不适用/尚未支持，不显示模拟数值 |
| 前端 | 记录导航 TTFB、DOMContentLoaded、load、关键区域首次可用。V2 LAN 首页 ≤1.5s、刷新零闪烁、大屏仅 LIVE |

列表接口一律分页（默认 100、最大 500），单次响应大小与查询数不随清单规模线性增长；快照与大屏的业务内容只来自内存中的已发布版本，读取不计算、不持久化、不创建快照版本。每个请求仍须实时认证与授权：一次会话读取（含主体与授权，撤销立即生效）、一次 Workspace 存在性检查；会话活动每会话每分钟至多写一次；成功读取不写审计。按组件计数的测试见 `TestSnapshotReadPathQueriesAndWritesByComponent`。

System Health 分开 Go CPU/Heap/RSS 与宿主机资源，说明缓存命中率类型/窗和数据源能力；适用但未取到为 Unknown 或 Stale，不适用 N/A。Prometheus 抓取、两个 exporter 探测及 Unpoller/LibreNMS 按可见观测；独立 AP 目标任务记录最近运行、发布年龄、耗时和错误；SSE 记录连接、队列、重连和丢弃，SQLite WAL 显示大小、checkpoint、写入和争用。

长历史曲线降采样须保留 Min/Max、有效样本与错误计数。P95/P99 使用原始样本或已验证误差的分布统计。平均值按真样本权重计算。真实零值与缺样/reset 不混，历史渲染断线。同样本时间内 RX/TX 同轴；保留原始字段时才提供精确悬停。以常态样本、目标规模、源抓取周期、请求并发、时段、软硬件版本和机器负载绑定基线。72h 影子样本需在稳定规模写明 RSS/Heap/Goroutine/队列前后差与上限；按场地归因和 Owner 审批锁定数值。

## 可重复离线基准

在仓库根目录执行。启动一个终端的 `python tools/phase0/benchmark_fixture.py --port 18088`，另一个运行：

```sh
python tools/phase0/benchmark.py --port 18088 --samples 24 --concurrency 4
node tools/phase0/benchmark_browser.mjs /path/to/chromium 18088
```

使用 V1 静态页面与 B/C 投影；健康路由、Prometheus 与采集时刻是合成服务。浏览器工具仅运行在预检通过的离线夹具上，旁路 Service Worker，拒绝被拦截的跨源 HTTP 或写请求，HTTP 200、必要资源与 API 成功、无未捕获运行异常且关键区域可见后才记录导航数值。导航 load 与按轮询观测的关键区域就绪时间分列。数值仅作工具校验。Node 22+，使用本地已安装的 Chromium，独立临时 profile。Linux 可加 `--pid` 记录独立进程 CPU 差值与瞬时 RSS，其他平台保留 null。另按相同 OS、网络、缓存状态重复采样，保留失败率，零样本结果保留 null。最近秩 P95 少于 20、P99 少于 100 个成功样本时输出 null，原始样本照常保留。`--scope isolated` 先确认端口返回夹具标记，否则拒绝运行。合并不同环境/模式的 P95 无效。

## Owner 一次性现场只读量测（PENDING）

仅在 Owner 决定并于对应站点执行。使用 V1 同 SHA、实际 8088 回环入口，只读请求不改变抓取、目标、配置或告警。现场工具串行调用固定 HTTP GET 路由，单请求总时限 3 秒，本工具直达 Prometheus 的查询时限 2 秒；仅返回没有目标标识的延迟和聚合值、实际规模和测试窗口。现有 B/C API 的内部查询沿用 V1 自身预算。现场浏览器证据仅记录 Owner 在常规操作中手动观察到的首次加载。当前阶段不提供故障注入命令。

```sh
# 在有 Phase 0 工具的单独目录执行，避免写入生产仓库。
python tools/phase0/benchmark.py --port 8088 --scope owner-site --samples 12 --concurrency 1
timeout 8s docker stats --no-stream --format '{{.CPUPerc}} {{.MemUsage}}' platform-api prometheus bigscreen
```

Prometheus `up` 只代表抓取存活与抓取新鲜度，不能代替设备源真实时间。不存在的 V1 指标标明 `PENDING/N/A`；接口样本/设备年龄、V1 生产并发、性能资源基线、专项真实 HA/故障发现证据各自记录缺口。禁止借生产测量改变频率。
