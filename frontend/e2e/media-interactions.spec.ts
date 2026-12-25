import path from 'node:path';
import { copyFile, mkdir, readFile, rm, writeFile } from 'node:fs/promises';
import type { Page } from '@playwright/test';
import { test, expect, openConsolePage } from './fixtures';

async function login(page: Page, live: { baseURL: string; credentials: { username: string; password: string } }, target: string) {
  await page.goto(`${live.baseURL}/admin#${target}`);
  await page.locator('#auth-user').fill(live.credentials.username);
  await page.locator('#auth-pw').fill(live.credentials.password);
  await page.locator('#auth-form button').click();
  await expect(page).toHaveURL(`${live.baseURL}/admin#${target}`);
}

async function movie(live: { request: (path: string, options?: object) => Promise<any> }, code = 'ABF-005') {
  return (await live.request('/api/admin/items?search=' + code)).items.find((m: { Number: string }) => m.Number === code);
}

test('full detail sections, real reread and failed refresh preserve expansion, recommendations and scroll', async ({ page, live }, info) => {
  const m = await movie(live); const directory = path.dirname(m.source_path); const relative = path.relative(path.resolve(live.root), path.resolve(directory));
  expect(relative.startsWith('..') || path.isAbsolute(relative)).toBe(false);
  const nfo = path.join(directory, 'ABF-005.nfo'); const original = await readFile(nfo, 'utf8'); const extra = path.join(directory, 'fanart1.png');
  await copyFile(path.join(directory, 'fanart.png'), extra);
  await writeFile(nfo, original.replace(/<plot>.*?<\/plot>/s, '<plot>' + '长简介测试。'.repeat(90) + '</plot>').replace('</movie>', `<trailer>${live.mediaURL}/sample.mp4</trailer><actor><name>P4 Actor</name></actor></movie>`));
  await live.request(`/api/admin/items/${m.id}/reread`, { method: 'POST' });
  try {
    const similarReads: string[] = [];
    const originalReads: string[] = [];
    page.on('request', request => {
      const url = new URL(request.url());
      if (url.pathname === `/Items/${m.id}/Similar`) similarReads.push(url.pathname);
      if (url.pathname.startsWith(`/Items/${m.id}/Images/Backdrop/`) && !url.searchParams.has('maxWidth')) originalReads.push(url.pathname);
    });
    await login(page, live, `/item/${m.id}?library_id=${live.library!.Id}`);
    const recommendations = page.locator('#item-similar .react-detail-similar');
    await expect(page.locator('#detail-play')).toBeVisible();
    await expect(recommendations.first()).toBeVisible();
    const recommended = await recommendations.first().getAttribute('data-similar');
    const gallery = page.getByRole('region', { name: '影片剧照' });
    await expect(gallery.getByRole('button')).toHaveCount(2);
    const actorImage = `${live.baseURL}/Items/person:UDQgQWN0b3I/Images/Primary?maxWidth=200`;
    expect((await page.request.get(actorImage)).status()).toBe(200);
    const trailer = page.locator('#item-trailer img'); const first = gallery.getByRole('img', { name: '剧照 1' });
    expect(new URL((await trailer.getAttribute('src'))!, live.baseURL).pathname).toBe(new URL((await first.getAttribute('src'))!, live.baseURL).pathname);
    const second = gallery.getByRole('button', { name: '查看剧照 2' });
    await expect(second.getByRole('img')).toHaveAttribute('src', new RegExp(`/Items/${m.id}/Images/Backdrop/1\\?tag=`, 'u'));
    expect((await second.getByRole('img').getAttribute('src')) ?? '').not.toContain('maxWidth=');
    await second.click();
    const lightbox = page.getByRole('dialog', { name: /^剧照 /u });
    await expect(lightbox).toHaveAccessibleName('剧照 2 / 2');
    const still = lightbox.getByRole('img', { name: '剧照 2' });
    const stillURL = new URL((await still.getAttribute('src'))!, live.baseURL);
    expect(stillURL.pathname).toBe(`/Items/${m.id}/Images/Backdrop/1`);
    expect(stillURL.searchParams.get('tag')).toBeTruthy();
    expect(stillURL.searchParams.has('maxWidth')).toBe(false);
    await expect.poll(() => still.evaluate(image => (image as HTMLImageElement).naturalWidth)).toBe(960);
    await expect.poll(() => [...new Set(originalReads)].sort()).toEqual([0, 1].map(index => `/Items/${m.id}/Images/Backdrop/${index}`));
    await page.keyboard.press('ArrowRight'); await expect(lightbox).toHaveAccessibleName('剧照 1 / 2');
    await page.keyboard.press('ArrowLeft'); await expect(lightbox).toHaveAccessibleName('剧照 2 / 2');
    await page.keyboard.press('Escape'); await expect(lightbox).toBeHidden();
    await expect(page).toHaveURL(`${live.baseURL}/admin#/item/${m.id}?library_id=${live.library!.Id}`);
    await expect(second).toBeFocused();
    const timeline = page.locator('.react-detail-file-timeline');
    await page.locator('#plot-toggle').click(); await expect(page.locator('#plot-toggle')).toHaveAttribute('aria-expanded', 'true');
    await page.locator('.react-detail-file-timeline summary').click(); await expect(timeline).toHaveAttribute('open', '');
    await page.locator('#detail-reread').scrollIntoViewIfNeeded(); const y = await page.evaluate(() => scrollY);
    await page.locator('#detail-reread').click(); await expect(page.locator('#toasts')).toContainText('状态已更新'); await expect(page.locator('#detail-reread')).toBeEnabled();
    await expect(page.locator('#plot-toggle')).toHaveAttribute('aria-expanded', 'true'); await expect(timeline).toHaveAttribute('open', '');
    await expect.poll(() => page.evaluate(expected => Math.abs(scrollY - expected), y)).toBeLessThan(3);
    let fail = true; await page.route(`**/api/admin/items/${m.id}/detail`, route => { if (fail) { fail = false; return route.fulfill({ status: 503, json: { error: 'P4 injected refresh failure' } }); } return route.continue(); });
    await page.locator('#detail-reread').click(); await expect(page.locator('#toasts')).toContainText('P4 injected refresh failure');
    await expect(page.locator('.react-item-title-row h1')).toHaveText(m.Title); await expect(page.locator('#plot-toggle')).toHaveAttribute('aria-expanded', 'true'); await expect(page.locator('#detail-reread')).toBeEnabled();
    await expect(timeline).toHaveAttribute('open', '');
    await page.locator('#detail-reread').click();
    await expect(page.locator('#detail-reread')).toBeEnabled();
    await expect(recommendations.first()).toBeVisible();
    await expect(recommendations.first()).toHaveAttribute('data-similar', recommended!);
    expect(similarReads).toHaveLength(1);
    await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    // 遮罩路径类名在 React 版是 .react-detail-meta-row dd（旧模板是 .detail-path / .item-details dd）。
    await page.screenshot({ path: info.outputPath('react-detail-full.png'), fullPage: true, animations: 'disabled', style: '.react-detail-meta-row dd, .react-detail-path-row p { color: transparent !important; text-shadow: none !important; }' });
    await page.locator('#item-trailer').click(); await expect(page.locator('#player-overlay')).toBeVisible(); await expect(page.locator('#player-title')).toContainText('预告片'); await expect(page.locator('#player-stage video')).toBeVisible();
    await page.keyboard.press('Escape'); await expect(page.locator('#player-overlay')).toHaveCount(0); await expect(page.locator('#item-trailer')).toBeFocused(); await expect(page).toHaveURL(new RegExp(`/item/${m.id}`));
  } finally { await writeFile(nfo, original); await rm(extra, { force: true }); await live.request(`/api/admin/items/${m.id}/reread`, { method: 'POST' }); }
});

test('entity chips preserve library, clear all entities, scrape filters toggle and recommendations navigate through history', async ({ page, live }) => {
  const m = await movie(live); await login(page, live, `/item/${m.id}?library_id=${live.library!.Id}&search=ignored`);
  // 详情页标签是 .react-item-tags button（React 版没有 .tag-chip[data-entity-value] 的样式类），点击仍然走 browseEntity('tag', ...)。
  await page.locator('.react-item-tags button', { hasText: 'Rare series' }).click();
  await expect(page).toHaveURL(/#\/items\?tag=Rare\+series&library_id=/);
  // 「Rare series」标签在 10 部夹具影片上（seed-media.mjs 的 rare 列表）。
  await expect(page.locator('#entity-clear')).toBeVisible(); await expect(page.locator('.wall-card')).toHaveCount(10); await expect(page.locator('.react-console-heading h1')).toHaveText('影视库');
  await page.locator('#entity-clear').click(); await expect(page).not.toHaveURL(/[?&](tag|search)=/); await expect(page.locator('.wall-card')).toHaveCount(100);
  // 刮削状态在折叠面板里，先展开再点，否则按钮不可见。
  await page.locator('.wall-filter-toggle').click();
  await expect(page.locator('[data-scrape=failed]')).toBeVisible();
  await page.locator('[data-scrape=failed]').click(); await expect(page).toHaveURL(/scrape=failed/);
  await page.locator('[data-scrape=failed]').click(); await expect(page).not.toHaveURL(/scrape=/);
  await page.goto(`${live.baseURL}/admin#/item/${m.id}`); await expect(page.locator('#item-similar .react-detail-similar').first()).toBeVisible();
  const recommendation = page.locator('#item-similar .react-detail-similar').first(); const id = await recommendation.getAttribute('data-similar'); await recommendation.click(); await expect(page).toHaveURL(new RegExp(`/item/${id}$`));
  await page.locator('#item-back').click(); await expect(page).toHaveURL(new RegExp(`/item/${m.id}$`));
});

test('quick play preserves the wall route; probe writes NFO; desktop deletion removes only the selected fixture', async ({ page, live }, info) => {
  const m = await movie(live, 'ABF-307');
  const directory = path.join(live.root, 'media', 'L307');
  const source = path.join(directory, 'ABF-307.strm');
  const nfo = path.join(directory, 'ABF-307.nfo');
  const neighbor = path.join(live.root, 'media', 'L306', 'ABF-306.strm');
  expect(path.resolve(m.source_path)).toBe(source);
  const [originalSource, originalNfo, originalNeighbor] = await Promise.all([readFile(source, 'utf8'), readFile(nfo), readFile(neighbor)]);
  expect(originalSource.trim()).toBe(`${live.mediaURL}/sample.mp4`);
  const wallURL = `${live.baseURL}/admin#/items?search=ABF-307`;
  const detailURL = `${live.baseURL}/admin#/item/${m.id}?search=ABF-307`;
  try {
    await login(page, live, '/items?search=ABF-307');
    const card = page.locator('.wall-card');
    await expect(card).toHaveCount(1);
    await expect(page.getByRole('main')).toHaveCSS('opacity', '1');
    const mobile = info.project.name === 'mobile';
    if (!mobile) {
      await card.focus();
      await expect(card.locator('.wall-actions')).toHaveCSS('opacity', '1');
      const bounds = await card.boundingBox();
      await card.hover();
      expect(await card.boundingBox()).toEqual(bounds);
    }

    const quickPlay = card.locator('[data-quickplay]');
    await expect(quickPlay).toHaveCSS('pointer-events', 'auto');
    await quickPlay.click();
    await expect(page.locator('#player-stage video')).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(page.locator('#player-overlay')).toBeHidden();
    await expect(quickPlay).toBeFocused();
    await expect(page).toHaveURL(wallURL);

    if (mobile) {
      // Narrow layouts put reread and probe in the detail view.
      await expect(card.locator('.wall-actions')).toBeHidden();
      await card.locator('.wall-meta').tap();
      await expect(page).toHaveURL(detailURL);
      await page.locator('#detail-reread').click();
    } else {
      await card.locator('[data-reread]').press('Enter');
    }
    await expect(page.locator('#toasts')).toContainText('状态已更新');
    await expect(page).toHaveURL(mobile ? detailURL : wallURL);
    await (mobile ? page.locator('#detail-probe') : card.locator('[data-probe]')).click();
    await expect(page.locator('#toasts')).toContainText('已写入 NFO');
    expect(await readFile(nfo, 'utf8')).toContain('<streamdetails>');
    await expect(page).toHaveURL(mobile ? detailURL : wallURL);

    if (mobile) {
      await page.locator('#item-back').click();
      await expect(page).toHaveURL(wallURL);
      await expect(card).toBeFocused();
      return;
    }
    await page.screenshot({ path: info.outputPath('react-card-focus.png'), animations: 'disabled' });
    const remove = card.locator('[data-delete]');
    const deletePath = `/api/admin/items/${m.id}`;
    const deleteRequests: string[] = [];
    page.on('request', request => {
      if (request.method() === 'DELETE') deleteRequests.push(new URL(request.url()).pathname);
    });
    page.once('dialog', dialog => dialog.dismiss());
    await remove.click();
    await expect(card).toHaveCount(1);
    expect(deleteRequests).toEqual([]);
    expect(await readFile(source, 'utf8')).toBe(originalSource);

    const deleted = page.waitForResponse(response => response.request().method() === 'DELETE' && new URL(response.url()).pathname === deletePath);
    let confirmation = '';
    page.once('dialog', async dialog => {
      confirmation = dialog.message();
      if (confirmation.includes('将删除本地文件')) await dialog.accept();
      else await dialog.dismiss();
    });
    await remove.click();
    expect(confirmation).toContain('将删除本地文件');
    expect((await deleted).status()).toBe(204);
    expect(deleteRequests).toEqual([deletePath]);
    await expect(card).toHaveCount(0);
    await expect(page.locator('.react-wall-empty')).toContainText('没有符合条件的影片');
    await expect(readFile(source)).rejects.toMatchObject({ code: 'ENOENT' });
    await expect(readFile(nfo)).rejects.toMatchObject({ code: 'ENOENT' });
    expect(await readFile(neighbor)).toEqual(originalNeighbor);
  } finally {
    await mkdir(directory, { recursive: true });
    await Promise.all([writeFile(source, originalSource), writeFile(nfo, originalNfo)]);
    await live.request('/api/admin/scan', { method: 'POST' });
  }
});

test('real Artplayer plays, closes and traps focus; one failed direct request falls back to muted proxy', async ({ page, live }, info) => {
  const m = await movie(live, 'ABF-299'); await login(page, live, `/item/${m.id}`);
  const requests: string[] = []; page.on('request', r => { if (r.url().includes(`/Videos/${m.id}/`)) requests.push(new URL(r.url()).pathname); });
  await page.route(`**/Videos/${m.id}/stream`, route => route.abort('failed'));
  // Record the event before opening because the sample ends within 500 ms.
  await page.evaluate(() => {
    document.addEventListener('playing', event => {
      const video = event.target;
      if (video instanceof HTMLVideoElement && video.muted && video.currentSrc.endsWith('/proxy')) {
        video.dataset.mutedProxyPlayed = 'true';
      }
    }, { capture: true });
  });
  await page.locator('#detail-play').click(); await expect(page.locator('#player-overlay')).toBeVisible(); await expect(page.locator('#player-stage video')).toBeVisible();
  await expect(page.locator('#player-stage video')).toHaveAttribute('data-muted-proxy-played', 'true');
  expect(requests.filter(p => p.endsWith('/stream')).length).toBe(1); expect(requests.filter(p => p.endsWith('/proxy')).length).toBe(1);
  await page.locator('#player-close').focus(); await page.keyboard.press('Shift+Tab'); expect(await page.evaluate(() => Boolean(document.activeElement?.closest('[role=dialog]')))).toBe(true);
  await page.screenshot({ path: info.outputPath('react-player-proxy.png'), animations: 'disabled' });
  await page.keyboard.press('Escape'); await expect(page.locator('#player-overlay')).toHaveCount(0); await expect(page.locator('#detail-play')).toBeFocused(); await expect(page).toHaveURL(new RegExp(`/item/${m.id}$`));
  await page.unroute(`**/Videos/${m.id}/stream`); await page.locator('#detail-play').click(); await expect(page.locator('#player-stage video')).toBeVisible();
  await expect.poll(() => page.locator('#player-stage video').evaluate((el: HTMLVideoElement) => el.readyState >= 2)).toBe(true);
  await page.locator('#player-close').click(); await expect(page.locator('#player-stage video')).toHaveCount(0); expect(await page.evaluate(() => document.body.classList.contains('player-open'))).toBe(false);
});

test('broken artwork becomes a placeholder, similar timeout does not block detail, and double player failure reports once', async ({ page, live }) => {
  const m = await movie(live); let release!: () => void; let started!: () => void; const pending = new Promise<void>(r => { started = r; });
  await page.route(`**/Items/${m.id}/Similar?*`, async route => { started(); await new Promise<void>(r => { release = r; }); await route.continue().catch(() => {}); });
  await page.route('**/Items/*/Images/**', route => route.fulfill({ status: 404, body: '' }));
  await login(page, live, `/item/${m.id}`); await pending; await expect(page.locator('.react-item-title-row h1')).toBeVisible();
  // 海报 / backdrop 加载失败后 DetailImage 退化为 .react-detail-image-placeholder（旧模板是 .item-hero-poster.image-placeholder）。
  await expect(page.locator('.react-item-poster.react-detail-image-placeholder')).toBeVisible();
  await expect(page.locator('.react-item-hero-image .react-detail-image-placeholder')).toBeVisible();
  await page.waitForTimeout(5200); await expect(page.locator('#item-similar')).toBeHidden(); release(); await page.unroute(`**/Items/${m.id}/Similar?*`);
  const attempts: string[] = [];
  for (const source of ['stream', 'proxy']) {
    await page.route(`**/Videos/${m.id}/${source}`, route => { attempts.push(source); return route.abort('failed'); });
  }
  await page.locator('#detail-play').click();
  await expect.poll(() => attempts).toEqual(['stream', 'proxy']);
  await expect(page.locator('#toasts .toast.error')).toHaveCount(1);
  await expect(page.locator('#player-overlay')).toBeVisible();
  await page.locator('#player-close').click(); await openConsolePage(page, 'items'); await expect(page.locator('#player-stage video')).toHaveCount(0);
});
