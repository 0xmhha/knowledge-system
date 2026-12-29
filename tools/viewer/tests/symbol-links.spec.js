// A link to a symbol (/?symbol=<id>) opens it with all its neighbors, also when
// the map leaves the symbol out, and Back leads from there to the map. The spec
// needs the source that ci.yml generates for the large index.
import { test, expect } from '@playwright/test';
import { seedFirstTimeSeen } from './_lib.js';
import { center, expectCenter, expectNoteClear, expectReadable, rowIds, rows, settledMap, sideTotal } from './_focus.js';

const PACKAGE = 'example.com/many';
const TOP_NODES = '**/api/v2/graph/nodes?top=*';
const SMALL_MAP = '100';
const HIDDEN_KINDS = { field: 'Item.Name', constant: 'Limit', variable: 'Latest' };

const id = (name) => `go:${PACKAGE}:${name}`;
const address = (name) => `/?symbol=${encodeURIComponent(id(name))}`;
const isMapSeed = (response) => response.url().includes('/graph/nodes?top=');
const back = (page) => page.locator('.topbar button', { hasText: 'Back' }).click();

let errors;

test.beforeEach(async ({ page }) => {
  errors = [];
  page.on('console', (msg) => { if (msg.type() === 'error') errors.push(`console: ${msg.text()}`); });
  page.on('pageerror', (err) => errors.push(`exception: ${err}`));
  page.on('response', (res) => {
    if (res.status() >= 400) errors.push(`HTTP ${res.status()} ${new URL(res.url()).pathname}`);
  });
  await seedFirstTimeSeen(page);
  await page.addInitScript(() => localStorage.setItem('ckg.viewMode', '2d'));
});

test.afterEach(() => {
  expect(errors).toEqual([]);
});

// openLink opens the address of a symbol and checks that the map leaves the
// symbol out.
async function openLink(page, name) {
  const seed = page.waitForResponse(isMapSeed);
  await page.goto(address(name));
  await expectCenter(page, id(name));
  const { nodes } = await (await seed).json();
  expect(nodes.map((n) => n.id)).not.toContain(id(name));
}

const SHOWN_BY_DEFAULT = (edge) => ['calls', 'uses_type'].includes(edge.type);

// neighborsOf asks the server for the neighbors on both sides, over all edges or
// some of them.
async function neighborsOf(request, name, isShown = () => true) {
  const answer = await request.post('/api/v2/graph/edges', { data: { node_ids: [id(name)] } });
  const edges = (await answer.json()).edges.filter(isShown);
  return {
    in: [...new Set(edges.filter((e) => e.dst === id(name)).map((e) => e.src))],
    out: [...new Set(edges.filter((e) => e.src === id(name)).map((e) => e.dst))],
  };
}

// expectMap checks that the map is in view: uncovered, laid out and framed.
async function expectMap(page) {
  await expect(center(page)).toHaveCount(0);
  await expect(page.locator('.canvas-host')).toHaveClass(/viewer-ready/, { timeout: 45000 });
  await expect(page.locator('.canvas-host')).toHaveAttribute('data-rendered-nodes', /^[1-9]/);
  const { screen } = await settledMap(page);
  const { width, height } = await page.locator('.canvas-host').boundingBox();
  const points = Object.values(screen);
  const inView = points.filter(([x, y]) => x >= 0 && x <= width && y >= 0 && y <= height);
  expect(inView.length / points.length).toBeGreaterThan(0.9);
}

for (const [kind, name] of Object.entries(HIDDEN_KINDS)) {
  test(`opens a ${kind}, a kind that is hidden by default, and shows its neighbors`, async ({ page, request }) => {
    await page.setViewportSize({ width: 1024, height: 768 });
    await openLink(page, name);
    await expect(page.locator('.node-detail')).toContainText(`${PACKAGE}:${name}`);
    // Its edges are of a kind that is off by default.
    const show = page.getByRole('button', { name: 'Show them' });
    await expect(page.locator('[data-focus-view]')).toContainText('Filters hide all 2 connections');
    await expectReadable(page);
    await expectNoteClear(page);
    await page.locator('.canvas-legend-trigger').click();
    await expectNoteClear(page);

    // The neighbors are loaded, so showing them does not ask for them again.
    const asked = [];
    page.on('request', (r) => {
      if (r.method() === 'POST' && r.url().endsWith('/graph/nodes')) asked.push(...r.postDataJSON().ids);
    });
    await show.click();
    await expect(show).toHaveCount(0);
    const expected = await neighborsOf(request, name);
    expect(expected.in).toHaveLength(2);
    expect((await rowIds(page, 'in')).toSorted()).toEqual(expected.in.toSorted());
    expect((await rowIds(page, 'out')).toSorted()).toEqual(expected.out.toSorted());
    expect(asked.filter((n) => expected.in.includes(n))).toEqual([]);
  });
}

test('opens a symbol outside the map with all its neighbors', async ({ page, request }) => {
  await page.addInitScript((limit) => localStorage.setItem('ckg.nodeLimit', limit), SMALL_MAP);
  await openLink(page, 'F250');
  const expected = await neighborsOf(request, 'F250', SHOWN_BY_DEFAULT);
  expect((await rowIds(page, 'in')).toSorted()).toEqual(expected.in.toSorted());
  expect((await rowIds(page, 'out')).toSorted()).toEqual(expected.out.toSorted());
});

test('loads every neighbor of a symbol, also those outside the map', async ({ page, request }) => {
  await page.addInitScript((limit) => localStorage.setItem('ckg.nodeLimit', limit), SMALL_MAP);
  await page.goto(address('Shared'));
  await expectCenter(page, id('Shared'));
  const expected = await neighborsOf(request, 'Shared', SHOWN_BY_DEFAULT);
  expect(expected.in.length).toBeGreaterThan(Number(SMALL_MAP));
  expect(await sideTotal(page, 'in')).toBe(expected.in.length);
  expect(await sideTotal(page, 'out')).toBe(expected.out.length);
});

test('each of several links opens its own symbol', async ({ page }) => {
  const names = ['F5', 'Limit', 'F9'];
  await page.route('**/api/v2/ontology/assertions*', (route) => route.fulfill({
    json: {
      assertions: names.map((name) => ({
        assertion_id: `as-${name}`, concept_id: 'c', symbol_id: id(name), predicate: 'IMPLEMENTED_BY',
        confidence: 1, status: 'verified', drift_status: 'fresh', created_at: 1,
      })),
      total: names.length, total_matching: names.length,
    },
  }));
  await page.goto(address('F20'));
  for (const name of names) {
    await page.getByRole('link', { name: 'Ontology', exact: true }).click();
    await page.getByRole('button', { name: 'assertions' }).click();
    await page.getByRole('link', { name: id(name), exact: true }).click();
    await expectCenter(page, id(name));
  }
});

test('the Graph tab returns to what the user left, not to the symbol of the address', async ({ page }) => {
  const visitOntology = async () => {
    await page.getByRole('link', { name: 'Ontology', exact: true }).click();
    await expect(page.getByRole('heading', { name: 'Ontology Explorer (Read-Only)' })).toBeVisible();
    await page.getByRole('link', { name: 'Graph', exact: true }).click();
  };
  await page.goto(address('F5'));
  await expectCenter(page, id('F5'));
  await rows(page, 'out').first().click();
  await expectCenter(page, id('F6'));
  await visitOntology();
  await expectCenter(page, id('F6'));

  await page.keyboard.press('Escape');
  await expect(center(page)).toHaveCount(0);
  await visitOntology();
  await expectMap(page);
});

test.describe('Back', () => {
  test('leads from a typed address to the map', async ({ page }) => {
    await openLink(page, 'Limit');
    await back(page);
    await expectMap(page);
    await expect(page.locator('.node-detail')).toContainText('No node selected');
  });

  test('leads to the map also while it is still loading', async ({ page }) => {
    let answer;
    const held = new Promise((resolve) => { answer = resolve; });
    await page.route(TOP_NODES, async (route) => { await held; await route.continue(); });
    await page.goto(address('Limit'));
    await expectCenter(page, id('Limit'));
    await back(page);
    await expect(center(page)).toHaveCount(0);
    answer();
    await expectMap(page);
  });

  test('leads through the nodes picked since to the map', async ({ page }) => {
    await page.goto(address('F5'));
    await expectCenter(page, id('F5'));
    await rows(page, 'out').first().click();
    await expectCenter(page, id('F6'));
    await back(page);
    await expectCenter(page, id('F5'));
    await back(page);
    await expectMap(page);
  });

  test('of the browser returns to the page with the link', async ({ page }) => {
    await page.goto('/ontology/');
    await page.goto(address('Limit'));
    await expectCenter(page, id('Limit'));
    await page.goBack();
    await expect(page.getByRole('heading', { name: 'Ontology Explorer (Read-Only)' })).toBeVisible();
    await page.goForward();
    await expectCenter(page, id('Limit'));
  });
});
