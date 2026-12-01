# Monitor V2 UI Design System

Owner 批准的实现合同。视图与验收见 [Frontend Contract](FRONTEND-CONTRACT.md)。

## 2. 前端技术栈与离线交付锁定

* **锁定栈**：React + TypeScript + Vite + Tailwind CSS + shadcn/ui（Radix UI 原语）+ Lucide Icons + TanStack Query / Table / Virtual + **uPlot（全站统一时序图表）** + **Cytoscape.js（骨干拓扑）** + **i18next + react-i18next（中英文国际化，版本在 V2.0-C 首次引入时锁定）** + Playwright（浏览器视觉/交互/离线/双语回归）。
* **排除与按需项**：默认**不引入 ECharts** 及重型组件库（AntD / MUI / HeroUI）；Storybook 可选；StyleKit 仅作开发期设计参考，严禁成为生产运行时网络依赖。
* **离线构建 vs 离线运行**：明确区分离线安装构建与生产运行无外网依赖；全部字体、图标、JS/CSS 本地化并通过 `web/embed.go` 内嵌至 Go 二进制，生产断外网零外部请求报错。
* **HTML 原型定位**：此前 `monitor_v2_infra_noc.html` 仅为 **`UI CONCEPT PROTOTYPE / SIMULATED DATA`**，严禁移植其 Tailwind CDN、手写 Canvas、硬编码时区、`innerHTML` 表格重建或模拟的 V2.1/V2.2 故障关联逻辑。

---

## 3. 视觉系统、双维健康模型与动效规范

### 3.1 视觉基因与六态语义双编码

风格锁定：**Dark Mode + Data Dense + Linear Style**（中性层级：`#0B0E14` / `#12161F` / `#181E2A` / `#232B3A`；1px 细边框，4–6px 圆角；禁止装饰性渐变、毛玻璃与霓虹光效）。

* **六态双编码（颜色 + 图标/文案，文字对比度须经真实浏览器验收）**：
  * `✓ Normal`：`#10B981`
  * `▲ Degraded`：`#F59E0B`
  * `× Critical`：`#EF4444`
  * `◷ Stale`：`#8B5CF6`（**专用于数据过期**，禁止用作装饰色，多目标对比图调色板强制避开该紫色系）
  * `? Unknown`：`#64748B`
  * `— Unconfigured`：`#94A3B8`
* **数字防抖排版**：除强制 `font-variant-numeric: tabular-nums` 外，必须**固定数值区域宽度、统一单位换算与小数精度切换规则**，杜绝刷新时版面横向微抖。

### 3.2 后端双维度健康模型 + 前端四态主视图

* **后端模型解耦**：后端严禁仅存单一四态枚举互相覆盖，必须独立维护两项维度：
  1. **网络业务健康状态**（确认故障 / 降级 / 正常 / 无法判断 Unknown）
  2. **监控数据覆盖与可信度**（新鲜完整 / 部分过期或盲区）
* **前端呈现**：主徽章继续采用 `ALL GOOD` / `DEGRADED` / `ACTIVE FAULT` / `MONITORING BLIND` 四态语义，但当**真实网络故障与监控盲区同时存在时必须并列显示**（如主标 `× ACTIVE FAULT` 同时附带 `◷ 部分监控数据过期，覆盖不完整`）。`ALL GOOD` 必须同时满足：必要证据完整、数据新鲜且全部健康判据正常。证据不足时保留 Unknown；与覆盖盲区一起显式呈现，避免映射为正常、降级或故障。

### 3.3 功能性微动效红线（Functional Motion Only）

* **允许**：抽屉/弹窗短时过渡（`100–150ms ease-out`）、拓扑定位平滑缩放、新故障出现或置顶时 `1.5–2s` 一次性背景高亮淡出、`● LIVE` 收到新帧时的极轻度反馈；完整支持 `prefers-reduced-motion`。
* **严禁**：uPlot 实时刷新动画（必须 `0ms` 瞬时重绘）、数字滚轮跳动、无限闪烁与装饰动效。

---

## 4. 双语排版规则（zh-CN / en-US）

行为合同见 [Frontend Contract](FRONTEND-CONTRACT.md) 4.4。

* **同一套 Token**：两种语言共用颜色、间距、圆角与组件；只允许字体栈与少量排版 Token（如英文大写标签的字距）按语言区分。六态的颜色与图标不随语言变化，文案通过翻译 Key 提供。
* **字体离线**：中文使用本地打包的开源 CJK 字体子集（字形覆盖界面用字与术语表，体积在 C 阶段实测后锁定），英文与数字使用本地打包的拉丁字体；`tabular-nums` 与固定数值区宽度规则对两种语言都成立。不得从外部加载字体。
* **长度弹性**：英文文案通常比中文长 30%–60%。
  * 布局使用弹性宽度、换行或带 Tooltip 的截断，不按中文长度写死标签宽度。
  * 导航、页签、按钮与徽章必须在两种语言最长文案下完整可读。
  * 大屏字号 Token 不得为容纳英文而缩小到可读下限以下；放不下时按 Frontend Contract 的拆屏规则处理，不缩字硬塞。
* **真实数据不翻译**：设备名、接口名、IP、MAC、VLAN、型号、厂商等原始数据保持原文与原有等宽或数字排版。
* **验收**：每个核心视图在两种语言下于 1080p、1440p、4K 与移动端截图对比，布局结构（区域位置、列数、舞台顺序）一致，无溢出、截断与图表尺寸变化。
