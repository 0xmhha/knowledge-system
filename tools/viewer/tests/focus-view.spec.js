// Selecting a node shows it with its neighbors, and the arrow keys walk from
// node to node. The spec needs the source that ci.yml generates: F1 to F301,
// where every F calls the next one and Shared.
import { test, expect } from '@playwright/test';
import { seedFirstTimeSeen } from './_lib.js';
import {
  boot, candidateId, center, centerId, EDGES_URL, expectCenter, expectNoteClear, expectReadable, hasRing,
  loneliestNode, mapState, readPicture, rowIds, rows, search, settledMap, sideTotal,
} from './_focus.js';

const PACKAGE = 'example.com/many';
const CALLERS_OF_SHARED = 300;
const PAGE_SIZE = 8;

const id = (name) => `go:${PACKAGE}:${name}`;
const open = async (page, name) => {
  await search(page, name, `${PACKAGE}:${name}`);
  await expectCenter(page, id(name));
};
const press = (page, key) => page.keyboard.press(key);
const walkButton = (page, side) => page.locator(`[data-walk="${side}"]`);

test.beforeEach(async ({ page }) => {
  await seedFirstTimeSeen(page);
});

test.describe('Picture', () => {
  for (const viewport of [{ width: 1440, height: 900 }, { width: 1024, height: 768 }]) {
    test(`is readable at ${viewport.width}x${viewport.height}`, async ({ page }) => {
      await page.setViewportSize(viewport);
      await boot(page);
      for (const name of ['F5', 'Shared', 'Item', 'Again', 'Ping']) {
        await open(page, name);
        await expectReadable(page);
      }
      // Closing the panel or opening the legend leaves a new area to fit.
      await page.locator('.topbar-detail-toggle').click();
      await expect.poll(async () => (await readPicture(page)).area.right).toBe(viewport.width);
      await expectReadable(page);
      await page.locator('.canvas-legend-trigger').click();
      await expectReadable(page);
    });
  }

  test('keeps headings apart from the page buttons in large type', async ({ page }) => {
    await page.setViewportSize({ width: 1024, height: 768 });
    await boot(page, { storage: { 'ckg.fontSize': 'L' } });
    await open(page, 'Shared');
    await press(page, 'ArrowLeft');
    await press(page, 'ArrowRight');
    await expectCenter(page, id('Shared'));
    await expectReadable(page);
  });

  test('the heading of a side that is off fits in large type', async ({ page }) => {
    await page.setViewportSize({ width: 1024, height: 768 });
    await boot(page, { storage: { 'ckg.fontSize': 'L' } });
    for (const [name, direction, off] of [
      ['Shared', 'Incoming', 'Outgoing off'], ['F5', 'Outgoing', 'Incoming off'], ['Item', 'Outgoing', 'Incoming off'],
    ]) {
      await open(page, name);
      await page.locator('.trace-controls button', { hasText: direction }).click();
      await expect(page.locator('[data-focus-side]').filter({ hasText: off })).toHaveCount(1);
      await expectReadable(page);
      const outside = await page.locator('[data-focus-side]').evaluateAll((sides) => sides.filter((side) => {
        const frame = side.querySelector('rect').getBoundingClientRect();
        const title = side.querySelector('[data-focus-heading]').getBoundingClientRect();
        return title.left < frame.left || title.right > frame.right;
      }).map((side) => side.dataset.focusSide));
      expect(outside, name).toEqual([]);
    }
  });

  for (const viewport of [{ width: 1440, height: 900 }, { width: 1024, height: 768 }]) {
    test(`shows the whole tooltip of the last row at ${viewport.width}x${viewport.height}`, async ({ page }) => {
      await page.setViewportSize(viewport);
      await boot(page);
      await open(page, 'Shared');
      for (const row of [rows(page, 'in').nth(PAGE_SIZE - 1), rows(page, 'in').first()]) {
        await row.hover();
        const tooltip = page.locator('[data-focus-view] [role="tooltip"]');
        await expect(tooltip).toContainText('many.go');
        await expect(tooltip).toContainText('calls');
        const [tip, target, area] = await Promise.all(
          [tooltip, row, page.locator('[data-focus-view]')].map((l) => l.boundingBox()));
        expect(tip.y).toBeGreaterThanOrEqual(area.y);
        expect(tip.y + tip.height).toBeLessThanOrEqual(area.y + area.height);
        expect(tip.y + tip.height <= target.y + 2 || tip.y >= target.y + target.height - 2).toBe(true);
      }
    });
  }

  test('shows the totals of the API and names what the filters hide', async ({ page, request }) => {
    await boot(page);
    const answer = await request.post('/api/v2/graph/edges', { data: { node_ids: [id('Shared')] } });
    const { edges } = await answer.json();
    const shown = edges.filter((e) => ['calls', 'uses_type'].includes(e.type) && e.src !== e.dst);
    const distinct = (list) => new Set(list).size;

    await open(page, 'Shared');
    expect(await sideTotal(page, 'in')).toBe(distinct(shown.filter((e) => e.dst === id('Shared')).map((e) => e.src)));
    expect(await sideTotal(page, 'out')).toBe(distinct(shown.filter((e) => e.src === id('Shared')).map((e) => e.dst)));
    expect(await sideTotal(page, 'in')).toBe(CALLERS_OF_SHARED);
    await expect(page.locator('[data-focus-side="in"]')).toContainText(`1–${PAGE_SIZE} of ${CALLERS_OF_SHARED}`);
    await expect(page.locator('[data-focus-hidden="1"]')).toContainText('reads field');
  });

  test('draws one line per neighbor, and recursion as a mark', async ({ page }) => {
    await boot(page);
    await open(page, 'F5');
    await expect(page.locator('[data-focus-edge]')).toHaveCount(4);
    expect(await rowIds(page, 'in')).toEqual([id('F4')]);
    expect(await rowIds(page, 'out')).toEqual([id('F6'), id('Shared'), id('Item')]);
    await expect(rows(page, 'out').last()).toContainText('uses type');

    await open(page, 'Again');
    await expect(page.locator('[data-focus-self]')).toHaveText(/calls itself/);
    expect([await sideTotal(page, 'in'), await sideTotal(page, 'out')]).toEqual([0, 0]);
    await expect(page.locator('[data-focus-view]')).toContainText('No connections to other symbols');
  });

  test('keeps the selected node when the filters hide its kind', async ({ page }) => {
    await boot(page, { storage: { 'ckg.hiddenNodeKinds.v1': JSON.stringify(['callable', 'field']) } });
    await open(page, 'F5');
    expect(await rowIds(page, 'out')).toEqual([id('Item')]);
    await expect(page.locator('[data-focus-hidden="3"]')).toContainText('Callable');
  });

  test('is on screen within half a second and then stands still', async ({ page }) => {
    await boot(page);
    // The first selection loads the data; the second needs no server.
    await open(page, 'Shared');
    await press(page, 'Escape');
    await expect(center(page)).toHaveCount(0);
    const start = Date.now();
    await page.locator(`.node-list .item[title="${PACKAGE}:Shared"]`).click();
    await expectCenter(page, id('Shared'));
    const first = await readPicture(page);
    expect(Date.now() - start).toBeLessThan(500);
    await page.waitForTimeout(2000);
    expect(await readPicture(page)).toEqual(first);
  });

  test('moves without a slide when the user asked for less motion', async ({ page }) => {
    await page.emulateMedia({ reducedMotion: 'reduce' });
    await boot(page);
    await open(page, 'F5');
    await press(page, 'ArrowRight');
    await expectCenter(page, id('F6'));
    expect(await page.evaluate(() => document.getAnimations().length)).toBe(0);
  });
});

test.describe('Walk', () => {
  test('five steps right and five left come back the same way', async ({ page }) => {
    await boot(page);
    await open(page, 'F10');
    const path = [await centerId(page)];
    for (let i = 11; i <= 15; i++) {
      await press(page, 'ArrowRight');
      await expectCenter(page, id(`F${i}`));
      path.push(await centerId(page));
      expect(await candidateId(page, 'in')).toBe(id(`F${i - 1}`));
    }
    const back = [await centerId(page)];
    for (let i = 14; i >= 10; i--) {
      await press(page, 'ArrowLeft');
      await expectCenter(page, id(`F${i}`));
      back.push(await centerId(page));
    }
    expect(back).toEqual(path.toReversed());
  });

  test('the buttons go the same way as the keys, and say where', async ({ page }) => {
    await boot(page);
    await open(page, 'F10');
    for (let i = 11; i <= 15; i++) {
      await expect(walkButton(page, 'out')).toContainText(`F${i}`);
      await walkButton(page, 'out').click();
      await expectCenter(page, id(`F${i}`));
    }
    for (let i = 14; i >= 10; i--) {
      await expect(walkButton(page, 'in')).toContainText(`F${i}`);
      await walkButton(page, 'in').click();
      await expectCenter(page, id(`F${i}`));
    }
  });

  test('a button without a way on is disabled and gives the reason', async ({ page }) => {
    await boot(page);
    await open(page, 'Item');
    await expect(walkButton(page, 'out')).toHaveAttribute('aria-disabled', 'true');
    await expect(walkButton(page, 'out')).toContainText('Nothing outgoing');
    await press(page, 'ArrowRight');
    await expectCenter(page, id('Item'));

    await page.locator('.trace-controls button', { hasText: 'Outgoing' }).click();
    await expect(walkButton(page, 'in')).toContainText('Turned off');
    await expect(rows(page, 'in')).toHaveCount(0);
  });

  test('down chooses the third neighbor and right moves there', async ({ page }) => {
    await boot(page);
    await open(page, 'F5');
    await press(page, 'ArrowDown');
    await press(page, 'ArrowDown');
    expect(await candidateId(page, 'out')).toBe(id('Item'));
    await expect(walkButton(page, 'out')).toContainText('Item');
    await press(page, 'ArrowRight');
    await expectCenter(page, id('Item'));
    await press(page, 'ArrowLeft');
    await expectCenter(page, id('F5'));
  });

  test('right, left, down, right looks at one neighbor after the other', async ({ page }) => {
    await boot(page);
    await open(page, 'F5');
    const [first, second] = await rowIds(page, 'out');
    await press(page, 'ArrowRight');
    await expectCenter(page, first);
    await press(page, 'ArrowLeft');
    await expectCenter(page, id('F5'));
    await press(page, 'ArrowDown');
    await press(page, 'ArrowRight');
    await expectCenter(page, second);
  });

  test('returns to a caller far down a long list', async ({ page }) => {
    await boot(page);
    await open(page, 'F200');
    await rows(page, 'out').filter({ hasText: 'Shared' }).click();
    await expectCenter(page, id('Shared'));
    expect(await candidateId(page, 'in')).toBe(id('F200'));
    await expect(rows(page, 'in').filter({ hasText: 'came from' })).toHaveAttribute('data-focus-node', id('F200'));
    await expectReadable(page);
    await press(page, 'ArrowLeft');
    await expectCenter(page, id('F200'));
  });

  test('two functions that call each other lead back to the start', async ({ page }) => {
    await boot(page);
    await open(page, 'Ping');
    await press(page, 'ArrowRight');
    await expectCenter(page, id('Pong'));
    expect([await rowIds(page, 'in'), await rowIds(page, 'out')]).toEqual([[id('Ping')], []]);
    await press(page, 'ArrowLeft');
    await expectCenter(page, id('Ping'));
  });

  test('paging reaches every neighbor once, with the button and the key', async ({ page }) => {
    await boot(page);
    await open(page, 'Shared');
    const nextPage = page.getByRole('button', { name: 'Incoming: next page' });
    const seen = await rowIds(page, 'in');
    while (await nextPage.getAttribute('aria-disabled') !== 'true') {
      await nextPage.click();
      seen.push(...await rowIds(page, 'in'));
    }
    expect(seen).toHaveLength(CALLERS_OF_SHARED);
    expect(new Set(seen).size).toBe(CALLERS_OF_SHARED);

    // Clicking the button made this side the active one; up leaves the page.
    await press(page, 'ArrowUp');
    expect(await candidateId(page, 'in')).toBe(seen.at(-1 - (CALLERS_OF_SHARED % PAGE_SIZE || PAGE_SIZE)));
    expect(await rowIds(page, 'in')).toHaveLength(PAGE_SIZE);
  });

  test('ten quick presses end where ten slow ones end', async ({ page }) => {
    await page.route(EDGES_URL, async (route) => {
      await new Promise((resolve) => setTimeout(resolve, 80));
      await route.continue();
    });
    await boot(page);
    await open(page, 'F100');
    for (let i = 0; i < 10; i++) await press(page, 'ArrowRight');
    await expectCenter(page, id('F110'));
    await open(page, 'F20');
    for (let i = 1; i <= 10; i++) {
      await press(page, 'ArrowRight');
      await expectCenter(page, id(`F${20 + i}`));
    }
  });

  test('a slow answer does not replace a later selection', async ({ page }) => {
    let release;
    const held = new Promise((resolve) => { release = resolve; });
    await boot(page);
    await page.route(EDGES_URL, async (route) => {
      if (route.request().postDataJSON().node_ids.includes(id('F50'))) await held;
      await route.continue();
    });
    await search(page, 'F50', `${PACKAGE}:F50`);
    await expect(center(page)).toHaveAttribute('data-focus-center', id('F50'));
    await open(page, 'F80');
    release();
    await page.waitForTimeout(500);
    await expectCenter(page, id('F80'));
  });

  test('says when loading failed, and tries again', async ({ page }) => {
    // A seed of 100 nodes leaves F-functions whose edges are not loaded.
    await boot(page, { storage: { 'ckg.nodeLimit': '100' } });
    await page.route(EDGES_URL, (route) => route.fulfill({ status: 500, body: 'no' }));
    await page.locator('input.search').fill('F250');
    await page.locator(`.node-list .item[title="${PACKAGE}:F250"]`).click();
    await expect(page.getByText('Could not load the connections')).toBeVisible();
    await page.unroute(EDGES_URL);
    await page.getByRole('button', { name: 'Try again' }).click();
    await expectCenter(page, id('F250'));
    expect(await sideTotal(page, 'out')).toBe(3);
  });

  test('offers no new try once a search has loaded the node', async ({ page }) => {
    // Without the edges of the first load, every selection asks for its own.
    await page.route(EDGES_URL, (route) => route.fulfill({ status: 500, body: 'no' }));
    await boot(page);
    await search(page, 'Again', `${PACKAGE}:Again`);
    await expect(page.getByRole('button', { name: 'Try again' })).toBeVisible();
    await page.unroute(EDGES_URL);
    await page.locator('input.search').fill('Agai');
    await expect(page.getByText('No connections to other symbols')).toBeVisible();
    await expect(page.getByRole('button', { name: 'Try again' })).toHaveCount(0);
  });

  test('keys pressed before or after a failure do nothing once loading works', async ({ page }) => {
    await boot(page, { storage: { 'ckg.nodeLimit': '100' } });
    let answer;
    const held = new Promise((resolve) => { answer = resolve; });
    await page.route(EDGES_URL, async (route) => {
      await held;
      await route.fulfill({ status: 500, body: 'no' });
    });
    await search(page, 'F250', `${PACKAGE}:F250`);
    await expect(center(page)).toHaveAttribute('data-focus-center', id('F250'));
    await press(page, 'ArrowRight');
    answer();
    await expect(page.getByText('Could not load the connections')).toBeVisible();
    await press(page, 'ArrowRight');
    await page.unroute(EDGES_URL);
    await page.getByRole('button', { name: 'Try again' }).click();
    await expectCenter(page, id('F250'));
    await page.waitForTimeout(300);
    await expectCenter(page, id('F250'));

    await press(page, 'ArrowRight');
    await expectCenter(page, id('F251'));
  });
});

test.describe('Hidden connections', () => {
  const NOTHING_HIDDEN = { 'ckg.hiddenNodeKinds.v1': '[]' };
  const note = (page) => page.locator('[data-focus-view] span[data-focus-note]');
  const showButton = (page) => page.locator('[data-focus-view]').getByRole('button', { name: /^Show (it|them)$/ });
  const edgeKind = (page, kind) => page.locator('.graph-group-edges').getByRole('checkbox', { name: kind, exact: true });
  const openGroup = (page, group) => page.locator('.graph-group-header', { hasText: group }).click();

  test('a button shows them, also with the keyboard, and the filter panel follows', async ({ page }) => {
    await boot(page, { storage: NOTHING_HIDDEN });
    await open(page, 'Shared');
    await expect(note(page)).toHaveText('1 more hidden by filters: reads field');
    const before = await sideTotal(page, 'out');
    for (let i = 0; i < 30 && !(await showButton(page).evaluate((b) => b === document.activeElement)); i++) {
      await press(page, 'Tab');
    }
    await expect(showButton(page)).toBeFocused();
    await expect(showButton(page)).toHaveCSS('outline-style', 'solid');
    await press(page, 'Enter');

    await expect(showButton(page)).toHaveCount(0);
    await expect(note(page)).toHaveCount(0);
    expect(await sideTotal(page, 'out')).toBe(before + 1);
    expect(await rowIds(page, 'out')).toContain(id('Item.Name'));
    await expect(center(page)).toBeFocused();
    await openGroup(page, 'G2');
    await expect(edgeKind(page, 'reads_field')).toBeChecked();
    await expect(edgeKind(page, 'references')).not.toBeChecked();
  });

  test('offers no button where a node filter hides them too', async ({ page }) => {
    await boot(page);
    await open(page, 'Shared');
    await expect(note(page)).toHaveText('1 more hidden by filters: Field, reads field');
    await expect(showButton(page)).toHaveCount(0);
  });

  test('says how many the button shows when there are two reasons', async ({ page }) => {
    await boot(page, { storage: { 'ckg.hiddenNodeKinds.v1': '["constant"]' } });
    await open(page, 'Show');
    await expect(note(page)).toHaveText('Filters hide all 2 connections: 1 by Constant, references; 1 by references');
    await showButton(page).click();
    await expect.poll(() => rowIds(page, 'out')).toEqual([id('Latest')]);
    await expect(note(page)).toHaveText('1 more hidden by filters: Constant');
    await expect(showButton(page)).toHaveCount(0);
  });

  test('the note stays clear of the legend at 1024 px', async ({ page }) => {
    await page.setViewportSize({ width: 1024, height: 768 });
    await boot(page, { storage: NOTHING_HIDDEN });
    for (const legend of ['closed', 'open']) {
      if (legend === 'open') await page.locator('.canvas-legend-trigger').click();
      for (const name of ['Shared', 'Show']) {
        await open(page, name);
        await expect(showButton(page)).toBeVisible();
        await expectNoteClear(page);
      }
    }
  });

  test('the filter panel shows the state in Solo mode too', async ({ page }) => {
    await boot(page, { storage: NOTHING_HIDDEN });
    const pill = (group) => page.locator('.graph-pill', { hasText: group });
    await page.locator('.graph-mode-toggle').click();
    await pill('G3').click();
    await expect(pill('G3')).toHaveClass(/pill-active/);
    await expect(pill('G2')).toHaveClass(/pill-off/);
    await open(page, 'Show');
    await showButton(page).click();
    await expect(pill('G2')).toHaveClass(/pill-partial/);
    await expect(pill('G3')).toHaveClass(/pill-on/);
  });
});

test.describe('Keys', () => {
  test('arrows stay with a field, a select and an open dialog', async ({ page }) => {
    await boot(page);
    await open(page, 'F5');
    await page.locator('input.search').focus();
    await press(page, 'ArrowRight');
    await page.locator('.topbar-node-limit select').focus();
    await press(page, 'ArrowLeft');
    await page.locator('.topbar button', { hasText: '?' }).click();
    await page.evaluate(() => document.activeElement.blur());
    await press(page, 'ArrowRight');
    await page.waitForTimeout(300);
    expect(await centerId(page)).toBe(id('F5'));
    // Escape closes the dialog first, then leaves for the map.
    await press(page, 'Escape');
    await expectCenter(page, id('F5'));
    await press(page, 'Escape');
    await expect(center(page)).toHaveCount(0);
  });

  test('arrows move on after a click on a filter', async ({ page }) => {
    await boot(page);
    await open(page, 'F5');
    const members = page.locator('.node-type-group', { hasText: 'Members' });
    await members.locator('.node-type-group-label').click();
    const checkbox = members.getByRole('checkbox', { name: 'Field' });
    await checkbox.click();
    await expect(checkbox).toBeFocused();
    await press(page, 'ArrowRight');
    await expectCenter(page, id('F6'));
  });

  test('Tab reaches the nodes and Enter opens one', async ({ page }) => {
    await boot(page);
    await open(page, 'F5');
    await expect(center(page)).toBeFocused();
    await press(page, 'Tab');
    await expect(rows(page, 'in').first()).toBeFocused();
    await press(page, 'Enter');
    await expectCenter(page, id('F4'));
    await expect(center(page)).toBeFocused();
  });
});

test.describe('Map', () => {
  for (const view of ['2d', '3d']) {
    test(`a click on a node opens it in ${view}`, async ({ page }) => {
      await boot(page, { view });
      const node = await loneliestNode(page);
      // The canvas finds the node under the pointer in its next frames.
      await page.mouse.move(node.x - 2, node.y);
      await page.mouse.move(node.x, node.y, { steps: 3 });
      await expect(page.locator('.graph-tooltip, .float-tooltip-kap').first()).toBeVisible();
      await page.mouse.click(node.x, node.y);
      await expectCenter(page, node.id);
      await expectReadable(page);
    });

    test(`is unchanged after the user comes back in ${view}`, async ({ page }) => {
      await boot(page, { view });
      const before = await settledMap(page);
      await open(page, 'Shared');
      await press(page, 'ArrowLeft');
      await expect(center(page)).not.toHaveAttribute('data-focus-center', id('Shared'));
      const last = await centerId(page);
      await press(page, 'Escape');
      await expect(center(page)).toHaveCount(0);
      await page.waitForTimeout(1000);
      const after = await mapState(page);
      expect(after.camera).toEqual(before.camera);
      for (const [nodeId, position] of Object.entries(before.nodes)) {
        expect(after.nodes[nodeId], nodeId).toEqual(position);
      }
      expect(await hasRing(page, last)).toBe(true);
    });
  }

  test('Back goes to the node before, then to the map', async ({ page }) => {
    await boot(page);
    await open(page, 'F5');
    await rows(page, 'out').first().click();
    await expectCenter(page, id('F6'));
    await page.locator('.topbar button', { hasText: 'Back' }).click();
    await expectCenter(page, id('F5'));
    await press(page, 'Backspace');
    await expect(center(page)).toHaveCount(0);
  });

  test('Home shows the same map without loading it again', async ({ page }) => {
    await boot(page);
    const before = await settledMap(page);
    await open(page, 'F5');
    const requests = [];
    page.on('request', (r) => { if (r.url().includes('top=')) requests.push(r.url()); });
    await page.locator('.topbar-home').click();
    await expect(center(page)).toHaveCount(0);
    await page.waitForTimeout(500);
    expect(requests).toEqual([]);
    expect((await mapState(page)).nodes).toEqual(before.nodes);
  });

  test('a package that the map did not load opens too', async ({ page }) => {
    // The page drops the package from the first load, as a large index does.
    await page.route('**/api/v2/graph/nodes?top=*', async (route) => {
      const response = await route.fetch();
      const body = await response.json();
      const nodes = (body.nodes ?? body).filter((n) => !n.id.startsWith('py:'));
      await route.fulfill({ response, json: body.nodes ? { ...body, nodes } : nodes });
    });
    await boot(page);
    expect(Object.keys((await mapState(page)).nodes).filter((n) => n.startsWith('py:'))).toEqual([]);
    await page.locator('.node-list .pkg-item', { hasText: 'helper' }).click();
    await expectCenter(page, 'py:helper:helper.py');
    // Its only edge is of a kind that is off by default.
    await expect(page.locator('[data-focus-view]')).toContainText('Filters hide its only connection: contains');
    await expect(page.locator('.panel')).not.toContainText('No node selected');
  });
});
