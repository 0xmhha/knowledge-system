// Browser login E2E for a viewer started with --auth-token-file.
//
// Run it against a protected server only:
//   VIEWER_BASE_URL=http://127.0.0.1:8787 VIEWER_AUTH_TOKEN_FILE=/path/to/token \
//     npx playwright test auth.spec.js
// Without VIEWER_AUTH_TOKEN_FILE the suite is skipped, because the other specs
// expect a server without a token.
import fs from 'node:fs';
import http from 'node:http';
import process from 'node:process';
import { test, expect } from '@playwright/test';
import { expectCenter } from './_focus.js';
import { seedFirstTimeSeen } from './_lib.js';

const tokenFile = process.env.VIEWER_AUTH_TOKEN_FILE;
const pages = ['/', '/atlas/', '/ontology/', '/governance/'];
const SYMBOL = 'go:example.test/ksfixture:Alpha';

const basic = (user, password) => `Basic ${Buffer.from(`${user}:${password}`).toString('base64')}`;

async function openLoggedIn(browser, baseURL, token) {
  const context = await browser.newContext({
    baseURL,
    httpCredentials: { username: 'cks', password: token },
  });
  const page = await context.newPage();
  await seedFirstTimeSeen(page);
  return { context, page };
}

test.describe('Viewer login with --auth-token-file', () => {
  test.skip(!tokenFile, 'VIEWER_AUTH_TOKEN_FILE is not set');

  let token;
  test.beforeAll(() => {
    token = fs.readFileSync(tokenFile, 'utf8').trim();
  });

  test('browser login loads every dashboard page', async ({ browser, baseURL }) => {
    const { context, page } = await openLoggedIn(browser, baseURL, token);
    const failures = [];
    page.on('response', (res) => {
      if (res.status() >= 400) failures.push(`${res.status()} ${new URL(res.url()).pathname}`);
    });

    for (const path of pages) {
      const data = page.waitForResponse(
        (res) => new URL(res.url()).pathname.startsWith('/api/v2/') && res.ok(),
      );
      const document = await page.goto(path);
      expect(document.status(), path).toBe(200);
      await data;
    }

    await page.goto('/');
    await page.waitForFunction(() => {
      const m = document.querySelector('.bottombar')?.textContent?.match(/(\d+)\s*nodes\s*\/\s*(\d+)\s*edges/);
      return !!m && Number(m[1]) > 0 && Number(m[2]) > 0;
    });
    expect(failures).toEqual([]);
    await context.close();
  });

  test('the saved theme is there before any code of the page runs', async ({ browser, baseURL }) => {
    const { context, page } = await openLoggedIn(browser, baseURL, token);
    await page.emulateMedia({ colorScheme: 'dark' });
    await page.addInitScript(() => localStorage.setItem('ckg.theme', 'light'));
    await page.route('**/_next/**/*.js', () => {});
    for (const path of pages) {
      await page.goto(path, { waitUntil: 'commit' });
      await expect(page.locator('html'), path).toHaveAttribute('data-theme', 'light');
    }
    await context.close();
  });

  test('a symbol link works after the login, clicked or typed', async ({ browser, baseURL }) => {
    const { context, page } = await openLoggedIn(browser, baseURL, token);
    const failures = [];
    page.on('response', (res) => {
      if (res.status() >= 400) failures.push(`${res.status()} ${new URL(res.url()).pathname}`);
    });
    // The index has no assertion with a symbol.
    await page.route('**/api/v2/ontology/assertions*', (route) => route.fulfill({
      json: {
        assertions: [{
          assertion_id: 'as-1', concept_id: 'c', symbol_id: SYMBOL, predicate: 'IMPLEMENTED_BY',
          confidence: 1, status: 'verified', drift_status: 'fresh', created_at: 1,
        }],
        total: 1, total_matching: 1,
      },
    }));
    await page.goto('/ontology/');
    await page.getByRole('button', { name: 'assertions' }).click();
    await page.getByRole('link', { name: SYMBOL }).click();
    await expectCenter(page, SYMBOL);
    await page.goto(`/?symbol=${encodeURIComponent(SYMBOL)}`);
    await expectCenter(page, SYMBOL);
    await page.goto('/governance/');
    await page.getByRole('link', { name: 'Graph', exact: true }).click();
    await expect(page.locator('.canvas-host')).toHaveAttribute('data-rendered-nodes', /^[1-9]/);
    expect(failures).toEqual([]);
    await context.close();
  });

  test('401 offers Basic so that a browser shows its login prompt', async ({ playwright, baseURL }) => {
    const api = await playwright.request.newContext({ baseURL });
    const res = await api.get('/');
    expect(res.status()).toBe(401);
    const schemes = res.headersArray()
      .filter((h) => h.name.toLowerCase() === 'www-authenticate')
      .map((h) => h.value.split(' ')[0]);
    expect(schemes).toEqual(['Bearer', 'Basic']);
    await api.dispose();
  });

  test('missing or wrong credentials get neither pages nor data', async ({ playwright, baseURL }) => {
    const rejected = [undefined, basic('cks', 'wrong'), basic('cks', ''), basic(token, ''), 'Bearer wrong'];
    for (const authorization of rejected) {
      const api = await playwright.request.newContext({
        baseURL,
        extraHTTPHeaders: authorization ? { Authorization: authorization } : {},
      });
      for (const path of ['/', '/api/v2/manifest']) {
        expect((await api.get(path)).status(), path).toBe(401);
      }
      await api.dispose();
    }
  });

  test('bearer clients keep working', async ({ playwright, baseURL }) => {
    const api = await playwright.request.newContext({
      baseURL,
      extraHTTPHeaders: { Authorization: `Bearer ${token}` },
    });
    expect((await api.get('/api/v2/manifest')).status()).toBe(200);
    await api.dispose();
  });

  test('the token file content works as the password as is', async ({ playwright, baseURL }) => {
    const api = await playwright.request.newContext({
      baseURL,
      extraHTTPHeaders: { Authorization: basic('cks', fs.readFileSync(tokenFile, 'utf8')) },
    });
    expect((await api.get('/')).status()).toBe(200);
    await api.dispose();
  });

  test('pages on another site or port cannot use the stored login', async ({ browser, baseURL }) => {
    const target = new URL('/api/v2/manifest', baseURL).href;
    const other = http.createServer((_req, res) => {
      res.setHeader('Content-Type', 'text/html');
      res.end(`<a href="${target}">data</a>`);
    });
    await new Promise((resolve) => other.listen(0, '127.0.0.1', resolve));
    const { context, page } = await openLoggedIn(browser, baseURL, token);
    try {
      expect((await page.goto('/')).status()).toBe(200);
      // localhost is another site than 127.0.0.1; 127.0.0.1 is the same site on another port.
      // A link is used because the browser hides the status of a blocked subresource.
      for (const host of ['localhost', '127.0.0.1']) {
        await page.goto(`http://${host}:${other.address().port}/`);
        const refused = page.waitForResponse((res) => res.url() === target);
        await page.getByRole('link').click();
        expect((await refused).status(), host).toBe(403);
      }
    } finally {
      await context.close();
      await new Promise((resolve) => other.close(resolve));
    }
  });
});
