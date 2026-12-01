import type { Page } from '@playwright/test';
import { writeFile } from 'node:fs/promises';
import { test, expect, openConsolePage } from './fixtures';

/*
 * React 控制台的 P7 性能/资源回收回归。
 *
 * 与旧模板的差异（都是 React 版真实语义的等价断言）：
 * - 播放钮 `.wall-play` 默认 `pointer-events:none`，只有卡片 hover / focus-within 时才可点；
 *   直接点 `[data-quickplay]` 会被遮罩里的海报图接管（Playwright 报 "subtree intercepts pointer events"）。
 * - 空选择器集中 `toHaveCount(0)` 会因为「元素不存在」而立即通过，必须先在错误发生时锁定现场
 *   （`expect(locator).toHaveCount(1)` 会用 auto-retry 抓住瞬时 `.toast.error`）。
 */

async function login(page: Page, live: { baseURL: string; credentials: { username: string; password: string } }, target = '/items') {
  await page.goto(`${live.baseURL}/admin#${target}`);
  await page.locator('#auth-user').fill(live.credentials.username);
  await page.locator('#auth-pw').fill(live.credentials.password);
  await page.locator('#auth-form button[type=submit]').click();
  await expect(page).toHaveURL(`${live.baseURL}/admin#${target}`);
}

/** 播放钮在 hover 前 pointer-events:none：先悬停卡片，等它真正可点，再点（触屏常驻可见，hover 也无害）。 */
async function quickPlay(page: Page, card = page.locator('.wall-card').first()) {
  await card.hover();
  await expect(card.locator('[data-quickplay]')).toHaveCSS('pointer-events', 'auto');
  await card.locator('[data-quickplay]').click();
}

test('P7 large library paginates 1000 records with unique requests and reserved poster sizes', async ({ page, live }, info) => {
  test.skip(Number(process.env.EMBY_E2E_MEDIA_COUNT || 307) < 7000, 'Run with EMBY_E2E_MEDIA_COUNT=8000');
  test.setTimeout(180_000);
  const reads: string[] = [];
  page.on('request', r => { if (new URL(r.url()).pathname === '/api/admin/items') reads.push(new URL(r.url()).search); });
  await page.addInitScript(() => {
    const durations: number[] = [];
    Object.assign(window, { p7LongTasks: durations });
    new PerformanceObserver(list => { for (const entry of list.getEntries()) durations.push(entry.duration); }).observe({ type: 'longtask', buffered: true });
  });
  const cdp = await page.context().newCDPSession(page);
  await cdp.send('Performance.enable');
  const samples = [];
  await login(page, live);
  for (let count = 100; count <= 1000; count += 100) {
    await expect(page.locator('.wall-card')).toHaveCount(count);
    await cdp.send('HeapProfiler.collectGarbage');
    const { metrics } = await cdp.send('Performance.getMetrics');
    samples.push({ count, metrics: Object.fromEntries(metrics.filter(m => ['JSHeapUsedSize', 'Nodes', 'JSEventListeners', 'TaskDuration'].includes(m.name)).map(m => [m.name, m.value])) });
    if (count < 1000) await page.locator('.wall-card').nth(count - 1).scrollIntoViewIfNeeded();
  }
  expect(reads).toHaveLength(10);
  expect(new Set(reads).size).toBe(10);
  expect(reads.map(q => new URLSearchParams(q).get('offset'))).toEqual(Array.from({ length: 10 }, (_, i) => String(i * 100)));
  expect(await page.locator('.wall-card').evaluateAll(cards => new Set(cards.map(c => (c as HTMLElement).dataset.play)).size)).toBe(1000);
  // React 版每张卡片最多一张海报（没有背板浮层），容器是 .react-wall-poster（2:3 由 CSS aspect-ratio 保留）。
  const images = await page.locator('.wall-poster img').evaluateAll(imgs => imgs.map(img => {
    const container = img.closest('.react-wall-poster')!;
    const rect = container.getBoundingClientRect();
    return { loading: (img as HTMLImageElement).loading, width: rect.width, height: rect.height, ratio: getComputedStyle(container).aspectRatio };
  }));
  expect(images.length).toBeGreaterThan(0);
  for (const image of images) { expect(image.loading).toBe('lazy'); expect(image.width).toBeGreaterThan(0); expect(image.height).toBeGreaterThan(0); expect(image.ratio).toBe('2 / 3'); }
  const longTasks = await page.evaluate(() => (window as unknown as { p7LongTasks: number[] }).p7LongTasks);
  const evidence = info.outputPath('large-library.json');
  await writeFile(evidence, JSON.stringify({ databaseCount: live.status!.success + live.status!.pending, reads, images, samples, longTasks }, null, 2));
  await info.attach('large-library-observations', { path: evidence, contentType: 'application/json' });
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
});

test('P7 50 navigations and 20 real player sessions return global resources to baseline', async ({ page, live }, info) => {
  test.setTimeout(180_000);
  await page.addInitScript(() => {
    const timers = new Set<number>(), intervals = new Set<number>();
    const timeout = window.setTimeout.bind(window), clear = window.clearTimeout.bind(window);
    window.setTimeout = ((callback: TimerHandler, delay?: number, ...args: unknown[]) => {
      const id = timeout(() => { timers.delete(id); if (typeof callback === 'function') callback(...args); }, delay);
      timers.add(id); return id;
    }) as typeof window.setTimeout;
    window.clearTimeout = (id?: number) => { timers.delete(id!); clear(id); };
    const interval = window.setInterval.bind(window), clearInterval = window.clearInterval.bind(window);
    window.setInterval = ((callback: TimerHandler, delay?: number, ...args: unknown[]) => { const id = interval(callback, delay, ...args); intervals.add(id); return id; }) as typeof window.setInterval;
    window.clearInterval = (id?: number) => { intervals.delete(id!); clearInterval(id); };
    const listeners: { target: EventTarget; type: string; callback: EventListenerOrEventListenerObject; capture: boolean }[] = [];
    const add = EventTarget.prototype.addEventListener, remove = EventTarget.prototype.removeEventListener;
    EventTarget.prototype.addEventListener = function(type, callback, options) {
      const capture = typeof options === 'boolean' ? options : Boolean(options?.capture);
      if (callback && (this === window || this === document) && !listeners.some(l => l.target === this && l.type === type && l.callback === callback && l.capture === capture)) listeners.push({ target: this, type, callback, capture });
      return add.call(this, type, callback, options);
    };
    EventTarget.prototype.removeEventListener = function(type, callback, options) {
      const capture = typeof options === 'boolean' ? options : Boolean(options?.capture);
      const index = listeners.findIndex(l => l.target === this && l.type === type && l.callback === callback && l.capture === capture);
      if (index >= 0) listeners.splice(index, 1);
      return remove.call(this, type, callback, options);
    };
    Object.assign(window, { p7Resources: () => ({ timers: timers.size, intervals: intervals.size, listeners: listeners.map(l => `${l.target === window ? 'window' : 'document'}:${l.type}:${l.capture}`).sort() }) });
  });
  const resourceState = () => page.evaluate(() => (window as unknown as { p7Resources: () => object }).p7Resources()) as Promise<{ timers: number; intervals: number; listeners: string[] }>;
  const cdp = await page.context().newCDPSession(page); await cdp.send('Performance.enable');
  const samples: object[] = [];
  async function sample(stage: string) {
    await cdp.send('HeapProfiler.collectGarbage');
    const { metrics } = await cdp.send('Performance.getMetrics');
    samples.push({ stage, resources: await resourceState(), metrics: Object.fromEntries(metrics.filter(m => ['JSHeapUsedSize', 'Nodes', 'JSEventListeners', 'Documents'].includes(m.name)).map(m => [m.name, m.value])) });
  }
  await login(page, live, '/items?search=ABF-005');
  await expect(page.locator('.wall-card')).toHaveCount(1);
  // Warm third-party code before taking a baseline; module caches are intentional.
  await quickPlay(page); await expect(page.locator('#player-stage video')).toBeVisible();
  await expect.poll(() => page.locator('#player-stage video').evaluate((v: HTMLVideoElement) => v.readyState >= 2)).toBe(true);
  await page.locator('#player-close').click();
  await expect.poll(async () => (await resourceState()).timers).toBe(0);
  const baseline = await resourceState(); await sample('warm');
  // 「GL-09：离开媒体墙必须解除滚动监听」用真实 DOM 现象判定。
  // 记录的监听器列表不能当判据：window 上还有路由滚动恢复（react-router useScrollRestoration）和
  // ViewHistoryProvider 各一个 window:scroll:false，媒体墙自己的监听只能靠「离开后滚到底会不会多拉一页」区分。
  // 实测：墙在 100 条时 #wall-more 顶部仍在视口内（maybeLoad 的 600px 预取阈值），
  // 一旦离开后还有 scroll 监听，首次滚动会触发 /api/admin/items?offset=100。
  const pageReads: string[] = [];
  page.on('request', r => { const url = new URL(r.url()); if (url.pathname === '/api/admin/items') pageReads.push(url.search); });
  // 每次离开前记下墙的加载进度：离开后若多出一条 offset == 该页大小 的读取，说明预取被提前触发。
  let loaded = 0;
  for (let cycle = 1; cycle <= 25; cycle++) {
    await openConsolePage(page, 'overview'); await expect(page.locator('.react-console-heading h1')).toHaveText('总览');
    const offWall = await resourceState();
    expect(offWall.timers).toBe(0);
    const before = pageReads.length;
    await page.evaluate(() => window.scrollTo(0, document.documentElement.scrollHeight));
    await page.waitForTimeout(200);
    const extra = pageReads.slice(before).map(q => Number(new URLSearchParams(q).get('offset')) || 0);
    expect(extra.filter(offset => offset === loaded)).toEqual([]);
    await openConsolePage(page, 'items'); await expect(page.locator('.wall-card')).toHaveCount(100);
    loaded = 100;
    if (cycle % 5 === 0) await sample(`navigation-${cycle * 2}`);
  }
  // Use a fixed small list so retained list size cannot mask a player leak.
  await page.locator('#item-search').fill('ABF-005'); await expect(page.locator('.wall-card')).toHaveCount(1);
  for (let cycle = 1; cycle <= 20; cycle++) {
    await quickPlay(page);
    await expect.poll(() => page.locator('#player-stage video').evaluate((v: HTMLVideoElement) => v.readyState >= 2)).toBe(true);
    await page.locator('#player-close').click(); await expect(page.locator('video, #player-overlay')).toHaveCount(0);
    const state = await resourceState();
    expect(state.timers).toBe(0); expect(state.intervals).toBe(0); expect(state.listeners).toEqual(baseline.listeners);
    expect(await page.evaluate(() => document.body.classList.contains('player-open'))).toBe(false);
    if (cycle % 5 === 0) await sample(`player-${cycle}`);
  }
  const evidence = info.outputPath('resource-trend.json');
  await writeFile(evidence, JSON.stringify({ navigations: 50, playerSessions: 20, baseline, samples }, null, 2));
  await info.attach('resource-trend', { path: evidence, contentType: 'application/json' });
});

test('P7 missing player chunk prompts refresh and preserves current input', async ({ page, live }) => {
  // 两种视口都在导航前拦截产物中的 ArtPlayer 懒加载模块。
  const chunk = /\/web\/ui\/assets\/artplayer[^/]*\.js$/iu;
  let intercepted = 0;
  let release!: () => void;
  const response = new Promise<void>(resolve => { release = resolve; });
  await page.route(chunk, async route => {
    intercepted++;
    await response;
    await route.fulfill({ status: 404, body: '' });
  });
  const errors: string[] = [];
  page.on('console', message => { if (message.type() === 'error') errors.push(message.text()); });
  page.on('pageerror', error => errors.push(error.message));
  try {
    await login(page, live, '/items?search=ABF-005');
    await expect(page.locator('.wall-card')).toHaveCount(1);
    expect(intercepted).toBe(0);
    await quickPlay(page);
    await expect.poll(() => intercepted).toBe(1);
    await page.locator('#item-search').fill('unsaved input');
  } finally { release(); }
  // React 版同时会出现两条 role=alert：播放器自己报的「播放器加载失败，请刷新后重试」和 AppProviders 的
  // vite:preloadError 提示，所以按文案定位，而不是 getByRole('alert') 默认的严格单元素匹配。
  await expect(page.locator('#toasts').getByRole('alert').filter({ hasText: '页面资源已更新' })).toBeVisible();
  await expect(page.locator('#item-search')).toHaveValue('unsaved input');
  await expect(page.getByRole('button', { name: '刷新页面', exact: true })).toBeVisible();
  await expect(page.locator('#toasts')).toContainText('播放器加载失败，请刷新后重试');
  // chunk 缺失时 PlayerDialog 无法挂载，会话立刻结束：既不能留下 #player-overlay，也不能残留 body.player-open 的滚动锁。
  // 这里先等错误提示出现（说明 import 已失败）再断言，避免「元素从未挂载」让 toHaveCount(0) 空转通过。
  await expect(page.locator('#player-overlay')).toHaveCount(0);
  expect(await page.evaluate(() => document.body.classList.contains('player-open'))).toBe(false);
  // 录制在点击播放之前开始：chunk 404 只会留下一条资源级 console error（404），
  // 不能出现页面脚本异常（pageerror）——被捕获的 preloadError 不该冒泡成未处理错误。
  await page.waitForTimeout(500);
  expect(errors.filter(error => /Failed to load resource.*404/u.test(error))).toHaveLength(1);
  expect(errors.filter(error => !/Failed to load resource.*404/u.test(error))).toEqual([]);
});
