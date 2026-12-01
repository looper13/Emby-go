import path from 'node:path';
import { mkdir, readFile, stat } from 'node:fs/promises';
import type { Page } from '@playwright/test';
import { test, expect, consolePageLink, openConsolePage } from './fixtures';
async function login(page: Page, live: { baseURL: string; credentials: { username: string; password: string } }) {
  await page.goto(`${live.baseURL}/admin#/overview`);
  await page.locator('#auth-user').fill(live.credentials.username); await page.locator('#auth-pw').fill(live.credentials.password);
  await page.locator('#auth-form button[type=submit]').click(); await expect(page.locator('#reindex')).toBeVisible();
}
const shellScan = (page: Page) => page.getByRole('banner').getByRole('button', { name: /^(开始扫描|扫描中…)$/ });

async function navigate(page: Page, name: string) {
  await openConsolePage(page, name);
  await expect(page).toHaveURL(new RegExp(`#/${name}$`));
}

test('management pages preserve layout, navigation, settings read-only and history refresh', async ({ page, live }, info) => {
  const errors: string[] = []; page.on('pageerror', e => errors.push(e.message));
  await login(page, live);
  for (const name of ['overview', 'libraries', 'manual', 'settings', 'apikeys', 'tasks', 'probe']) {
    await navigate(page, name); await expect(page.locator('.react-page-panel').first()).toHaveCSS('opacity', '1');
    await expect(consolePageLink(page, name)).toHaveAttribute('aria-current', 'page');
    await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    if (name === 'settings') {
      const runtime = page.locator('section.react-page-panel').filter({ has: page.getByRole('heading', { name: '当前运行状态' }) });
      await expect(runtime.getByRole('row', { name: /Redis 状态/ })).toContainText('在线');
      await expect(runtime.locator('input, form')).toHaveCount(0);
    }
    if (name === 'tasks') { await expect(page.locator('#content')).toContainText('增量扫描媒体库'); await page.locator('[aria-label="刷新任务"]').click(); await expect(page.locator('#content')).toContainText('成功'); }
    await page.screenshot({ path: info.outputPath(`react-${name}.png`), fullPage: true, animations: 'disabled',
      mask: [page.locator('input, textarea, [data-private-path], [data-secret], [data-lib-path]')], maskColor: '#262b31' });
  }
  expect(errors).toEqual([]);
});
test('library create survives navigation; cancellation and deletion only remove the index', async ({ page, live }) => {
  const directory = path.join(live.root, `extra-${test.info().project.name}`); await mkdir(directory);
  await login(page, live); await navigate(page, 'libraries');
  let release!: () => void; let started!: () => void; const submitted = new Promise<void>(r => { started = r; });
  await page.route('**/api/admin/libraries', async route => {
    if (route.request().method() !== 'POST') return route.continue();
    started(); await new Promise<void>(r => { release = r; }); await route.continue();
  });
  // React 版的「添加媒体库」表单默认收起，先展开再填。
  await page.getByRole('button', { name: '添加媒体库' }).click();
  await page.locator('#lib-name').fill('P3 新媒体库'); await page.locator('#lib-path').fill(directory);
  await page.locator('#library-form button[data-submit-library]').click(); await submitted; await navigate(page, 'settings');
  release(); await expect(page.locator('#toasts')).toContainText('已添加媒体库'); await page.unroute('**/api/admin/libraries');
  await navigate(page, 'libraries');
  const library = page.locator('[data-lib-card], [data-lib-row]').filter({ hasText: 'P3 新媒体库' });
  await expect(library).toBeVisible();
  const remove = library.getByRole('button', { name: '删除 P3 新媒体库', exact: true });
  page.once('dialog', dialog => dialog.dismiss()); await remove.click(); await expect(library).toBeVisible();
  page.once('dialog', async dialog => { expect(dialog.message()).toBe('删除媒体库「P3 新媒体库」及其影片索引？不会删除磁盘文件，但会清除该库的播放进度和收藏。'); await dialog.accept(); });
  await remove.click(); await expect(library).toHaveCount(0); expect((await stat(directory)).isDirectory()).toBe(true);
});
test('API key create, clipboard failure, client access and revocation use real endpoints', async ({ page, request, live }) => {
  await login(page, live); await navigate(page, 'apikeys');
  await page.getByRole('textbox', { name: '名称', exact: true }).fill('P3 测试客户端');
  const created = page.waitForResponse(r => r.url().endsWith('/api/admin/apikeys') && r.request().method() === 'POST');
  await page.getByRole('button', { name: '创建密钥', exact: true }).click();
  const response = await created; const key = (await response.json()).key; live.addSecret(key);
  expect(response.ok()).toBe(true);
  const row = page.getByRole('row').filter({ hasText: 'P3 测试客户端' }); await expect(row).toBeVisible();
  const access = await request.get(`${live.baseURL}/Users/Me`, { headers: { 'X-Emby-Token': key } }); expect(access.status()).toBe(200);
  await page.evaluate(() => Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: () => Promise.reject(new Error('denied')) } }));
  await row.getByRole('button', { name: '复制 P3 测试客户端', exact: true }).click(); await expect(page.locator('#toasts')).toContainText('复制失败，请手动选择');
  const remove = row.getByRole('button', { name: '删除 P3 测试客户端', exact: true });
  page.once('dialog', dialog => dialog.dismiss()); await remove.click(); await expect(row).toBeVisible();
  page.once('dialog', async dialog => { expect(dialog.message()).toBe('删除该 API 密钥？使用它的客户端将立即失效。'); await dialog.accept(); });
  await remove.click(); await expect(row).toHaveCount(0);
  expect((await request.get(`${live.baseURL}/Users/Me`, { headers: { 'X-Emby-Token': key } })).status()).toBe(401);
});
test('manual failure preserves draft; success writes strm/NFO and enters the media wall', async ({ page, live }) => {
  await login(page, live); await navigate(page, 'manual');
  const outside = path.join(live.root, 'p3-manual-outside'); await mkdir(outside);
  const first = path.join(live.root, 'p3-manual-root-1'); await mkdir(first);
  const second = path.join(live.root, 'p3-manual-root-2'); await mkdir(second);
  const library = await live.request('/api/admin/libraries', {
    method: 'POST', body: { Name: 'P3 补录媒体库', Paths: [first, second], Type: 'movies' },
  });
  const source = path.join(second, 'P3-001.strm');
  const outsideSource = path.join(outside, 'P3-001.strm');
  const endpoint = '/api/admin/items/manual';
  try {
    await page.locator('#m-title').fill('P3 手动补录影片'); await page.locator('#m-path').fill(outsideSource);
    await page.locator('#m-url').fill(`${live.mediaURL}/sample.mp4`); await page.locator('#m-year').fill('2024');
    await page.getByRole('textbox', { name: '类型（逗号分隔）', exact: true }).fill('剧情，测试');
    await page.getByRole('textbox', { name: '标签（逗号分隔）', exact: true }).fill('P3, test');
    await page.getByRole('textbox', { name: '制作商', exact: true }).fill('Studio');
    const failed = page.waitForResponse(r => new URL(r.url()).pathname === endpoint && r.request().method() === 'POST');
    await page.locator('#manual-submit').click();
    expect((await failed).status()).toBe(400);
    await expect(page.getByRole('main').getByRole('alert')).toContainText('补录路径必须位于启用的目录媒体库内');
    await expect(page.locator('#manual-submit')).toBeEnabled();
    await expect(page.locator('#m-title')).toHaveValue('P3 手动补录影片');
    await expect(page.locator('#m-path')).toHaveValue(outsideSource);
    await expect(stat(outsideSource)).rejects.toMatchObject({ code: 'ENOENT' });
    await expect(stat(path.join(outside, 'P3-001.nfo'))).rejects.toMatchObject({ code: 'ENOENT' });

    await page.locator('#m-path').fill(source);
    const saved = page.waitForResponse(r => new URL(r.url()).pathname === endpoint && r.request().method() === 'POST');
    await page.locator('#manual-submit').click();
    const response = await saved;
    expect(response.status()).toBe(200);
    await expect(page.locator('#m-title')).toHaveValue('');
    expect(await readFile(source, 'utf8')).toBe(`${live.mediaURL}/sample.mp4\n`);
    const nfo = await readFile(path.join(second, 'P3-001.nfo'), 'utf8');
    for (const value of ['<year>2024</year>', '<genre>剧情</genre>', '<genre>测试</genre>', '<tag>P3</tag>', '<studio>Studio</studio>']) expect(nfo).toContain(value);
    const { id } = await response.json();
    const detail = await live.request(`/api/admin/items/${id}/detail`);
    expect(detail.movie.library_id).toBe(library.Id);
    expect(detail.library_name).toBe(library.Name);
    expect(detail.movie.source_path).toBe(source);
    await navigate(page, 'items'); await page.locator('#item-search').fill('P3 手动补录影片'); await expect(page.locator('.wall-card')).toHaveCount(1);
    await expect(page.locator('.wall-card .wall-meta > strong')).toHaveText('P3 手动补录影片');
  } finally {
    await live.request(`/api/admin/libraries/${library.Id}`, { method: 'DELETE', expected: 204 });
  }
});
test('unknown protocol requests appear in probe and 204 clears the records', async ({ page, request, live }) => {
  await login(page, live); await request.get(`${live.baseURL}/P3UnknownClientEndpoint`);
  await navigate(page, 'probe'); await expect(page.locator('#content')).toContainText('/P3UnknownClientEndpoint');
  const cleared = page.waitForResponse(r => r.url().endsWith('/api/admin/probe') && r.request().method() === 'DELETE');
  page.once('dialog', dialog => dialog.accept());
  await page.getByRole('button', { name: '清空记录', exact: true }).click();
  expect((await cleared).status()).toBe(204);
  await expect(page.getByRole('main').getByRole('status')).toHaveText('暂无 探针记录');
});
test('a scan request stays alive across navigation, locks all scan buttons and refreshes current task history', async ({ page, live }) => {
  await login(page, live); let started!: () => void; let release!: () => void;
  const submitted = new Promise<void>(r => { started = r; });
  await page.route('**/api/admin/scan', async route => { started(); await new Promise<void>(r => { release = r; }); await route.continue(); });
  await shellScan(page).click(); await submitted;
  await expect(page.locator('#reindex')).toBeDisabled();
  await navigate(page, 'tasks');
  await expect(shellScan(page)).toBeDisabled(); await expect(page.locator('#task-scan')).toBeDisabled();
  const prior = (await live.request('/api/admin/tasks')).items.length;
  release(); await expect(page.locator('#toasts')).toContainText('增量扫描完成');
  await expect(shellScan(page)).toBeEnabled(); await expect(page.locator('#task-scan')).toBeEnabled();
  await expect.poll(() => page.locator('#content tbody tr').count()).toBe(prior + 1); await expect(page).toHaveURL(/#\/tasks$/);
  await page.unroute('**/api/admin/scan');
  await navigate(page, 'overview'); await page.locator('#reindex').click(); await expect(page.locator('#toasts')).toContainText('重建完成');
  await navigate(page, 'tasks'); await expect(page.locator('#content')).toContainText('全量重建索引');
  let wallStarted!: () => void; let wallRelease!: () => void;
  const wallSubmitted = new Promise<void>(r => { wallStarted = r; });
  await page.route('**/api/admin/scan', async route => { wallStarted(); await new Promise<void>(r => { wallRelease = r; }); await route.continue(); });
  await shellScan(page).click(); await wallSubmitted; await navigate(page, 'items');
  await page.getByRole('button', { name: /^筛选/ }).click();
  await page.locator('#wall-filter-panel [data-status=success]').click(); await expect(page.locator('.wall-card')).toHaveCount(100);
  await page.locator('.wall-card').nth(99).scrollIntoViewIfNeeded(); await expect(page.locator('.wall-card')).toHaveCount(200);
  await page.locator('.wall-card').nth(199).scrollIntoViewIfNeeded(); await expect(page.locator('.wall-card')).toHaveCount(300);
  const card = page.locator('.wall-card').nth(249); await card.scrollIntoViewIfNeeded(); await card.focus();
  const id = await card.getAttribute('data-play'); const position = await page.evaluate(() => scrollY);
  const refresh = page.waitForResponse(response => {
    const url = new URL(response.url());
    return url.pathname === '/api/admin/items' && url.searchParams.get('status') === 'success';
  });
  wallRelease();
  const refreshed = await refresh;
  expect(refreshed.ok()).toBe(true);
  const refreshedQuery = new URL(refreshed.url()).searchParams;
  expect(refreshedQuery.get('limit')).toBe('300'); expect(refreshedQuery.get('offset')).toBe('0');
  expect((await refreshed.json()).items).toHaveLength(300);
  await expect(page.locator('.wall-card')).toHaveCount(300);
  await expect.poll(() => page.evaluate(() => (document.activeElement as HTMLElement)?.dataset.play)).toBe(id);
  await expect.poll(() => page.evaluate(y => Math.abs(scrollY - y), position)).toBeLessThan(3);
  await page.unroute('**/api/admin/scan'); await card.press('Enter'); await expect(page.locator('.react-item-title-row h1')).toBeVisible();
  let detailReads = 0; page.on('request', r => { if (new URL(r.url()).pathname === `/api/admin/items/${id}/detail`) detailReads++; });
  await shellScan(page).click(); await expect.poll(() => detailReads).toBe(1); await expect(page.locator('.react-item-title-row h1')).toBeVisible();
});
