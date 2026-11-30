# Web UI 设计规范与落地说明

本文说明 Emby-go React 控制台的视觉体系**如何落地**、令牌定义在哪个文件、组件基类是什么、以及改样式时必须遵守的约束。规范的理论依据与逐组件对照见 [Emby 视觉规范参考](EMBY-VISUAL-SPEC.md)。

- 令牌唯一来源：`frontend/src/styles/theme.css`
- 组件级样式：与组件同目录的 `*.css`（例如 `frontend/src/react/media/media-wall.css`）
- 冻结基线：`frontend/src/styles/legacy.css` 与 `internal/server/web/style.css` 字节一致，由 `frontend/tests/baseline.test.ts` 校验，**不得修改**

## 一、设计定位

控制台对齐 **Emby Server Web 客户端与管理控制台**，不是通用 SaaS 后台。判断一次改动"像不像 Emby"，只看下面六条：任何一条被破坏，整体气质就会滑回"自制后台"。

| # | 规则 | 唯一正确做法 |
|---|---|---|
| 1 | 圆角必须小 | 卡片 / 海报 / 输入 / 按钮 `--radius-sm` 4px；面板、弹窗容器 `--radius` 6px；角标 `--radius-xs` 3px；头像与圆形按钮 `--radius-pill`。**任何超过 6px 的卡片圆角都不允许** |
| 2 | 只有一个强调色 | 实心填充 `--accent-dim` `#52b54b`；深色底上的强调文字 `--accent` `#6ccf65`；浅色主题强调文字压深为 `--accent` 深绿。**禁止把蓝色当主色**；`--accent-alt` 只留给加载指示器 |
| 3 | 分层靠描边不靠投影 | 边框 `--line`（黑白 14% 透明度）；卡片阴影只有 `--shadow-card`（几乎不可见）；只有浮层才用 `--shadow-strong` / `--shadow-overlay` |
| 4 | 字重只有 400 与 600 | 删掉 500 / 700；**字距恒为 0**；标题不加粗（Emby 的 h1 是 400） |
| 5 | 字号阶梯只有 8 档 | `--fs-2xs` 11 / `--fs-xs` 12 / `--fs-sm` 13 / `--fs-base` 14 / `--fs-md` 16 / `--fs-lg` 20 / `--fs-xl` 26 / `--fs-2xl` 32；比例守 1 : .86 : 1.17 : 1.8 : 2 |
| 6 | hover 零位移 | 只换底色（`--hover-fill` / `--hover-strong`）或淡入遮罩（`--card-veil`）；统一 `--dur` 200ms、`--ease` `cubic-bezier(.2,0,0,1)`，无回弹、无 `translateY` |

## 二、令牌清单（`theme.css`）

### 背景与描边

| 令牌 | 暗色 | 浅色 | 用途 |
|---|---|---|---|
| `--bg` | `#101010` | `#ffffff` | 页面底 |
| `--bg-soft` | `#161616` | `#f7f7f7` | 顶栏、次级条带 |
| `--bg-elevated` | `#1f1f1f` | `#ffffff` | 抽屉、浮层 |
| `--panel` | `#1a1a1a` | `#f2f2f7` | 侧栏、面板、卡片外容器 |
| `--panel-2` | `#262626` | `#f3f4f6` | 输入框、中性按钮、卡片底 |
| `--panel-3` | `#333333` | `#e6e6e6` | 选中面、二级浮起 |
| `--line` / `--line-soft` / `--line-strong` | `#2a2a2a` / `#222` / `#3d3d3d` | `#dedede` / `#e9e9e9` / `#c4c4c4` | 边框三档 |
| `--line-overlay` | `rgba(255,255,255,.14)` | `rgba(0,0,0,.15)` | **浮在图片上**的边框必须用这个 |
| `--hover-fill` / `--hover-strong` | 白 10% / 白 20% | 黑 10% / 黑 20% | 全站唯一的两种 hover 底 |
| `--overlay` / `--overlay-item` / `--scrim` / `--scrim-strong` | 黑 80% / 82% / 72% / 86% | 白 80% / 黑 82% / 黑 55% / 72% | 遮罩四档 |

### 文字与强调

`--text`（纯白 / 纯黑）→ `--text-secondary` → `--muted` → `--dim` 四级灰阶；`--accent` / `--accent-strong` / `--accent-dim` / `--accent-soft` / `--accent-line` / `--accent-fill` / `--accent-fill-hover` 品牌绿族；`--ok` / `--warn` / `--danger` / `--info` 状态族（各配 `-text` / `-soft` 衍生）；`--favorite` / `--star` 语义色。

### 度量

`--radius` 6 / `--radius-sm` 4 / `--radius-xs` 3 / `--radius-pill` / `--radius-dialog` 4；
`--control-h` 34 / `--control-h-sm` 28 / `--control-h-lg` 40 / `--icon-btn` 34 / `--avatar` 32 / `--row-h` 44 / `--progress-h` 4；
间距 `--sp-1` … `--sp-8` = 4 / 8 / 12 / 16 / 20 / 24 / 32 / 40；
外壳 `--sidebar-w` 232 / `--sidebar-w-collapsed` 68 / `--topbar-h` 60 / `--nav-item-h` 40；
动效 `--ease` / `--dur-fast` .14s / `--dur` .2s / `--dur-slow` .28s；
焦点 `--focus-ring` / `--focus-outline`。

## 三、组件基类（`theme.css` 中定义，全站共用）

改样式时**优先复用这些类**，不要为单个页面重新发明一套。

| 类 | 形态 | 备注 |
|---|---|---|
| `.btn` | 中性面按钮，`--panel-2` 底、无边框、hover 换 `--hover-fill` | 历史类名，仍在多页使用 |
| `.btn-accent` | 实心 `--accent-fill` 主操作 | 一屏最多一个 |
| `.btn-danger` | `--danger-soft` 底 + `--danger-text` 字 | hover 反转为实心 |
| `.btn-sm` | 28px 高小号 | |
| `.icon-btn` | 34px 方形图标钮，透明底，hover 换底色 | 圆形场景用 `.react-icon-button` + `--radius-pill` |
| `.panel` / `.card` | 面板与卡片：`--radius`、`--line` 描边、无阴影 | |
| `.pill` | 筛选胶囊：`--panel-2` 底，选中态 `--accent-soft` + `--accent-line` | **不要实心强调色** |
| `.tag-chip` / `.filter-chip` / `.badge` / `.status-badge` | 角标与标签，3px 圆角 | `.badge::before` 的小圆点已移除 |
| `table`（元素选择器） | 行高 44px、表头 12px/600、行线 `--line-soft` | 页面可覆盖但不能改字号档位 |
| `input` / `select` / `textarea`（元素选择器） | `--panel-2` 底、透明边框、focus 出绿边 + `--accent-soft` 外环 | 高度 `--control-h` |
| `.empty` / `.empty-state` | 居中空态，图标 `--dim` | |
| `.toast` / `.toasts` | 左下角通知，3px 圆角、无模糊 | Emby 的位置 |
| `.detail-section` | 详情页分区块 | |
| `kbd` / `code` / `.mono` | 等宽文本，`--panel-2` 底 | |

## 四、页面级样式职责划分

| 区域 | 文件 |
|---|---|
| 令牌与基类 | `frontend/src/styles/theme.css` |
| 应用外壳（侧栏 / 顶栏 / 移动抽屉 / 移动底栏） | `frontend/src/react/console-layout.css` |
| 全局搜索弹窗 | `frontend/src/react/global-search.css` |
| 登录页 | `frontend/src/react/login-page.css` |
| 媒体墙与海报卡片 | `frontend/src/react/media/media-wall.css` |
| 媒体墙筛选工具条 | `frontend/src/react/media/wall-filters.css` |
| 影视详情页 | `frontend/src/react/media/item-detail.css` |
| 播放器外壳 | `frontend/src/react/media/player-dialog.css` |
| 电视节目浏览 | `frontend/src/react/media/television-browser.css` |
| 剧照灯箱 | `frontend/src/styles/artwork.css` |
| 管理类页面（总览 / 任务 / 探针 / 密钥等） | `frontend/src/react/pages/basic-pages.css` |
| 媒体库与系统设置 | `frontend/src/react/pages/library-settings-pages.css` |
| 用户与账号 | `frontend/src/react/pages/identity-pages.css` |
| 演员 / 刮削 / 计划任务 | `frontend/src/react/pages/operations-pages.css` |
| AVdb 在线（R18） | `frontend/src/react/pages/r18-pages.css` |

样式引入顺序由 `frontend/src/react/main.tsx` 决定：`react-shell.css` → `legacy.css` → `library.css` → `artwork.css` → `theme.css`。`theme.css` 在最后，因此它对 `legacy.css` 同名规则的覆盖是稳定的；页面级 CSS 由组件自己 import，与 `theme.css` 的顺序不保证，**页面级规则要么提高选择器特异性，要么对关键属性加 `!important`**。

## 五、改造约束（硬性）

1. **不要修改 `legacy.css`**：它与 `internal/server/web/style.css` 字节一致，`baseline.test.ts` 会逐字节校验。需要修正旧规则时，在 `theme.css` 里用更高特异性覆盖（文件末尾已有专门的"兜底修正"段）。
2. **不要改可访问性契约**：`aria-label`、`role`、`id`（如 `#item-back` / `#detail-play` / `#player-close` / `#wall-random-play`）、`data-*` 测试属性、表单字段名与文案都不属于样式范畴，改动会让单测与 e2e 失败。
3. **不要为过测试改测试**：样式改动导致测试失败时，先把契约改回去。
4. **所有颜色走令牌**：禁止在页面 CSS 里写死 `#fff` / `#000` / `#333` 这类中性色（深色弹窗内部的白色文字属于"永远深底"的场景，可以写死）。
5. **两套主题都要验证**：暗色与浅色都要看，尤其是图片上的文字、遮罩、徽章。
6. **动效可关闭**：所有新增动画必须能被 `@media (prefers-reduced-motion: reduce)` 关闭；`theme.css` 已提供全局兜底，页面 CSS 不需要重复写，但也不要阻止它生效。

## 六、自检流程

```bash
npm --prefix frontend run typecheck          # 类型检查
npm --prefix frontend run test:unit -- --run # 单测（256 项）
```

视觉自检用隔离预览环境 + 批量截图脚本：

```bash
npm --prefix frontend run dev:isolated        # 输出 url / 账号，Ctrl+C 清理
# 另开一个终端，用输出的地址与账号跑截图（--routes 用逗号分隔）
node frontend/scripts/ui-shots.mjs --routes /overview,/items,/item/1 --theme dark --view desktop
```

`frontend/scripts/ui-shots.mjs` 会登录一次，然后按「主题 × 视口 × 路由」逐页截图，写入 `frontend/test-results/shots/`，并同时检查：

- 控制台错误与页面异常；
- 横向溢出（`scrollWidth > clientWidth`）。

- 桌面用 1440×900，移动用 390×844；主题取 `dark` / `light`。
- 截图目录 `frontend/test-results/` 与浏览器证据目录 `output/playwright/` 已在 `.gitignore` 中，不得提交。

## 七、常见翻车点

| 症状 | 原因 | 修法 |
|---|---|---|
| 一眼"自制后台" | 卡片圆角 8–12px + 重投影 | 圆角压到 4px，阴影换 `--shadow-card` |
| 卡片墙"灰盒子堆" | 给卡片额外加了浅灰底或亮描边 | 卡片不要静态边框，只在 hover/focus 出现 `--line-overlay` |
| 主色发脏 | 实心绿用了 `#3a8538` 这类降明度色 | 小面积高信号元素（进度、选中、勾选框）用 `--accent-dim` |
| 蓝绿混杂 | 链接 / focus 环用了浏览器默认蓝或 RGB 蓝 | 全部换 `--accent` / `--accent-line` |
| 字号碎档 | 出现 10.5 / 13.5 / 15px | 收敛到 8 档 `--fs-*` |
| 页面忽轻忽重 | 一处 700 字重、一处 500 | 只留 400 / 600 |
| 输入框"浮起来" | 常显 1px 边框 + 阴影 | 无边框 + `--panel-2` 底，focus 才出绿边 |
| 移动端横向滚动 | 固定宽度、`min-width` 未归零、grid 未用 `minmax(0,1fr)` | 用 `minmax(0,1fr)` 与 `min(100%, ...)` |
