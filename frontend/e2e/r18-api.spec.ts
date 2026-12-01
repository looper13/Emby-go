import type { BrowserContext, Page } from '@playwright/test';
import { execFile } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { test, expect } from './fixtures';
import type { R18LocalSource } from '../src/api/r18';

const libraryId = 9001;
const videoId = 'WyJmaXh0dXJlMDAxIiwiamF2ZGIiXQ';
const number = 'TEST-001';
const imageBase = `/api/r18/libraries/${libraryId}/videos/${videoId}/images/`;
const magnetHash = 'a'.repeat(40);
const magnet = `magnet:?xt=urn:btih:${magnetHash}`;
const apiAddress = 'https://avdb.fixture.invalid';
const poster = '<svg xmlns="http://www.w3.org/2000/svg" width="600" height="900" viewBox="0 0 600 900"><rect width="600" height="900" fill="#183e4a"/><rect x="60" y="120" width="480" height="660" rx="24" fill="#cfb87c"/></svg>';
const videosPath = `/api/r18/libraries/${libraryId}/videos`;
const tagsPath = `/api/r18/libraries/${libraryId}/tags`;
const connectionPath = `/api/admin/r18/libraries/${libraryId}`;
const detailPath = `${videosPath}/${videoId}`;
const previewPath = `${detailPath}/preview.m3u8`;
const previewSegmentPath = `${detailPath}/preview/e2e-session/segment-0`;
const samplePath = fileURLToPath(new URL('../../internal/server/testdata/probe-sample.mp4', import.meta.url));
const video = {
  id: videoId, content_id: 'fixture001', service_code: 'javdb', number,
  title: 'JavDB 在线测试影片', original_title: '在线资源隔离夹具', release_date: '2026-01-02',
  cover_url: imageBase + 'poster', images: [0, 1, 2].map(index => imageBase + index),
  duration: 120, score: 8.6, magnets_count: 13, has_local: false,
  tags: ['隔离剧情', '高清样本', '测试标签'], has_preview: true, preview_url: previewPath,
};
const localSources: R18LocalSource[] = [
  { id: 'strm-70001', item_id: '70001', name: '本地高清测试版本.strm', library_name: '隔离本地资料库', container: 'mp4' },
  { id: 'strm-70002', item_id: '70002', name: '本地第二测试版本.strm', library_name: '另一隔离资料库', container: 'mp4' },
];
const tagCatalog = {
  categories: [
    { id: 'main', name: '基础条件', type: '0', tags: [
      { id: 'p', name: '可预览', type: '0' }, { id: 'm', name: '有磁链', type: '0' },
      { id: 'c', name: '中文字幕', type: '0' }, { id: 's', name: '单体影片', type: '0' },
      { id: 'i', name: '高清图', type: '0' }, { id: 'v', name: '可播放', type: '0' },
    ] },
    { id: 'year', name: '年份', type: '0', tags: [{ id: '2024', name: '2024', type: '0' }] },
    { id: 'month', name: '月份', type: '0', tags: [{ id: '12', name: '十二月', type: '0' }] },
    { id: 'duration', name: '时长', type: '0', tags: [{ id: '45-90', name: '45 到 90 分钟', type: '0' }] },
    { id: 'fixture-category-0', name: '测试题材', type: '0', tags: [
      { id: '23', name: '隔离剧情', type: '0' }, { id: '1', name: '高清样本', type: '0' },
      { id: '2', name: '测试类别二', type: '0' }, { id: '3', name: '测试类别三', type: '0' },
      { id: '4', name: '测试类别四', type: '0' }, { id: '5', name: '测试类别五', type: '0' },
    ] },
    { id: 'fixture-category-1', name: '另一测试分类', type: '1', tags: [
      { id: 'a-1', name: '另一隔离标签', type: '1' },
    ] },
  ],
};
type CatalogQuery = Record<string, string>;
type LoginEnvironment = { baseURL: string; credentials: { username: string; password: string } };
type JavDBMockOptions = { imageFailures?: number; singleItem?: boolean; noPreview?: boolean; noTags?: boolean; previewSegment?: string };

async function preparePreviewSample(output: string) {
  // 从仓库样本生成本次独立报告中的 TS 片段；不依赖外站，也不改写或清理已有样本。
  await promisify(execFile)(process.env.EMBY_E2E_FFMPEG || 'ffmpeg', [
    '-nostdin', '-v', 'error', '-stream_loop', '11', '-i', samplePath,
    '-t', '6', '-map', '0', '-c', 'copy', '-bsf:v', 'h264_mp4toannexb',
    '-f', 'mpegts', output,
  ], { windowsHide: true, timeout: 20_000 });
  return output;
}

async function assertNoHorizontalOverflow(page: Page) {
  await expect.poll(() => page.evaluate(() => ({
    document: document.documentElement.scrollWidth <= innerWidth,
    body: document.body.scrollWidth <= innerWidth,
  }))).toEqual({ document: true, body: true });
}

async function observePreviewPlayback(page: Page) {
  await page.evaluate(() => {
    document.addEventListener('timeupdate', event => {
      if (event.target instanceof HTMLVideoElement && event.target.closest('#player-stage') && event.target.currentTime > 0) {
        event.target.dataset.previewAdvanced = 'true';
      }
    }, true);
  });
}

async function mockJavDB(context: BrowserContext, page: Page, baseURL: string, sources: R18LocalSource[] = [], options: JavDBMockOptions = {}) {
  const errors: string[] = [];
  const queries: CatalogQuery[] = [];
  const saved: Record<string, unknown>[] = [];
  const unexpectedRequests: string[] = [];
  const externalRequests: string[] = [];
  const offlineRequests: string[] = [], localRequests: string[] = [], mediaRequests: string[] = [];
  const imageRequests: string[] = [];
  const previewRequests: string[] = [], playbackRequests: string[] = [];
  const tagQueries: CatalogQuery[] = [];
  const currentVideo = {
    ...video, has_local: sources.length > 0,
    tags: options.noTags ? [] : video.tags,
    has_preview: !options.noPreview, preview_url: options.noPreview ? '' : previewPath,
  };
  const catalogDetails = new Map([[videoId, currentVideo]]);
  page.on('pageerror', error => errors.push(error.message));
  page.on('request', request => {
    const url = new URL(request.url());
    if (url.origin !== baseURL) externalRequests.push('出现非隔离服务请求');
    // 请求监听独立于 mock 分支，错误的正片调用即使返回失败也不能漏检。
    if (/^\/Items\/[^/]+\/PlaybackInfo$/u.test(url.pathname) || url.pathname.startsWith('/Videos/') ||
      url.pathname.startsWith('/Sessions/Playing') || /^\/Users\/[^/]+\/PlayedItems(?:\/|$)/u.test(url.pathname)) {
      playbackRequests.push(`${request.method()} ${url.pathname}`);
    }
  });
  let library = { Id: libraryId, Name: 'JavDB 在线测试资料库', Path: '', SourceType: 'avdb_javdb', Revision: 7, Type: 'movies' };

  // 只模拟隔离服务器的浏览器请求，不访问 AVdb、JavDB 或真实 115 服务。
  await context.route(`${baseURL}/api/**`, async route => {
    const request = route.request();
    const url = new URL(request.url());
    if (url.pathname === previewPath || url.pathname === previewSegmentPath) {
      previewRequests.push(url.pathname + url.search);
      if (options.noPreview || !options.previewSegment || request.method() !== 'GET' || url.search) {
        unexpectedRequests.push('预览请求不符合隔离夹具契约');
        await route.fulfill({ status: 404 });
      } else if (url.pathname === previewPath) {
        const manifest = ['#EXTM3U', '#EXT-X-VERSION:3', '#EXT-X-TARGETDURATION:6', '#EXT-X-MEDIA-SEQUENCE:0',
          '#EXT-X-PLAYLIST-TYPE:VOD', '#EXTINF:6.000,', previewSegmentPath, '#EXT-X-ENDLIST', ''].join('\n');
        await route.fulfill({ contentType: 'application/vnd.apple.mpegurl', body: manifest, headers: { 'Cache-Control': 'no-store' } });
      } else await route.fulfill({ path: options.previewSegment, contentType: 'video/mp2t', headers: { 'Cache-Control': 'no-store' } });
    } else if (url.pathname.startsWith(imageBase)) {
      imageRequests.push(url.pathname + url.search);
      // 单卡片夹具让同 URL 的失败次数可精确验证，不依赖浏览器合并多个图片请求。
      if (url.pathname === imageBase + 'poster' && imageRequests.length <= (options.imageFailures || 0)) {
        await route.fulfill({ status: 503, contentType: 'text/plain', body: '隔离测试图片短暂不可用', headers: { 'Cache-Control': 'no-store' } });
      } else await route.fulfill({ contentType: 'image/svg+xml', body: poster, headers: { 'Cache-Control': 'no-store' } });
    } else if (url.pathname === '/api/admin/libraries' || url.pathname === '/api/r18/libraries') {
      await route.fulfill({ json: { items: [library], total: 1 } });
    } else if (url.pathname === tagsPath) {
      tagQueries.push(Object.fromEntries(url.searchParams));
      if (![null, 'all', '0', '1', '2', '3', '4'].includes(url.searchParams.get('type')) || request.method() !== 'GET') {
        unexpectedRequests.push('标签目录请求类型或方法不正确');
        await route.fulfill({ status: 400, json: { error: '隔离夹具拒绝标签请求' } });
      } else await route.fulfill({ json: tagCatalog });
    } else if (url.pathname === videosPath) {
      const query = Object.fromEntries(url.searchParams);
      queries.push(query);
      // 路由保留 page_size，但 HTTP 必须使用 limit，禁止夹具掩盖真实契约错误。
      if (url.searchParams.has('page_size') || !['24', '40', '50'].includes(query.limit || '')) {
        unexpectedRequests.push('列表请求缺少有效 limit，或错误发送 page_size');
        await route.fulfill({ status: 400, json: { error: '分页参数不正确' } });
        return;
      }
      const currentPage = Number(query.page), pageSize = Number(query.limit);
      const ranked = ['top250', 'ranking', 'playback', 'popular'].includes(query.mode || 'latest');
      if (ranked && (query.filter !== 'all' || ['sort', 'order', 'tag_ids', 'main_filter'].some(key => url.searchParams.has(key)))) {
        unexpectedRequests.push('榜单错误携带普通排序、分类或磁力过滤');
        await route.fulfill({ status: 400, json: { error: '榜单参数不正确' } });
        return;
      }
      const count = options.singleItem ? 1 : query.mode === 'top250' ? Math.max(0, Math.min(pageSize, 250 - (currentPage - 1) * pageSize)) : pageSize;
      const items = Array.from({ length: count }, (_, index) => {
        const item = index === 0 ? currentVideo : {
        ...currentVideo,
        id: Buffer.from(JSON.stringify([`fixture-${currentPage}-${index}`, 'javdb'])).toString('base64url'),
        content_id: `fixture-${currentPage}-${index}`,
        number: `TEST-${String(index + 1).padStart(3, '0')}`,
        title: `在线分页测试影片 ${currentPage}-${index + 1}`,
        };
        // An excluded watched movie can leave a gap in the upstream ranks.
        const rank = (currentPage - 1) * pageSize + index + 1 + (query.ignore_watched === 'true' ? 1 : 0);
        catalogDetails.set(item.id, item);
        return ranked ? { ...item, rank } : item;
      });
      await route.fulfill({ json: { items, page: currentPage, page_size: pageSize,
        has_more: query.mode === 'top250' ? currentPage * pageSize < 250 : currentPage < 9999, has_previous: currentPage > 1,
        ...(ranked && query.mode !== 'top250' ? { total: 96 } : {}) } });
    } else if (url.pathname.startsWith(`${videosPath}/`) && catalogDetails.has(url.pathname.slice(videosPath.length + 1))) {
      await route.fulfill({ json: { video: catalogDetails.get(url.pathname.slice(videosPath.length + 1)), library_name: library.Name, playable: sources.length > 0, local_sources: sources } });
    } else if (url.pathname === `${detailPath}/local-playback`) {
      const sourceId = url.searchParams.get('source_id') || '';
      localRequests.push(sourceId);
      const source = sources.find(value => value.id === sourceId);
      await route.fulfill({ status: source ? 200 : 404, json: source ? { source } : { error: '本地版本不可用' } });
    } else if (url.pathname === `${detailPath}/resources`) {
      await route.fulfill({ json: { items: [{ id: `btih-${magnetHash}`, title: 'JavDB 在线磁力测试版本', number, date: '2026-01-03', magnet, website: 'JavDB 在线', detail_url: '', size_bytes: 1073741824, size_mb: 0, tags: ['HD', '中文字幕'], origins: ['online', 'library'] }], has_more: false, next_offset: 1 } });
    } else if (url.pathname.startsWith(`${videosPath}/`) && url.pathname.endsWith('/resources') && catalogDetails.has(url.pathname.slice(videosPath.length + 1, -'/resources'.length))) {
      await route.fulfill({ json: { items: [], has_more: false, next_offset: 0 } });
    } else if (url.pathname === connectionPath && request.method() === 'GET') {
      await route.fulfill({ json: { library, connection: { base_url: apiAddress, has_api_key: true } } });
    } else if (url.pathname === connectionPath && request.method() === 'PUT') {
      saved.push(request.postDataJSON() as Record<string, unknown>);
      library = { ...library, Revision: library.Revision + 1 };
      await route.fulfill({ json: library });
    } else if (url.pathname.startsWith('/api/r18/') || url.pathname.startsWith('/api/admin/r18/')) {
      if (url.pathname.includes('/offline')) offlineRequests.push(`${request.method()} ${url.pathname}`);
      // React 版详情页会按 provider 读取网盘任务状态（播放面板的只读探测），
      // 只允许这条读接口，其它 r18 侧接口仍然必须为零。
      if (request.method() === 'GET' && /^\/api\/r18\/libraries\/\d+\/videos\/[^/]+\/offline(?:\/(?:115|guangya))?$/u.test(url.pathname)) {
        await route.fulfill({ json: { configured: false, tasks: [], sources: [] } });
        return;
      }
      unexpectedRequests.push(`${request.method()} ${url.pathname}`);
      await route.fulfill({ status: 404, json: { error: '隔离夹具不允许此请求' } });
    } else {
      await route.fallback();
    }
  });
  if (sources.length) {
    // 普通播放接口也限制在隔离服务内，视频使用仓库已有的小型样本，不能访问外站。
    await context.route(`${baseURL}/Items/**`, async route => {
      const pathname = new URL(route.request().url()).pathname;
      const source = sources.find(value => pathname === `/Items/${value.item_id}/PlaybackInfo`);
      if (!source) { unexpectedRequests.push(pathname); await route.fulfill({ status: 404 }); return; }
      await route.fulfill({ json: { MediaSources: [{ Id: `mediasource_${source.item_id}`, Container: source.container, MediaStreams: [{ Index: 0, Type: 'Video' }], DefaultAudioStreamIndex: -1, DefaultSubtitleStreamIndex: -1 }] } });
    });
    await context.route(`${baseURL}/Videos/**`, async route => {
      const pathname = new URL(route.request().url()).pathname;
      if (!sources.some(source => [`/Videos/${source.item_id}/stream`, `/Videos/${source.item_id}/proxy`].includes(pathname))) {
        unexpectedRequests.push(pathname); await route.fulfill({ status: 404 }); return;
      }
      mediaRequests.push(pathname);
      await route.fulfill({ path: samplePath, contentType: 'video/mp4' });
    });
    await context.route(`${baseURL}/Sessions/Playing/**`, route => route.fulfill({ status: 204 }));
    await context.route(`${baseURL}/Users/*/PlayedItems/**`, route => route.fulfill({ status: 204 }));
  }
  return { errors, queries, saved, unexpectedRequests, externalRequests, offlineRequests, localRequests, mediaRequests, imageRequests, previewRequests, playbackRequests, tagQueries };
}
type JavDBMock = Awaited<ReturnType<typeof mockJavDB>>;

const card = (page: Page) => page.locator('.react-r18-card');
const cardLink = (page: Page) => page.locator('.react-r18-card > a');
const cardArt = (page: Page) => card(page).locator('.react-r18-art');
const cardImage = (page: Page) => cardArt(page).locator('img');
const cardRank = (page: Page) => page.locator('.r18-rank');
const resultGrid = (page: Page) => page.locator('[data-r18-grid]');
const listMeta = (page: Page) => page.locator('.react-r18-results-head');
const facts = (page: Page) => page.locator('.r18-facts');
const detailCopy = (page: Page) => page.locator('.react-r18-detail-copy');
const thumbnails = (page: Page) => page.locator('.react-detail-artwork-grid button');

async function submitFilters(page: Page) {
  await page.locator('.react-r18-filters').getByRole('button', { name: '查询', exact: true }).click();
}
async function setYear(page: Page, value: string) {
  await page.locator('#r18-year').fill(value);
  await page.locator('#r18-year').press('Tab');
}
async function expectYear(page: Page, value: string) {
  await expect.poll(() => page.locator('#r18-year').inputValue()).toBe(value);
}
async function login(page: Page, live: LoginEnvironment, query = `library_id=${libraryId}`) {
  await page.goto(`${live.baseURL}/admin#/r18?${query}`);
  await expect(page.locator('#auth-form')).toBeVisible();
  // URL 在挂载时已被改写为 #/login?returnTo=…；不写入会话存储，避免后续 page.goto 绕过登录页。
  await expect(page).toHaveURL(/#\/login\?returnTo=/u);
  await page.locator('#auth-user').fill(live.credentials.username);
  await page.locator('#auth-pw').fill(live.credentials.password);
  await page.locator('#auth-form button[type=submit]').click();
  // 首次访问 #/r18 会先被跳转到登录页并携带 returnTo，登录成功后回到同一份筛选条件。
  await expect(page.locator('.react-r18-catalog')).toBeVisible();
}

async function expectCatalog(page: Page, mock: JavDBMock, query: CatalogQuery) {
  await expect.poll(() => mock.queries.at(-1)).toEqual(query);
  await expect(resultGrid(page)).toHaveAttribute('aria-busy', 'false');
  await expect(listMeta(page)).toContainText(`第 ${query.page} 页`);
  await expect(page.locator('#r18-list-total')).toHaveText(`${query.limit} 部`);
  await expect(card(page)).toHaveCount(Number(query.limit));
  await expect(page.locator('#r18-page-size')).toHaveValue(query.limit!);
  await expect.poll(() => page.locator('#r18-jump-page').inputValue()).toBe(query.page!);
  await expect(listMeta(page)).not.toContainText(/上游总数|源表|约\s*\d|共\s*\d+\s*条|估算/u);
}

async function expectRanking(page: Page, mock: JavDBMock, query: CatalogQuery, count = Number(query.limit), firstRank = (Number(query.page) - 1) * Number(query.limit) + 1) {
  await expect.poll(() => mock.queries.at(-1)).toEqual(query);
  await expect(resultGrid(page)).toHaveAttribute('aria-busy', 'false');
  await expect(card(page)).toHaveCount(count);
  await expect(page.locator('#r18-page-size')).toHaveValue(query.limit!);
  await expect.poll(() => page.locator('#r18-jump-page').inputValue()).toBe(query.page!);
  await expect(page.locator(`#r18-mode-${query.mode}`)).toHaveAttribute('aria-pressed', 'true');
  await expect(page.locator('#r18-list-page')).toHaveText(`第 ${query.page} 页`);
  await expect(cardRank(page)).toHaveCount(count);
  await expect(cardRank(page).first()).toHaveAttribute('data-rank', String(firstRank));
  for (const id of ['r18-filter', 'r18-sort', 'r18-order']) await expect(page.locator(`#${id}`)).toHaveCount(0);
}

async function jump(page: Page, mock: JavDBMock, query: CatalogQuery, target = '7') {
  // 分页器重新挂载时输入框会回到当前页，等它可编辑再填目标页码。
  await expect(page.locator('#r18-jump-page')).toBeEnabled();
  await page.locator('#r18-jump-page').fill(target);
  await page.getByRole('navigation', { name: 'AVdb 目录分页' }).getByRole('button', { name: '跳转', exact: true }).click();
  await expectCatalog(page, mock, { ...query, page: target });
}

async function openFirstCard(page: Page) {
  await cardLink(page).first().click();
  await expect(page).toHaveURL(/#\/r18\/\d+\/item\//u);
}

function expectSafeMock(mock: JavDBMock) {
  expect(mock.errors).toEqual([]);
  expect(mock.unexpectedRequests).toEqual([]);
  expect(mock.externalRequests).toEqual([]);
}

function expectPreviewIsolation(mock: JavDBMock) {
  expect(mock.offlineRequests).toEqual([]);
  expect(mock.localRequests).toEqual([]);
  expect(mock.mediaRequests).toEqual([]);
  expect(mock.playbackRequests).toEqual([]);
  expectSafeMock(mock);
}
// 预览不能连网盘：React 版只会以只读方式查询任务状态，必须停在同一字段上且不触发任何写入。
function expectNoCloudWrites(mock: JavDBMock) {
  for (const entry of mock.offlineRequests) expect(entry).toMatch(/^GET /u);
  expect(mock.saved).toEqual([]);
}

test('JavDB 页码、每页数量与分类筛选排序变动保持一致', async ({ page, context, live }, info) => {
  test.setTimeout(120_000);
  const mock = await mockJavDB(context, page, live.baseURL);
  let query: CatalogQuery = { type: 'all', filter: 'magnets', sort: 'release', order: 'desc', page: '1', limit: '24' };
  await login(page, live);
  await expectCatalog(page, mock, query);
  expect(page.viewportSize()?.width).toBe(info.project.name === 'mobile' ? 390 : 1280);
  const firstCard = card(page).first();
  await expect(firstCard).toContainText(number);
  await expect(firstCard).toContainText('120 分钟');
  await expect(firstCard).toContainText('8.6');
  await expect(firstCard).toContainText('13 条磁力');
  await expect(cardImage(page).first()).toBeVisible();
  await expect(page.locator('#r18-query-hint')).toContainText('发行日期');
  await assertNoHorizontalOverflow(page);

  const pager = page.getByRole('navigation', { name: 'AVdb 目录分页' });
  await expect(pager.getByRole('button', { name: '上一页', exact: true })).toBeDisabled();
  await pager.getByRole('button', { name: '下一页', exact: true }).click();
  await expectCatalog(page, mock, { ...query, page: '2' });
  await expect(pager.getByRole('button', { name: '上一页', exact: true })).toBeEnabled();
  await pager.getByRole('button', { name: '上一页', exact: true }).click();
  await expectCatalog(page, mock, query);
  await jump(page, mock, query);

  for (const limit of ['40', '50']) {
    await page.locator('#r18-page-size').selectOption(limit);
    query = { ...query, limit, page: '1' };
    await expectCatalog(page, mock, query);
    await assertNoHorizontalOverflow(page);
    await jump(page, mock, query);
  }

  // 最新影片的独立筛选立即请求；年份输入在失焦时应用。
  for (const [id, key, selected] of [
    ['r18-type', 'type', '1'], ['r18-filter', 'filter', 'subtitle'], ['r18-sort', 'sort', 'score'], ['r18-order', 'order', 'asc'],
  ]) {
    await page.locator(`#${id}`).selectOption(selected!);
    query = { ...query, [key!]: selected!, page: '1' };
    await expectCatalog(page, mock, query);
    await expect(page.locator(`#${id}`)).toHaveValue(selected!);
    await assertNoHorizontalOverflow(page);
    await jump(page, mock, query);
  }
  // 排序改成「最近更新」时与年份互斥，这里先确认两者不会互相覆盖。
  await page.locator('#r18-sort').selectOption('release');
  query = { ...query, sort: 'release', page: '1' };
  await expectCatalog(page, mock, query);
  await setYear(page, '2024');
  query = { ...query, year: '2024', page: '1' };
  await expectCatalog(page, mock, query);
  await expectYear(page, '2024');
  await assertNoHorizontalOverflow(page);
  await jump(page, mock, query);
  await page.evaluate(() => window.scrollTo(0, 0));
  await page.screenshot({ path: info.outputPath('javdb-catalog-filters.png'), animations: 'disabled' });
  expectSafeMock(mock);
});

test('JavDB 详情返回恢复页码筛选，关键词搜索仅按相关性查询', async ({ page, context, live }) => {
  test.setTimeout(120_000);
  const mock = await mockJavDB(context, page, live.baseURL);
  const query: CatalogQuery = { type: '2', filter: 'can_play', sort: 'watched_count', order: 'asc', year: '2023', page: '7', limit: '40' };
  const routeQuery = new URLSearchParams({ library_id: String(libraryId), ...query, page_size: query.limit! });
  routeQuery.delete('limit');
  await login(page, live, routeQuery.toString());
  await expectCatalog(page, mock, query);
  const catalogURL = page.url();
  const focusedCard = card(page).nth(23);
  const opener = focusedCard.getByRole('link');
  await opener.scrollIntoViewIfNeeded();
  await opener.focus();
  const scrollPosition = await page.evaluate(() => scrollY);
  expect(scrollPosition).toBeGreaterThan(0);
  await opener.press('Enter');
  await expect(detailCopy(page)).toContainText('在线分页测试影片 7-24');
  await expect(facts(page)).toContainText('120 分钟');
  await expect(facts(page)).toContainText('8.6');
  await expect(facts(page)).toContainText('13 个 · 实际版本见下方');
  await expect(page.locator('#detail-play')).toHaveCount(0);
  await assertNoHorizontalOverflow(page);
  await page.getByRole('button', { name: '返回 AVdb 目录', exact: true }).click();
  await expect(page).toHaveURL(catalogURL);
  await expectCatalog(page, mock, query);
  await expect(focusedCard).toBeFocused();
  await expect.poll(() => page.evaluate(y => Math.abs(scrollY - y), scrollPosition)).toBeLessThan(3);
  for (const [id, key] of [['r18-type', 'type'], ['r18-filter', 'filter'], ['r18-sort', 'sort'], ['r18-order', 'order']]) {
    await expect(page.locator(`#${id}`)).toHaveValue(query[key!]!);
  }
  await expectYear(page, query.year!);

  await page.locator('#r18-search').fill('  TEST online  ');
  await submitFilters(page);
  const searchQuery: CatalogQuery = { type: '2', filter: 'can_play', search: 'TEST online', page: '1', limit: '40' };
  await expectCatalog(page, mock, searchQuery);
  // 关键词搜索把模式收敛为「最新影片」，榜单周期与已看过滤整块卸载。
  await expect(page.locator('#r18-period')).toHaveCount(0);
  await expect(page.locator('#r18-sort')).toHaveValue('release');
  await expect(page.locator('#r18-query-hint')).toContainText('相关性');
  const searchParams = new URLSearchParams(new URL(page.url()).hash.split('?')[1]);
  for (const key of ['sort', 'order', 'year']) expect(searchParams.has(key)).toBe(false);
  await jump(page, mock, searchQuery);
  const searchURL = page.url();
  await openFirstCard(page);
  await expect(detailCopy(page)).toContainText(video.title);
  await page.getByRole('button', { name: '返回 AVdb 目录', exact: true }).click();
  await expect(page).toHaveURL(searchURL);
  await expectCatalog(page, mock, { ...searchQuery, page: '7' });
  await expect(page.locator('#r18-search')).toHaveValue(searchQuery.search!);
  await assertNoHorizontalOverflow(page);
  expectSafeMock(mock);
});

test('JavDB 共用剧照灯箱、影片标签与留空 API Key 保存保持安全', async ({ page, context, live }, info) => {
  test.setTimeout(120_000);
  const mock = await mockJavDB(context, page, live.baseURL);
  await login(page, live);
  await expectCatalog(page, mock, { type: 'all', filter: 'magnets', sort: 'release', order: 'desc', page: '1', limit: '24' });
  await openFirstCard(page);
  await expect(detailCopy(page)).toContainText(video.title);
  await expect(page.locator('#r18-magnets')).toContainText('AVdb 在线磁力');
  await expect(page.locator('.react-r18-magnet')).toHaveText(magnet);
  const thumbs = thumbnails(page);
  await expect(thumbs).toHaveCount(3);
  await expect(page.locator('.react-detail-artwork-grid img')).toHaveCount(3);
  for (let index = 0; index < 3; index++) {
    await expect(thumbs.nth(index)).toHaveAttribute('aria-label', `查看剧照 ${index + 1}`);
    const image = thumbs.nth(index).locator('img');
    await image.scrollIntoViewIfNeeded();
    await expect(image).toHaveAttribute('src', imageBase + index);
    await expect.poll(() => image.evaluate(element => (element as HTMLImageElement).complete && (element as HTMLImageElement).naturalWidth > 0)).toBe(true);
  }
  // 影片标签以不可点击的标签云展示，不提供跳转或筛选入口。
  await expect(page.locator('.react-r18-tags > span')).toHaveText(video.tags);
  await expect(page.locator('.react-r18-tags').getByRole('button').or(page.locator('.react-r18-tags').getByRole('link'))).toHaveCount(0);
  await expect(page.locator('#item-trailer')).toBeVisible();
  expect(mock.previewRequests).toEqual([]);

  const opener = thumbs.nth(1);
  await opener.click();
  const overlay = page.locator('#artwork-overlay');
  const dialog = overlay.getByRole('dialog');
  await expect(dialog).toHaveAttribute('aria-modal', 'true');
  await expect(dialog).toBeVisible();
  await expect(page.locator('#react-artwork-title')).toHaveText('剧照 2 / 3');
  await expect(page.locator('.react-artwork-image')).toHaveAttribute('src', imageBase + '1');
  await expect(dialog).toContainText('剧照 2 / 3');
  await expect.poll(() => overlay.evaluate(element => {
    const bounds = element.getBoundingClientRect();
    // The fixed backdrop fills the visible content width; desktop reserves a stable scrollbar gutter.
    return {
      top: bounds.top, left: bounds.left,
      uncoveredWidth: Math.max(0, document.documentElement.getBoundingClientRect().right - bounds.right),
      uncoveredHeight: Math.max(0, innerHeight - bounds.bottom),
    };
  })).toEqual({ left: 0, top: 0, uncoveredWidth: 0, uncoveredHeight: 0 });
  await page.keyboard.press('ArrowRight');
  await expect(page.locator('#react-artwork-title')).toHaveText('剧照 3 / 3');
  await page.keyboard.press('ArrowRight');
  await expect(page.locator('#react-artwork-title')).toHaveText('剧照 1 / 3');
  await page.keyboard.press('ArrowLeft');
  await expect(page.locator('#react-artwork-title')).toHaveText('剧照 3 / 3');
  await page.locator('#artwork-prev').click();
  await expect(page.locator('#react-artwork-title')).toHaveText('剧照 2 / 3');
  await page.locator('#artwork-next').click();
  await expect(page.locator('#react-artwork-title')).toHaveText('剧照 3 / 3');
  await expect(page.locator('.react-artwork-image')).toHaveAttribute('src', imageBase + '2');
  await expect.poll(() => page.locator('.react-artwork-image').evaluate(element => (element as HTMLImageElement).naturalWidth > 0)).toBe(true);
  await page.locator('#artwork-close').focus();
  await page.keyboard.press('Shift+Tab');
  await expect(page.locator('#artwork-next')).toBeFocused();
  await page.keyboard.press('Tab');
  await expect(page.locator('#artwork-close')).toBeFocused();
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-gallery-lightbox.png'), animations: 'disabled' });
  await page.locator('#artwork-close').click();
  await expect(overlay).toHaveCount(0);
  await expect(opener).toBeFocused();
  await thumbs.first().click();
  await page.locator('#artwork-next').click();
  await page.keyboard.press('Escape');
  await expect(overlay).toHaveCount(0);
  await expect(thumbs.first()).toBeFocused();
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-detail.png'), fullPage: true, animations: 'disabled' });

  await page.goto(`${live.baseURL}/admin#/libraries`);
  const main = page.getByRole('main');
  const libraryHeading = main.getByRole('heading', { name: '媒体库', exact: true });
  await expect(libraryHeading).toBeVisible();
  await expect.poll(() => libraryHeading.evaluate(element => element.getBoundingClientRect().height / Number.parseFloat(getComputedStyle(element).fontSize))).toBeLessThan(2);
  const config = main.getByRole('button', { name: 'API 配置', exact: true });
  await config.click();
  const connection = main.locator('section.react-page-panel').filter({ has: page.getByRole('heading', { name: /编辑 AVdb 连接/ }) });
  const apiKey = connection.getByLabel('API Key', { exact: true });
  await expect(connection.getByLabel('AVdb-Only API 地址', { exact: true })).toHaveValue(apiAddress);
  await expect(apiKey).toHaveValue('');
  await expect(apiKey).toHaveAttribute('type', 'password');
  await expect(apiKey).toHaveAttribute('placeholder', '已配置，留空保留现有密钥');
  await expect(connection).toContainText('API Key 只提交到服务端保存，不会回显');
  await assertNoHorizontalOverflow(page);
  await connection.getByRole('button', { name: '保存连接配置', exact: true }).click();
  await expect.poll(() => mock.saved).toEqual([{ name: 'JavDB 在线测试资料库', base_url: apiAddress, revision: 7 }]);
  await expect(page.locator('#toasts')).toContainText('已保存「JavDB 在线测试资料库」');
  await config.click();
  await expect(apiKey).toHaveValue('');
  await expect(apiKey).toHaveAttribute('placeholder', '已配置，留空保留现有密钥');
  await assertNoHorizontalOverflow(page);
  expectSafeMock(mock);
});

test('JavDB 预览真实播放仅读取第一方HLS，不进入115或正片状态链', async ({ page, context, live }, info) => {
  test.setTimeout(120_000);
  const previewSegment = await preparePreviewSample(info.outputPath('preview-sample.ts'));
  const mock = await mockJavDB(context, page, live.baseURL, localSources, { previewSegment, singleItem: true });
  await login(page, live);
  await openFirstCard(page);
  const preview = page.locator('#item-trailer');
  await expect(preview).toBeVisible();
  await expect(page.locator('#detail-play')).toHaveText('播放本地 STRM');
  expect(mock.previewRequests).toEqual([]);
  expectPreviewIsolation(mock);

  await observePreviewPlayback(page);
  await preview.click();
  await expect(page.locator('#player-overlay')).toBeVisible();
  await expect(page.locator('#player-title')).toHaveText('预览视频 · ' + video.title);
  await expect.poll(() => mock.previewRequests.filter(entry => entry === previewPath)).toEqual([previewPath]);
  await expect.poll(() => mock.previewRequests.includes(previewSegmentPath)).toBe(true);
  const player = page.locator('#player-stage video');
  await expect(player).toBeVisible();
  await expect(player).toHaveAttribute('data-preview-advanced', 'true');
  await expect(page.locator('.player-track-toolbar')).toHaveCount(0);
  expectPreviewIsolation(mock);
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-preview-playing.png'), animations: 'disabled' });

  // 结束与关闭都会触发普通影片状态回写；预览没有影片标识，必须在这两条路径上保持零写入。
  await player.evaluate(element => element.dispatchEvent(new Event('ended')));
  await page.keyboard.press('Escape');
  await expect(page.locator('#player-overlay')).toHaveCount(0);
  await expect(preview).toBeFocused();
  await page.waitForTimeout(200);
  expectPreviewIsolation(mock);
  // hls.js 会按缓冲策略重复拉取同一 TS 片段；只要求读的都是本次夹具的清单与片段，不多出一条。
  expect(mock.previewRequests[0]).toBe(previewPath);
  expect(new Set(mock.previewRequests)).toEqual(new Set([previewPath, previewSegmentPath]));
});

test('JavDB 缺少预览与影片标签时不渲染虚假入口', async ({ page, context, live }, info) => {
  test.setTimeout(120_000);
  const mock = await mockJavDB(context, page, live.baseURL, localSources, { noPreview: true, noTags: true, singleItem: true });
  await login(page, live);
  await openFirstCard(page);
  await expect(detailCopy(page)).toContainText(video.title);
  await expect(thumbnails(page)).toHaveCount(3);
  await expect(thumbnails(page).first()).toBeVisible();
  // 无标签时「影片标签」整块卸载；无预览时不渲染预告入口。
  await expect(page.locator('.react-r18-tags')).toHaveCount(0);
  await expect(page.locator('#item-trailer')).toHaveCount(0);
  await expect(page.locator('#player-overlay')).toHaveCount(0);
  await expect(page.locator('#detail-play')).toHaveText('播放本地 STRM');
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-detail-no-preview.png'), fullPage: true, animations: 'disabled' });
  expect(mock.previewRequests).toEqual([]);
  expectPreviewIsolation(mock);
});

test('JavDB 隐藏媒体图片后封面、剧照和预览缩略图零请求，预览仍可播放', async ({ page, context, live }, info) => {
  test.setTimeout(120_000);
  await context.addInitScript(() => localStorage.setItem('emby_hide_media_images', 'true'));
  const previewSegment = await preparePreviewSample(info.outputPath('preview-sample.ts'));
  const mock = await mockJavDB(context, page, live.baseURL, localSources, { previewSegment, singleItem: true });
  await login(page, live);
  await expect(page.locator('html')).toHaveAttribute('data-hide-media', 'true');
  await expect(card(page).first()).toBeVisible();
  await expect(cardImage(page)).toHaveCount(0);
  await openFirstCard(page);
  await expect(detailCopy(page)).toContainText(video.title);
  await expect(page.locator('.r18-detail-cover img')).toHaveCount(0);
  await expect(page.locator('.r18-detail-cover').getByLabel('媒体图片已隐藏')).toHaveCount(1);
  // React 版在图片隐藏时直接不渲染剧照网格与预览缩略图。
  await expect(page.locator('.react-detail-artwork-grid')).toHaveCount(0);
  const preview = page.locator('#item-trailer');
  await expect(preview).toBeVisible();
  await expect(page.locator('.react-r18-preview img')).toHaveCount(0);
  await expect(page.locator('.react-r18-tags > span')).toHaveText(video.tags);
  await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight));
  await page.waitForTimeout(750);
  expect(mock.imageRequests).toEqual([]);
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-images-hidden.png'), fullPage: true, animations: 'disabled' });
  expect(mock.previewRequests).toEqual([]);
  await observePreviewPlayback(page);
  await preview.click();
  await expect(page.locator('#player-stage video')).toHaveAttribute('data-preview-advanced', 'true');
  await page.locator('#player-close').click();
  await expect(page.locator('#player-overlay')).toHaveCount(0);
  await expect(preview).toBeFocused();
  expect(new Set(mock.previewRequests)).toEqual(new Set([previewPath, previewSegmentPath]));
  expect(mock.imageRequests).toEqual([]);
  expectPreviewIsolation(mock);
});

test('JavDB 优先播放已存在的本地STRM，切换版本全过程零115请求', async ({ page, context, live }, info) => {
  test.setTimeout(120_000);
  const mock = await mockJavDB(context, page, live.baseURL, localSources);
  await login(page, live);
  await expectCatalog(page, mock, { type: 'all', filter: 'magnets', sort: 'release', order: 'desc', page: '1', limit: '24' });
  await expect(card(page).first()).toContainText('本地 STRM 可播放');
  await openFirstCard(page);
  await expect(page.locator('#r18-local-version option')).toHaveCount(2);
  await expect(page.locator('#detail-play')).toHaveText('播放本地 STRM');
  await expect(page.locator('#detail-play')).toBeEnabled();
  await expect(page.locator('.offline-panel')).toHaveCount(0);
  // React 版把两个来源渲染成同一行里的并列标签，合并断言保持顺序。
  await expect(page.locator('.react-r18-resource-meta')).toContainText('AVdb 在线磁力');
  await expect(page.locator('.react-r18-resource-meta')).toContainText('AVdb 本地资源库磁力');
  await expect(page.locator('#r18-magnets')).toContainText('本地 STRM 可播放状态只由上方本地匹配确认');
  await assertNoHorizontalOverflow(page);
  expectNoCloudWrites(mock);

  for (const source of localSources) {
    await page.locator('#r18-local-version').selectOption(source.id);
    await page.locator('#detail-play').click();
    await expect(page.locator('#player-overlay')).toBeVisible();
    await expect(page.locator('#player-title')).toHaveText(source.name);
    await expect.poll(() => mock.localRequests.at(-1)).toBe(source.id);
    await expect.poll(() => mock.mediaRequests.includes(`/Videos/${source.item_id}/stream`)).toBe(true);
    await expect.poll(() => page.locator('#player-stage video').evaluate(element => (element as HTMLVideoElement).currentTime)).toBeGreaterThan(0);
    expectNoCloudWrites(mock);
    await page.locator('#player-close').click();
    await expect(page.locator('#player-overlay')).toHaveCount(0);
  }
  expect(mock.localRequests).toEqual(localSources.map(source => source.id));
  expectNoCloudWrites(mock);
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-local-strm.png'), fullPage: true, animations: 'disabled' });
  expectSafeMock(mock);
});

test('JavDB 封面一次503后有界重试恢复原URL图片', async ({ page, context, live }, info) => {
  const mock = await mockJavDB(context, page, live.baseURL, [], { imageFailures: 1, singleItem: true });
  await login(page, live);
  await expect(card(page)).toHaveCount(1);
  const image = cardImage(page);
  await expect(image).toBeVisible();
  await expect.poll(() => image.evaluate(element => (element as HTMLImageElement).naturalWidth)).toBeGreaterThan(0);
  await expect(image).toHaveAttribute('src', imageBase + 'poster');
  expect(mock.imageRequests).toEqual([imageBase + 'poster', imageBase + 'poster']);
  await page.waitForTimeout(750);
  expect(mock.imageRequests).toHaveLength(2);
  await expect(cardArt(page)).not.toContainText('图片加载失败');
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-image-auto-recovered.png'), fullPage: true, animations: 'disabled' });
  expectSafeMock(mock);
});
test('JavDB 封面两次503停止重试，手动列表刷新同URL后恢复', async ({ page, context, live }, info) => {
  const mock = await mockJavDB(context, page, live.baseURL, [], { imageFailures: 2, singleItem: true });
  await login(page, live);
  await expect(cardArt(page)).toContainText('图片加载失败');
  await expect(cardImage(page)).toHaveCount(0);
  expect(mock.imageRequests).toEqual([imageBase + 'poster', imageBase + 'poster']);
  // Observe past a full retry interval to catch additional unwanted requests.
  await page.waitForTimeout(1250);
  expect(mock.imageRequests).toHaveLength(2);
  await page.screenshot({ path: info.outputPath('javdb-image-bounded-failure.png'), fullPage: true, animations: 'disabled' });
  await page.getByRole('main').getByRole('button', { name: '刷新', exact: true }).click();
  const image = cardImage(page);
  await expect(image).toBeVisible();
  await expect.poll(() => image.evaluate(element => (element as HTMLImageElement).naturalWidth)).toBeGreaterThan(0);
  await expect(image).toHaveAttribute('src', imageBase + 'poster');
  await expect(cardArt(page)).not.toContainText('图片加载失败');
  expect(mock.imageRequests).toEqual(Array(3).fill(imageBase + 'poster'));
  expect(mock.queries).toHaveLength(2);
  expect(mock.queries.at(-1)).toMatchObject({ refresh: '1' });
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-image-manual-recovered.png'), fullPage: true, animations: 'disabled' });
  expectSafeMock(mock);
});

test('JavDB 分类标签与基础条件集中提交，最多五项并恢复详情返回条件', async ({ page, context, live }, info) => {
  test.setTimeout(120_000);
  const mock = await mockJavDB(context, page, live.baseURL);
  const latest = { type: 'all', filter: 'magnets', sort: 'release', order: 'desc', page: '1', limit: '24' };
  await login(page, live);
  await expectCatalog(page, mock, latest);
  await page.locator('#r18-mode-categories').click();
  let query: CatalogQuery = { ...latest, mode: 'categories' };
  await expectCatalog(page, mock, query);
  await expect.poll(() => mock.tagQueries).toEqual([{ type: 'all' }]);
  const reads = mock.queries.length;
  const draftStartURL = page.url();
  const group = page.locator('.react-r18-tag-groups details[data-r18-group="0-fixture-category-0"]');
  await group.locator('summary').click();
  for (const id of ['23', '1', '2', '3', '4']) await page.locator(`#r18-tag-0-${id}`).check();
  await page.locator('#r18-tag-0-5').click();
  await expect(page.locator('#r18-tag-0-5')).not.toBeChecked();
  await expect(page.locator('#r18-category-warning')).toContainText('最多选');
  for (const id of ['2', '3', '4']) await page.locator(`#r18-tag-0-${id}`).uncheck();
  await page.locator('#r18-main-p').check();
  await page.locator('#r18-main-m').check();
  await page.locator('#r18-month').selectOption('12');
  await page.locator('#r18-duration').selectOption('45-90');
  await page.locator('#r18-category-search').fill('隔离剧情');
  await expect(page.locator('#r18-tag-0-23')).toBeVisible();
  await expect(page.locator('#r18-tag-0-1')).toHaveCount(0);
  await page.locator('#r18-category-search').fill('');
  expect(mock.tagQueries).toHaveLength(1);
  await page.locator('#r18-year').selectOption('2024');
  expect(mock.queries).toHaveLength(reads);
  await expect(page).toHaveURL(draftStartURL);
  await submitFilters(page);
  query = { ...query, year: '2024', month: '12', duration: '45-90', tag_ids: '0:1,0:23', main_filter: 'm,p' };
  await expectCatalog(page, mock, query);
  expect(mock.queries).toHaveLength(reads + 1);
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-categories-selected.png'), fullPage: true, animations: 'disabled' });
  await jump(page, mock, query);
  const categoryURL = page.url();
  await openFirstCard(page);
  await expect(detailCopy(page)).toContainText(video.title);
  await page.getByRole('button', { name: '返回 AVdb 目录', exact: true }).click();
  await expect(page).toHaveURL(categoryURL);
  await expectCatalog(page, mock, { ...query, page: '7' });
  await expect(page.locator('#r18-year')).toHaveValue('2024');
  await expect(page.locator('#r18-month')).toHaveValue('12');
  await expect(page.locator('#r18-duration')).toHaveValue('45-90');
  await expect(page.locator('.react-r18-selected-tags')).toContainText('隔离剧情');
  await expect(page.locator('.react-r18-selected-tags')).toContainText('高清样本');

  // 换类型会清空当前类别草稿；提交前已显示的第七页仍然可见。
  const beforeType = mock.queries.length;
  await page.locator('#r18-type').selectOption('1');
  await expect(page.locator('.react-r18-selected-tags')).toHaveCount(0);
  for (const id of ['r18-year', 'r18-month', 'r18-duration']) await expect(page.locator(`#${id}`)).toHaveValue('');
  expect(mock.queries).toHaveLength(beforeType);
  await expect(page).toHaveURL(categoryURL);
  await submitFilters(page);
  await expectCatalog(page, mock, { ...latest, mode: 'categories', type: '1' });
  expect(mock.queries).toHaveLength(beforeType + 1);
  expectSafeMock(mock);
});

test('JavDB TOP250保持真实排名和末页边界，榜单周期刷新与关键词切换互不混用', async ({ page, context, live }, info) => {
  const mock = await mockJavDB(context, page, live.baseURL);
  await login(page, live);
  await page.locator('#r18-mode-top250').click();
  let top: CatalogQuery = { mode: 'top250', type: 'all', filter: 'all', page: '1', limit: '24' };
  await expectRanking(page, mock, top);
  await expect(page.locator('#r18-list-total')).toHaveText('24 部');
  await expect(page.locator('#r18-query-hint')).toContainText('上游榜单顺序');
  await expect(page.locator('#r18-query-hint')).toContainText('榜单最多 250 部');
  await page.locator('#r18-page-size').selectOption('40');
  top = { ...top, limit: '40' };
  await expectRanking(page, mock, top);
  const pager = page.getByRole('navigation', { name: 'AVdb 目录分页' });
  const jumpPage = page.locator('#r18-jump-page');
  const jumpButton = pager.getByRole('button', { name: '跳转', exact: true });
  await jumpPage.fill('7');
  await jumpButton.click();
  top = { ...top, page: '7' };
  await expectRanking(page, mock, top, 10);
  await expect(page.locator('#r18-list-total')).toHaveText('10 部');
  await expect(cardRank(page).last()).toHaveAttribute('data-rank', '250');
  await expect(pager.getByRole('button', { name: '下一页', exact: true })).toBeDisabled();
  await expect(jumpPage).toHaveAttribute('max', '7');
  const topURL = page.url();
  const beforeOverflow = mock.queries.length;
  await jumpPage.fill('8');
  await jumpButton.click();
  await expect(page.getByRole('alert')).toContainText('页码必须在 1 到 7 之间');
  expect(mock.queries).toHaveLength(beforeOverflow);
  await expect(page).toHaveURL(topURL);
  await jumpPage.fill('7');
  await page.screenshot({ path: info.outputPath('javdb-top250-last-page.png'), fullPage: true, animations: 'disabled' });
  await openFirstCard(page);
  await expect(detailCopy(page)).toContainText(video.title);
  await page.getByRole('button', { name: '返回 AVdb 目录', exact: true }).click();
  await expect(page).toHaveURL(topURL);
  await expectRanking(page, mock, top, 10);
  await page.locator('#r18-ignore-watched').check();
  top = { ...top, page: '1', ignore_watched: 'true' };
  await expectRanking(page, mock, top, 40, 2);
  await setYear(page, '2024');
  top = { ...top, year: '2024' };
  await expectRanking(page, mock, top, 40, 2);

  await page.locator('#r18-mode-ranking').click();
  let ranking: CatalogQuery = { mode: 'ranking', type: '0', filter: 'all', period: 'daily', page: '1', limit: '40' };
  await expectRanking(page, mock, ranking);
  await expect(listMeta(page)).toContainText('榜单共 96 条');
  await expect(page.locator('#r18-type option')).toHaveCount(4);
  await page.locator('#r18-period').selectOption('weekly');
  ranking = { ...ranking, period: 'weekly' };
  await expectRanking(page, mock, ranking);
  await page.locator('#r18-type').selectOption('2');
  ranking = { ...ranking, type: '2' };
  await expectRanking(page, mock, ranking);
  await page.getByRole('main').getByRole('button', { name: '刷新', exact: true }).click();
  await expectRanking(page, mock, { ...ranking, refresh: '1' });
  for (const mode of ['playback', 'popular']) {
    await page.locator(`#r18-mode-${mode}`).click();
    await expectRanking(page, mock, { mode, type: 'all', filter: 'all', period: 'daily', page: '1', limit: '40' });
    await expect(page.locator('#r18-type')).toHaveCount(0);
  }
  await page.locator('#r18-search').fill('  TEST keywords  ');
  await submitFilters(page);
  await expectCatalog(page, mock, { type: 'all', filter: 'all', search: 'TEST keywords', page: '1', limit: '40' });
  await expect(page.locator('#r18-mode-latest')).toHaveAttribute('aria-pressed', 'true');
  await expect(cardRank(page)).toHaveCount(0);
  await expect(page.locator('#r18-period')).toHaveCount(0);
  await assertNoHorizontalOverflow(page);
  expectSafeMock(mock);
});

test('JavDB 隐藏图片时分类与榜单仍可快速浏览且不请求封面', async ({ page, context, live }, info) => {
  test.setTimeout(120_000);
  await context.addInitScript(() => localStorage.setItem('emby_hide_media_images', 'true'));
  const mock = await mockJavDB(context, page, live.baseURL);
  await login(page, live);
  await page.locator('#r18-mode-categories').click();
  await expectCatalog(page, mock, { mode: 'categories', type: 'all', filter: 'magnets', sort: 'release', order: 'desc', page: '1', limit: '24' });
  await expect.poll(() => mock.tagQueries).toEqual([{ type: 'all' }]);
  await page.locator('#r18-category-search').fill('隔离剧情');
  await page.locator('#r18-tag-0-23').check();
  await submitFilters(page);
  await expectCatalog(page, mock, { mode: 'categories', type: 'all', filter: 'magnets', sort: 'release', order: 'desc', page: '1', limit: '24', tag_ids: '0:23' });
  await page.locator('#r18-mode-top250').click();
  const query = { mode: 'top250', type: 'all', filter: 'all', page: '1', limit: '24' };
  await expectRanking(page, mock, query);
  await page.locator('.react-page-heading').getByRole('button', { name: '刷新', exact: true }).click();
  await expect.poll(() => mock.queries.at(-1)).toEqual({ ...query, refresh: '1' });
  await expect(cardImage(page)).toHaveCount(0);
  expect(mock.imageRequests).toEqual([]);
  expectPreviewIsolation(mock);
  await assertNoHorizontalOverflow(page);
  await page.screenshot({ path: info.outputPath('javdb-ranking-images-hidden.png'), fullPage: true, animations: 'disabled' });
});
