// The layout of all pages: every text can be read, everything can be reached and
// clicked, and nothing covers or cuts anything else. Runs against the database
// that CI builds from testdata/wbs-smoke; data that it does not have is mocked.
import { test, expect } from '@playwright/test';
import { boot, expectCenter } from './_focus.js';
import { seedFirstTimeSeen } from './_lib.js';

const PACKAGE = 'example.test/ksfixture';
const SOURCE_LINES = 40;

let errors;

test.beforeEach(async ({ page }) => {
  errors = [];
  page.on('console', (msg) => { if (msg.type() === 'error') errors.push(`console: ${msg.text()}`); });
  page.on('pageerror', (err) => errors.push(`exception: ${err}`));
  page.on('response', (res) => {
    if (res.status() >= 400) errors.push(`HTTP ${res.status()} ${new URL(res.url()).pathname}`);
  });
  await seedFirstTimeSeen(page);
});

test.afterEach(() => {
  expect(errors).toEqual([]);
});

test.describe('The right panel', () => {
  const list = (page) => page.locator('.node-list');
  const body = (page) => page.locator('.panel-body');
  const scrollTop = (page) => body(page).evaluate((el) => el.scrollTop);
  const height = async (locator) => (await locator.boundingBox()).height;

  async function select(page, name) {
    await page.locator('input.search').fill(name);
    await expect(list(page)).toContainText('Search Results');
    await list(page).locator(`.item[title="${PACKAGE}:${name}"]`).click();
    await expectCenter(page, `go:${PACKAGE}:${name}`);
  }

  test.beforeEach(async ({ page }) => {
    await page.setViewportSize({ width: 1024, height: 768 });
    const source = Array.from({ length: SOURCE_LINES }, (_, i) => `line ${i + 1}`).join('\n');
    await page.route('**/api/v2/graph/blob/**', (route) => route.fulfill({ body: source }));
  });

  test('gives the details the room that a short list leaves', async ({ page }) => {
    await page.setViewportSize({ width: 1024, height: 500 });
    await boot(page);
    const panel = await height(page.locator('.panel'));
    expect(await height(list(page))).toBeCloseTo(0.4 * panel, 0);

    await page.locator('input.search').fill('TestAlpha');
    await expect(list(page).locator('.item')).toHaveCount(1);
    expect(await height(list(page))).toBeLessThan(0.35 * panel);
    expect(await height(list(page)) + await height(body(page))).toBeCloseTo(panel, 0);
    // The whole row is there.
    expect(await list(page).evaluate((el) => el.scrollHeight - el.clientHeight)).toBe(0);
  });

  test('scrolls in two places only, down to its last control', async ({ page }) => {
    await boot(page);
    await select(page, 'Alpha');
    const scrolling = await page.locator('.panel, .panel *').evaluateAll((els) => els
      .filter((el) => el.scrollHeight > el.clientHeight + 1 && /auto|scroll/.test(getComputedStyle(el).overflowY))
      .map((el) => el.className));
    expect(['node-list', 'panel-body']).toEqual(expect.arrayContaining(scrolling));
    expect(scrolling).toContain('panel-body');

    const last = body(page).locator('button, label').last();
    await expect(last).not.toBeInViewport();
    await body(page).hover();
    await page.mouse.wheel(0, 5000);
    await expect(last).toBeInViewport({ ratio: 1 });
  });

  test('goes back to the top for another node, and only then', async ({ page }) => {
    await boot(page);
    await select(page, 'Alpha');
    for (const name of ['.node-type-group-toggle', '.graph-group-toggle', '.graph-pill']) {
      const filter = body(page).locator(name).last();
      await filter.scrollIntoViewIfNeeded();
      const before = await scrollTop(page);
      expect(before).toBeGreaterThan(0);
      for (let i = 0; i < 2; i++) {
        await filter.click();
        await page.waitForLoadState('networkidle');
        expect(await scrollTop(page), `after a click on ${name}`).toBe(before);
      }
    }

    await select(page, 'TestAlpha');
    expect(await scrollTop(page)).toBe(0);
    await expect(body(page).getByRole('heading', { name: 'TestAlpha', exact: true })).toBeInViewport();
  });

  test('shows the start of a long source, and all of it on request', async ({ page }) => {
    await boot(page);
    await select(page, 'Alpha');
    const source = body(page).locator('pre');
    await expect(source).toContainText('line 1');
    await expect(source).not.toContainText(`line ${SOURCE_LINES}`);
    await body(page).getByRole('button', { name: `Show all ${SOURCE_LINES} lines` }).click();
    await expect(source).toContainText(`line ${SOURCE_LINES}`);
    await body(page).getByRole('button', { name: 'Show less' }).click();
    await expect(source).not.toContainText(`line ${SOURCE_LINES}`);
  });

  test('leaves nothing behind when it is closed', async ({ page }) => {
    await boot(page);
    await page.locator('.topbar-detail-toggle').click();
    const panel = page.locator('.panel');
    await expect(panel).toBeHidden();
    expect(await panel.evaluate((el) => el.offsetWidth)).toBe(0);
    // The keyboard does not get lost in it either.
    await page.locator('.bottombar button').focus();
    await page.keyboard.press('Shift+Tab');
    expect(await page.evaluate(() => Boolean(document.activeElement.closest('.panel')))).toBe(false);
  });
});
