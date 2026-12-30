// The light and the dark theme: every text is readable in both, the choice is
// kept, and changing it changes nothing but colors. Runs against the database
// that CI builds from testdata/wbs-smoke; data that it does not have is mocked.
import { test, expect } from '@playwright/test';
import { expectCanvasContrast, expectContrast, recordCanvasTexts } from './_contrast.js';
import { boot, center, centerId, expectCenter, hasRing, loneliestNode, mapState, search, settledMap } from './_focus.js';
import { seedFirstTimeSeen } from './_lib.js';

const THEME_KEY = 'ckg.theme';
const PAGES = ['/', '/atlas/', '/ontology/', '/governance/'];
// --bg and --ring in app/globals.css, and the callable of src/lib/theme.ts.
const THEMES = {
  light: { background: 'rgb(246, 247, 249)', ring: [0x00, 0x81, 0x9c], callable: [0x03, 0x13, 0x96] },
  dark: { background: 'rgb(21, 23, 28)', ring: [0x00, 0xdd, 0xff], callable: [0x19, 0x7e, 0xf7] },
};
const OTHER = { light: 'dark', dark: 'light' };
const ALPHA = 'go:example.test/ksfixture:Alpha';
const TEST_ALPHA = 'go:example.test/ksfixture:TestAlpha';
const MAIN = 'go:example.test/ksfixture/make-pack:main';
const SHA = '0123456789abcdef0123456789abcdef01234567';

let errors;

test.beforeEach(async ({ page }) => {
  errors = [];
  page.on('console', (msg) => { if (msg.type() === 'error') errors.push(`console: ${msg.text()}`); });
  page.on('pageerror', (err) => errors.push(`exception: ${err}`));
  page.on('response', (res) => {
    if (res.status() >= 400) errors.push(`HTTP ${res.status()} ${new URL(res.url()).pathname}`);
  });
  await page.exposeFunction('reportBlocked', (what) => errors.push(`blocked: ${what}`));
  await page.addInitScript(() => document.addEventListener('securitypolicyviolation',
    (ev) => window.reportBlocked(`${ev.violatedDirective} ${ev.blockedURI} ${ev.sourceFile}`)));
});

test.afterEach(() => {
  expect(errors).toEqual([]);
});

const seedTheme = (page, theme) => page.addInitScript(
  ([key, value]) => { if (localStorage.getItem(key) === null) localStorage.setItem(key, value); }, [THEME_KEY, theme]);
const background = (page) => page.evaluate(() => getComputedStyle(document.body).backgroundColor);
const option = (page, name) => page.getByRole('radiogroup', { name: 'Theme' }).getByRole('radio', { name });
const expectTheme = (page, theme) => expect.poll(() => background(page)).toBe(THEMES[theme].background);
const answer = (page, url, json) => page.route(url, (route) => route.fulfill({ json }));

// failing makes a request fail, and drops the errors the browser reports for it.
async function failing(page, url, action) {
  await page.route(url, (route) => route.fulfill({ status: 500, json: { error: 'out of order' } }));
  await action();
  await page.unroute(url);
  errors = errors.filter((e) => !e.includes('500'));
}

for (const theme of ['light', 'dark']) {
  test.describe(`All text is readable in the ${theme} theme`, () => {
    test.beforeEach(async ({ page }) => {
      await page.emulateMedia({ colorScheme: OTHER[theme] });
      await seedTheme(page, theme);
    });

    test('Graph: welcome card', async ({ page }) => {
      await page.goto('/');
      await expect(page.locator('dialog.first-time-overlay, .first-time-overlay dialog').first()).toBeVisible();
      await expectContrast(page, ['Welcome']);
    });

    test('Graph: map, filters, help and messages', async ({ page }) => {
      await seedFirstTimeSeen(page);
      await boot(page);
      for (const header of await page.locator('.graph-group-header').all()) await header.click();
      await expectContrast(page, ['Callable', 'Execution', 'No node selected', 'search', 'System', 'Visible Nodes']);

      const node = await loneliestNode(page);
      await page.mouse.move(node.x - 2, node.y);
      await page.mouse.move(node.x, node.y, { steps: 3 });
      const tooltip = page.locator('.float-tooltip-kap');
      await expect(tooltip).toBeVisible();
      await expectContrast(page, ['in-edges', 'click to see its connections']);

      await page.keyboard.press('?');
      await expect(page.getByRole('dialog', { name: 'Keyboard shortcuts' })).toBeVisible();
      await expectContrast(page, ['Keyboard Shortcuts', 'zoom in']);

      await page.goto('/?symbol=go:missing');
      await expect(page.locator('.load-error-banner')).toBeVisible();
      await expectContrast(page, ['is not in this index']);
    });

    test('Graph: focus view and source', async ({ page }) => {
      await seedFirstTimeSeen(page);
      await boot(page);
      await search(page, 'TestAlpha', 'example.test/ksfixture:TestAlpha');
      await expectCenter(page, TEST_ALPHA);
      await expect(page.locator('.panel pre').first()).toContainText('func TestAlpha');
      await expectContrast(page, ['Outgoing', 'Incoming', 'TestAlpha', 'func TestAlpha', 'move along the graph', 'Map']);

      await page.locator(`[data-focus-node="${ALPHA}"]`).hover();
      await expect(page.locator('[data-focus-view] [role="tooltip"]')).toBeVisible();
      await expectContrast(page, ['main.go:3']);

      await failing(page, '**/api/**impact*', async () => {
        await page.getByRole('button', { name: /Impact/ }).click();
        await expect(page.locator('.impact-error, .impact-panel').first()).toBeVisible();
        await expectContrast(page, ['Impact']);
      });
    });

    test('Graph: patches of tickets and of rewritten history', async ({ page }) => {
      const commit = { sha: SHA, subject: 'fix: retry the charge (#66)', author_time: 1767225600 };
      await answer(page, '**/api/tickets?*', [{
        issue_id: '#66', hunk_count: 1, commit_count: 1, sample_commits: [{ ...commit, top_files: ['shop/billing'] }],
      }]);
      await answer(page, '**/api/evidence?*', {
        intent: '',
        hits: [{
          commit: { ...commit, issue_ids: ['#66'] },
          hunks: [{
            id: 'hunk-1', file_path: 'shop/charge.go', start_line: 12, end_line: 14,
            patch_text: '@@ -12,1 +12,1 @@\n-charge()\n+retry(charge)\n unchanged\n',
            modifies: [{ qname: 'shop.Charge', type: 'callable', file_path: 'shop/charge.go', start_line: 12 }],
          }],
        }],
      });
      await answer(page, '**/api/nodes/ambiguous', [
        { id: 'c1', type: 'commit', name: SHA.slice(0, 12), qualified_name: `commit:${SHA}`, signature: '1767225600: feat: add coupons', confidence: 'AMBIGUOUS' },
        { id: 'h1', type: 'hunk', name: 'hunk', qualified_name: `hunk:${SHA}:shop/coupon.go:0`, file_path: 'shop/coupon.go', start_line: 3, confidence: 'AMBIGUOUS' },
      ]);
      await page.route('**/api/v2/graph/blob/h1', (route) => route.fulfill({ body: '+func Coupon() {}' }));
      await seedFirstTimeSeen(page);
      await boot(page);

      await page.getByRole('button', { name: 'Toggle Ticket index panel' }).click();
      await page.locator('.ticket-index').getByRole('button', { name: /#66/ }).click();
      await page.getByRole('button', { name: 'Load patches for #66' }).click();
      await page.getByRole('button', { name: 'Toggle Recovery panel' }).click();
      await page.locator('.recovery-panel').getByRole('button', { name: /feat: add coupons/ }).click();
      await page.getByRole('button', { name: 'Show patch for shop/coupon.go' }).click();
      await expect(page.locator('.recovery-panel')).toContainText('+func Coupon() {}');
      await expectContrast(page, ['@@ -12,1 +12,1 @@', '-charge()', '+retry(charge)', 'unchanged', '+func Coupon() {}']);
    });

    test('Atlas: panels and canvas', async ({ page }) => {
      await page.addInitScript(recordCanvasTexts);
      await page.goto('/atlas/');
      await expect(page.getByText(/chunks loaded/)).toBeVisible();
      await expectContrast(page, ['Atlas', '공간 3D', 'points', '색 기준']);
      await page.getByRole('textbox').fill('Alpha');
      await expect(page.locator('[class*="hit"]').first()).toBeVisible();
      await expectContrast(page, ['Alpha', '종합', 'return "alpha"', '검색 히트']);
      for (const [view, label] of [['공간 3D', 'PC1'], ['점수 축', '종합 점수'], ['유사도 행렬', '코사인 유사도']]) {
        await page.getByRole('button', { name: view }).click();
        await expectContrast(page, [view]);
        await expectCanvasContrast(page, [label]);
      }
      await failing(page, '**/api/v2/vector/search*', async () => {
        await page.getByRole('textbox').fill('Beta');
        await expect(page.locator('[class*="err"]')).toBeVisible();
        await expectContrast(page, ['out of order']);
      });
    });

    test('Ontology: tabs, tables and an error', async ({ page }) => {
      await page.goto('/ontology/');
      for (const [tab, text] of [['concepts', 'alpha-behavior'], ['requirements', 'req-alpha-01'],
        ['assertions', 'as-alpha-01'], ['drift', 'No drifted assertions.']]) {
        await page.getByRole('button', { name: tab, exact: true }).click();
        await expect(page.locator('tbody')).toContainText(text);
        await expectContrast(page, [tab, text, 'Search rows']);
      }
      await failing(page, '**/api/v2/ontology/concepts*', async () => {
        await page.reload();
        await expect(page.getByText(/500|out of order/).first()).toBeVisible();
        await expectContrast(page, ['concepts']);
      });
    });

    test('Governance: the four states of the banner, tables and an error', async ({ page }) => {
      const AUDIT_LOG = '**/api/v2/governance/audit-log*';
      const entry = { audit_id: 1, decision_id: 'dec-1', action: 'staged', created_at: 1, entry_hash: 'ab12' };
      const verdict = (chain_status, entries = []) => ({
        entries, total: entries.length, chain_status, chain_valid: chain_status === 'verified',
        chain_entries: entries.length, chain_error: 'chain is broken',
      });
      for (const [body, text] of [
        [verdict('verified', [entry]), 'VALID (SHA-256'],
        [verdict('invalid', [entry]), 'INVALID (chain is broken)'],
        [verdict('empty'), 'the audit log has no hash-chained entries'],
        [verdict('unavailable'), 'this server has no audit log'],
      ]) {
        await answer(page, AUDIT_LOG, body);
        await page.goto('/governance/');
        await expect(page.getByText(text)).toBeVisible();
        await expectContrast(page, ['Audit Chain Verification', text, body.total ? 'dec-1' : 'No audit entries.']);
      }
      await failing(page, AUDIT_LOG, async () => {
        await page.reload();
        await expect(page.getByText(/500|out of order/).first()).toBeVisible();
        await expectContrast(page, ['Governance']);
      });
    });
  });
}

test.describe('The theme', () => {
  for (const theme of ['light', 'dark']) {
    test(`${theme} is there before any code of the page runs`, async ({ page }) => {
      await page.emulateMedia({ colorScheme: OTHER[theme] });
      await seedTheme(page, theme);
      await page.route('**/_next/**/*.js', () => {});
      for (const path of PAGES) {
        await page.goto(path, { waitUntil: 'commit' });
        await expect(page.getByRole('radiogroup', { name: 'Theme' })).toBeVisible();
        await expectTheme(page, theme);
      }
      await page.unrouteAll({ behavior: 'ignoreErrors' });
    });
  }

  test('the Atlas draws nothing before it knows the colors', async ({ page }) => {
    await seedTheme(page, 'light');
    await page.addInitScript(() => {
      window.lineColors = [];
      const stroke = CanvasRenderingContext2D.prototype.stroke;
      CanvasRenderingContext2D.prototype.stroke = function record(...args) {
        window.lineColors.push(this.strokeStyle);
        return stroke.apply(this, args);
      };
    });
    await page.goto('/atlas/');
    await expect.poll(() => page.evaluate(() => window.lineColors.length)).toBeGreaterThan(0);
    // A canvas keeps black, its default, when it is given an empty color.
    expect(await page.evaluate(() => window.lineColors)).not.toContain('#000000');
  });

  test('follows the operating system until the user chooses one', async ({ page }) => {
    await page.emulateMedia({ colorScheme: 'light' });
    await page.goto('/ontology/');
    await expectTheme(page, 'light');
    await expect(option(page, 'System')).toBeChecked();
    await page.emulateMedia({ colorScheme: 'dark' });
    await expectTheme(page, 'dark');

    await option(page, 'Light').click();
    await expectTheme(page, 'light');
    await page.emulateMedia({ colorScheme: 'light' });
    await page.emulateMedia({ colorScheme: 'dark' });
    await expectTheme(page, 'light');

    await option(page, 'System').click();
    await expectTheme(page, 'dark');
  });

  test('stays after a reload, on every page and in other tabs', async ({ page, context }) => {
    await seedFirstTimeSeen(page);
    await page.emulateMedia({ colorScheme: 'dark' });
    await page.goto('/governance/');
    const other = await context.newPage();
    await other.emulateMedia({ colorScheme: 'dark' });
    await other.goto('/ontology/');
    await expectTheme(other, 'dark');

    await option(page, 'Light').click();
    await expectTheme(other, 'light');
    await expect(option(other, 'Light')).toBeChecked();
    await page.reload();
    await expectTheme(page, 'light');
    for (const name of ['Graph', 'Atlas', 'Ontology', 'Governance']) {
      await page.getByRole('link', { name }).click();
      await expect(page.getByRole('link', { name })).toHaveClass(/active/);
      await expect(option(page, 'Light')).toBeChecked();
      await expectTheme(page, 'light');
    }
  });

  test('works when the browser blocks the storage', async ({ page }) => {
    await page.addInitScript(() => Object.defineProperty(window, 'localStorage', {
      get() { throw new DOMException('blocked', 'SecurityError'); },
    }));
    await page.emulateMedia({ colorScheme: 'light' });
    await page.goto('/ontology/');
    await expectTheme(page, 'light');
    await option(page, 'Dark').click();
    await expectTheme(page, 'dark');
  });

  test('can be chosen with the keyboard, and the graph keeps its keys', async ({ page }) => {
    await seedFirstTimeSeen(page);
    await seedTheme(page, 'dark');
    await boot(page);
    await search(page, 'TestAlpha', 'example.test/ksfixture:TestAlpha');
    await expectCenter(page, TEST_ALPHA);
    await option(page, 'Dark').focus();
    await page.keyboard.press('ArrowLeft');
    await expectTheme(page, 'light');
    await expect(option(page, 'Light')).toBeFocused();
    expect(await centerId(page)).toBe(TEST_ALPHA);

    await option(page, 'Dark').click();
    await expectTheme(page, 'dark');
    await page.keyboard.press('ArrowRight');
    await expect(center(page)).not.toHaveAttribute('data-focus-center', TEST_ALPHA);
    await expectTheme(page, 'dark');
  });
});

// pixelsOf counts the pixels of the map in a color.
const pixelsOf = (page, rgb) => page.evaluate(([r, g, b]) => {
  const canvas = document.querySelector('.map-layer canvas');
  const { data } = canvas.getContext('2d').getImageData(0, 0, canvas.width, canvas.height);
  let count = 0;
  for (let i = 0; i < data.length; i += 4) {
    if (data[i] === r && data[i + 1] === g && data[i + 2] === b) count++;
  }
  return count;
}, rgb);

test.describe('Changing the theme', () => {
  for (const view of ['2d', '3d']) {
    test(`keeps the map, the node and the way to it in ${view}, and loads nothing`, async ({ page }) => {
      await seedFirstTimeSeen(page);
      await seedTheme(page, 'dark');
      await boot(page, { view });
      const before = await settledMap(page);
      await page.locator('.node-list .item[title="example.test/ksfixture/make-pack:main"]').click();
      await expectCenter(page, MAIN);
      await page.keyboard.press('ArrowRight');
      await expect(center(page)).not.toHaveAttribute('data-focus-center', MAIN);
      const last = await centerId(page);
      await expectCenter(page, last);

      const requests = [];
      page.on('request', (req) => requests.push(req.url()));
      await page.evaluate(() => { window.samePage = true; });
      await option(page, 'Light').click();
      await expectTheme(page, 'light');
      expect(await centerId(page)).toBe(last);

      await page.keyboard.press('Escape');
      await expect(center(page)).toHaveCount(0);
      await option(page, 'Dark').click();
      await option(page, 'Light').click();
      const after = await settledMap(page);
      expect(after.camera).toEqual(before.camera);
      for (const [id, position] of Object.entries(before.nodes)) expect(after.nodes[id], id).toEqual(position);
      expect(await page.evaluate(() => window.samePage)).toBe(true);
      expect(requests).toEqual([]);

      await expect.poll(() => hasRing(page, last, THEMES.light.ring)).toBe(true);
      if (view === '2d') {
        await expect.poll(() => pixelsOf(page, THEMES.light.callable)).toBeGreaterThan(20);
        expect(await pixelsOf(page, THEMES.dark.callable)).toBe(0);
      }
      await page.locator('.topbar').getByRole('button', { name: /Back/ }).click();
      await expectCenter(page, last);
      await page.locator('.topbar').getByRole('button', { name: /Back/ }).click();
      await expectCenter(page, MAIN);
    });
  }
});
