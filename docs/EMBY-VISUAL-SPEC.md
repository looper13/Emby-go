# Emby Web 视觉规范参考（Emby-go 控制台改写依据）

> **来源诚实标注**：色值/透明度公式、卡片圆角与栅格、按钮与 OSD 度量，取自实测的 Emby 官方主题文件（`app.emby.media/modules/themes/{dark,light}/theme.css`）与 Jellyfin Web 源码（Emby 上游，同一套 `emby-*` / `card` / `videoOsd` 类名）；**部分推导值与"当前实现偏差"判断来自既有认知，未逐一联网复核**（排查期间 `web_search` 端点返回 401，未再纠缠联网）。
>
> **本文给出的令牌名 = 主集成方已在 `frontend/src/styles/theme.css` 落地的命名**。工程师可直接把下表的值贴进对应变量，无需改名。
> 【E】= Emby 官方主题实测值 【J】= Jellyfin Web 源码（Emby 上游同构代码） 【推】= 由前两者换算或既有认知
>
> 先读 §1 的"6 条铁律"，再按 §6 的逐组件对照表施工。

---

## 1. 六条铁律（只改令牌时也必须在令牌层面守住）

1. **圆角必须小**：卡片/输入/按钮 `.2em`→`--radius-sm`；面板 `--radius`；弹窗 `--radius-dialog`≈0。超过 8px 就"不像 Emby"。
2. **品牌绿分两档**：填充 `#52b54b`（`--accent-dim` / `--accent-fill` 的基色），深底上的**文字**用 `#6ccf65`（`--accent`），亮底压深为 `green`。永远不要用蓝色当主色。
3. **分层靠描边不靠投影**：边框 = 黑/白 14~15% α；卡片阴影仅 `0 .0725em .29em rgba(0,0,0,.37)`。
4. **hover 零位移**：只换底色 `rgba(255,255,255,.10)`；卡片只淡入 `rgba(0,0,0,.5)` 遮罩。
5. **字重只有 400 / 600**，字距 0，标题不加粗。
6. **海报 2:3、横距 12px、列数按 em 断点走**；Dashboard 侧栏常驻、导航项直角、字重 400。

---

## 2. 色彩体系（暗色）— 对齐现有令牌名

### 2.1 背景层级【E】

| 现有令牌 | 值 | Emby 依据 | 用途 |
|---|---|---|---|
| `--bg` | `#101010` | `--background-lightness:7.96%` ≈ #141414，取更深的 `#101010`（Jellyfin palette `$background-default`） | html/body 页面底 |
| `--bg-soft` | `#161616` | `bg+5%` = `--header-background` | 顶栏、详情 ribbon 底 |
| `--bg-elevated` | `#1f1f1f` | dialog `hsl(240,3.4%,16.4%)` ≈ #292929 的收敛值 | 弹窗、抽屉、浮层 |
| `--panel` | `#1a1a1a` | 侧栏 `.mainDrawer` = `bg+10%` | 侧边栏、内容容器 |
| `--panel-2` | `#262626` | `--card-background-lightness: bg+12%`（`#242424`）| 卡片、按钮底、输入框底 |
| `--panel-3` | `#333333` | `bg+15~20%`，`.selectionCommandsPanel` / 文件夹视觉 | 选区内、二级浮起 |
| `--overlay`（建议新增） | `rgba(0,0,0,.80)` | `.backgroundContainer.withBackdrop` | 全屏遮罩 |
| `--overlay-item` | `rgba(0,0,0,.82)` | `.itemBackgroundContainer.withBackdrop` | 详情页背景遮罩 |
| `--hover-fill`（= `--hover`） | `rgba(255,255,255,.10)` | `.paper-icon-button-light:hover`、`dataGridItem:hover` | **唯一** hover 底 |
| `--hover-strong` | `rgba(255,255,255,.20)` | `.listItem-hoverable:hover::before` | 列表/导航 hover |
| `--card-bg`（建议新增） | `rgba(36,36,36,.70)` | `--card-background-alpha:.7` | 需要半透明卡片时用 |

> 注意 `--panel-2 #262626` 比 Emby 的 `#242424` 略亮 2 级，可接受；关键是**不要**再往上加 `--panel-4 #3a3a3a` 之类做卡片，否则卡片墙会发散成"一堆灰盒子"。

### 2.2 线（边框/分隔）

| 现有令牌 | 值 | Emby 依据 |
|---|---|---|
| `--line` | `#2a2a2a` | 实色近似 `rgba(255,255,255,.14)` 叠在 `#1a1a1a` 上 |
| `--line-soft` | `#222` | `rgba(255,255,255,.05)`（`.programCell` 级弱分隔） |
| `--line-strong` | `#3d3d3d` | `rgba(255,255,255,.20)`，focus/hover 描边 |
| `--line-overlay`（推荐增量） | `rgba(255,255,255,.14)` | 悬浮在图片上的边框必须用 α 而非实色 |

### 2.3 文字四级灰阶

| 现有令牌 | 当前值 | Emby 依据 | 语义 |
|---|---|---|---|
| `--text` | `#f2f2f2` | 官方是纯 `#fff`（α 1） | 主文字：标题、条目名、正文。**建议拉到 `#ffffff`**，Emby 的对比很强 |
| `--text-secondary` | `#c4c4c4` | `hsla(0,0%,100%,.6)` 叠 `#101010` ≈ `#a6a6a6` | 次要文字：描述、辅助说明 |
| `--muted` | `#9b9b9b` | 同上级，略低 | 说明文字、表格次列 |
| `--dim` | `#7a7a7a` | `× .45` ≈ `rgba(255,255,255,.27)` | 占位、禁用、图标静默 |

> Emby 原生的次级文字其实**只有两档**（α 1 与 α .6）。四级灰阶可以用，但 `--text-secondary` 与 `--muted` 的差值要小于 `--muted` 与 `--dim` 的差值，否则会出现"四块不同亮度的灰字并排"的杂感。

### 2.4 品牌绿

| 现有令牌 | 值 | Emby 依据 | 允许用途 |
|---|---|---|---|
| `--accent` | `#6ccf65` | `--theme-accent-text-color-darkbg` 原值 | 深底**文字/图标**：链接、tab 激活字、选中图标 |
| `--accent-strong` | `#8ade83` | `#6ccf65` 提亮 | hover 态文字 |
| `--accent-dim` | `#52b54b` | `--theme-primary-color: hsl(116,41.7%,50.2%)` | 主按钮实心底、进度条前景、选中导航底 |
| `--accent-soft` | `rgba(108,207,101,.14)` | `rgba(82,181,75,.20)` 的收敛 | 选中底纹、focus 外发光底 |
| `--accent-line` | `rgba(82,181,75,.5)`【推】 | — | 选中态描边、focus ring 描边 |
| `--accent-fill` | `#3a8538` | `hsl(116,41.7%,50.2%)` 降明度作按下态 | 按钮主底（如果不想用高饱和 `#52b54b`） |
| `--accent-fill-hover` | `#438f40` | fill 提亮 | 按钮 hover |
| `--accent-ink` | `#ffffff` | `.button-submit{color:#fff}` | 绿底上的文字 |
| `--accent-alt`（增量） | `hsl(209,100%,50.2%)`=`#00a4dc` | `--theme-accent-text-color-darkbg-alt` | **仅** spinner/次要强调；**禁止**当主色 |

> `--accent-fill #3a8538` 是"按下/主按钮"的更沉稳版本，可以保留；但**进度条、选中导航、勾选框**这类小面积高信号元素应直接用 `--accent-dim #52b54b`，用 `#3a8538` 会发暗发脏。

### 2.5 状态色

| 语义 | 现有可用令牌 | Emby 值 | 出处 |
|---|---|---|---|
| 错误文字 | `--danger` | `#ea3841` | `.errorColor` |
| 错误横幅 | `--danger-soft` | 底 `#cc3232`，字 `rgba(255,255,255,.9)`；横幅浅底用 `rgba(234,56,65,.10)` | `.errorBanner` |
| 警告文字 | `--warn` | 暗色 `orange`(`#ffa500`)；浅色 `#ff8c00` | `.warningColor` |
| 警告横幅 | `--warn-soft` | 底 `rgba(255,69,0,.10)`，字 `#ff4500` | `.warningBanner` |
| 成功 | `--ok`=`#6ccf65` / `--ok-soft` | 复用品牌绿（`.playstatebutton-icon-played`） | — |
| 信息 | `--info` / `--info-soft` | 底 `#0288d1`，字 `#fff` | `$alert-infoFilledBg` |
| 录制/直播中 | `--recording`（增量） | `#c33` / `#cb272a` | `.itemProgressBarForeground-recording` |
| 转码进度 | `--transcode`（增量） | `#dd4919` | `.transcodingProgress` |

---

## 3. 浅色主题（同一套令牌名，只换值）

Emby 浅色主题**不是另画一套**，是把 `--background-lightness` 从 8% 换成 100%、文字亮度 100%→0%、`--theme-secondary-text-color-alpha` 从 .6 降到 .56。主色 `hsl(116,41.7%,50.2%)` **两套完全相同**。

```css
[data-theme="light"] {
  --bg:#ffffff;                                    /* bg 100% */
  --bg-soft:#f7f7f7;                               /* bg-3% = --header-background */
  --bg-elevated:#ffffff;
  --panel:#f2f2f7;                                 /* .mainDrawer 官方直给 */
  --panel-2:#f3f4f6;                               /* hsla(240,14.29%,95.75%,.7) */
  --panel-3:#e6e6e6;
  --overlay:rgba(255,255,255,.80);                 /* .withBackdrop 浅色是白色 80% */
  --overlay-item:rgba(0,0,0,.82);                  /* 详情页遮罩两主题一致 */
  --hover-fill:rgba(0,0,0,.10);
  --hover-strong:rgba(0,0,0,.20);
  --line:#dedede;        /* rgba(0,0,0,.15) */
  --line-soft:#e9e9e9;   /* rgba(0,0,0,.06) */
  --line-strong:#c4c4c4; /* rgba(0,0,0,.24) */
  --line-overlay:rgba(0,0,0,.15);
  --text:#000000;                                  /* text lightness 0% */
  --text-secondary:rgba(0,0,0,.56);                /* = --theme-secondary-text-color-alpha .56 */
  --muted:#5c5c5c;
  --dim:#8a8a8a;
  --accent:green;                                  /* ★ 亮底强调文字压深为 green */
  --accent-strong:#1b5e20;
  --accent-dim:#52b54b;                            /* ★ 填充色不变 */
  --accent-soft:rgba(82,181,75,.16);
  --accent-line:rgba(82,181,75,.55);
  --accent-fill:#3a8538;
  --accent-fill-hover:#2f7130;
  --danger:#ea3841; --warn:#ff8c00; --info:#0288d1;
  --shadow-card:0 .0725em .29em 0 rgba(0,0,0,.18);
}
```
- 浅色卡片底 `hsla(240,14.29%,95.75%,.7)` 带一点点蓝紫（hue 240 / sat 14%），不是纯中性灰——这是 Emby 浅色看起来"不发黄"的原因。
- 弹窗阴影：`inset 0 0 0 .07em rgba(255,255,255,.2), 0 .56em 2.8em rgba(0,0,0,.25)`。

---

## 4. 度量令牌

### 4.1 圆角
| 令牌 | 值 | Emby 依据 | 用在哪 |
|---|---|---|---|
| `--radius` | `6px` | 略大于官方 `.2em`(4px@20px)，可保留给面板 | 面板、弹窗、大容器 |
| `--radius-sm` | `4px` | `.2em` | **卡片、海报、输入框、按钮** |
| `--radius-xs` | `3px` | `.15em` | 角标、tag、toast |
| `--radius-pill` | `999px` | `50%` / `100em` | 头像、圆形图标钮、FAB、点状指示 |
| `--radius-dialog`（增量，建议 0） | `0` | `--dialog-border-width:0` | 全屏弹窗/抽屉 |

### 4.2 控件尺寸

| 令牌 | 值 | Emby 依据（@20px 基准换算） |
|---|---|---|
| `--control-h` | `34px` | `.emby-button padding:.9em 1em` ≈ 高 60px 的"大按钮"；控制台 34px 属压缩档，可接受 |
| `--control-h-sm` | `28px` | 小号按钮 |
| `--control-h-lg` | `40px` | 主操作按钮 |
| `--icon-btn` | `34px` | `.paper-icon-button-light padding:.556em` + 图标 1.67em ≈ 56px（原生偏大，34px 是控制台合理收敛） |
| 按钮主内距（增量 `--btn-pad-x`） | `12px` | `.9em 1em` 的左右 |
| 输入框内距（增量 `--input-pad`) | `8px 10px` | `.emby-input padding:.4em .25em`，字号 110% |
| 进度条高（增量 `--progress-h`） | `4px` | `.itemProgressBar` 贴底全宽；会话卡 6px |
| 表格行高（增量 `--row-h`） | `44px` | dataGrid 无定高，靠 padding |

### 4.3 外壳与栅格

| 令牌 | 值 | Emby 依据 |
|---|---|---|
| `--sidebar-w` | `232px` | 官方 Dashboard `20.205em × 94%` ≈ **380px**；232px 是控制台取舍，但**不要再瘦到 160px** |
| `--sidebar-w-collapsed` | `68px` | 仅图标列，图标 20px + 左右 24px |
| `--topbar-h` | `60px` | `.headerTop padding:.54em 0` + 内容；不要加底部阴影 |
| `--nav-item-h` | `40px` | `.navMenuOption padding:.9em 0 .9em 2.4em` |
| 导航左内距（增量 `--nav-pad-x`） | `12px` | `.9em 0 .9em 2.4em` 的 2.4em ≈ 48px 是"图标缩进"；控制台可压到 12px |
| 内容左右留白（`--sp-5`） | `20px` | `.emby-scroller padding: 3.3%`、`.content-primary padding:0 1em` |
| 海报横距 | `.6em` → **12px** = `--sp-3` | `.cardBox{margin:.6em}` |
| 海报行距 | `1.8em` → 24px = `--sp-6` | `.cardBox-bottompadded{margin-bottom:1.8em}` |
| 海报最小列宽 | `176px` | 断点换算（见 §5.4） |

### 4.4 间距刻度 `--sp-1..8`

`4 / 8 / 12 / 16 / 20 / 24 / 32 / 40`。
Emby 对应关系：`--sp-1`=2px 级细节（卡片文字 `padding:.06em`）、`--sp-2`=`.3em`（cardFooter）、`--sp-3`=`.6em`（卡片外距）、`--sp-4`=`.9em`（按钮纵向内距）、`--sp-5`=`1em`（标准内距）、`--sp-6`=`1.2~1.5em`（区块间）、`--sp-7`=`1.8em`（卡片行距）、`--sp-8`=`2em+`（大区块）。

### 4.5 动效

| 令牌 | 值 | Emby 依据 |
|---|---|---|
| `--ease` | `cubic-bezier(.2,0,0,1)` | 官方用 `ease-out` / `ease-in-out`，此曲线可接受（无回弹是关键） |
| `--dur-fast` | `.14s` | 小元素 hover |
| `--dur` | `.2s` | 官方全局 `transition:.2s`（按钮、卡片遮罩、tab） |
| `--dur-slow` | `.28s` | 官方 `.3s`：侧栏开合、顶栏背景、toast、OSD |

---

## 5. 排版

### 5.1 字体栈【J】

```css
--font-sans: "Noto Sans SC","Noto Sans","Microsoft YaHei UI","Microsoft YaHei",
             "PingFang SC","Hiragino Sans GB","Source Han Sans SC", system-ui, sans-serif;
```
官方原始：`"Noto Sans","Noto Sans HK","Noto Sans JP","Noto Sans KR","Noto Sans SC","Noto Sans TC",sans-serif`，且 `html[lang|="zh-CN"]` 把 `Noto Sans SC` 提到第二位。全局 `line-height:1.35`、`-webkit-font-smoothing:antialiased`。图标用 Material Icons（填充风格），不用描边线性图标。

### 5.2 字号阶梯：现有令牌 vs Emby

| 现有令牌 | 值 | Emby 对应（@20px） | 用途 |
|---|---|---|---|
| `--fs-2xs` | 11 | `55%`，角标 | 角标、极小元信息 |
| `--fs-xs` | 12 | `60%`≈`--fs-xs` | 徽章、表格辅助 |
| `--fs-sm` | 13 | `86%`≈17px 的压缩档 | **次要文字/卡片副标题**（官方 `.cardText-secondary{font-size:86%}`） |
| `--fs-base` | 14 | `1em`=20px 的压缩档 | 正文基准 |
| `--fs-md` | 16 | `80%`·`1em` 之间 | 表单值、卡片主标题 |
| `--fs-lg` | 20 | `1.17em`≈23px | H3 面板标题 |
| `--fs-xl` | 26 | `1.8em`=36px | H2 区块标题 |
| `--fs-2xl` | 32 | `2em`=40px（desktop h1） | 页面标题 |

> 换算说明：Emby 用视口高度驱动的 rem（16/20/27px 三档），所以同一 `1.17em` 在 1080p 是 23px、在 768p 是 18.7px。控制台的固定 14px 基准相当于"始终按最小档"，可接受；但**比例关系要守住**：
> `正文 : 次要 : 面板标题 : 区块标题 : 页面标题 = 1 : .86 : 1.17 : 1.8 : 2`
> 按 14px 基准即 `14 / 12~13 / 16~17 / 25~26 / 28~32`，与现有阶梯吻合，**无需重排**。

### 5.3 字重与字距（最常见的翻车点）

- **只有 400 与 600 两档**。官方 `header-font` mixin 里 h1/h2/h3 全是 `font-weight:400`；按钮/tab/导航标签/卡片名是 600 或 400。
- 字距 **0**。禁止 `letter-spacing:-0.02em` 的"高级感"负字距，也禁止 `0.08em` 全大写的小标题。
- 标题不加粗：`h1{font-size:2em;font-weight:400}`。当前若 `--fs-2xl:32` 配 700 字重，请改成 400。

### 5.4 海报栅格断点（em 驱动）【J】

`portraitCard` 2:3，宽度百分比：

| 视口 | 列数 | 宽度 |
|---|---|---|
| < 500px | 3 | 33.33% |
| ≥ 700px | 4 | 25% |
| ≥ 800px | 5 | 20% |
| ≥ 1200px | 6 | 16.667% |
| ≥ 1400px | 7 | 14.286% |
| ≥ 1600px | 8 | 12.5% |
| ≥ 1920px | 9 | 11.111% |
| ≥ 2100px | 10 | 10% |

横版卡（16:9）：≥770px 3 列、≥1200px 4 列、≥1600px 5 列、≥2500px 6 列。
卡片容器左右留白 `3.3%`（约 `--sp-5`）。

---

## 6. 逐组件对照表：当前自制做法 → Emby 做法 → 用哪个令牌

> 这一节是本文的核心交付。每行都能直接落成一条 CSS 改动。

### 6.1 外壳 / 侧边栏 / 顶栏

| 组件 | 当前自制做法（错误） | Emby 做法 | 令牌 |
|---|---|---|---|
| 侧栏宽度 | 164px 或 244px，图标+短字 | 官方 20.205em×94%≈380px；控制台取 **232px** 常驻固定 | `--sidebar-w` |
| 侧栏容器 | 浮起卡片、圆角 12px、右阴影 | `position:absolute;inset:0 auto 0 0`；无圆角、无阴影、右侧仅 1px 描边 | `--panel`, `--line`, `--radius-dialog:0` |
| 导航项形状 | 胶囊 `border-radius:999px`、字重 600、12px 字 | `border-radius:0`、字重 400、字 1em、高 `--nav-item-h` | `--radius-*`→0, `--nav-item-h`, `--fs-base` |
| 导航选中 | 半透明蓝底 + 左侧竖条 + 发光阴影 + 粗体 | 实心 `#52b54b` + 白字 + 直角，**无阴影无装饰条** | `--accent-dim`, `--accent-ink` |
| 导航 hover | 背景变 `#333`、文字变白、`translateX(2px)` | 仅背景 `rgba(255,255,255,.10)`（或 .20），零位移 | `--hover-fill` / `--hover-strong` |
| 导航分组标题 | 10px、700 字重、`letter-spacing:.06em`、全大写 | 1em、400 字重、字距 0、无 text-transform；靠间距分组 | `--fs-base`, `--text-secondary` |
| 顶栏高度 | 72px + 底部阴影 + 毛玻璃 | 60px，`position:sticky/fixed`，只有底边框；滚动时才起底色 | `--topbar-h`, `--bg-soft` |
| 顶栏标题 | 700 字重 + 负字距 | 400~600，字距 0 | — |
| 内容留白 | 24~32px 且各页不一致 | 统一 `20px`，底部额外留出 5em 给播放条 | `--sp-5`, `--sp-8` |
| 侧栏收起 | 宽度动画 + 图标变形 | `width..28s` 线性过渡，仅显隐文字 | `--dur-slow`, `--ease` |

### 6.2 卡片 / 海报墙

| 组件 | 当前自制做法 | Emby 做法 | 令牌 |
|---|---|---|---|
| 海报圆角 | 8~12px | `.2em` = **4px** | `--radius-sm` |
| 海报边框 | `1px solid #3a3a3a` 静态可见 | 无静态边框；仅 focus 时出强调色描边 | `--line-overlay` |
| 海报阴影 | `0 4px 16px rgba(0,0,0,.4)` | `0 .0725em .29em 0 rgba(0,0,0,.37)`，几乎不可见 | `--shadow-card` |
| 卡片 hover | `translateY(-6px)` + 阴影变深 + 图片 `scale(1.05)` | **零位移**；图片不缩放；`rgba(0,0,0,.5)` 遮罩 `opacity 0→1`，`.2s` | `--dur`, `--overlay-card` |
| 中央播放钮 | 56~64px、玻璃拟态、`backdrop-filter` | `3em`≈60px、`rgba(0,0,0,.7)`、圆、**无 blur**；hover 仅按钮自身 `scale(1.4)`（`.2s`） | `--radius-pill`, `--accent-dim` 可选 |
| 角落操作钮 | 常显、彩色 | 只在 hover/focus 时浮现；`rgba(0,0,0,.7)` 圆形底，图标 `1.5em` | `--radius-pill` |
| 角标（已看/来源） | 999px 彩色胶囊 + 大写 + 字距 | 圆形 `2em` 或直角小方块，单色；`font-size:88%`，字重 500 | `--radius-xs`, `--accent-dim` |
| 进度条 | 6px、圆角、灰绿分离 | 全宽贴底、**4px**、无圆角、底 `rgba(255,255,255,.30)`、前景 `#52b54b` | `--progress-h`, `--accent-dim` |
| 卡片标题/副标题 | 13px/11px，字重 600/400 | 1em / `86%`，字重 400 / 400；单行 ellipsis | `--fs-md`/`--fs-sm` |
| 卡片间距 | 24/24 四方等距 | 横 `12px`、纵 `24px`；横向滚动条内卡片 `margin-right:24px` | `--sp-3`, `--sp-6` |
| 网格列宽 | `minmax(180px,1fr)` 固定像素 + 任意 gap | 百分比列宽 + em 断点（3→4→5→6→8→10 列） | 见 §5.4 |
| 骨架屏 | 彩虹 shimmer 渐变 | 纯色占位 `#242424`，无动画 | `--panel-2` |

### 6.3 详情页 hero

| 组件 | 当前自制做法 | Emby 做法 | 令牌 |
|---|---|---|---|
| 背景图高度 | 全屏 100vh 或用页面主色铺底 | `.itemBackdrop{height:40vh;background-attachment:fixed}` | — |
| 背景遮罩 | 左右渐变 `90deg`，或彩色叠加 | 整块 `rgba(0,0,0,.80)`；如用渐变则 `180deg`（上 .3 → 下 0） | `--overlay`, `--overlay-item` |
| 海报尺寸 | 200~260px 固定宽 | `width:25vw`，`top:-12.96em`（压住 ribbon），`z-index:3` | — |
| 海报圆角/阴影 | 12px + `0 16px 36px` | 4px + `0 .1em .5em 0 rgba(0,0,0,.75)` | `--radius-sm` |
| Ribbon | 有时无，或通栏深色块 | `height:7.2em; margin-top:-7.2em; background:rgba(32,32,32,.8)`，内容 `padding-left:32.45vw` | `--bg-soft`, `--panel-2` |
| 标题 | 32px/700，负字距 | `2em`/600（`.itemName`），字距 0；或 h1 400 | `--fs-2xl` |
| 元信息行 | 彩色徽章一排 | 纯文本 `2019 · PG-13 · 2h 8m · ★8.1`，分隔符 `·`，`margin:0 .35em`，次要色 | `--text-secondary` |
| 操作按钮 | 横向长条主按钮「▶ 播放」 | **纵向按钮**：图标 `1.6em` 在上、文字 `80%` 在下，`padding:.7em`；首按钮实心绿 | `--control-h-lg`, `--accent-fill` |
| 简介折叠 | `-webkit-line-clamp` 3 行 + "更多" | 桌面 clamp **6** 行（移动 12 行），链接文字色 `--accent` | `--accent` |

### 6.4 播放器外壳

| 组件 | 当前自制做法 | Emby 做法 | 令牌 |
|---|---|---|---|
| 覆盖层 | `rgba(4,5,8,.86)` + `blur(14px)` | `rgba(16,16,16,.75)` 渐变，无 blur；或纯 `#101010` 底 | `--bg` |
| 外壳圆角 | 12px | 0~4px | `--radius-sm` |
| 外壳边框 | `1px solid rgba(255,255,255,.12)`（保留） | `rgba(255,255,255,.14)` | `--line-overlay` |
| 外壳阴影 | `0 24px 64px rgba(0,0,0,.8)` | `0 .56em 2.8em rgba(0,0,0,.55)` | 新增 `--shadow-dialog` |
| 顶/底渐变 | 无，或顶栏纯色 | 顶 `linear-gradient(180deg, rgba(16,16,16,.75), transparent)`，底 `linear-gradient(0deg, …)`，各 `7.5em` | — |
| 控制条内距 | 12px/18px 混 | `--osdControls{padding:0 .8em}`，按钮行 `padding:.25em 0 0` | `--sp-3` |
| 时间文字 | 居中 | 左对齐、`margin-left:1em; margin-right:auto` | `--fs-sm`, `--text-secondary` |
| OSD 显隐 | `display` 切换或 `.3s ease` | `opacity .3s ease-out`，按钮仍可聚焦 | `--dur-slow` |
| 关闭钮 | 彩色 / 无边框 | 圆形 34px，`rgba(255,255,255,.08)` 底 + `1px rgba(255,255,255,.12)` 边 | `--icon-btn`, `--line-overlay` |

### 6.5 表单 / 表格 / 面板 / 统计卡 / 浮层

| 组件 | 当前自制做法 | Emby 做法 | 令牌 |
|---|---|---|---|
| 输入框形状 | 圆角 8px + `1px solid #333` 常显边框 | `border-radius:4px`，边框 `.16em` 且**默认同底色（隐形）**，focus 才显色 | `--radius-sm`, `--panel-2` |
| 输入框 focus | 蓝色 outline | `box-shadow:0 0 0 .2rem hsla(116,41.7%,50.2%,.6)`，border 透明 | `--accent-soft`, `--accent-line` |
| 输入框高度 | 40~44px | 靠 `padding:.4em .25em` + 字号 110% 撑开（≈44px@20） | `--control-h` |
| 表单宽度 | 撑满容器 | `form{max-width:54em}` 居中 | — |
| 字段标签 | 12px、600、大写 | 1em、400、`--text-secondary` | `--fs-base` |
| 字段描述 | 无，或与标签同色 | 1em、α .6、`padding-left:.15em`、与输入框间距 `.25em` | `--muted` |
| 面板 | 圆角 12px + 重阴影 + 顶部装饰线 | 圆角 4px、无阴影（或极轻）、无装饰线；`bg = panel-2` | `--radius-sm`, `--shadow-card` |
| 面板标题 | 15px/700 | 1.17em/400 | `--fs-lg` |
| 表格表头 | 深色块 + 大写 + 字距 | `bg: bg+2%`、600 字重、无大写、底部分隔线 | `--panel`, `--line` |
| 表格斑马纹 | 用 `border` 画线 + 奇偶行同色 | 实际**不用边框**画行线：奇数行透明、偶数行 `bg+2%`；hover 铺 `rgba(255,255,255,.10)` | `--line-soft`, `--hover-fill` |
| 表格行高 | 36~40px，13px 字 | 44px 左右，1em 字 | `--row-h`, `--fs-base` |
| 统计卡数字 | 2em/700 + 渐变文字 | `2em`/400，纯 `--text` 色 | `--fs-xl`/`--text` |
| 徽章 | 999px + 彩色描边 + 大写 | `--radius-xs`、单色实底或透明底+同色字、`font-size:88%`、字重 600 | `--radius-xs` |
| 弹窗 | 圆角 16px + 大阴影 + 居中 | 圆角 **0**（或 4px），`min(90vw, 53em)` 宽，footer `position:absolute;bottom:0` | `--radius-dialog`, `--shadow-dialog` |
| Toast | 右上角、圆角 8px、彩色左边条 | **左下角**，`min-width:20em`、`padding:1em 1.5em`、`radius:.15em`、`transform .3s ease-out` | `--radius-xs`, `--dur-slow`, `--sp-5` |
| 骨架/加载 | 蓝色 spinner + 渐变条 | 纯色占位 + `progressring` 用 `--accent` | `--panel-2`, `--accent` |
| 空状态 | 大插画 + 主按钮 | 居中图标（`opacity:.6`）+ 一行 1em 说明 + 可选链接，`padding:5em 0` | `--muted`, `--sp-8` |

### 6.6 全局（一条就能改一片）

| 项 | 当前自制做法 | Emby 做法 | 令牌 |
|---|---|---|---|
| 过渡声明 | `transition: all .2s` | 只列具体属性（`opacity`/`background-color`/`transform`/`border-color`） | `--dur*` |
| 缓动 | `cubic-bezier(.16,1,.3,1)` 弹跳 | `ease-out` / `ease-in-out`，无回弹 | `--ease` |
| focus 环 | `outline:2px solid #3b82f6` | 品牌绿环或反色底；`outline-offset:2px` 可用 | `--accent`, `--accent-soft` |
| 滚动条 | 6px 圆角深灰滑块 | `scrollbar-width:thin`，滑块 `rgba(255,255,255,.45)`，轨道透明 | — |
| 选中文本 | `::selection` 用主色 | `background:#52b54b; color:#fff` | `--accent-dim` |
| 链接 | 蓝色 + 无下划线 | `--accent` 绿 + hover 下划线 | `--accent`, `--accent-strong` |
| 禁用态 | 变灰 + 无提示 | `opacity:.3~.5` + `cursor:not-allowed`，底色不变 | — |

---

## 7. "只允许改令牌 + 一套组件基类"时怎么让它更像 Emby

按投入产出排序，做前 5 件就能拿到 80% 的效果：

1. **圆角降级**：把 `--radius`/`--radius-sm`/`--radius-xs` 全线压到 `4/4/3`，并把所有 `border-radius:8px` 以上的写死值改为引用令牌；弹窗归 0。→ 视觉立刻"收干净"。
2. **杀掉位移与重阴影**：全仓删除 `translateY(-*px)` 与 `box-shadow` 中的大模糊值，统一 `--shadow-card`；卡片 hover 改成遮罩淡入。→ 从"SaaS 卡片墙"回到"媒体墙"。
3. **hover 统一**：所有交互底纹只用 `--hover-fill` / `--hover-strong`，禁止各页面自造 `#2a2a2a`、`#333`、`#f1f3f5`。
4. **主色收敛**：实心填充一律 `--accent-dim`(#52b54b)，文字强调一律 `--accent`(#6ccf65)，蓝 `<anything>` 全部替换；`--accent-alt` 只留给 spinner。
5. **字号/字重收敛**：删掉 500 与 700 字重，只留 400/600；删掉所有负 `letter-spacing`；标题改 400。
6. （其次）网格改百分比列宽 + em 断点；侧栏提到 232px 并去掉圆角/阴影；表头去大写去字距；toast 挪到左下。

---

## 8. 来源

- Emby 官方暗色主题：<https://app.emby.media/modules/themes/dark/theme.css>
- Emby 官方浅色主题：<https://app.emby.media/modules/themes/light/theme.css>
- Jellyfin Web 主题基座（Emby 上游同构）：<https://github.com/jellyfin/jellyfin-web/blob/master/src/themes/_base/_theme.scss>
- 调色板：<https://github.com/jellyfin/jellyfin-web/blob/master/src/themes/_base/_palette.scss>
- 字号阶梯：<https://github.com/jellyfin/jellyfin-web/blob/master/src/styles/fonts.sized.scss>
- 字体栈（中文回退）：<https://github.com/jellyfin/jellyfin-web/blob/master/src/styles/fonts.noto.scss>
- 卡片（比例/遮罩/FAB/角标/栅格断点）：<https://github.com/jellyfin/jellyfin-web/blob/master/src/components/cardbuilder/card.scss>
- 库页/详情 hero/侧栏/顶栏度量：<https://github.com/jellyfin/jellyfin-web/blob/master/src/styles/librarybrowser.scss>
- 仪表盘面板与进度条：<https://github.com/jellyfin/jellyfin-web/blob/master/src/styles/dashboard.scss>
- 播放器 OSD：<https://github.com/jellyfin/jellyfin-web/blob/master/src/styles/videoosd.scss>
- 按钮 / 图标钮 / FAB：<https://github.com/jellyfin/jellyfin-web/blob/master/src/elements/emby-button/emby-button.scss>
- 输入框：<https://github.com/jellyfin/jellyfin-web/blob/master/src/elements/emby-input/emby-input.scss>
- Tab：<https://github.com/jellyfin/jellyfin-web/blob/master/src/elements/emby-tabs/emby-tabs.scss>
- 弹窗：<https://github.com/jellyfin/jellyfin-web/blob/master/src/components/formdialog.scss>
- Toast：<https://github.com/jellyfin/jellyfin-web/blob/master/src/components/toast/toast.scss>
- 站点级（line-height / headroom / 内容宽度）：<https://github.com/jellyfin/jellyfin-web/blob/master/src/styles/site.scss>

> 说明：`app.emby.media` 对外仅暴露 `modules/themes/{dark,light}/theme.css`，其余模块路径返回 404；因此**度量**部分引用 Jellyfin Web 源码（同一套 `emby-*` 类名、卡片与 OSD 实现，Emby 为其上游），**色值与透明度公式**以 Emby 官方主题文件为准。

---

## 9. 总结：最关键的 6 个数值/规则

这套设计"一眼是 Emby"靠的是 6 条克制规则，而非配色表：**(1) 圆角 `--radius-sm`=4px、弹窗 0**，任何 >6px 的卡片圆角立刻失去 Emby 感；**(2) 品牌绿分两档——实心填充 `--accent-dim` #52b54b、深底文字 `--accent` #6ccf65、亮底文字压成 `green`**，且绝不用蓝色当主色；**(3) 边框是黑/白 14~15% α 的 `--line` 而非实色灰，卡片阴影仅 `0 .0725em .29em rgba(0,0,0,.37)`**，分层靠描边不靠投影；**(4) hover 零位移**，只把底色换成 `--hover-fill`（rgba(255,255,255,.10)）、卡片只淡入 `rgba(0,0,0,.5)` 遮罩，过渡统一 `--dur`=.2s 且无回弹；**(5) 字重只有 400/600、字距恒为 0**，字号阶梯守住 `1 : .86 : 1.17 : 1.8 : 2` 的比例；**(6) 海报 2:3、横距 `--sp-3`=12px、列数按 em 断点 3→4→5→6→8→10、Dashboard 侧栏常驻且导航项 `border-radius:0`、字重 400**。先把这 6 条对齐，再谈细节装饰。
