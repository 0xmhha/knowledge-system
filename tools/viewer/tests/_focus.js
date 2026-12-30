// Helpers for specs that use the focus view: the selected node with its
// neighbors, drawn over the map.
import { expect } from '@playwright/test';

export const EDGES_URL = '**/api/v2/graph/edges';

export async function boot(page, { view = '2d', storage = {} } = {}) {
  await page.addInitScript((entries) => {
    for (const [k, v] of Object.entries(entries)) localStorage.setItem(k, v);
  }, { 'ckg.viewMode': view, ...storage });
  await page.goto('/');
  await expect(page.locator('.canvas-host')).toHaveClass(/viewer-ready/, { timeout: 45000 });
  await expect(page.locator('.node-list .item').first()).toBeVisible({ timeout: 30000 });
}

export const center = (page) => page.locator('[data-focus-center]');
export const centerId = (page) => center(page).getAttribute('data-focus-center');
export const sideTotal = async (page, side) =>
  Number(await page.locator(`[data-focus-side="${side}"]`).getAttribute('data-total'));
export const rows = (page, side) => page.locator(`[data-focus-node][data-side="${side}"]`);
export const rowIds = (page, side) =>
  rows(page, side).evaluateAll((els) => els.map((el) => el.dataset.focusNode));
export const candidateId = (page, side) =>
  page.locator(`[data-side="${side}"][data-candidate]`).getAttribute('data-focus-node');

// expectCenter waits until a node stands in the middle with all its neighbors.
export async function expectCenter(page, id) {
  await expect(center(page)).toHaveAttribute('data-focus-center', id);
  await expect(page.locator('[data-focus-view="ready"]')).toBeVisible();
}

// search finds a symbol by name and clicks its row in the list.
export async function search(page, query, qualifiedName) {
  await page.locator('input.search').fill(query);
  await page.locator(`.node-list .item[title="${qualifiedName}"]`).first().click();
}

// readPicture returns the boxes on screen of all names and nodes, and the area
// they may use, once a slide has ended.
export function readPicture(page) {
  return page.evaluate(async () => {
    await Promise.all(document.getAnimations().map((a) => a.finished));
    const edges = ({ left, top, right, bottom }) => ({ left, top, right, bottom });
    const box = (el) => edges(el.getBoundingClientRect());
    const all = (selector) => [...document.querySelectorAll(selector)];
    const strip = (selector) => document.querySelector(selector)?.getBoundingClientRect();
    const view = document.querySelector('[data-focus-view]').getBoundingClientRect();
    const walk = strip('[data-walk]');
    return {
      names: all('[data-focus-name], [data-focus-heading], [data-focus-place]').map((el) => ({
        text: el.lastChild.textContent, size: Number(getComputedStyle(el).fontSize.replace('px', '')) *
          el.getScreenCTM().a, isName: 'focusName' in el.dataset, ...box(el),
      })),
      // One box per line of text.
      notes: all('[data-focus-note]').flatMap((el) => [...el.getClientRects()].map(edges)),
      marks: all('[data-focus-node] > path, [data-focus-side] [role="button"]').map(box),
      center: box(document.querySelector('[data-focus-center] > rect')),
      legend: box(document.querySelector('.canvas-legend, .canvas-legend-trigger')),
      area: { left: view.left, right: view.right, top: walk.bottom, bottom: view.bottom },
    };
  });
}

const overlaps = (a, b) =>
  Math.min(a.right, b.right) - Math.max(a.left, b.left) > 0.5 &&
  Math.min(a.bottom, b.bottom) - Math.max(a.top, b.top) > 0.5;

// expectNoteClear checks that nothing covers the note about hidden neighbors and
// its button.
export async function expectNoteClear(page) {
  const { names, notes, marks, center: card, legend, area } = await readPicture(page);
  expect(notes.length).toBeGreaterThan(0);
  for (const [i, note] of notes.entries()) {
    expect(note.left).toBeGreaterThanOrEqual(area.left);
    expect(note.right).toBeLessThanOrEqual(area.right);
    expect(note.bottom).toBeLessThanOrEqual(area.bottom);
    for (const other of [legend, card, ...names, ...marks, ...notes.slice(i + 1)]) {
      expect(overlaps(note, other), `the note on ${other.text ?? 'something else'}`).toBe(false);
    }
  }
}

// expectReadable checks that a person can read every name in the picture.
export async function expectReadable(page) {
  const { names, marks, center: card, legend, area } = await readPicture(page);
  expect(names.length).toBeGreaterThan(0);
  for (const [i, name] of names.entries()) {
    expect(name.size, `size of ${name.text}`).toBeGreaterThanOrEqual(12);
    expect(name.left, `left of ${name.text}`).toBeGreaterThanOrEqual(area.left);
    expect(name.right, `right of ${name.text}`).toBeLessThanOrEqual(area.right);
    expect(name.top, `top of ${name.text}`).toBeGreaterThanOrEqual(area.top);
    expect(name.bottom, `bottom of ${name.text}`).toBeLessThanOrEqual(area.bottom);
    expect(overlaps(name, legend), `${name.text} under the legend`).toBe(false);
    for (const other of [...names.slice(i + 1), ...marks]) {
      expect(overlaps(name, other), `${name.text} on ${other.text ?? 'a node or button'}`).toBe(false);
    }
  }
  expect(Math.abs((card.left + card.right) / 2 - (area.left + area.right) / 2)).toBeLessThan(2);
  const share = ((card.top + card.bottom) / 2 - area.top) / (area.bottom - area.top);
  expect(share).toBeGreaterThan(0.35);
  expect(share).toBeLessThan(0.65);
}

// reactRoot returns the root of the component tree. Its "current" is the tree on
// the screen. React keeps a second, older one, and a DOM element may point to that.
export const reactRoot = (page) => page.evaluateHandle(() => {
  const host = document.querySelector('.canvas-host');
  let fiber = host[Object.keys(host).find((k) => k.startsWith('__reactFiber'))];
  while (fiber.return) fiber = fiber.return;
  return fiber.stateNode;
});

// mapState reads the node positions and the camera from the component that owns
// the canvas. Nothing in the DOM shows them.
export async function mapState(page) {
  return page.evaluate((root) => {
    const fibers = [root.current];
    let nodes = null;
    let graph = null;
    while (fibers.length > 0 && !(nodes && graph)) {
      const fiber = fibers.pop();
      for (let hook = fiber.memoizedState; hook && 'next' in Object(hook); hook = hook.next) {
        const value = hook.memoizedState?.current;
        if (Array.isArray(value?.nodes) && Array.isArray(value.links)) nodes = value.nodes;
        if (value?.d3Force && (value.centerAt || value.cameraPosition)) graph = value;
      }
      if (fiber.sibling) fibers.push(fiber.sibling);
      if (fiber.child) fibers.push(fiber.child);
    }
    const round = (v) => Math.round((v ?? 0) * 100) / 100;
    const point = (p) => [round(p.x), round(p.y), round(p.z)];
    return {
      camera: graph.centerAt
        ? [...point(graph.centerAt()), round(graph.zoom())]
        : [...point(graph.cameraPosition()), ...point(graph.cameraPosition().lookAt ?? {})],
      nodes: Object.fromEntries(nodes.map((n) => [n.id, point(n)])),
      // screen holds the points of the canvas at which the nodes are drawn.
      screen: Object.fromEntries(nodes.map((n) => {
        const at = graph.graph2ScreenCoords(n.x, n.y, n.z);
        return [n.id, [at.x, at.y]];
      })),
    };
  }, await reactRoot(page));
}

// settledMap waits until the layout of the map has come to rest.
export async function settledMap(page) {
  let last = null;
  await expect.poll(async () => {
    const now = JSON.stringify(await mapState(page));
    const isStill = now === last;
    last = now;
    return isStill;
  }, { timeout: 45000, intervals: [700] }).toBe(true);
  return mapState(page);
}

// loneliestNode finds the node on the canvas with the most free space around
// it, so that a click there cannot mean another node, and where to click.
export async function loneliestNode(page) {
  const { screen } = await settledMap(page);
  const host = await page.locator('.canvas-host').boundingBox();
  const legend = await page.locator('.canvas-legend, .canvas-legend-trigger').boundingBox();
  const margin = 40;
  const all = Object.entries(screen).map(([id, [x, y]]) => ({ id, x: host.x + x, y: host.y + y }));
  const free = all.filter(({ x, y }) =>
    x > host.x + margin && y > host.y + margin &&
    x < host.x + host.width - margin && y < host.y + host.height - margin &&
    !(x > legend.x - margin && y > legend.y - margin));
  const space = (n) => Math.min(...all.filter((o) => o.id !== n.id).map((o) => Math.hypot(o.x - n.x, o.y - n.y)));
  return free.map((n) => ({ ...n, space: space(n) })).sort((a, b) => b.space - a.space)[0];
}

const DARK_RING = [0x00, 0xdd, 0xff];

// hasRing looks for the ring that marks the last selected node on the map.
export async function hasRing(page, nodeId, color = DARK_RING) {
  return page.evaluate(([root, wanted, [r, g, b]]) => {
    const canvas = document.querySelector('.map-layer canvas');
    const context = canvas.getContext('2d');
    if (context) {
      const { data } = context.getImageData(0, 0, canvas.width, canvas.height);
      for (let i = 0; i < data.length; i += 4) {
        if (data[i] === r && data[i + 1] === g && data[i + 2] === b) return true;
      }
      return false;
    }
    const fibers = [root.current];
    while (fibers.length > 0) {
      const fiber = fibers.pop();
      for (let hook = fiber.memoizedState; hook && 'next' in Object(hook); hook = hook.next) {
        const node = hook.memoizedState?.current?.nodes?.find?.((n) => n.id === wanted);
        if (node) return node.__threeObj.children.some((c) => c.isSprite && c.visible);
      }
      if (fiber.sibling) fibers.push(fiber.sibling);
      if (fiber.child) fibers.push(fiber.child);
    }
    return false;
  }, [await reactRoot(page), nodeId, color]);
}
