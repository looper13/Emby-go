import { test, expect } from './fixtures';
import { login } from './p5-fixtures';

test('configuration draft, explicit save, live name, restart state and responsive layout', async ({ page, live }, info) => {
  const original = await live.request('/api/admin/config');
  await login(page, live, '/settings');
  await expect(page.locator('#cfg-name')).toHaveValue(original.config.server_name);
  await expect(page.locator('#cfg-r18-preferred-cloud')).toHaveValue(original.config.r18_preferred_cloud);
  await page.locator('#cfg-name').fill('Unsaved fixture');
  expect((await live.request('/System/Info/Public')).ServerName).toBe(original.config.server_name);
  await expect(page.locator('#cfg-dirty')).toHaveText('有未保存的修改');
  await page.locator('#cfg-restore').click();
  await expect(page.locator('#cfg-name')).toHaveValue(original.config.server_name);
  await page.locator('#cfg-name').fill('Settings acceptance');
  const preferredCloud = original.config.r18_preferred_cloud === '115' ? 'guangya' : '115';
  await page.locator('#cfg-r18-preferred-cloud').selectOption(preferredCloud);
  expect((await live.request('/api/admin/config')).effective.r18_preferred_cloud).toBe(original.config.r18_preferred_cloud);
  await page.locator('#cfg-debug').check();
  await page.locator('#cfg-add-domain').click();
  await page.locator('#cfg-domain-name-0').fill('Fixture');
  await page.locator('#cfg-domain-url-0').fill('https://example.invalid/emby');
  await page.locator('#cfg-save').click();
  await expect(page.locator('#cfg-dirty')).toHaveText('与已保存配置一致');
  // React 版的保存提示由后端返回的 restart_fields 生成，文案为「配置已保存。等待重启：<字段>。」，
  // 不再附带「当前服务继续使用原值。」——运行时值是否仍未更新由下面的 effective.debug 断言覆盖。
  await expect(page.locator('#cfg-message')).toHaveText('配置已保存。等待重启：调试模式。');
  const saved = await live.request('/api/admin/config');
  expect(saved.config.debug).toBe(true); expect(saved.effective.debug).toBe(false);
  expect(saved.config.r18_preferred_cloud).toBe(preferredCloud);
  expect(saved.effective.r18_preferred_cloud).toBe(preferredCloud);
  expect(saved.restart_fields).not.toContain('r18_preferred_cloud');
  expect((await live.request('/System/Info/Public')).ServerName).toBe('Settings acceptance');
  expect(saved.config).not.toHaveProperty('redis_password');
  await page.reload(); await expect(page.locator('#cfg-name')).toHaveValue('Settings acceptance');
  await expect(page.locator('#cfg-r18-preferred-cloud')).toHaveValue(preferredCloud);
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
  await page.screenshot({ path: info.outputPath('system-config.png'), fullPage: true, animations: 'disabled', mask: [page.locator('[data-private-path], [data-secret]')] });
  const current = await live.request('/api/admin/config');
  await live.request('/api/admin/config', { method: 'PUT', body: { revision: current.revision, config: {
    server_name: original.config.server_name, debug: original.config.debug, server_domains: original.config.server_domains,
    r18_preferred_cloud: original.config.r18_preferred_cloud,
  } } });
});
