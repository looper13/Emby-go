import { test, expect, consolePageLink } from './fixtures';
import { startLiveEnvironment } from '../test-support/live-env/environment.mjs';

test('P7 root and web entries preserve old bookmark targets; admin-vue redirects to admin', async ({ page, live }) => {
  const item = (await live.request('/api/admin/items?search=ABF-005')).items[0];
  for (const entry of ['/', '/web', '/web/index.html']) {
    await page.goto(`${live.baseURL}${entry}?library_id=${live.library!.Id}#item/${item.id}`);
    if (entry === '/') {
      await expect(page.locator('#auth-form')).toBeVisible();
      await page.locator('#auth-user').fill(live.credentials.username); await page.locator('#auth-pw').fill(live.credentials.password);
      await page.locator('#auth-form button[type=submit]').click();
    }
    await expect(page.locator('.react-item-title-row h1')).toHaveText(item.Title);
    // 认证后仍从访问的入口文档恢复原详情 hash 和查询。
    await expect(page).toHaveURL(`${live.baseURL}${entry}#/item/${item.id}?library_id=${live.library!.Id}`);
    await page.reload(); await expect(page.locator('.react-item-title-row h1')).toHaveText(item.Title);
  }
  await page.goto(`${live.baseURL}/admin-vue?library_id=${live.library!.Id}#items`);
  await expect(page).toHaveURL(`${live.baseURL}/admin#/items?library_id=${live.library!.Id}`);
  await expect(page.locator('.wall-card')).toHaveCount(100);
});

test('P7 390/768/1280 layouts and player overlays do not overflow or cover their close action', async ({ page, live }, info) => {
  await page.goto(`${live.baseURL}/admin#/items?search=ABF-005`);
  await page.locator('#auth-user').fill(live.credentials.username); await page.locator('#auth-pw').fill(live.credentials.password);
  await page.locator('#auth-form button[type=submit]').click(); await expect(page.locator('.wall-card')).toHaveCount(1);
  for (const width of [390, 768, 1280]) {
    await page.setViewportSize({ width, height: 844 });
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    // 播放钮只在 hover/focus 时浮现：先 hover 卡片再点，避免点到未稳定的隐藏按钮。
    await page.locator('.wall-card').first().hover();
    await page.locator('[data-quickplay]').click(); await expect(page.locator('#player-stage video')).toBeVisible();
    const close = await page.locator('#player-close').boundingBox(); expect(close).not.toBeNull();
    expect(close!.x).toBeGreaterThanOrEqual(0); expect(close!.x + close!.width).toBeLessThanOrEqual(width);
    expect(await page.locator('#player-close').evaluate(el => { const b = el.getBoundingClientRect(); return el.contains(document.elementFromPoint(b.x + b.width / 2, b.y + b.height / 2)); })).toBe(true);
    await page.screenshot({ path: info.outputPath(`player-${width}.png`), animations: 'disabled', mask: [page.locator('.wall-path')] });
    await page.locator('#player-close').click(); await expect(page.locator('video')).toHaveCount(0);
  }
});

test('P7 an old database keeps its administrator and media through upgrade, rollback and React restart', async ({ page, live }, info) => {
  const previousBinary = process.env.EMBY_E2E_ROLLBACK_BIN;
  test.skip(!previousBinary, 'Run verify-release.mjs and set EMBY_E2E_ROLLBACK_BIN');
  test.setTimeout(120_000);
  // The old binary reads the administrator created in its own schema.
  const legacy = await startLiveEnvironment({ binaryPath: previousBinary });
  for (const secret of [legacy.credentials.username, legacy.credentials.password, legacy.root, legacy.root.replaceAll('\\', '/'), JSON.stringify(legacy.root).slice(1, -1)]) {
    live.addSecret(secret);
  }

  async function signIn(entry: string) {
    await page.goto(legacy.baseURL + entry);
    await expect(page.locator('#auth-form')).toBeVisible();
    await expect(page.locator('#auth-confirm')).toHaveCount(0);
    await page.locator('#auth-user').fill(legacy.credentials.username);
    await page.locator('#auth-pw').fill(legacy.credentials.password);
    const authenticated = page.waitForResponse(response => new URL(response.url()).pathname === '/Users/AuthenticateByName');
    await page.locator('#auth-form button[type=submit]').click();
    const response = await authenticated;
    expect(response.ok()).toBe(true);
    await expect(page.locator('#auth-form')).toBeHidden();
    live.addSecret(await page.evaluate(() => localStorage.getItem('emby_token')));
  }

  try {
    await page.context().route(`${legacy.baseURL}/**`, route => route.continue());
    const initial = await legacy.request('/api/admin/items?search=ABF-005');
    const original = initial.items[0];
    expect(original.Title).toContain('ABF-005');

    await legacy.restart(live.binaryPath);
    await signIn('/admin#/items?search=ABF-005');
    await expect(page.locator('.wall-card')).toHaveAttribute('data-play', String(original.id));
    await expect(page.locator('.wall-meta > strong')).toHaveText(original.Title);
    await page.evaluate(() => localStorage.removeItem('emby_token'));

    await legacy.restart(previousBinary);
    await signIn('/');
    await expect(page).toHaveURL(`${legacy.baseURL}/admin`);
    await expect(page.getByRole('heading', { name: '总览', level: 1 })).toBeVisible();
    await expect(page.locator('#content .cards')).toBeVisible();
    await page.getByRole('navigation', { name: '主导航' }).getByRole('button', { name: '媒体墙', exact: true }).click();
    await expect(page.locator('.wall-card')).toHaveCount(100);
    await page.locator('#item-search').fill('ABF-005');
    await expect(page.locator('.wall-card')).toHaveCount(1);
    await expect(page.locator('.wall-card')).toHaveAttribute('data-play', String(original.id));
    await page.locator('.wall-card strong').click();
    await expect(page.locator('#content .item-hero-title')).toHaveText(original.Title);
    await page.evaluate(() => localStorage.removeItem('emby_token'));

    await legacy.restart(live.binaryPath);
    // Leaving the old document forces the browser to load a new app shell.
    await page.goto('about:blank');
    await signIn('/admin#/items?search=ABF-005');
    await expect(page.locator('.wall-card')).toHaveAttribute('data-play', String(original.id));
    await expect(consolePageLink(page, 'items')).toHaveAttribute('aria-current', 'page');
    await info.attach('rollback', { body: JSON.stringify({ platform: process.platform, databaseOrigin: 'pre-migration binary from EMBY_E2E_ROLLBACK_BIN', upgraded: true, rollback: true, reactRestart: true, originalItemId: original.id }), contentType: 'application/json' });
  } finally { await legacy.close(); }
});
