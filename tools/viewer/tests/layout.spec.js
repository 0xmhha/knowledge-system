// The layout of all pages: every text can be read, everything can be reached and
// clicked, and nothing covers or cuts anything else. Runs against the database
// that CI builds from testdata/wbs-smoke; data that it does not have is mocked.
import { test, expect } from '@playwright/test';
import { boot, center, expectCenter, readPicture } from './_focus.js';
import { seedFirstTimeSeen } from './_lib.js';

const PACKAGE = 'example.test/ksfixture';
// --fs-name in app/globals.css.
const NAME_SIZES = { S: 13, M: 14, L: 16 };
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

const list = (page) => page.locator('.node-list');

async function select(page, name) {
  await page.locator('input.search').fill(name);
  await expect(list(page)).toContainText('Search Results');
  await list(page).locator(`.item[title="${PACKAGE}:${name}"]`).click();
  await expectCenter(page, `go:${PACKAGE}:${name}`);
}

test.describe('The right panel', () => {
  const body = (page) => page.locator('.panel-body');
  const scrollTop = (page) => body(page).evaluate((el) => el.scrollTop);
  const height = async (locator) => (await locator.boundingBox()).height;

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

test.describe('The legend', () => {
  const legend = (page) => page.locator('.canvas-legend');
  const open = (page) => page.getByRole('button', { name: 'Show legend' }).click();
  const entries = (page) => legend(page).locator('.legend-label').allTextContents();

  test('starts closed and stays the way the user left it', async ({ page }) => {
    await boot(page);
    await expect(legend(page)).toHaveCount(0);
    await select(page, 'Alpha');
    await expect(legend(page)).toHaveCount(0);

    await open(page);
    await page.keyboard.press('Escape');
    await expect(center(page)).toHaveCount(0);
    await expect(legend(page)).toBeVisible();
    await page.reload();
    await expect(legend(page)).toBeVisible();
  });

  test('explains what is on the screen and nothing else', async ({ page }) => {
    await boot(page);
    await open(page);
    // The database has functions and symbols of other projects, linked by calls.
    expect(await entries(page)).toEqual(['Callable', 'External', 'Execution']);
    await page.locator('.node-type-group', { hasText: 'Modules' }).getByRole('button').click();
    await expect.poll(() => entries(page)).not.toContain('External');

    await select(page, 'TestAlpha');
    const drawn = await page.locator('[data-focus-node]').evaluateAll((els) => els.map((el) => el.ariaLabel));
    expect(drawn.every((name) => name.includes('Callable'))).toBe(true);
    await expect.poll(() => entries(page)).toEqual(['Callable', 'Execution']);
  });

  for (const [size, pixels] of Object.entries(NAME_SIZES)) {
    for (const [width, isBeside] of [[1440, true], [1024, false]]) {
      test(`leaves the names at their full size at ${width} px in size ${size}`, async ({ page }) => {
        await page.setViewportSize({ width, height: 768 });
        await boot(page, { storage: { 'ckg.fontSize': size } });
        await select(page, 'Alpha');
        for (const step of ['closed', 'open']) {
          if (step === 'open') await open(page);
          const { names, area } = await readPicture(page);
          const smallest = Math.min(...names.filter((n) => n.isName).map((n) => n.size));
          expect(smallest, step).toBeCloseTo(pixels, 1);
          // Without room beside the picture an open legend lies over it.
          const box = await page.locator('.canvas-legend, .canvas-legend-trigger').boundingBox();
          expect(area.right < box.x + 1, step).toBe(step === 'open' && isBeside);
        }
      });
    }
  }
});
