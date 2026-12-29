import http from 'node:http';
import { test, expect } from '@playwright/test';
import { seedFirstTimeSeen } from './_lib.js';

function attachTrackers(page) {
  const consoleErrors = [];
  const pageErrors = [];
  const failedAPIs = [];

  page.on('console', (msg) => {
    if (msg.type() === 'error') {
      consoleErrors.push(msg.text());
    }
  });
  page.on('pageerror', (err) => {
    pageErrors.push(String(err));
  });
  page.on('requestfailed', (req) => {
    const pathname = new URL(req.url()).pathname;
    if (pathname.startsWith('/api/v2/')) {
      failedAPIs.push(`${req.method()} ${pathname}: ${req.failure()?.errorText || 'failed'}`);
    }
  });
  page.on('response', (res) => {
    const pathname = new URL(res.url()).pathname;
    if (pathname.startsWith('/api/v2/') && res.status() >= 400) {
      failedAPIs.push(`${res.request().method()} ${pathname}: HTTP ${res.status()}`);
    }
  });

  return { consoleErrors, pageErrors, failedAPIs };
}

function assertCleanRun(trackers) {
  expect(trackers.consoleErrors, `console errors: ${trackers.consoleErrors.join('; ')}`).toEqual([]);
  expect(trackers.pageErrors, `page errors: ${trackers.pageErrors.join('; ')}`).toEqual([]);
  expect(trackers.failedAPIs, `failed /api/v2/* calls: ${trackers.failedAPIs.join('; ')}`).toEqual([]);
}

function assertStrictSecurityHeaders(headers, label) {
  const csp = headers['content-security-policy'] || '';
  expect(csp, `${label}: missing CSP`).toContain("default-src 'self'");
  expect(csp, `${label}: missing script-src 'self'`).toContain("script-src 'self'");
  expect(csp, `${label}: missing object-src 'none'`).toContain("object-src 'none'");
  expect(csp, `${label}: missing frame-ancestors 'none'`).toContain("frame-ancestors 'none'");
  expect(csp, `${label}: missing base-uri 'self'`).toContain("base-uri 'self'");
  expect(csp, `${label}: must not allow unsafe-eval`).not.toContain('unsafe-eval');
  for (const dir of csp.split(';')) {
    const trimmed = dir.trim();
    if (trimmed.startsWith('script-src')) {
      expect(trimmed, `${label}: script-src must not allow unsafe-inline`).not.toContain('unsafe-inline');
    }
  }
  expect(headers['x-content-type-options'], `${label}: X-Content-Type-Options`).toBe('nosniff');
  expect(headers['x-frame-options'], `${label}: X-Frame-Options`).toBe('DENY');
  expect(headers['referrer-policy'], `${label}: Referrer-Policy`).toBe('no-referrer');
}

function rawHTTPGet(baseURL, reqPath, extraHeaders = {}) {
  const u = new URL(baseURL);
  return new Promise((resolve, reject) => {
    const req = http.request(
      {
        hostname: u.hostname,
        port: u.port,
        path: reqPath,
        method: 'GET',
        headers: extraHeaders,
      },
      (res) => {
        const chunks = [];
        res.on('data', (c) => chunks.push(c));
        res.on('end', () => {
          resolve({
            status: res.statusCode,
            headers: res.headers,
            body: Buffer.concat(chunks).toString('utf8'),
          });
        });
      },
    );
    req.on('error', reject);
    req.end();
  });
}

test.beforeEach(async ({ page }) => {
  await seedFirstTimeSeen(page);
});

test.describe('Unified v2 viewer E2E', () => {
  test('/ Graph explorer renders nodes, edges, flow controls, and impact', async ({ page }) => {
    const trackers = attachTrackers(page);

    const manifestPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/manifest') && res.status() === 200,
    );
    await page.goto('/');
    await manifestPromise;

    await expect(page.locator('.canvas-host canvas')).toBeVisible({ timeout: 30000 });
    await page.waitForFunction(
      () => {
        const m = document.querySelector('.bottombar')?.textContent?.match(/(\d+)\s*nodes\s*\/\s*(\d+)\s*edges/);
        return !!m && parseInt(m[1], 10) > 0 && parseInt(m[2], 10) > 0;
      },
      null,
      { timeout: 30000 },
    );

    await expect(page.locator('.trace-controls')).toBeVisible();
    await expect(page.locator('.node-list .item').first()).toBeVisible({ timeout: 15000 });
    await page.locator('.node-list .item').first().click();

    await expect(page.locator('.node-detail h3')).toBeVisible();
    const impactBtn = page.locator('.node-detail .impact-btn');
    await expect(impactBtn).toBeEnabled();

    const impactPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/graph/impact') && res.status() === 200,
    );
    await impactBtn.click();
    await impactPromise;

    assertCleanRun(trackers);
  });

  test('/atlas/ Vector Atlas loads projection and searches', async ({ page }) => {
    const trackers = attachTrackers(page);

    const projPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/vector/atlas-projection') && res.status() === 200,
    );
    await page.goto('/atlas/');
    await projPromise;

    await expect(page.locator('h1')).toContainText('Atlas');
    await expect(page.locator('canvas')).toBeVisible();

    const searchInput = page.getByRole('textbox');
    const searchPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/vector/search') && res.status() === 200,
    );
    await searchInput.fill('Alpha');
    await searchPromise;

    assertCleanRun(trackers);
  });

  test('/atlas/ XSS payloads in symbols, files, and cluster labels render safely as text', async ({ page }) => {
    const trackers = attachTrackers(page);
    const xssPayload = '<img src=x onerror="window.__atlasXss=1">';

    await page.route('**/api/v2/vector/atlas-projection*', async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          n: 1,
          xyz: [0, 0, 0],
          meta: [[
            'chunk-xss-1',
            xssPayload,
            'pkg/' + xssPayload + '.go',
            xssPayload,
            'go',
            'callable',
            42,
            0,
            0,
          ]],
          cluster_labels: [xssPayload],
          dim: 64,
          evr: [0.5, 0.3, 0.2],
          db: 'xss-mock.db',
          model: 'hash',
          projection: true,
        }),
      });
    });

    await page.route('**/api/v2/vector/search*', async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          hits: [{
            chunk_id: 'chunk-xss-1',
            symbol: xssPayload,
            score: { normalized: 0.85 },
            citation: { file: 'pkg/' + xssPayload + '.go', start_line: 1, end_line: 10 },
            snippet: xssPayload,
            category: 'code',
          }],
          query_xyz: [0.1, 0.1, 0.1],
          sim: [[1.0]],
          metadata: { tokens_used: 10 },
        }),
      });
    });

    const projPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/vector/atlas-projection') && res.status() === 200,
    );
    await page.goto('/atlas/');
    await projPromise;
    await expect(page.getByText('1 chunks loaded')).toBeVisible();

    const canvas = page.locator('canvas');
    await expect(canvas).toBeVisible();
    const box = await canvas.boundingBox();
    expect(box).not.toBeNull();

    const tip = page.locator('canvas + div');

    // 1. Space mode hover (point at [0,0,0] projects to exact canvas center).
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    await expect(tip).toBeVisible();
    await expect(tip).toContainText(xssPayload);
    expect(await tip.locator('img').count()).toBe(0);

    // Trigger search so score and matrix modes also render the XSS payload.
    const searchPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/vector/search') && res.status() === 200,
    );
    await page.getByRole('textbox').fill('xss');
    await searchPromise;
    await expect(page.getByText(xssPayload).first()).toBeVisible();

    // 2. Score axis mode hover.
    await page.getByRole('button', { name: '점수 축' }).click();
    const scoreX = box.x + 80 + ((0.85 - 0.3) / 0.7) * (box.width - 130);
    const scoreY = box.y + box.height - 124;
    await page.mouse.move(scoreX, scoreY);
    await expect(tip).toBeVisible();
    await expect(tip).toContainText(xssPayload);
    expect(await tip.locator('img').count()).toBe(0);

    // 3. Similarity matrix mode hover (cell (0,0) at ox=120, oy=70).
    await page.getByRole('button', { name: '유사도 행렬' }).click();
    await page.mouse.move(box.x + 125, box.y + 75);
    await expect(tip).toBeVisible();
    await expect(tip).toContainText(xssPayload);
    expect(await tip.locator('img').count()).toBe(0);

    expect(await page.evaluate(() => window.__atlasXss)).toBeUndefined();
    assertCleanRun(trackers);
  });

  test('/ontology/ Ontology Explorer loads concepts, requirements, assertions, and drift', async ({ page }) => {
    const trackers = attachTrackers(page);

    const conceptsPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/ontology/concepts') && res.status() === 200,
    );
    const reqsPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/ontology/requirements') && res.status() === 200,
    );
    const assertionsPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/ontology/assertions') && res.status() === 200,
    );
    const driftPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/ontology/drift') && res.status() === 200,
    );

    await page.goto('/ontology/');
    await Promise.all([conceptsPromise, reqsPromise, assertionsPromise, driftPromise]);

    await expect(page.locator('h1')).toHaveText('Ontology Explorer (Read-Only)');
    await expect(page.locator('table')).toBeVisible();

    for (const tab of ['requirements', 'assertions', 'drift', 'concepts']) {
      await page.getByRole('button', { name: tab, exact: true }).click();
    }

    assertCleanRun(trackers);
  });

  test('/governance/ Governance & Audit Log reports the hash chain state', async ({ page }) => {
    const trackers = attachTrackers(page);

    const pendingPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/governance/pending') && res.status() === 200,
    );
    const auditPromise = page.waitForResponse(
      (res) => res.url().includes('/api/v2/governance/audit-log') && res.status() === 200,
    );

    await page.goto('/governance/');
    await Promise.all([pendingPromise, auditPromise]);

    await expect(page.locator('h1')).toHaveText('Governance & Audit Log (Read-Only)');
    // The fixture database has no audit entries.
    await expect(page.getByText('NOTHING TO VERIFY')).toBeVisible();
    await expect(page.locator('h2', { hasText: 'Decision Proposals' })).toBeVisible();
    await expect(page.locator('h2', { hasText: 'Audit Log' })).toBeVisible();

    assertCleanRun(trackers);
  });

  test('Security headers, DNS rebinding 403, and path traversal rejection', async ({ request }, testInfo) => {
    const baseURL = testInfo.project.use.baseURL;

    for (const route of ['/', '/atlas/', '/ontology/', '/governance/', '/api/v2/manifest']) {
      const resp = await request.get(route);
      expect(resp.status(), `${route} status`).toBe(200);
      assertStrictSecurityHeaders(resp.headers(), route);
    }

    const evilHostResp = await rawHTTPGet(baseURL, '/api/v2/manifest', { Host: 'evil.attacker.com' });
    expect(evilHostResp.status).toBe(403);
    assertStrictSecurityHeaders(evilHostResp.headers, 'evil Host 403');

    for (const fwdHeaders of [
      { 'X-Forwarded-Host': 'evil.example' },
      { 'X-Forwarded-Host': '127.0.0.1:3001' },
      { Forwarded: 'for=127.0.0.1; host=127.0.0.1:3001' },
    ]) {
      const fwdResp = await rawHTTPGet(baseURL, '/api/v2/manifest', fwdHeaders);
      expect(fwdResp.status, JSON.stringify(fwdHeaders)).toBe(403);
      assertStrictSecurityHeaders(fwdResp.headers, `forwarded host 403 ${JSON.stringify(fwdHeaders)}`);
    }

    const traversalResp = await rawHTTPGet(baseURL, '/%2e%2e/etc/passwd');
    expect([403, 404]).toContain(traversalResp.status);
    assertStrictSecurityHeaders(traversalResp.headers, 'traversal');
  });
});
