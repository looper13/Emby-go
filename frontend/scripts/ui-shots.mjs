// 统一截图脚本：登录一次，然后按「主题 × 视口 × 路由」批量截图。
// 用法：node scripts/ui-shots.mjs [--out shots] [--routes /overview,/items,...]
import { chromium } from 'playwright';
import fs from 'node:fs/promises';
import path from 'node:path';
import os from 'node:os';

const BASE = process.env.UI_SHOT_BASE || 'http://127.0.0.1:5173/web/ui/';
const USER = process.env.UI_SHOT_USER || 'live_f19b55166d';
const PASS = process.env.UI_SHOT_PASS || 'Twetw4iwR1D8-ynKk7zes9fxpTJLO5TP';

const argOut = process.argv.indexOf('--out');
const OUT = path.resolve(argOut > -1 ? process.argv[argOut + 1] : 'test-results/shots');
const argRoutes = process.argv.indexOf('--routes');
const ROUTES = (argRoutes > -1 ? process.argv[argRoutes + 1] : '/overview,/items,/libraries,/settings').split(',');
const onlyTheme = process.argv.indexOf('--theme');
const THEMES = onlyTheme > -1 ? [process.argv[onlyTheme + 1]] : ['dark', 'light'];
const onlyView = process.argv.indexOf('--view');
const VIEWS = onlyView > -1
  ? [{ name: process.argv[onlyView + 1], width: process.argv[onlyView + 1] === 'mobile' ? 390 : 1440, height: process.argv[onlyView + 1] === 'mobile' ? 844 : 900 }]
  : [{ name: 'desktop', width: 1440, height: 900 }, { name: 'mobile', width: 390, height: 844 }];

await fs.mkdir(OUT, { recursive: true });
const browser = await chromium.launch();
const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
const page = await context.newPage();
const problems = [];

page.on('console', (message) => {
  if (message.type() === 'error') problems.push(`console: ${message.text()}`);
});
page.on('pageerror', (error) => problems.push(`pageerror: ${error.message}`));

await page.goto(`${BASE}#/login`, { waitUntil: 'domcontentloaded' });
await page.waitForSelector('#auth-user', { timeout: 20000 });
await page.fill('#auth-user', USER);
await page.fill('#auth-pw', PASS);
if (await page.locator('#auth-confirm').count()) {
  await page.fill('#auth-confirm', PASS);
}
await page.click('button[type="submit"]');
await page.waitForURL(/#\/overview|#\/items/, { timeout: 20000 });
await page.waitForTimeout(800);

const report = [];
for (const theme of THEMES) {
  for (const view of VIEWS) {
    await page.setViewportSize({ width: view.width, height: view.height });
    for (const route of ROUTES) {
      const url = `${BASE}?theme=${theme}#${route}`;
      // 先写主题，再做整页加载：hash 变更不会重新挂载页面，必须真导航。
      await page.goto('about:blank');
      await page.goto(`${BASE}#/login`, { waitUntil: 'domcontentloaded' });
      await page.evaluate((value) => {
        try { localStorage.setItem('emby_theme', value); } catch { /* ignore */ }
      }, theme);
      await page.goto(url, { waitUntil: 'domcontentloaded' });
      await page.waitForTimeout(1500);
      const name = `${theme}-${view.name}-${route.replace(/[^a-z0-9]+/gi, '_').replace(/^_|_$/g, '') || 'root'}.png`;
      const file = path.join(OUT, name);
      // 只对短页面做 fullPage，长列表墙截取视口，避免超长图难以审阅。
      const tall = await page.evaluate(() => document.documentElement.scrollHeight);
      await page.screenshot({ path: file, fullPage: view.name === 'desktop' && tall < 4000 });
      const metrics = await page.evaluate(() => ({
        scrollWidth: document.documentElement.scrollWidth,
        clientWidth: document.documentElement.clientWidth,
        bodyBg: getComputedStyle(document.body).backgroundColor,
        bodyColor: getComputedStyle(document.body).color,
        font: getComputedStyle(document.body).fontFamily,
      }));
      if (metrics.scrollWidth > metrics.clientWidth + 1) {
        problems.push(`horizontal overflow on ${route} @ ${theme}/${view.name}: ${metrics.scrollWidth} > ${metrics.clientWidth}`);
      }
      report.push({ theme, view: view.name, route, file, ...metrics });
      console.log(`shot ${path.basename(file)} (${metrics.scrollWidth}/${metrics.clientWidth})`);
    }
  }
}

await fs.writeFile(path.join(OUT, 'report.json'), JSON.stringify({ report, problems }, null, 2));
if (problems.length) {
  console.log('\nPROBLEMS:');
  for (const problem of problems) console.log(` - ${problem}`);
} else {
  console.log('\nno console errors / overflow detected');
}
await browser.close();
console.log(`\nout=${OUT}`);
console.log(`tmp=${os.tmpdir()}`);
