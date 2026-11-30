# ADR 002 · React、TypeScript 与离线资源

状态：锁定。React + TypeScript + Vite，Tailwind CSS、shadcn/ui、Radix、Lucide、TanStack Query/Table/Virtual、uPlot、Cytoscape.js、Playwright。样式、交互与默认排除项由 [UI Design System](../UI-DESIGN-SYSTEM.md) 规定。StyleKit 仅供开发参考。

`web/embed.go` 嵌入同目录树的 `dist/`。依赖锁定与离线构建材料在发布时验证；生产页面只加载本地内嵌资源。先通过 [六视图 Prototype Gate](../FRONTEND-CONTRACT.md) 再批量实施。
