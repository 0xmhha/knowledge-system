// Checks that a record can be found on the Ontology and Governance pages, and
// that a symbol link leads from it to the Graph page. Runs against the database
// that CI builds from testdata/wbs-smoke. It has no decisions and no assertion
// with a symbol, so those come from mocked responses.
import { test, expect } from '@playwright/test';
import { center, expectCenter, hasRing, search } from './_focus.js';
import { seedFirstTimeSeen } from './_lib.js';

const CONCEPTS = '**/api/v2/ontology/concepts*';
const ASSERTIONS = '**/api/v2/ontology/assertions*';
const DRIFT = '**/api/v2/ontology/drift*';
const DECISIONS = '**/api/v2/governance/pending*';
const AUDIT_LOG = '**/api/v2/governance/audit-log*';
const NODES = '**/api/v2/graph/nodes';

const ALPHA = 'go:example.test/ksfixture:Alpha';
const BETA = 'go:example.test/ksfixture:Beta';
const REMOVED = 'go:example.test/ksfixture:(*Old).Name&more=1#x';

const HASH = '9f2c4e61a7b8d3051c6e9fa2b4d7083e5a1c6f92b8e4d7301f5a9c2e6b8d4f07';
const CREATED = 1798550700; // 2026-12-29T13:25:00Z
const REVIEWED = CREATED + 3600;

// Times on the page are local. This zone has no whole-hour offset, so a time
// shown in UTC or with swapped minutes fails.
test.use({ timezoneId: 'Asia/Kolkata' });
const CREATED_LOCAL = '2026-12-29 18:55';
const REVIEWED_LOCAL = '2026-12-29 19:55';

const decision = (id, status, extra = {}) => ({
  decision_id: id, title: `Title of ${id}`, body_text: 'body', proposer: 'architect',
  status, created_at: CREATED, ...extra,
});

const DECISION_ROWS = [
  decision('dec-one', 'approved', { reviewer: 'lead', reviewed_at: REVIEWED }),
  decision('dec-two', 'pending'),
  decision('dec-three', 'pending', { title: 'Keep the Token budget', created_at: 0 }),
];

const auditEntry = (id, extra = {}) => ({
  audit_id: id, decision_id: 'dec-one', action: 'approved', actor: 'lead',
  reason: 'agreed', created_at: CREATED, entry_hash: HASH, ...extra,
});

const auditLog = (entries, matching = entries.length) => ({
  entries, total: entries.length, total_matching: matching,
  chain_valid: true, chain_status: 'verified', chain_entries: matching,
});

const assertion = (id, symbolId) => ({
  assertion_id: id, concept_id: 'alpha-behavior', symbol_id: symbolId, predicate: 'IMPLEMENTED_BY',
  confidence: 1, status: 'verified', drift_status: 'fresh', created_at: CREATED,
});

const list = (key, rows, matching = rows.length) => ({
  [key]: rows, total: rows.length, total_matching: matching,
});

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

const json = (route, body) => route.fulfill({
  status: 200, contentType: 'application/json', body: JSON.stringify(body),
});

const mock = (page, url, body) => page.route(url, (route) => json(route, body));

// mockDecisions answers like the server: only the rows of the requested status.
async function mockDecisions(page, rows) {
  await page.route(DECISIONS, (route) => {
    const status = new URL(route.request().url()).searchParams.get('status');
    return json(route, list('decisions', rows.filter((d) => status === 'all' || d.status === status)));
  });
}

async function openGovernance(page, { decisions = DECISION_ROWS, audit = auditLog([auditEntry(1)]) } = {}) {
  await mockDecisions(page, decisions);
  await mock(page, AUDIT_LOG, audit);
  await page.goto('/governance/');
}

async function openAssertions(page, rows) {
  await mock(page, ASSERTIONS, list('assertions', rows));
  await page.goto('/ontology/');
  await page.getByRole('button', { name: 'assertions' }).click();
}

// isNodeLookup tells a request for nodes by ID from the one for the first graph.
const isNodeLookup = (request) => request.method() === 'POST' && request.url().endsWith('/api/v2/graph/nodes');
const searchBox = (page) => page.getByRole('searchbox', { name: 'Search rows' });
const tableUnder = (page, heading) => page.locator('section').filter({
  has: page.getByRole('heading', { name: heading }),
});
const decisions = (page) => tableUnder(page, 'Decision Proposals');
const audit = (page) => tableUnder(page, 'Audit Log');
const bodyRows = (scope) => scope.locator('tbody tr');
const details = (page) => page.locator('.node-detail');
const graphIsDrawn = (page) => expect(page.locator('.canvas-host')).toHaveClass(/viewer-ready/, { timeout: 45000 });

// Nothing on the page marks that a link left the selection alone, so the tests
// give it this long to do the wrong thing.
const QUIET_MS = 1000;

// holdLookup keeps the answer about a symbol back until the returned function
// is called.
async function holdLookup(page, id) {
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  const isHeld = (request) => isNodeLookup(request) && request.postDataJSON().ids.includes(id);
  await page.route(NODES, async (route) => {
    if (isHeld(route.request())) await held;
    return route.fallback();
  });
  return async () => {
    const answered = page.waitForResponse((r) => isHeld(r.request()));
    release();
    await answered;
  };
}

const pickBeta = async (page) => {
  await search(page, 'Beta', BETA.replace('go:', ''));
  await expectCenter(page, BETA);
};

test.describe('Search', () => {
  test('finds decisions by any column, ignoring case', async ({ page }) => {
    await openGovernance(page);
    await expect(decisions(page)).toContainText('3 of 3 rows');
    for (const [query, id] of [['tOKEN BUDGET', 'dec-three'], ['  dec-two ', 'dec-two'], [REVIEWED_LOCAL, 'dec-one']]) {
      await searchBox(page).fill(query);
      await expect(bodyRows(decisions(page))).toHaveCount(1);
      await expect(bodyRows(decisions(page))).toContainText(id);
      await expect(decisions(page)).toContainText('1 of 3 rows');
    }
  });

  test('finds an audit entry by the end of its hash', async ({ page }) => {
    await openGovernance(page, { audit: auditLog([auditEntry(2, { entry_hash: 'ab'.repeat(32) }), auditEntry(1)]) });
    await searchBox(page).fill(HASH.slice(-12).toUpperCase());
    await expect(bodyRows(audit(page))).toHaveCount(1);
    await expect(audit(page)).toContainText('1 of 2 rows');
  });

  test('tells a search without a match from a table without data', async ({ page }) => {
    await openGovernance(page, { audit: auditLog([]) });
    await searchBox(page).fill('nothing like this');
    await expect(decisions(page).locator('tbody')).toHaveText('No row matches "nothing like this".');
    await expect(audit(page).locator('tbody')).toHaveText('No audit entries.');
  });

  test('filters every ontology table of the real server', async ({ page }) => {
    await page.goto('/ontology/');
    await searchBox(page).fill('ALPHA-BEHAVIOR');
    await expect(bodyRows(page)).toHaveCount(1);
    await expect(page.getByText(/^1 of \d+ rows$/)).toBeVisible();
    await page.getByRole('button', { name: 'requirements' }).click();
    await searchBox(page).fill('req-alpha');
    await expect(bodyRows(page)).toHaveCount(1);
    await page.getByRole('button', { name: 'assertions' }).click();
    await searchBox(page).fill('as-alpha-01');
    await expect(bodyRows(page)).toHaveCount(1);
    await searchBox(page).fill('no such assertion');
    await expect(page.locator('tbody')).toHaveText('No row matches "no such assertion".');
  });
});

test('the status filter asks the server and offers every status', async ({ page }) => {
  await openGovernance(page);
  const filter = page.getByRole('combobox', { name: 'Status' });
  await expect(filter).toHaveValue('all');
  await expect(filter.locator('option')).toHaveText(['all', 'pending', 'approved', 'rejected', 'revoked']);
  await filter.selectOption('pending');
  await expect(bodyRows(decisions(page))).toHaveCount(2);
  await expect(decisions(page)).toContainText('2 of 2 rows');
  await filter.selectOption('revoked');
  await expect(decisions(page).locator('tbody')).toHaveText('No revoked decision proposals.');
  await expect(bodyRows(audit(page))).toHaveCount(1);
});

test('the real server accepts every status of the filter', async ({ page }) => {
  await page.goto('/governance/');
  const filter = page.getByRole('combobox', { name: 'Status' });
  for (const status of ['pending', 'approved', 'rejected', 'revoked']) {
    const response = page.waitForResponse(DECISIONS);
    await filter.selectOption(status);
    expect((await response).status()).toBe(200);
    await expect(decisions(page).locator('tbody')).toHaveText(`No ${status} decision proposals.`);
  }
});

test('record times are local, with the ISO time on hover and a dash for none', async ({ page }) => {
  await openGovernance(page);
  const cells = (id) => bodyRows(decisions(page)).filter({ hasText: id }).locator('td');
  await expect(cells('dec-one').nth(4)).toHaveText(CREATED_LOCAL);
  await expect(cells('dec-one').nth(4).locator('time')).toHaveAttribute('title', '2026-12-29T13:25:00.000Z');
  await expect(cells('dec-one').nth(6)).toHaveText(REVIEWED_LOCAL);
  await expect(cells('dec-two').nth(6)).toHaveText('-');
  await expect(cells('dec-three').nth(4)).toHaveText('-');
  await expect(audit(page).locator('time')).toHaveText(CREATED_LOCAL);

  await mock(page, CONCEPTS, list('concepts', [{
    concept_id: 'c', name: 'c', kind: 'entity', status: 'verified', created_at: CREATED, updated_at: CREATED, terms: [],
  }]));
  await page.goto('/ontology/');
  await expect(page.locator('tbody time')).toHaveText(CREATED_LOCAL);
});

test.describe('Entry hash', () => {
  const copyButton = (page) => page.getByRole('button', { name: 'Copy entry hash of audit entry 1' });

  test('shows in full on hover and can be copied', async ({ page, context }) => {
    await context.grantPermissions(['clipboard-read', 'clipboard-write']);
    await openGovernance(page);
    await expect(page.getByTitle(HASH)).toBeVisible();
    await copyButton(page).click();
    await expect(page.getByRole('button', { name: 'Copied' })).toBeVisible();
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(HASH);
    await expect(copyButton(page)).toHaveText('Copy');
  });

  test('says so when the page may not use the clipboard', async ({ page }) => {
    await page.addInitScript(() => {
      Object.defineProperty(Navigator.prototype, 'clipboard', { get: () => undefined });
    });
    await openGovernance(page);
    await copyButton(page).click();
    await expect(audit(page).getByText('Cannot copy: select the text')).toBeVisible();
  });
});

test('a table that is cut off says so, with the numbers of the server', async ({ page }) => {
  const entries = Array.from({ length: 200 }, (_, i) => auditEntry(1000 - i));
  await openGovernance(page, { audit: auditLog(entries, 1000) });
  await expect(audit(page)).toContainText('Only the first 200 of 1,000 are loaded, newest first.');
  await expect(decisions(page)).not.toContainText('Only the first');
});

for (const path of ['/ontology/', '/governance/']) {
  test(`the navigation leads from ${path} to the map`, async ({ page }) => {
    await page.goto(path);
    await page.getByRole('link', { name: 'Graph', exact: true }).click();
    await graphIsDrawn(page);
    await expect(page.locator('.canvas-host')).toHaveAttribute('data-rendered-nodes', /^[1-9]/);
  });
}

for (const tab of ['Atlas', 'Ontology', 'Governance']) {
  test(`the ${tab} tab does not reload the page when it is clicked early`, async ({ page }) => {
    // The files that the router prefetches for the tabs never arrive.
    await page.route(/__next.*\.txt/, () => {});
    await page.goto('/');
    await page.evaluate(() => { window.isSamePage = true; });
    await page.getByRole('link', { name: tab, exact: true }).click();
    await expect(page).toHaveURL(new RegExp(`/${tab.toLowerCase()}/$`));
    await expect(page.locator('.canvas-host')).toHaveCount(0);
    expect(await page.evaluate(() => window.isSamePage)).toBe(true);
  });
}

test.describe('Symbol link', () => {
  const address = (id) => `/?symbol=${encodeURIComponent(id)}`;

  test('leads from an assertion to the view of the symbol', async ({ page }) => {
    await openAssertions(page, [assertion('as-1', ALPHA), assertion('as-2', undefined)]);
    await expect(page.locator('tbody a')).toHaveCount(1);
    await page.getByRole('link', { name: ALPHA }).click();
    await expectCenter(page, ALPHA);
    await expect(details(page)).toContainText('ksfixture:Alpha');
    expect(new URL(page.url()).searchParams.get('symbol')).toBe(ALPHA);
  });

  test('links the drifted assertions too', async ({ page }) => {
    await mock(page, DRIFT, {
      drifted_assertions: [assertion('as-1', BETA)], drifted_chunks: [], pending_decisions: 0,
    });
    await page.goto('/ontology/');
    await page.getByRole('button', { name: 'drift' }).click();
    await page.getByRole('link', { name: BETA }).click();
    await expectCenter(page, BETA);
  });

  test('works when typed, survives a reload, and lets go of the selection', async ({ page }) => {
    await page.goto(address(ALPHA));
    await expectCenter(page, ALPHA);
    await pickBeta(page);
    await page.waitForTimeout(QUIET_MS);
    await expectCenter(page, BETA);

    await page.reload();
    await expectCenter(page, ALPHA);
    expect(new URL(page.url()).search).toBe(new URL(address(ALPHA), page.url()).search);
  });

  test('opens the details panel when the user keeps it closed', async ({ page }) => {
    await page.addInitScript(() => localStorage.setItem('ckg.panelOpen', '0'));
    await page.goto(address(ALPHA));
    await expect(details(page)).toContainText('ksfixture:Alpha');
    // A closed panel has no width, but its content still counts as visible.
    await expect(details(page)).toBeInViewport({ ratio: 0.5 });
  });

  test('keeps what the user picks while the symbol is still loading', async ({ page }) => {
    const answer = await holdLookup(page, ALPHA);
    await page.goto(address(ALPHA));
    await pickBeta(page);
    await answer();
    await page.waitForTimeout(QUIET_MS);
    await expectCenter(page, BETA);
  });

  test.describe('to a symbol that is not in the index', () => {
    const message = (page) => page.getByRole('alert').filter({ hasText: 'is not in this index' });

    test('says so until the message is dismissed', async ({ page }) => {
      await openAssertions(page, [assertion('as-1', REMOVED)]);
      await page.getByRole('link', { name: REMOVED }).click();
      await expect(message(page)).toContainText(REMOVED);
      await graphIsDrawn(page);
      await expect(details(page)).toContainText('No node selected');
      await message(page).getByRole('button', { name: 'Dismiss message' }).click();
      await expect(message(page)).toHaveCount(0);
    });

    // The history of the browser can change the address without loading the page.
    const changeAddress = (page, id) => page.evaluate((to) => history.pushState(null, '', to), address(id));

    for (const [place, leave] of [['view', () => {}], ['map', (page) => page.keyboard.press('Escape')]]) {
      test(`drops an earlier selection in the ${place}`, async ({ page }) => {
        await page.goto('/');
        await graphIsDrawn(page);
        await pickBeta(page);
        await leave(page);
        await expect.poll(() => hasRing(page, BETA)).toBe(true);
        await changeAddress(page, REMOVED);
        await expect(message(page)).toContainText(REMOVED);
        await expect(center(page)).toHaveCount(0);
        await expect(details(page)).toContainText('No node selected');
        expect(await hasRing(page, BETA)).toBe(false);
        await page.locator('.topbar button', { hasText: 'Back' }).click();
        await expectCenter(page, BETA);
      });
    }

    test('keeps what the user picks meanwhile', async ({ page }) => {
      const answer = await holdLookup(page, REMOVED);
      await page.goto(address(REMOVED));
      await pickBeta(page);
      await answer();
      await expect(message(page)).toContainText(REMOVED);
      await expectCenter(page, BETA);
      await expect(details(page)).toContainText('ksfixture:Beta');
    });
  });

  test('says when the symbol cannot be loaded', async ({ page }) => {
    await page.route(NODES, (route) => (isNodeLookup(route.request()) ? route.abort() : route.fallback()));
    await page.goto(address(REMOVED));
    await expect(page.getByRole('alert').filter({ hasText: `Could not load symbol "${REMOVED}"` })).toBeVisible();
    // The aborted request is the point of this test.
    errors = errors.filter((e) => !e.includes('net::ERR_FAILED'));
  });
});
