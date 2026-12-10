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

  test('/governance/ Governance & Audit Log verifies hash chain', async ({ page }) => {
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
    await expect(page.locator('text=VALID (SHA-256 hash chain verified)')).toBeVisible();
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

    const traversalResp = await rawHTTPGet(baseURL, '/%2e%2e/etc/passwd');
    expect([403, 404]).toContain(traversalResp.status);
    assertStrictSecurityHeaders(traversalResp.headers, 'traversal');
  });
});
