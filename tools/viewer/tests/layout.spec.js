// The layout of all pages: every text can be read, everything can be reached and
// clicked, and nothing covers or cuts anything else. Runs against the database
// that CI builds from testdata/wbs-smoke; data that it does not have is mocked.
import { test, expect } from '@playwright/test';
import { boot, center, centerId, expectCenter, readPicture, settledMap } from './_focus.js';
import { canvasTexts, overlapsIn, recordTextBoxes } from './_canvas.js';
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

const VIEWS = {
  Graph: async (page) => {
    await boot(page, { storage: { 'ckg.canvasLegend.open': '1' } });
    for (const group of await page.locator('.node-type-group-header, .graph-group-header').all()) await group.click();
  },
  Focus: async (page) => {
    await boot(page);
    await select(page, 'Alpha');
  },
  Atlas: async (page) => {
    await page.goto('/atlas/');
    await page.getByRole('textbox').fill('alpha');
    await expect(page.getByText('hits')).toBeVisible();
  },
  Ontology: async (page) => {
    await page.goto('/ontology/');
    await expect(page.locator('tbody tr').first()).toBeVisible();
  },
  Governance: async (page) => {
    await page.goto('/governance/');
    await expect(page.getByText('Audit Chain Verification')).toBeVisible();
  },
};
const WINDOWS = [[1440, 900], [1280, 720], [1024, 768]];
const MIN_TEXT = 11;
const MIN_CONTROL = 24;

test('the call flow list shows long paths without scrolling to the side', async ({ page }) => {
  const path = 'internal/retrieval/pipeline/candidate_generation_and_ranking.go';
  await page.route('**/api/v2/graph/nodes*', async (route) => {
    const response = await route.fetch();
    const body = await response.text();
    await route.fulfill({ response, body: body.replaceAll('"main.go"', `"${path}"`) });
  });
  await page.setViewportSize({ width: 1440, height: 900 });
  await boot(page, { storage: { 'ckg.fontSize': 'L' } });
  await select(page, 'Alpha');
  const flow = page.locator('.call-flow .cf-list');
  await expect(flow).toContainText(path);
  expect(await flow.evaluate((el) => el.scrollWidth - el.clientWidth)).toBe(0);
});

const sizeOption = (page, name) => page.getByRole('radiogroup', { name: 'Text size' }).getByRole('radio', { name });

// faultsOf lists the texts and controls on the page that are too small, in a
// font of their own, or cut by the bar they are in.
const faultsOf = (page) => page.evaluate(([minText, minControl]) => {
  const familyOf = (name) => {
    const probe = document.body.appendChild(document.createElement('p'));
    probe.style.fontFamily = `var(${name})`;
    const { fontFamily } = getComputedStyle(probe);
    probe.remove();
    return fontFamily;
  };
  const families = [familyOf('--font-ui'), familyOf('--font-code')];
  const shown = (selector) => [...document.querySelectorAll(selector)]
    .filter((el) => el.checkVisibility({ visibilityProperty: true }) && el.getBoundingClientRect().width > 0);
  const nameOf = (el) => `${el.tagName} ${el.getAttribute('class') ?? ''} "${(el.ariaLabel ?? el.textContent).trim().slice(0, 30)}"`;
  const hasText = (el) => [...el.childNodes].some((n) => n.nodeType === Node.TEXT_NODE && n.textContent.trim());

  const texts = shown('body *').filter(hasText).flatMap((el) => {
    const { fontSize, fontFamily } = getComputedStyle(el);
    const faults = [];
    if (parseFloat(fontSize) < minText) faults.push(`${fontSize}: ${nameOf(el)}`);
    if (!families.includes(fontFamily)) faults.push(`${fontFamily}: ${nameOf(el)}`);
    return faults;
  });
  const controls = shown('button, select, input, textarea, summary, a[href], [role="button"]').flatMap((el) => {
    // A checkbox or a radio button and its label are one target.
    const label = ['checkbox', 'radio'].includes(el.type) ? el.labels[0] : null;
    const boxes = [el, label].filter(Boolean).map((e) => e.getBoundingClientRect());
    const width = Math.max(...boxes.map((b) => b.right)) - Math.min(...boxes.map((b) => b.left));
    const height = Math.max(...boxes.map((b) => b.bottom)) - Math.min(...boxes.map((b) => b.top));
    return Math.min(width, height) < minControl - 0.1 ? [`${width}x${height}: ${nameOf(el)}`] : [];
  });
  const cut = shown('nav *, .topbar *, .bottombar *')
    .filter((el) => getComputedStyle(el).textOverflow !== 'ellipsis')
    .filter((el) => {
      const bar = el.closest('nav, .topbar, .bottombar').getBoundingClientRect();
      const box = el.getBoundingClientRect();
      return el.clientHeight > 0 && el.scrollHeight > el.clientHeight + 1 || box.top < bar.top - 0.5 ||
        box.bottom > bar.bottom + 0.5 || box.right > innerWidth + 0.5;
    })
    .map((el) => `cut: ${nameOf(el)}`);
  return [...texts, ...controls, ...cut];
}, [MIN_TEXT, MIN_CONTROL]);

const overflowOf = (page) => page.evaluate(() => [document.documentElement, document.body]
  .flatMap((el) => [el.scrollWidth - el.clientWidth, el.scrollHeight - el.clientHeight]));

// expectMenuStays scrolls the page as far as it goes, with the mouse over its
// middle.
async function expectMenuStays(page) {
  const { width, height } = page.viewportSize();
  await page.mouse.move(width / 2, height / 2);
  await page.mouse.wheel(0, 5000);
  await page.waitForTimeout(100);
  const menu = page.getByRole('navigation').first();
  expect((await menu.boundingBox()).y).toBe(0);
}

for (const [view, open] of Object.entries(VIEWS)) {
  test.describe(`${view} in every text size`, () => {
    for (const [width, height] of WINDOWS) {
      test(`is readable, reachable and inside the window at ${width}x${height}`, async ({ page }) => {
        await page.setViewportSize({ width, height });
        await open(page);
        for (const size of Object.keys(NAME_SIZES)) {
          await sizeOption(page, size).click();
          await expect(page.locator('html')).toHaveAttribute('data-text-size', size);
          expect(await faultsOf(page), size).toEqual([]);
          expect(await overflowOf(page), size).toEqual([0, 0, 0, 0]);
        }
        await expectMenuStays(page);
      });
    }
  });
}

test('the mouse help of the 3D map is readable and clear of the legend button', async ({ page }) => {
  await page.setViewportSize({ width: 1024, height: 768 });
  await boot(page, { view: '3d' });
  const help = page.getByText('Left-click: rotate');
  for (const size of Object.keys(NAME_SIZES)) {
    await sizeOption(page, size).click();
    await expect(page.locator('html')).toHaveAttribute('data-text-size', size);
    await expect(help).toBeVisible();
    expect(await faultsOf(page), size).toEqual([]);
    const [text, button] = await Promise.all(
      [help, page.locator('.canvas-legend-trigger')].map((box) => box.boundingBox()));
    expect(text.x + text.width, size).toBeLessThanOrEqual(button.x);
  }
});

test.describe('The labels of the Atlas', () => {
  // Ten hits next to the query and on one end of an axis: the worst case.
  const HITS = Array.from({ length: 10 }, (_, i) => ({
    chunk_id: `code:go:${PACKAGE}:Symbol${i}`,
    symbol: `${PACKAGE}:Symbol${i}`,
    score: { normalized: 0.78 - i * 0.01, dense: 0.56 },
    citation: { file: 'main.go', start_line: 1 + i, end_line: 2 + i },
    snippet: 'func example()',
    category: 'summary',
  }));
  const PROJECTION = {
    n: HITS.length, xyz: HITS.flatMap((_, i) => [0.95 + i * 0.01, 0.04 * (i % 3), 0]),
    evr: [0.2, 0.1, 0.05], dim: 384, model: 'example', db: 'mock.db', projection: true,
    meta: HITS.map((h, i) => [h.chunk_id, h.symbol, 'main.go', 'summary', 'go', 'code', 1 + i, 0, 0]),
    cluster_labels: ['c0:example'],
    axes: [0, 1, 2].map(() => ({ pos: `${PACKAGE}:FirstEnd`, neg: `${PACKAGE}:SecondEnd` })),
  };

  // boxesOverCanvas returns the boxes with explanations that cover the canvas.
  const boxesOverCanvas = (page) => page.evaluate(() => {
    const canvas = document.querySelector('canvas');
    const base = canvas.getBoundingClientRect();
    return [...canvas.parentElement.children].filter((el) => el !== canvas && el.offsetWidth > 0).map((el) => {
      const { left, right, top, bottom } = el.getBoundingClientRect();
      return {
        text: el.textContent.slice(0, 20),
        left: left - base.left, right: right - base.left, top: top - base.top, bottom: bottom - base.top,
      };
    });
  });

  // The low window has no room for every name.
  for (const [size, height] of Object.keys(NAME_SIZES).flatMap((s) => [[s, 768], [s, 600]])) {
    test(`stay apart in size ${size} in a window ${height} px high`, async ({ page }) => {
      await page.setViewportSize({ width: 1024, height });
      await page.addInitScript(recordTextBoxes);
      await page.addInitScript((s) => localStorage.setItem('ckg.fontSize', s), size);
      await page.route('**/api/v2/vector/atlas-projection*', (route) => route.fulfill({ json: PROJECTION }));
      await page.route('**/api/v2/vector/search*', (route) => route.fulfill({
        json: { hits: HITS, query_xyz: [0.97, 0.1, 0], sim: null, metadata: { mode: 'hybrid' } },
      }));
      await page.goto('/atlas/');
      await expect(page.getByText(/chunks loaded/)).toBeVisible();
      await page.getByRole('textbox').fill('symbol');
      const ranks = async () => (await canvasTexts(page))
        .flatMap(({ text }) => text.match(/^#(\d+) Symbol/)?.[1] ?? []).map(Number);
      await expect.poll(ranks).toContain(1);
      const topRanks = await ranks();
      if (height === 768) expect(topRanks).toEqual([1, 2, 3, 4, 5]);

      for (const labels of ['hits', 'hits10']) {
        await page.getByLabel('라벨').selectOption(labels);
        // More names never push out those of a higher rank.
        expect((await ranks()).slice(0, topRanks.length)).toEqual(topRanks);
        const texts = await canvasTexts(page);
        // The numbers in the circles may meet, as the hits do.
        const names = texts.filter(({ text }) => !/^\d+$/.test(text));
        expect(names.map((l) => l.text).join()).toContain('PC1+ · FirstEnd');
        expect(overlapsIn(names)).toEqual([]);
        const others = [...texts.filter((t) => !names.includes(t)), ...await boxesOverCanvas(page)];
        for (const name of names) {
          for (const other of others) expect(overlapsIn([name, other])).toEqual([]);
        }
        expect(Math.min(...texts.map((t) => t.size))).toBeGreaterThanOrEqual(MIN_TEXT);
      }
    });
  }
});

test('the menu stays in a window too low for the graph page', async ({ page }) => {
  await page.setViewportSize({ width: 1024, height: 360 });
  await boot(page);
  await page.locator('.bottombar').scrollIntoViewIfNeeded();
  await expect(page.locator('.bottombar')).toBeInViewport({ ratio: 1 });
  await expect(page.getByRole('navigation').first()).toBeInViewport({ ratio: 1 });
});

test.describe('The text size', () => {
  const step = (page) => page.locator('html').getAttribute('data-text-size');

  test('changes the letters and nothing else on the map', async ({ page }) => {
    await boot(page);
    const before = await settledMap(page);
    // A search would load more nodes and lay out the map again.
    await list(page).locator(`.item[title="${PACKAGE}/make-pack:main"]`).click();
    await expectCenter(page, `go:${PACKAGE}/make-pack:main`);
    for (const size of ['S', 'L']) await sizeOption(page, size).click();
    await expectCenter(page, `go:${PACKAGE}/make-pack:main`);
    await page.keyboard.press('Escape');
    await expect(center(page)).toHaveCount(0);
    for (const size of ['M', 'L', 'S']) await sizeOption(page, size).click();
    const after = await settledMap(page);
    expect(after.camera).toEqual(before.camera);
    expect(after.nodes).toEqual(before.nodes);
  });

  test('leaves the arrow keys to the graph after a click', async ({ page }) => {
    await page.setViewportSize({ width: 1024, height: 768 });
    await boot(page);
    await select(page, 'TestAlpha');
    const start = await centerId(page);
    await sizeOption(page, 'L').click();
    await page.keyboard.press('ArrowRight');
    await expect(center(page)).not.toHaveAttribute('data-focus-center', start);
    expect(await step(page)).toBe('L');

    // With the keyboard on the buttons the arrow keys choose between them.
    const next = await centerId(page);
    await sizeOption(page, 'L').focus();
    await page.keyboard.press('ArrowLeft');
    await expect(page.locator('html')).toHaveAttribute('data-text-size', 'M');
    expect(await centerId(page)).toBe(next);
  });

  test('stays after a reload, on every page and in other tabs', async ({ page, context }) => {
    await page.goto('/ontology/');
    const other = await context.newPage();
    await other.goto('/governance/');
    await sizeOption(page, 'L').click();
    await expect(other.locator('html')).toHaveAttribute('data-text-size', 'L');
    await expect(sizeOption(other, 'L')).toBeChecked();
    await page.reload();
    await expect(sizeOption(page, 'L')).toBeChecked();
    // The head sets it, before any code of the page runs.
    await page.route('**/_next/**/*.js', (route) => route.abort());
    await page.goto('/atlas/');
    expect(await step(page)).toBe('L');
    errors = errors.filter((e) => !e.includes('ERR_FAILED'));
  });
});

test.describe('The map says that it is loading', () => {
  const message = (page) => page.getByText('Loading map…');
  const hold = async (page) => {
    let release;
    const held = new Promise((resolve) => { release = resolve; });
    await page.route('**/api/v2/graph/nodes?top=*', async (route) => { await held; await route.continue(); });
    return release;
  };

  test('until it is there', async ({ page }) => {
    const release = await hold(page);
    await page.goto('/');
    await expect(message(page)).toBeVisible();
    release();
    await expect(page.locator('.canvas-host')).toHaveClass(/viewer-ready/, { timeout: 45000 });
    await expect(message(page)).toHaveCount(0);
  });

  test('when the user goes to it from a linked symbol', async ({ page }) => {
    const release = await hold(page);
    await page.goto(`/?symbol=${encodeURIComponent(`go:${PACKAGE}:Alpha`)}`);
    await expect(center(page)).toBeVisible();
    await expect(message(page)).toHaveCount(0);
    await page.keyboard.press('Escape');
    await expect(message(page)).toBeVisible();
    release();
    await expect(page.locator('.canvas-host')).toHaveClass(/viewer-ready/, { timeout: 45000 });
    await expect(message(page)).toHaveCount(0);
  });

  test('but not after it failed', async ({ page }) => {
    await page.route('**/api/v2/graph/nodes?top=*', (route) => route.fulfill({ status: 500, json: { error: 'internal' } }));
    await page.goto('/');
    const alert = page.locator('.load-error-banner');
    await expect(alert).toContainText('Could not load the graph');
    await expect(message(page)).toHaveCount(0);
    errors = errors.filter((e) => !e.includes('500'));
  });
});
