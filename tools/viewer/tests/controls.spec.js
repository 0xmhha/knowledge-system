// Every control on the Graph page does what it says, and controls without a
// function are not shown.
//
// The tests about the page itself run against the index the server was started
// with. Tests that need a known answer, or data this server does not have
// (tickets, recovery, communities), answer the requests themselves.
import { test, expect } from '@playwright/test';
import { seedFirstTimeSeen } from './_lib.js';
import { expectCenter, mapState, rowIds, settledMap } from './_focus.js';

// ---------------------------------------------------------------------------
// A small graph whose connections can be worked out by hand.
//
//   main ─► handler ─► service ─► repo ─► db ─► driver
//              │        ▲  │ ▲      ▲
//              └► audit │  │ └ pkg  └ seed
//                  cron ┘  └► Config

const node = (id, type, extra = {}) => ({
  id, symbol_id: id, type, kind: type, name: id, qualified_name: `example.com/shop.${id}`,
  file_path: `shop/${id}.go`, start_line: 10, end_line: 20, language: 'go',
  confidence: 'EXTRACTED', in_degree: 1, out_degree: 1, usage_score: 1, pagerank: 0.1, ...extra,
});

/** @type {import('../src/types').GraphNode[]} */
const NODES = [
  ...['main', 'handler', 'audit', 'cron', 'repo', 'db', 'driver', 'seed']
    .map((id) => node(id, 'callable')),
  node('service', 'interface'),
  node('Config', 'type'),
  node('pkg', 'module'),
];

const edge = (src, dst, type) => ({ src, dst, type });
/** @type {import('../src/types').GraphEdge[]} */
const EDGES = [
  edge('main', 'handler', 'calls'),
  edge('handler', 'service', 'calls'),
  edge('handler', 'audit', 'calls'),
  edge('cron', 'service', 'calls'),
  edge('pkg', 'service', 'contains'),
  edge('service', 'repo', 'calls'),
  edge('service', 'Config', 'uses_type'),
  edge('seed', 'repo', 'calls'),
  edge('repo', 'db', 'calls'),
  edge('db', 'driver', 'calls'),
];

function answerNodes(url, body, nodes) {
  if (body) return nodes.filter((n) => body.ids.includes(n.id));
  const q = url.searchParams;
  if (q.has('q')) return nodes.filter((n) => n.name.toLowerCase().includes(q.get('q').toLowerCase()));
  if (q.has('kind')) return nodes.filter((n) => n.type === q.get('kind'));
  return nodes;
}

async function mockGraph(page, nodes = NODES) {
  await page.route('**/api/v2/graph/nodes**', (route) => {
    const req = route.request();
    const rows = answerNodes(new URL(req.url()), req.postDataJSON(), nodes);
    return route.fulfill({ json: { view_gen: 1, nodes: rows } });
  });
  await page.route('**/api/v2/graph/edges', (route) => {
    const ids = route.request().postDataJSON().node_ids;
    const rows = EDGES.filter((e) => ids.includes(e.src) || ids.includes(e.dst));
    return route.fulfill({ json: { view_gen: 1, edges: rows } });
  });
  await page.route('**/api/v2/graph/blob/**', (route) => route.fulfill({ body: 'func example() {}' }));
}

// ---------------------------------------------------------------------------

let errors;

test.beforeEach(async ({ page }) => {
  errors = [];
  page.on('console', (msg) => { if (msg.type() === 'error') errors.push(`console: ${msg.text()}`); });
  page.on('pageerror', (err) => errors.push(`exception: ${err}`));
  page.on('response', (res) => {
    if (res.status() >= 400) errors.push(`HTTP ${res.status()} ${new URL(res.url()).pathname}`);
  });
  await page.addInitScript(() => localStorage.setItem('ckg.viewMode', '2d'));
});

const expectNoErrors = () => expect(errors).toEqual([]);

async function boot(page, storage = {}) {
  await seedFirstTimeSeen(page);
  await page.addInitScript((entries) => {
    for (const [k, v] of Object.entries(entries)) {
      if (localStorage.getItem(k) === null) localStorage.setItem(k, v);
    }
  }, storage);
  await page.goto('/');
  await graphReady(page);
}

async function graphReady(page) {
  await expect(page.locator('.canvas-host')).toHaveClass(/viewer-ready/, { timeout: 45000 });
  await expect.poll(async () => (await drawn(page)).nodes).toBeGreaterThan(0);
}

async function drawn(page) {
  const host = page.locator('.canvas-host');
  return {
    nodes: Number(await host.getAttribute('data-rendered-nodes')),
    edges: Number(await host.getAttribute('data-rendered-edges')),
  };
}

// heading reads the title of a side without its tooltip and the arrows sign.
const heading = (page, side) => page.locator(`[data-focus-side="${side}"] [data-focus-heading]`).first()
  .evaluate((el) => el.lastChild.textContent.replace(' ↑↓', ''));

const trace = (page) => page.locator('.trace-controls');
const traceButton = (page, name) => trace(page).getByRole('button', { name });
const listItem = (page, name) =>
  page.locator('.node-list .item').filter({ has: page.locator(`text=/\\] ${name}$/`) });
const listTitle = (page) => page.locator('.node-list .title');
const bottomBar = (page) => page.locator('.bottombar');
const colorButton = (page) => page.locator('.topbar').getByRole('button', { name: /^(TYPE|LANG|COMMUNITY)$/ });

// clickOnMap selects a node the way the map offers it.
async function clickOnMap(page, id) {
  const { screen } = await settledMap(page);
  const host = await page.locator('.canvas-host').boundingBox();
  const [x, y] = [host.x + screen[id][0], host.y + screen[id][1]];
  // The canvas finds the node under the pointer in its next frames.
  await page.mouse.move(x - 2, y);
  await page.mouse.move(x, y, { steps: 3 });
  await expect(page.locator('.float-tooltip-kap')).toBeVisible();
  await page.mouse.click(x, y);
  await expectCenter(page, id);
}

test.describe('Navigation strip', () => {
  test('holds only entries that do something', async ({ page }) => {
    await boot(page);
    const names = await page.locator('.side-nav-btn').evaluateAll((els) => els.map((e) => e.ariaLabel));
    expect(names).toEqual(['Search', 'Filters']);
    expectNoErrors();
  });

  test('Search moves the focus to the search box', async ({ page }) => {
    await boot(page);
    await page.locator('.side-nav-btn[aria-label="Search"]').click();
    await expect(page.locator('.search')).toBeFocused();
    expectNoErrors();
  });

  test('Filters opens the panel and focuses the node types', async ({ page }) => {
    await page.setViewportSize({ width: 1024, height: 500 });
    await boot(page, { 'ckg.panelOpen': '0' });
    const section = page.getByRole('group', { name: 'Node types' });
    await expect(section).not.toBeInViewport();

    await page.locator('.side-nav-btn[aria-label="Filters"]').click();
    await expect(section).toBeFocused();
    await expect(section).toBeInViewport({ ratio: 0.9 });

    // With the panel open but scrolled away, the section comes back into view.
    await page.locator('.panel-body').evaluate((el) => { el.scrollTop = 0; });
    await page.locator('.side-nav-btn[aria-label="Search"]').click();
    await page.locator('.side-nav-btn[aria-label="Filters"]').click();
    await expect(section).toBeFocused();
    await expect(section).toBeInViewport({ ratio: 0.9 });
    expectNoErrors();
  });
});

test.describe('Welcome dialog', () => {
  const dialog = (page) => page.getByRole('dialog', { name: /Welcome/ });

  async function openDialog(page) {
    await page.goto('/');
    await expect(dialog(page)).toBeVisible();
  }

  test('takes the focus, keeps it, and keeps keys from the page behind', async ({ page }) => {
    await openDialog(page);
    const button = dialog(page).getByRole('button');
    await expect(button).toBeFocused();
    for (const key of ['Tab', 'Tab', 'Shift+Tab']) {
      await page.keyboard.press(key);
      const outside = await page.evaluate(() => {
        const active = document.activeElement;
        return active !== document.body && !active.closest('dialog');
      });
      expect(outside, `focus after ${key}`).toBe(false);
    }
    await button.focus();
    await page.keyboard.press('?');
    await expect(page.getByRole('dialog', { name: 'Keyboard shortcuts' })).toHaveCount(0);
    await expect(dialog(page)).toBeVisible();
    expectNoErrors();
  });

  for (const key of ['Escape', 'Enter', 'Space']) {
    test(`closes on ${key}, for good`, async ({ page }) => {
      await openDialog(page);
      await page.evaluate(() => {
        window.pageKeys = [];
        window.addEventListener('keydown', (e) => window.pageKeys.push(e.key));
      });
      await page.keyboard.press(key);
      // The browser hides the card first and reports the closing a frame later.
      // Only then does the page remember it and drop the card.
      await expect(page.locator('.first-time-overlay')).toHaveCount(0);
      expect(await page.evaluate(() => window.pageKeys)).toEqual([]);

      await page.reload();
      await graphReady(page);
      await expect(dialog(page)).toHaveCount(0);
      expectNoErrors();
    });
  }

  test('is never on screen before it can be closed', async ({ page }) => {
    await page.addInitScript(() => {
      window.shownUnopened = false;
      new MutationObserver(() => {
        const card = document.querySelector('.first-time-overlay');
        if (card?.getClientRects().length && !card.matches('dialog[open]')) window.shownUnopened = true;
      }).observe(document, { childList: true, subtree: true });
    });
    await openDialog(page);
    expect(await page.evaluate(() => window.shownUnopened)).toBe(false);
    expectNoErrors();
  });

  test('closes on a click beside the card', async ({ page }) => {
    await openDialog(page);
    await page.mouse.click(5, 5);
    await expect(dialog(page)).toHaveCount(0);
    expectNoErrors();
  });

  test('returns the focus to where it was', async ({ page }) => {
    // The dialog opens once the server has answered; until then the page has
    // the focus.
    let answer;
    const held = new Promise((resolve) => { answer = resolve; });
    await page.route('**/api/v2/manifest', async (route) => { await held; await route.continue(); });
    await page.goto('/');
    const link = page.getByRole('link', { name: 'Atlas' });
    await link.focus();
    answer();
    await expect(dialog(page).getByRole('button')).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(dialog(page)).toHaveCount(0);
    await expect(link).toBeFocused();
    expectNoErrors();
  });
});

test('the panel can grow while a selected node leaves no room for the call flow', async ({ page }) => {
  await page.setViewportSize({ width: 1024, height: 768 });
  await mockGraph(page);
  await boot(page);
  await listItem(page, 'service').click();
  await expectCenter(page, 'service');
  await expect(page.locator('.call-flow')).toHaveCount(0);

  const width = async () => (await page.locator('.panel').boundingBox()).width;
  const before = await width();
  const handle = await page.getByRole('separator', { name: 'Resize panel column' }).boundingBox();
  const [x, y, by] = [handle.x + handle.width / 2, handle.y + 200, 80];
  await page.mouse.move(x, y);
  await page.mouse.down();
  await page.mouse.move(x - by, y, { steps: 4 });
  await page.mouse.up();
  await expect.poll(width).toBe(before + by);
  expectNoErrors();
});

test.describe('Panels that need data', () => {
  const TICKETS = '**/api/tickets?*';
  const RECOVERY = '**/api/nodes/ambiguous';

  test('are absent without it, and the community color mode too', async ({ page }) => {
    const answered = Promise.all(['/api/tickets', '/api/nodes/ambiguous'].map(
      (path) => page.waitForResponse((res) => new URL(res.url()).pathname === path)));
    await boot(page);
    for (const res of await answered) expect(await res.json()).toEqual([]);
    for (const panel of ['.ticket-index', '.recovery-panel', '.legend']) {
      await expect(page.locator(panel)).toHaveCount(0);
    }
    await expect(page.locator('.panel')).not.toContainText('M2');

    const seen = [];
    for (let i = 0; i < 3; i++) {
      seen.push(await colorButton(page).textContent());
      await colorButton(page).click();
    }
    expect(seen).toEqual(['TYPE', 'LANG', 'TYPE']);
    expectNoErrors();
  });

  test('a saved community color mode falls back to TYPE without communities', async ({ page }) => {
    await boot(page, { 'ckg.colorMode': 'community' });
    await expect(colorButton(page)).toHaveText('TYPE');
    await page.keyboard.press('m');
    await expect(colorButton(page)).toHaveText('LANG');
    await page.keyboard.press('m');
    await expect(colorButton(page)).toHaveText('TYPE');
    expectNoErrors();
  });

  test('tickets are listed with their commits and patches', async ({ page }) => {
    /** @type {import('../src/lib/api').TicketRow[]} */
    const rows = [{
      issue_id: '#66', hunk_count: 4, commit_count: 2,
      sample_commits: [{
        sha: '0123456789abcdef0123456789abcdef01234567', subject: 'fix: retry the charge (#66)',
        author_time: 1767225600, top_files: ['shop/billing'],
      }],
    }, { issue_id: '#12', hunk_count: 1, commit_count: 1 }];
    /** @type {import('../src/lib/api').EvidencePack} */
    const evidence = {
      intent: '',
      hits: [{
        commit: { sha: rows[0].sample_commits[0].sha, subject: 'fix: retry the charge (#66)', author_time: 1767225600, issue_ids: ['#66'] },
        hunks: [{
          id: 'hunk-1', file_path: 'shop/billing/charge.go', start_line: 12, end_line: 14,
          patch_text: '@@ -12,1 +12,1 @@\n-charge()\n+retry(charge)\n',
          modifies: [{ qname: 'shop/billing.Charge', type: 'callable', file_path: 'shop/billing/charge.go', start_line: 12 }],
        }],
      }],
    };
    await page.route(TICKETS, (route) => route.fulfill({ json: rows }));
    await page.route('**/api/evidence?*', (route) => route.fulfill({ json: evidence }));
    await boot(page);

    const panel = page.locator('.ticket-index');
    await expect(panel.locator('.ticket-meta')).toHaveText('2 tickets');
    await panel.getByRole('button', { name: 'Toggle Ticket index panel' }).click();
    await panel.getByRole('button', { name: /#66/ }).click();
    await expect(panel).toContainText('fix: retry the charge (#66)');
    await panel.getByRole('button', { name: 'Load patches for #66' }).click();
    await expect(panel).toContainText('retry(charge)');
    expectNoErrors();
  });

  test('rewritten history is listed with its patches', async ({ page }) => {
    const sha = 'fedcba9876543210fedcba9876543210fedcba98';
    /** @type {import('../src/types').GraphNode[]} */
    const rows = [
      { id: 'c1', type: 'commit', name: sha.slice(0, 12), qualified_name: `commit:${sha}`, signature: '1767225600: feat: add coupons', confidence: 'AMBIGUOUS' },
      { id: 'h1', type: 'hunk', name: 'hunk', qualified_name: `hunk:${sha}:shop/coupon.go:0`, file_path: 'shop/coupon.go', start_line: 3, confidence: 'AMBIGUOUS' },
    ];
    await page.route(RECOVERY, (route) => route.fulfill({ json: rows }));
    await page.route('**/api/v2/graph/blob/h1', (route) => route.fulfill({ body: '+func Coupon() {}' }));
    await boot(page);

    const panel = page.locator('.recovery-panel');
    await expect(panel.locator('.recovery-meta')).toHaveText('1 commits / 1 hunks');
    await panel.getByRole('button', { name: 'Toggle Recovery panel' }).click();
    await panel.getByRole('button', { name: /feat: add coupons/ }).click();
    await panel.getByRole('button', { name: 'Show patch for shop/coupon.go' }).click();
    await expect(panel).toContainText('+func Coupon() {}');
    expectNoErrors();
  });

  test('communities bring their list and color mode, and a saved mode applies', async ({ page }) => {
    /** @type {import('../src/types').GraphNode[]} */
    const nodes = NODES.map((n, i) => ({ ...n, community_id: i % 2, topic_label: i % 2 ? 'billing' : 'orders' }));
    await mockGraph(page, nodes);
    await boot(page, { 'ckg.colorMode': 'community' });
    await expect(page.locator('.legend .legend-item')).toHaveCount(2);
    await expect(page.locator('.legend')).toContainText('billing');

    await expect(colorButton(page)).toHaveText('COMMUNITY');
    for (const next of ['TYPE', 'LANG', 'COMMUNITY']) {
      await colorButton(page).click();
      await expect(colorButton(page)).toHaveText(next);
    }
    expectNoErrors();
  });
});

test.describe('Trace', () => {
  const CALLERS = ['cron', 'handler'];
  const CALLEES = ['repo', 'Config'];

  test('the direction buttons show the side they name', async ({ page }) => {
    await mockGraph(page);
    await boot(page);
    for (const button of await trace(page).getByRole('button').all()) await expect(button).toBeDisabled();
    await clickOnMap(page, 'service');

    const CASES = [
      ['Incoming', CALLERS, [], ['Incoming 2', 'Outgoing off'], /what calls, uses, or contains the selected node/],
      ['Both', CALLERS, CALLEES, ['Incoming 2', 'Outgoing 2'], /both directions/],
      ['Outgoing', [], CALLEES, ['Incoming off', 'Outgoing 2'], /what the selected node calls, uses, or contains/],
    ];
    for (const [name, incoming, outgoing, headings, title] of CASES) {
      await expect(traceButton(page, name)).toHaveAttribute('title', title);
      await traceButton(page, name).click();
      await expect(traceButton(page, name)).toHaveClass('active');
      await expect.poll(() => rowIds(page, 'in'), { message: name }).toEqual(incoming);
      await expect.poll(() => rowIds(page, 'out'), { message: name }).toEqual(outgoing);
      expect([await heading(page, 'in'), await heading(page, 'out')]).toEqual(headings);
    }
    await expect(trace(page).getByRole('button')).toHaveCount(CASES.length);

    // A side that is on and has no connections still says so with a number.
    await page.locator('[data-focus-node="Config"]').click();
    await expectCenter(page, 'Config');
    expect([await heading(page, 'in'), await heading(page, 'out')]).toEqual(['Incoming off', 'Outgoing 0']);
    expectNoErrors();
  });

  test('going back shows the earlier node in the direction that is set now', async ({ page }) => {
    await mockGraph(page);
    await boot(page);
    await clickOnMap(page, 'service');
    await page.locator('.call-flow .cf-row', { hasText: 'driver' }).click();
    await expectCenter(page, 'driver');
    await traceButton(page, 'Outgoing').click();

    await page.locator('.topbar-back').click();
    await expectCenter(page, 'service');
    await expect(page.locator('.node-detail h3')).toHaveText('service');
    expect(await rowIds(page, 'in')).toEqual([]);
    expect(await rowIds(page, 'out')).toEqual(CALLEES);
    expectNoErrors();
  });
});

test.describe('Shortcuts', () => {
  const view = (page) => page.locator('[data-focus-view]');
  const viewButton = (page) => page.locator('.topbar').getByRole('button', { name: /^(2D|3D)$/ });

  test.beforeEach(async ({ page }) => {
    await mockGraph(page);
    await boot(page);
    await listItem(page, 'service').click();
    await expectCenter(page, 'service');
  });

  test('work after a click on a filter, which keeps only its own key', async ({ page }) => {
    const declarations = page.locator('.node-type-group', { hasText: 'Declarations' });
    await declarations.locator('.node-type-group-label').click();
    const checkbox = declarations.getByRole('checkbox', { name: 'Callable' });
    await checkbox.click();
    await expect(checkbox).toBeFocused();
    await expect(checkbox).not.toBeChecked();

    await page.keyboard.press('t');
    await expect(traceButton(page, 'Outgoing')).toHaveClass('active');
    await page.keyboard.press('m');
    await expect(colorButton(page)).toHaveText('LANG');
    await page.keyboard.press('Space');
    await expect(checkbox).toBeChecked();
    await expect(view(page)).toBeVisible();

    await page.keyboard.press('Escape');
    await expect(view(page)).toHaveCount(0);
    await expect(page.locator('.map-layer')).toBeVisible();

    await checkbox.focus();
    await page.keyboard.press('/');
    await expect(page.locator('.search')).toBeFocused();
    expectNoErrors();
  });

  test('do nothing while the user types in the search box', async ({ page }) => {
    const search = page.locator('.search');
    await search.focus();
    await page.keyboard.type('tmv/?0');
    await expect(search).toHaveValue('tmv/?0');
    await page.keyboard.press('Backspace');
    await page.keyboard.press('Home');
    await page.keyboard.press('ArrowRight');
    await expect(search).toHaveValue('tmv/?');
    await page.waitForTimeout(300);
    await expect(traceButton(page, 'Both')).toHaveClass('active');
    await expect(colorButton(page)).toHaveText('TYPE');
    await expect(viewButton(page)).toHaveText('2D');
    await expect(page.getByRole('dialog')).toHaveCount(0);
    await expectCenter(page, 'service');

    // Escape leaves the box first, and the selected node after that.
    await page.keyboard.press('Escape');
    await expect(search).not.toBeFocused();
    await page.waitForTimeout(300);
    await expectCenter(page, 'service');
    await page.keyboard.press('Escape');
    await expect(view(page)).toHaveCount(0);
    expectNoErrors();
  });

  test('do nothing while the user writes in an editable text', async ({ page }) => {
    await page.evaluate(() => {
      const note = document.body.appendChild(document.createElement('div'));
      // Not the value "true": an empty one and "plaintext-only" do the same.
      note.contentEditable = 'plaintext-only';
      note.id = 'note';
      note.focus();
    });
    await page.keyboard.type('tmv');
    await expect(page.locator('#note')).toHaveText('tmv');
    await expect(traceButton(page, 'Both')).toHaveClass('active');
    await expect(colorButton(page)).toHaveText('TYPE');
    await expect(viewButton(page)).toHaveText('2D');
    expectNoErrors();
  });

  test('leave key combinations to the browser', async ({ page }) => {
    for (const key of ['Meta+ArrowRight', 'Alt+ArrowLeft', 'Shift+ArrowRight', 'Control+Backspace', 'Alt+Escape']) {
      await page.keyboard.press(key);
    }
    await page.waitForTimeout(300);
    await expectCenter(page, 'service');

    await page.keyboard.press('Escape');
    await expect(view(page)).toHaveCount(0);
    // Shift is part of typing "+" and "?". Zooming in also gives "0" something to do.
    const start = (await settledMap(page)).camera;
    await page.keyboard.press('Shift+Equal');
    const { camera } = await settledMap(page);
    expect(camera).not.toEqual(start);

    const COMBINATIONS = [
      'Control+v', 'Meta+v', 'Control+m', 'Meta+m', 'Alt+t', 'Meta+0', 'Control+0', 'Meta+Equal', 'Control+Minus',
    ];
    for (const key of COMBINATIONS) await page.keyboard.press(key);
    expect((await settledMap(page)).camera).toEqual(camera);
    await expect(viewButton(page)).toHaveText('2D');
    await expect(colorButton(page)).toHaveText('TYPE');
    await expect(traceButton(page, 'Both')).toHaveClass('active');

    await page.keyboard.press('0');
    await expect.poll(async () => (await mapState(page)).camera).not.toEqual(camera);
    await page.keyboard.press('Shift+Slash');
    await expect(page.getByRole('dialog')).toBeVisible();
    await page.keyboard.press('Escape');
    await expect(page.getByRole('dialog')).toHaveCount(0);
    await page.keyboard.press('v');
    await expect(viewButton(page)).toHaveText('3D');
    expectNoErrors();
  });

  test('leave a select its letters and arrows, but not Escape', async ({ page }) => {
    await page.locator('.topbar-node-limit select').focus();
    for (const key of ['t', 'm', 'v', 'ArrowRight']) await page.keyboard.press(key);
    await page.waitForTimeout(300);
    await expect(traceButton(page, 'Both')).toHaveClass('active');
    await expect(colorButton(page)).toHaveText('TYPE');
    await expect(viewButton(page)).toHaveText('2D');
    await expectCenter(page, 'service');

    await page.keyboard.press('Escape');
    await expect(view(page)).toHaveCount(0);
    expectNoErrors();
  });
});

test.describe('Search', () => {
  for (const wayOut of ['Clear search', 'Home']) {
    test(`says so when nothing matches, and ${wayOut} brings the list back`, async ({ page }) => {
      await boot(page);
      const all = await page.locator('.node-list .item').count();
      await page.locator('.search').fill('zzqqxx');
      await expect(listTitle(page)).toContainText('Search Results (0)');
      await expect(page.locator('.node-list')).toContainText('No results for “zzqqxx”');
      await expect(page.locator('.node-list .item')).toHaveCount(0);

      await page.locator('.topbar').getByRole('button', { name: wayOut }).click();
      await expect(page.locator('.search')).toHaveValue('');
      await expect(listTitle(page)).toContainText('Visible Nodes');
      await expect(page.locator('.node-list .item')).toHaveCount(all);
      expectNoErrors();
    });
  }

  test('a late answer to an earlier query does not replace the current one', async ({ page }) => {
    await mockGraph(page);
    await page.route('**/api/v2/graph/nodes?q=serv', async (route) => {
      await new Promise((resolve) => setTimeout(resolve, 1500));
      await route.fallback();
    });
    await boot(page);
    const late = page.waitForResponse((res) => res.url().endsWith('?q=serv'));
    const asked = page.waitForRequest((req) => req.url().endsWith('?q=serv'));
    await page.locator('.search').fill('serv');
    await asked;
    await page.locator('.search').fill('zzqqxx');
    await expect(page.locator('.node-list')).toContainText('No results for “zzqqxx”');
    await late;
    await page.waitForTimeout(300);
    await expect(page.locator('.node-list')).toContainText('No results for “zzqqxx”');
    expectNoErrors();
  });

  test('a failed search is reported as a failure, not as no results', async ({ page }) => {
    await boot(page);
    await page.route('**/api/v2/graph/nodes?q=*', (route) =>
      route.fulfill({ status: 500, json: { error: 'internal' } }));
    await page.locator('.search').fill('Alpha');
    await expect(page.locator('.load-error-banner')).toContainText('Search failed');
    await expect(page.locator('.node-list')).not.toContainText('No results');
  });
});

test('the bottom bar counts what is drawn, and what is loaded when that differs', async ({ page }) => {
  await mockGraph(page);
  await boot(page);
  // The `contains` edge is loaded but not drawn.
  await expect(bottomBar(page)).toContainText('11 nodes / 9 edges (11 / 10 loaded)');

  const callables = page.locator('.node-type-group', { hasText: 'Declarations' });
  await callables.locator('.node-type-group-label').click();
  await callables.getByRole('checkbox', { name: 'Callable' }).uncheck();
  await expect(bottomBar(page)).toContainText('3 nodes / 1 edges (11 / 10 loaded)');
  expect(await drawn(page)).toEqual({ nodes: 3, edges: 1 });

  await callables.getByRole('checkbox', { name: 'Callable' }).check();
  await page.locator('.graph-pill', { hasText: 'G1' }).click();
  await expect(bottomBar(page)).toContainText('11 nodes / 10 edges');
  await expect(bottomBar(page)).not.toContainText('loaded');

  // A selected node covers the map, whose numbers stay.
  await listItem(page, 'service').click();
  await expectCenter(page, 'service');
  await expect(bottomBar(page)).toContainText('map: 11 nodes / 10 edges');
  expectNoErrors();
});

test.describe('Backend', () => {
  const manifestRequests = (page) => {
    const urls = [];
    page.on('request', (req) => { if (req.url().includes('manifest')) urls.push(new URL(req.url()).pathname); });
    return urls;
  };

  test('the server is asked for its manifest once', async ({ page }) => {
    const asked = manifestRequests(page);
    await boot(page);
    await expect(page.locator('.topbar .src-info')).not.toBeEmpty();
    expect(asked).toEqual(['/api/v2/manifest']);
    expectNoErrors();
  });

  test('without a server the page reads the exported files', async ({ page }) => {
    const asked = manifestRequests(page);
    await page.route('**/api/**', (route) => route.fulfill({ status: 404, body: 'not found' }));
    await page.route('**/manifest.json', (route) => route.fulfill({ json: { src_root: 'exported-shop' } }));
    const files = { nodes: NODES, edges: EDGES };
    await page.route(/\/(nodes|edges)\/chunk_\d+\.json$/, (route) => {
      const [, kind, index] = route.request().url().match(/(nodes|edges)\/chunk_(\d+)/);
      return Number(index) === 0
        ? route.fulfill({ json: files[kind] })
        : route.fulfill({ status: 404, body: 'not found' });
    });
    await boot(page);
    await expect(page.locator('.topbar .src-info')).toHaveText('exported-shop');
    await expect.poll(async () => (await drawn(page)).nodes).toBe(NODES.length);
    expect(asked).toEqual(['/api/v2/manifest', '/manifest.json']);
    expect(errors.filter((e) => e.startsWith('exception'))).toEqual([]);
  });
});
