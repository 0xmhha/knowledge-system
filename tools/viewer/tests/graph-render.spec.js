// The graph must actually draw what it loads. The numbers of the canvas come
// from its data attributes, the loaded ones from the bottom bar.
//
// The spec runs against any index. VIEWER_MIN_NODES makes it fail when the
// index is smaller than the caller expects, so that the run which is meant to
// cover several request batches cannot silently shrink to one.
import process from 'node:process';
import { test, expect } from '@playwright/test';
import { settledMap } from './_focus.js';
import { seedFirstTimeSeen } from './_lib.js';

const MIN_NODES = Number(process.env.VIEWER_MIN_NODES || 1);
const MAX_IDS_PER_REQUEST = 256; // maxPostIDs in pkg/viewerapi/graph_handlers.go
const MAX_REQUESTS_IN_FLIGHT = 4;
const CALLABLE_RGB = [0x19, 0x7e, 0xf7]; // src/lib/nodeKinds.ts
const EDGES_URL = '**/api/v2/graph/edges';
const NODES_URL = '**/api/v2/graph/nodes?*';

function trackErrors(page) {
  const errors = [];
  page.on('console', (msg) => {
    if (msg.type() === 'error') errors.push(`console: ${msg.text()}`);
  });
  page.on('pageerror', (err) => errors.push(`page: ${err}`));
  page.on('response', (res) => {
    if (res.url().includes('/api/') && res.status() >= 400) {
      errors.push(`HTTP ${res.status()} ${res.request().method()} ${res.url()}`);
    }
  });
  return errors;
}

function trackEdgeRequests(page) {
  const seen = { sizes: [], inFlight: 0, maxInFlight: 0 };
  const isEdgePost = (req) =>
    req.method() === 'POST' && new URL(req.url()).pathname === '/api/v2/graph/edges';
  page.on('request', (req) => {
    if (!isEdgePost(req)) return;
    seen.sizes.push(req.postDataJSON().node_ids.length);
    seen.inFlight++;
    seen.maxInFlight = Math.max(seen.maxInFlight, seen.inFlight);
  });
  const done = (req) => { if (isEdgePost(req)) seen.inFlight--; };
  page.on('requestfinished', done);
  page.on('requestfailed', done);
  return seen;
}

async function boot(page, viewMode, storage = {}) {
  await page.addInitScript((entries) => {
    for (const [k, v] of Object.entries(entries)) localStorage.setItem(k, v);
  }, { 'ckg.viewMode': viewMode, ...storage });
  await page.goto('/');
  await expect(page.locator('.canvas-host canvas').first()).toBeVisible({ timeout: 30000 });
  await expect(page.locator('.canvas-host')).toHaveClass(/viewer-ready/, { timeout: 45000 });
  await expect.poll(async () => (await loaded(page)).nodes, { timeout: 30000 }).toBeGreaterThan(0);
}

// loaded reads the bottom bar: nodes and edges in the current view, whether or
// not the filters let them through. The bar names them apart from the drawn ones
// only when the two differ.
async function loaded(page) {
  const text = (await page.locator('.bottombar').textContent()) ?? '';
  const m = text.match(/\((\d+) \/ (\d+) loaded\)/) ?? text.match(/(\d+) nodes \/ (\d+) edges/);
  return { nodes: Number(m?.[1] ?? 0), edges: Number(m?.[2] ?? 0) };
}

async function rendered(page) {
  const host = page.locator('.canvas-host');
  return {
    nodes: Number(await host.getAttribute('data-rendered-nodes')),
    edges: Number(await host.getAttribute('data-rendered-edges')),
  };
}

const renderedNodes = (page) => async () => (await rendered(page)).nodes;

// detachedEdges counts the edges whose endpoint is no longer the node object in
// the graph. The canvas draws such an edge where its former endpoint was, apart
// from the node. Nothing in the DOM shows this, so the data comes from the
// component that owns the canvas.
async function detachedEdges(page) {
  return page.evaluate(() => {
    const host = document.querySelector('.canvas-host');
    const fibers = [host[Object.keys(host).find((k) => k.startsWith('__reactFiber'))]];
    while (fibers.length > 0) {
      const fiber = fibers.pop();
      for (let hook = fiber.memoizedState; hook && 'next' in Object(hook); hook = hook.next) {
        const data = hook.memoizedState?.current;
        if (!Array.isArray(data?.nodes) || !Array.isArray(data.links)) continue;
        const nodes = new Set(data.nodes);
        return data.links.filter((l) => !nodes.has(l.source) || !nodes.has(l.target)).length;
      }
      if (fiber.sibling) fibers.push(fiber.sibling);
      if (fiber.child) fibers.push(fiber.child);
    }
    throw new Error('graph data not found');
  });
}

async function openKindGroup(page, label) {
  const group = page.locator('.node-type-group').filter({
    has: page.locator('.node-type-group-label', { hasText: new RegExp(`^${label}$`) }),
  });
  await group.locator('.node-type-group-label').click();
  return group;
}

test.beforeEach(async ({ page }) => {
  await seedFirstTimeSeen(page);
});

for (const view of ['2d', '3d']) {
  test.describe(`Graph canvas in ${view}`, () => {
    test('draws every loaded node, and edges, without errors', async ({ page }) => {
      const errors = trackErrors(page);
      const requests = trackEdgeRequests(page);
      await boot(page, view);

      const inView = await loaded(page);
      expect(inView.nodes).toBeGreaterThanOrEqual(MIN_NODES);
      await expect.poll(renderedNodes(page)).toBe(inView.nodes);
      const drawn = await rendered(page);
      expect(drawn.edges).toBeGreaterThan(0);
      expect(drawn.edges).toBeLessThanOrEqual(inView.edges);

      expect(Math.max(...requests.sizes)).toBeLessThanOrEqual(MAX_IDS_PER_REQUEST);
      expect(requests.sizes.reduce((a, b) => a + b, 0)).toBeGreaterThanOrEqual(inView.nodes);
      expect(requests.maxInFlight).toBeLessThanOrEqual(MAX_REQUESTS_IN_FLIGHT);
      expect(errors).toEqual([]);
    });

    test('hiding a node kind removes its nodes, showing it brings them back', async ({ page }) => {
      await boot(page, view);
      const all = (await loaded(page)).nodes;
      await expect.poll(renderedNodes(page)).toBe(all);

      const group = await openKindGroup(page, 'Declarations');
      const callable = group.getByRole('checkbox', { name: 'Callable' });
      await callable.uncheck();
      await expect.poll(renderedNodes(page)).toBeLessThan(all);
      await callable.check();
      await expect.poll(renderedNodes(page)).toBe(all);
    });

    test('a filter saved under the former type names hides nothing', async ({ page }) => {
      await boot(page, view, {
        'ckg.nodeTypeWhitelist': JSON.stringify(['Function', 'Method', 'Struct', 'Package']),
      });
      const inView = await loaded(page);
      await expect.poll(renderedNodes(page)).toBe(inView.nodes);
    });
  });
}

test('the 2D canvas shows callable-coloured pixels', async ({ page }) => {
  await boot(page, '2d');
  await expect.poll(() => page.evaluate(([r, g, b]) => {
    const canvas = document.querySelector('.canvas-host canvas');
    const { data } = canvas.getContext('2d').getImageData(0, 0, canvas.width, canvas.height);
    let n = 0;
    for (let i = 0; i < data.length; i += 4) {
      if (data[i] === r && data[i + 1] === g && data[i + 2] === b && data[i + 3] === 255) n++;
    }
    return n;
  }, CALLABLE_RGB), { timeout: 10000 }).toBeGreaterThan(20);
});

test('the Packages list holds modules only, or is absent', async ({ page, request }) => {
  const res = await request.get('/api/v2/graph/nodes?limit=100000');
  const modules = (await res.json()).nodes.filter((n) => n.type === 'module');
  await boot(page, '2d');
  await expect(page.locator('.node-list .item').first()).toBeVisible();

  const section = page.locator('.pkg-section');
  if (modules.length === 0) {
    await expect(section).toHaveCount(0);
    return;
  }
  await expect(section.locator('.pkg-section-count')).toHaveText(String(modules.length));
  const names = new Set(modules.map((n) => n.qualified_name));
  const titles = await section.locator('.pkg-item').evaluateAll((els) => els.map((e) => e.title));
  expect(titles.length).toBeGreaterThan(0);
  expect(titles.filter((t) => !names.has(t))).toEqual([]);
});

test('a hidden-by-default kind is fetched when it is switched on', async ({ page, request }) => {
  const res = await request.get('/api/v2/graph/nodes?kind=field&limit=1');
  test.skip((await res.json()).nodes.length === 0, 'this index has no fields');
  await boot(page, '2d');
  const before = (await loaded(page)).nodes;

  const group = await openKindGroup(page, 'Members');
  await group.getByRole('checkbox', { name: 'Field' }).check();
  await expect.poll(async () => (await loaded(page)).nodes).toBeGreaterThan(before);
  await expect.poll(async () => (await rendered(page)).nodes).toBe((await loaded(page)).nodes);

  // The choice survives a reload.
  await page.reload();
  await expect.poll(async () => (await loaded(page)).nodes).toBeGreaterThan(before);
});

test('nodes that are loaded again stay attached to their edges', async ({ page }) => {
  await boot(page, '3d');
  expect(await detachedEdges(page)).toBe(0);
  const title = await page.locator('.node-list .item').first().getAttribute('title');
  const searched = page.waitForResponse((res) => new URL(res.url()).searchParams.has('q'));
  await page.locator('.search').fill(title.match(/\w+$/)[0]);
  await searched;
  await expect(page.locator('.node-list .title', { hasText: 'Search Results' })).toBeVisible();
  await page.waitForTimeout(1000); // the canvas takes the reloaded nodes in later
  expect(await detachedEdges(page)).toBe(0);
});

test('the canvas stays hidden until there is a graph to show', async ({ page }) => {
  // Longer than the layout runs on an empty canvas.
  const EDGE_DELAY_MS = 3500;
  await page.route(EDGES_URL, async (route) => {
    await new Promise((resolve) => setTimeout(resolve, EDGE_DELAY_MS));
    await route.continue();
  });
  await page.addInitScript(() => localStorage.setItem('ckg.viewMode', '2d'));
  await page.goto('/');
  await expect(page.locator('.canvas-host')).toHaveClass(/viewer-ready/, { timeout: 45000 });
  expect((await rendered(page)).nodes).toBeGreaterThan(0);
});

test('framing the map before its nodes have a position does not lose it', async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('ckg.viewMode', '2d');
    // The canvas gives new nodes a position after a timer of 1 ms. Making it
    // longer leaves time to frame the map before that.
    const { setTimeout } = window;
    window.setTimeout = (run, ms, ...args) => setTimeout(run, ms === 1 ? 1000 : ms, ...args);
  });
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  await page.route(NODES_URL, async (route) => { await held; await route.continue(); });
  await page.goto('/');
  await expect(page.locator('.canvas-host canvas').first()).toBeVisible({ timeout: 30000 });
  release();
  await expect.poll(renderedNodes(page), { timeout: 30000 }).toBeGreaterThan(0);
  await page.keyboard.press('0');
  await expect(page.locator('.canvas-host')).toHaveClass(/viewer-ready/, { timeout: 45000 });

  const { screen } = await settledMap(page);
  const { width, height } = await page.locator('.canvas-host').boundingBox();
  const points = Object.values(screen);
  const inView = points.filter(([x, y]) => x >= 0 && x <= width && y >= 0 && y <= height);
  expect(inView.length / points.length).toBeGreaterThan(0.9);
});

test('edge group badges add up to the edge count of the index', async ({ page, request }) => {
  const counts = (await (await request.get('/api/v2/graph/edges/counts')).json()).counts;
  const total = Object.values(counts).reduce((a, b) => a + b, 0);
  await boot(page, '2d');
  await expect.poll(async () => {
    const titles = await page.locator('.graph-pill').evaluateAll((els) => els.map((e) => e.title));
    return titles
      .map((t) => Number((t.match(/([\d,]+) edges total/)?.[1] ?? '0').replaceAll(',', '')))
      .reduce((a, b) => a + b, 0);
  }).toBe(total);
});

test('a failed edge request is shown, and the nodes stay', async ({ page }) => {
  await page.route(EDGES_URL, (route) => route.fulfill({ status: 500, json: { error: 'internal' } }));
  await boot(page, '2d');
  const alert = page.locator('.load-error-banner');
  await expect(alert).toBeVisible();
  await expect(alert).toContainText('Could not load edges');
  const inView = await loaded(page);
  await expect.poll(renderedNodes(page)).toBe(inView.nodes);
  expect((await rendered(page)).edges).toBe(0);

  await alert.getByRole('button', { name: 'Dismiss error' }).click();
  await expect(alert).toHaveCount(0);
});

test('a failed node request is shown', async ({ page }) => {
  await page.route(NODES_URL, (route) => route.fulfill({ status: 500, json: { error: 'internal' } }));
  await page.goto('/');
  await expect(page.locator('.load-error-banner')).toContainText('Could not load the graph');
});

test('kinds the viewer does not know are drawn and listed', async ({ page }) => {
  await page.route(NODES_URL, async (route) => {
    const res = await route.fetch();
    const body = await res.json();
    const node = body.nodes.find((n) => n.type === 'callable');
    if (node) node.type = 'widget';
    await route.fulfill({ response: res, json: body });
  });
  await page.route('**/api/v2/graph/edges/counts', (route) =>
    route.fulfill({ json: { counts: { calls: 7, teleports: 5 } } }));
  await page.route(EDGES_URL, async (route) => {
    const res = await route.fetch();
    const body = await res.json();
    for (const e of body.edges) if (e.type === 'calls') e.type = 'teleports';
    await route.fulfill({ response: res, json: body });
  });
  await boot(page, '2d');

  const all = (await loaded(page)).nodes;
  await expect.poll(renderedNodes(page)).toBe(all);
  expect((await rendered(page)).edges).toBeGreaterThan(0);
  await expect(page.locator('.graph-pill', { hasText: 'Other' })).toContainText('5');

  const group = await openKindGroup(page, 'Other');
  await group.getByRole('checkbox', { name: 'widget' }).uncheck();
  await expect.poll(renderedNodes(page)).toBe(all - 1);
});
