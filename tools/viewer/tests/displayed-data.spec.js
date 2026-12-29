// Checks that the viewer shows what the server knows, and says so when it does
// not know. Runs against the database that CI builds from testdata/wbs-smoke;
// states that this database does not have are served by mocked responses.
import { test, expect } from '@playwright/test';
import { seedFirstTimeSeen } from './_lib.js';

const AUDIT_LOG = '**/api/v2/governance/audit-log*';
const PROJECTION = '**/api/v2/vector/atlas-projection*';
const SEARCH = '**/api/v2/vector/search*';

const MIN_CONTRAST = 4.5;
const WIDTHS = [1440, 1280, 1024];

const LONG_PATH = 'github.com/example-organization/knowledge-base/internal/retrieval/composer';
// Close scores put the first five hits next to each other on the score axis.
const HITS = Array.from({ length: 20 }, (_, i) => ({
  chunk_id: `code:go:${LONG_PATH}:Symbol${i}`,
  symbol: `${LONG_PATH}:Symbol${i}`,
  score: { normalized: 0.78 - i * 0.012, dense: 0.561 - i * 0.01 },
  citation: { file: 'internal/retrieval/composer/composer.go', start_line: 100 + i, end_line: 120 + i },
  snippet: 'func example()',
  category: 'summary',
}));

let errors;

test.beforeEach(async ({ page }) => {
  errors = [];
  page.on('console', (msg) => { if (msg.type() === 'error') errors.push(`console: ${msg.text()}`); });
  page.on('pageerror', (err) => errors.push(`exception: ${err}`));
  page.on('response', (res) => {
    if (res.status() >= 400) errors.push(`HTTP ${res.status()} ${new URL(res.url()).pathname}`);
  });
  await seedFirstTimeSeen(page);
  // Canvas text is not in the DOM, so record where each frame draws it.
  await page.addInitScript(() => {
    window.canvasTexts = [];
    const proto = CanvasRenderingContext2D.prototype;
    const { clearRect, fillText } = proto;
    proto.clearRect = function (...args) {
      window.canvasTexts = [];
      return clearRect.apply(this, args);
    };
    proto.fillText = function (text, x, y, ...rest) {
      const width = this.measureText(text).width;
      const left = { center: x - width / 2, right: x - width }[this.textAlign] ?? x;
      window.canvasTexts.push({ text, left, right: left + width, y });
      return fillText.call(this, text, x, y, ...rest);
    };
  });
});

test.afterEach(() => {
  expect(errors).toEqual([]);
});

function mock(page, url, body) {
  return page.route(url, (route) => route.fulfill({
    status: 200, contentType: 'application/json', body: JSON.stringify(body),
  }));
}

async function openAtlas(page) {
  const projection = page.waitForResponse(PROJECTION);
  await page.goto('/atlas/');
  const payload = await (await projection).json();
  await expect(page.getByText(/chunks loaded/)).toBeVisible();
  return payload;
}

// searchDuring runs action and returns the parameters and body of the search it starts.
async function searchDuring(page, action) {
  const response = page.waitForResponse(SEARCH, { timeout: 5000 });
  await action();
  const res = await response;
  return { params: new URL(res.url()).searchParams, body: await res.json() };
}

async function search(page, query) {
  const result = await searchDuring(page, () => page.getByRole('textbox').fill(query));
  await expect(page.locator('[class*="status"]')).toContainText(`"${query}" →`);
  return result;
}

const canvasTexts = (page) => page.evaluate(() => window.canvasTexts);

// contrastOf returns the WCAG contrast ratio between the text and the background
// that is painted behind it.
function contrastOf(locator) {
  return locator.evaluate((el) => {
    const channels = (color) => color.match(/[\d.]+/g).map(Number);
    const luminance = (color) => {
      const [r, g, b] = channels(color).slice(0, 3).map((v) => {
        const c = v / 255;
        return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
      });
      return 0.2126 * r + 0.7152 * g + 0.0722 * b;
    };
    let painted = el;
    while (painted.parentElement && channels(getComputedStyle(painted).backgroundColor)[3] === 0) {
      painted = painted.parentElement;
    }
    const a = luminance(getComputedStyle(el).color);
    const b = luminance(getComputedStyle(painted).backgroundColor);
    return (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
  });
}

test.describe('Governance', () => {
  const banner = (page) => page.getByText(/^Audit Chain Verification:/);

  test('an empty audit log is not called valid', async ({ page }) => {
    await page.goto('/governance/');
    await expect(banner(page)).toContainText('NOTHING TO VERIFY');
    await expect(banner(page)).not.toContainText('VALID');
    expect(await contrastOf(banner(page))).toBeGreaterThanOrEqual(MIN_CONTRAST);
    await expect(page.getByText('No decision proposals.')).toBeVisible();
    await expect(page.getByText('No audit entries.')).toBeVisible();
  });

  const entry = { audit_id: 1, decision_id: 'dec-1', action: 'staged', created_at: 1, entry_hash: 'ab12' };
  for (const { name, body, text } of [
    {
      name: 'verified',
      body: { entries: [entry], total: 1, chain_valid: true, chain_status: 'verified', chain_entries: 12 },
      text: 'VALID (SHA-256 hash chain verified, 12 entries)',
    },
    {
      name: 'invalid',
      body: { entries: [entry], total: 1, chain_valid: false, chain_status: 'invalid', chain_entries: 0, chain_error: 'chain is broken' },
      text: 'INVALID (chain is broken)',
    },
    {
      name: 'no audit log',
      body: { entries: [], total: 0, chain_valid: false, chain_status: 'unavailable', chain_entries: 0 },
      text: 'NOTHING TO VERIFY (this server has no audit log)',
    },
    {
      name: 'server without chain_status, empty log',
      body: { entries: [], total: 0, chain_valid: true },
      text: 'NOTHING TO VERIFY',
    },
  ]) {
    test(`the banner is readable: ${name}`, async ({ page }) => {
      await mock(page, AUDIT_LOG, body);
      await page.goto('/governance/');
      await expect(banner(page)).toContainText(text);
      expect(await contrastOf(banner(page))).toBeGreaterThanOrEqual(MIN_CONTRAST);
    });
  }
});

test('Ontology tables say when they are empty', async ({ page }) => {
  await mock(page, '**/api/v2/ontology/concepts*', { concepts: [] });
  await mock(page, '**/api/v2/ontology/requirements*', { requirements: [] });
  await mock(page, '**/api/v2/ontology/assertions*', { assertions: [] });
  await mock(page, '**/api/v2/ontology/drift*', { drifted_assertions: [], drifted_chunks: [], pending_decisions: 0, total: 0 });
  await page.goto('/ontology/');
  for (const [tab, text] of [
    ['concepts', 'No concepts in this database.'],
    ['requirements', 'No requirements in this database.'],
    ['assertions', 'No assertions in this database.'],
    ['drift', 'No drifted assertions.'],
  ]) {
    await page.getByRole('button', { name: tab, exact: true }).click();
    await expect(page.locator('tbody')).toHaveText(text);
  }
});

test.describe('Atlas', () => {
  // Facts that were written into the page instead of coming from the database.
  const HARD_CODED = /bge-m3|sqlite-vec|1024차원|~11%|임계값|threshold|ollama|engine\.Search|0번 블록|gasTip/i;

  async function expectNoHardCodedFacts(page) {
    expect(await page.locator('body').innerText()).not.toMatch(HARD_CODED);
    expect(await page.getByRole('textbox').getAttribute('placeholder')).not.toMatch(HARD_CODED);
    for (const { text } of await canvasTexts(page)) expect(text).not.toMatch(HARD_CODED);
  }

  test('model, dimension and explained variance come from the database', async ({ page }) => {
    const payload = await openAtlas(page);
    expect(payload.model).not.toBe('');
    const body = page.locator('body');
    const variance = (payload.evr.reduce((sum, v) => sum + v, 0) * 100).toFixed(1);
    await expect(body).toContainText(`dim ${payload.dim}`);
    await expect(body).toContainText(`model: ${payload.model}`);
    await expect(body).toContainText(`${payload.dim}차원 임베딩`);
    await expectNoHardCodedFacts(page);

    await search(page, 'Alpha');
    await expect(body).toContainText(`설명분산 ${variance}%`);
    await expectNoHardCodedFacts(page);
    for (const view of ['점수 축', '유사도 행렬']) {
      await page.getByRole('button', { name: view }).click();
      await expectNoHardCodedFacts(page);
    }
  });

  test('a hit shows the lines of its symbol, and only the file when they are unknown', async ({ page }) => {
    await openAtlas(page);
    await search(page, 'TestAlpha');
    // TestAlpha is on lines 5 to 9 of testdata/wbs-smoke/main_test.go.
    const hit = page.locator('[class*="hit"]').filter({ hasText: /^\d+TestAlpha/ });
    await expect(hit).toContainText('main_test.go:5-9');

    await search(page, 'Fixture');
    const document = page.locator('[class*="file"]').filter({ hasText: 'README.md' });
    await expect(document.first()).toHaveText(/^README\.md( · \w+)?$/);
    await expect(page.locator('body')).not.toContainText(':1-1');
    await expect(page.locator('body')).not.toContainText('undefined');
  });

  test('changing the result count or language searches again', async ({ page }) => {
    const payload = await openAtlas(page);
    await search(page, 'Alpha');

    const count = page.locator('select').first();
    const byCount = await searchDuring(page, () => count.selectOption('10'));
    expect(byCount.params.get('q')).toBe('Alpha');
    expect(byCount.params.get('k')).toBe('10');

    const language = page.locator('select').nth(1);
    const known = [...new Set(payload.meta.map((m) => m[4]).filter(Boolean))].sort();
    expect((await language.locator('option').allTextContents()).slice(1)).toEqual(known);

    const byLanguage = await searchDuring(page, () => language.selectOption('markdown'));
    expect(byLanguage.params.get('q')).toBe('Alpha');
    expect(byLanguage.params.get('lang')).toBe('markdown');
    for (const h of byLanguage.body.hits) expect(h.language).toBe('markdown');
  });

  test('scores are named for what they are', async ({ page }) => {
    await mock(page, SEARCH, { hits: HITS, query_xyz: null, sim: null, metadata: { mode: 'hybrid' } });
    await openAtlas(page);
    await search(page, 'symbol');
    const first = page.locator('[class*="hit"]').filter({ hasText: 'Symbol0' });
    await expect(first).toContainText('종합 0.780');
    await expect(first).toContainText('코사인 0.561');
    await expect(page.getByText(/검색 순위 순서/)).toBeVisible();

    await page.getByRole('button', { name: '점수 축' }).click();
    const texts = (await canvasTexts(page)).map((t) => t.text);
    expect(texts).toContain('종합 점수 →');
    expect(texts.join(' ')).not.toContain('코사인');
  });

  for (const width of WIDTHS) {
    test(`scores and labels are readable at ${width}px`, async ({ page }) => {
      await page.setViewportSize({ width, height: 768 });
      await mock(page, SEARCH, { hits: HITS, query_xyz: null, sim: null, metadata: { mode: 'hybrid' } });
      await openAtlas(page);
      await search(page, 'symbol');

      const scores = page.locator('[class*="score"]');
      await expect(scores).toHaveCount(HITS.length);
      const rights = await scores.evaluateAll((els) => els.map((el) => el.getBoundingClientRect().right));
      for (const right of rights) expect(right).toBeLessThanOrEqual(width);

      await page.getByRole('button', { name: '점수 축' }).click();
      const labels = (await canvasTexts(page)).filter(({ text }) => / · 0\.\d{3}$/.test(text));
      expect(labels).toHaveLength(5);
      labels.forEach((a, i) => {
        expect(a.text).toContain(`Symbol${i} `);
        expect(a.left).toBeGreaterThanOrEqual(0);
        for (const b of labels.slice(i + 1)) {
          const apart = a.right <= b.left || b.right <= a.left || Math.abs(a.y - b.y) >= 11;
          expect(apart, `"${a.text}" overlaps "${b.text}"`).toBe(true);
        }
      });
    });
  }

  test('labels in the 3D view start with the symbol name', async ({ page }) => {
    await mock(page, PROJECTION, {
      n: 1, xyz: [0, 0, 0], evr: [0.2, 0.1, 0.05], dim: 384, model: 'example-embedder', db: 'mock.db', projection: false,
      meta: [[HITS[0].chunk_id, `${HITS[0].symbol}@internal/retrieval/composer/composer.go:100`, HITS[0].citation.file, 'summary', 'go', 'code', 100, 0, 0]],
      cluster_labels: ['c0:composer'],
      axes: [0, 1, 2].map(() => ({ pos: `${LONG_PATH}:Left, other`, neg: `${LONG_PATH}:Right` })),
    });
    await mock(page, SEARCH, { hits: HITS.slice(0, 1), query_xyz: null, sim: null, metadata: { mode: 'fts' } });
    await openAtlas(page);
    await expect(page.locator('body')).toContainText('384차원 임베딩');
    await search(page, 'symbol');
    const texts = (await canvasTexts(page)).map((t) => t.text);
    expect(texts).toEqual(expect.arrayContaining(['Symbol0 · 0.78', 'PC1+ · Left', 'PC1− · Right']));
    await expect(page.locator('body')).toContainText('설명분산 35.0%');
  });

  test('display settings have names, and the selection explains itself', async ({ page }) => {
    await openAtlas(page);
    await expect(page.getByRole('slider', { name: '점 크기' })).toBeVisible();
    await expect(page.getByRole('checkbox', { name: '검색 시 배경 dim' })).toBeVisible();
    await expect(page.getByText('점을 클릭하면 여기에 정보가 표시됩니다')).toBeVisible();
  });
});
