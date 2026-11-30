// 诊断脚本：读取实际计算样式，定位「内容比视口短时下方露白」的真实原因。
import { chromium } from 'playwright';

const BASE = process.env.UI_SHOT_BASE || 'http://127.0.0.1:5173/web/ui/';
const USER = 'live_f19b55166d';
const PASS = 'Twetw4iwR1D8-ynKk7zes9fxpTJLO5TP';

const browser = await chromium.launch();
const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
await page.goto(`${BASE}#/login`, { waitUntil: 'domcontentloaded' });
await page.waitForSelector('#auth-user');
await page.fill('#auth-user', USER);
await page.fill('#pw', PASS).catch(() => {});
await page.fill('#auth-pw', PASS);
await page.click('button[type="submit"]');
await page.waitForURL(/#\/(overview|items)/);
await page.evaluate(() => { try { localStorage.setItem('emby_theme', 'light') } catch {} });
await page.goto(`${BASE}?theme=light#/overview`, { waitUntil: 'domcontentloaded' });
await page.waitForTimeout(1500);

const info = await page.evaluate(() => {
  const pick = (element) => {
    if (!element) return null
    const style = getComputedStyle(element)
    const rect = element.getBoundingClientRect()
    return {
      tag: element.tagName + (element.className && typeof element.className === 'string' ? '.' + element.className.split(' ').join('.') : ''),
      background: style.backgroundColor,
      backgroundImage: style.backgroundImage.slice(0, 80),
      height: Math.round(rect.height),
      top: Math.round(rect.top),
      bottom: Math.round(rect.bottom),
      position: style.position,
      zIndex: style.zIndex,
    }
  }
  return {
    viewport: { w: innerWidth, h: innerHeight },
    scroll: { docH: document.documentElement.scrollHeight, bodyH: document.body.scrollHeight },
    html: pick(document.documentElement),
    body: pick(document.body),
    bodyAfterBg: getComputedStyle(document.body, '::after').backgroundColor,
    console: pick(document.querySelector('.react-console')),
    body2: pick(document.querySelector('.react-console-body')),
    sidebar: pick(document.querySelector('.react-console-sidebar')),
  }
});
console.log(JSON.stringify(info, null, 2));
await browser.close();
