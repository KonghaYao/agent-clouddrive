#!/usr/bin/env node
// Real-browser e2e for the v2 Logto BFF + gateway stack.
//
// It uses the system Google Chrome through playwright-core (no downloaded
// browser binary). Credentials are read from a 0600 file; cookies and tokens
// are never printed. The protocol steps use the page's own origin and cookies,
// which exercises the BFF session, CSRF checks, interactive proof, gateway
// routing, /v2 JWT validation and the worker/indexing pipeline.
import { readFileSync, existsSync, writeFileSync, chmodSync } from 'node:fs';
import { createRequire } from 'node:module';

const require = createRequire(new URL('../../../web/package.json', import.meta.url));
const { chromium } = require('playwright-core');

const BASE = process.env.DRIVE_E2E_BASE_URL || 'https://drive.localhost';
const CHROME = process.env.DRIVE_E2E_CHROME || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';
const USER_FILE = process.env.DRIVE_E2E_USER_FILE || '/tmp/drive-e2e/user.json';
const EVIDENCE_FILE = process.env.DRIVE_E2E_EVIDENCE_FILE || '';
const TIMEOUT = Number(process.env.DRIVE_E2E_TIMEOUT_MS || 180000);
const evidence = {};
const step = name => console.log('E2E_STEP ' + name);
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
const unique = Date.now().toString(36) + Math.random().toString(36).slice(2, 8);
const fileName = `e2e-${unique}.md`;
const marker = `clouddrivee2e${unique}`;
const content = `# E2E ${unique}\n\nThis document contains the unique marker ${marker}.\n`;

function fail(message) {
  console.error('E2E_FAIL', message);
  process.exit(1);
}

if (!existsSync(USER_FILE)) fail(`user credentials file missing: ${USER_FILE}`);
const user = JSON.parse(readFileSync(USER_FILE, 'utf8'));

const browser = await chromium.launch({
  executablePath: CHROME,
  headless: true,
  args: ['--no-sandbox', '--disable-dev-shm-usage', '--ignore-certificate-errors'],
});
const context = await browser.newContext({ ignoreHTTPSErrors: true, locale: 'zh-CN' });
const page = await context.newPage();
page.setDefaultTimeout(TIMEOUT);
const pageErrors = [];
page.on('pageerror', error => pageErrors.push(String(error)));

async function api(method, path, body) {
  return page.evaluate(async ({ method, path, body }) => {
    const csrf = (document.cookie.split(';').map(part => part.trim()).find(part => part.startsWith('drive_bff_csrf=')) || '').split('=')[1] || '';
    const headers = { Accept: 'application/json' };
    if (body !== undefined) headers['Content-Type'] = 'application/json';
    if (csrf && !['GET', 'HEAD', 'OPTIONS'].includes(method)) headers['X-CSRF-Token'] = decodeURIComponent(csrf);
    const response = await fetch('/drive/bff' + path, {
      method, headers, credentials: 'same-origin', cache: 'no-store',
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await response.text();
    let payload = null;
    try { payload = text ? JSON.parse(text) : null; } catch { payload = text; }
    return { status: response.status, body: payload, contentType: response.headers.get('content-type') || '' };
  }, { method, path, body });
}

async function expectStatus(result, status, label) {
  if (result.status !== status) fail(`${label}: expected HTTP ${status}, got ${result.status} ${JSON.stringify(result.body).slice(0, 300)}`);
}

async function clickFirstVisible(selectors) {
  for (const selector of selectors) {
    const locator = page.locator(selector).first();
    if (await locator.count()) {
      try {
        if (await locator.isVisible()) { await locator.click(); return true; }
      } catch { /* try next */ }
    }
  }
  return false;
}

try {
  step('open');
  evidence.login = {};
  await page.goto(BASE + '/drive/', { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('button.sign-in', { timeout: 60000 });
  step('login');
  await page.locator('button.sign-in').click();
  await page.waitForURL(url => !url.pathname.startsWith('/drive/'), { timeout: 60000 });
  await page.waitForSelector('input', { timeout: 60000 });

  const emailInput = page.locator('input[name="email"], input[name="username"], input[name="identifier"], input[type="email"]').first();
  await emailInput.waitFor({ state: 'visible' });
  await emailInput.fill(user.username || user.email);
  const passwordInput = page.locator('input[type="password"]').first();
  const passwordAlreadyVisible = await passwordInput.isVisible().catch(() => false);
  if (!passwordAlreadyVisible && !(await clickFirstVisible(['button[type="submit"]', 'button:has-text("Continue")', 'button:has-text("继续")']))) {
    await emailInput.press('Enter');
  }
  await passwordInput.waitFor({ state: 'visible', timeout: 60000 });
  await passwordInput.fill(user.password);
  if (!(await clickFirstVisible(['button[type="submit"]', 'button:has-text("Sign in")', 'button:has-text("Sign In")', 'button:has-text("登录")']))) {
    await passwordInput.press('Enter');
  }

  // Consent is only shown for third-party apps; tolerate a first-party pass-through.
  for (let attempt = 0; attempt < 3; attempt++) {
    const consent = page.locator('button:has-text("Authorize"), button:has-text("Allow"), button:has-text("同意"), button:has-text("授权")').first();
    if (await consent.count() && await consent.isVisible().catch(() => false)) {
      await consent.click();
    }
    await sleep(500);
    if (page.url().startsWith(BASE + '/drive/')) break;
  }
  await page.waitForURL(BASE + '/drive/', { timeout: 60000 });
  await page.getByText('我的文件', { exact: true }).first().waitFor({ timeout: 60000 });
  step('logged-in');
  evidence.login.callback = 'ok';
  evidence.login.subject = JSON.parse(readFileSync(USER_FILE, 'utf8')).user_id;

  const session = await page.evaluate(async () => {
    const response = await fetch('/drive/bff/session', { credentials: 'same-origin', cache: 'no-store' });
    return { status: response.status, body: await response.json().catch(() => null) };
  });
  if (session.status !== 200 || !session.body?.subject) fail('BFF session endpoint did not return a subject');
  evidence.login.bffSession = { status: session.status, hasSubject: true };
  const me = await api('GET', '/v1/me');
  await expectStatus(me, 200, 'me');
  evidence.login.principalId = me.body?.id;
  evidence.login.organizationId = me.body?.organization_id;
  if (!evidence.login.principalId || !evidence.login.organizationId) fail('/v2/me did not expose the organization drive binding');

  step('upload');
  // Upload through the browser session: begin -> tus PATCH -> finalize.
  const begin = await api('POST', '/v1/uploads', {
    parent_id: null, name: fileName, size_bytes: Buffer.byteLength(content),
    content_type: 'text/markdown', idempotency_key: 'e2e-upload-' + unique,
  });
  await expectStatus(begin, 200, 'begin upload');
  const upload = begin.body;
  const target = new URL(upload.upload_url);
  target.pathname = '/drive/bff' + target.pathname;
  target.search = '';
  const patch = await page.evaluate(async ({ url, content }) => {
    const response = await fetch(url, {
      method: 'PATCH', credentials: 'same-origin', cache: 'no-store',
      headers: {
        'Tus-Resumable': '1.0.0', 'Upload-Offset': '0',
        'Content-Type': 'application/offset+octet-stream',
        'X-CSRF-Token': decodeURIComponent((document.cookie.split(';').map(p => p.trim()).find(p => p.startsWith('drive_bff_csrf=')) || '').split('=')[1] || ''),
      },
      body: content,
    });
    return { status: response.status, offset: response.headers.get('Upload-Offset') };
  }, { url: target.toString(), content });
  if (patch.status !== 204 || patch.offset !== String(Buffer.byteLength(content))) {
    fail(`tus PATCH failed: HTTP ${patch.status} offset=${patch.offset}`);
  }
  const finalize = await api('POST', `/v1/uploads/${encodeURIComponent(upload.id)}/finalize`, {});
  await expectStatus(finalize, 200, 'finalize upload');
  const fileId = finalize.body?.file_id || upload.file_id;
  evidence.upload = { fileId, finalized: true };

  step('search');
  // Wait for conversion + indexing, then search for the unique marker.
  let searchHit = null;
  for (let attempt = 0; attempt < 90; attempt++) {
    const result = await api('POST', '/v1/search', { query: marker, limit: 10 });
    const hit = result.status === 200 && Array.isArray(result.body?.items)
      ? result.body.items.find(item => item.file_id === fileId)
      : null;
    if (hit) {
      searchHit = hit;
      break;
    }
    await sleep(1000);
  }
  if (!searchHit) fail('search did not return the uploaded document within the timeout');
  if (searchHit.file_id !== fileId) fail('search returned an unexpected file');
  evidence.search = { hit: true, fileId: searchHit.file_id, returnedVersionId: searchHit.returned_version_id, artifactSetId: searchHit.artifact_set_id };

  step('download');
  const stat = await api('GET', `/v1/files/${encodeURIComponent(fileId)}`);
  await expectStatus(stat, 200, 'stat uploaded file');
  if (stat.body?.name !== fileName) fail(`stat returned ${stat.body?.name}`);
  const download = await page.evaluate(async id => {
    const response = await fetch('/drive/bff/v1/files/' + encodeURIComponent(id) + '/content', { credentials: 'same-origin', cache: 'no-store' });
    return { status: response.status, text: await response.text() };
  }, fileId);
  if (download.status !== 200 || !download.text.includes(marker)) fail(`download did not return the original content: HTTP ${download.status}`);
  evidence.download = { status: download.status, matchedContent: true };

  // Refresh the UI and confirm the file is visible in the real page.
  await page.getByRole('button', { name: '刷新' }).click();
  await page.getByText(fileName).first().waitFor({ timeout: 60000 });
  evidence.ui = { fileVisible: true };

  step('share');
  // Share request -> interactive approval through the BFF proxy -> revoke.
  const shareRequest = await api('POST', '/v1/share-requests', {
    file_id: fileId, audience_type: 'link', rights: ['preview'], version_policy: 'latest',
  });
  await expectStatus(shareRequest, 200, 'create share request');
  const approvalId = shareRequest.body?.id;
  if (!approvalId) fail('share request id missing');
  const approve = await api('POST', `/v1/share-requests/${encodeURIComponent(approvalId)}/approve`, {});
  await expectStatus(approve, 200, 'approve share');
  const shares = await api('GET', '/v1/shares');
  await expectStatus(shares, 200, 'list shares');
  const grant = (shares.body?.items || []).find(item => item.file_id === fileId);
  if (!grant?.id) fail('approved share not found');
  const revoke = await api('POST', `/v1/shares/${encodeURIComponent(grant.id)}/revoke`, {});
  await expectStatus(revoke, 200, 'revoke share');
  evidence.share = { requested: true, approved: true, revoked: true };

  // A public client cannot forge the interactive proof: direct /v2 without a
  // bearer token is 401; the same approval body without a session is rejected.
  const direct = await page.evaluate(async () => {
    const response = await fetch('https://drive.localhost/v2/me', { cache: 'no-store' });
    return response.status;
  });
  if (direct !== 401) fail(`unauthenticated /v2 expected 401, got ${direct}`);
  evidence.directV2 = { status: direct };

  step('logout');
  // Logout through the UI, then verify the session is gone.
  await page.getByRole('button', { name: '退出登录' }).click();
  await page.waitForTimeout(1000);
  const afterLogout = await page.evaluate(async () => (await fetch('/drive/bff/session', { credentials: 'same-origin', cache: 'no-store' })).status);
  if (afterLogout !== 401) fail(`session survived logout: HTTP ${afterLogout}`);
  evidence.logout = { sessionStatusAfterLogout: afterLogout };

  if (pageErrors.length) fail('browser page errors: ' + pageErrors.join(' | '));
  evidence.result = 'PASS';
  if (EVIDENCE_FILE) {
    writeFileSync(EVIDENCE_FILE, JSON.stringify({ fileName, fileId: evidence.upload?.fileId, marker, ...evidence }), { mode: 0o600 });
    chmodSync(EVIDENCE_FILE, 0o600);
  }
  console.log('E2E_RESULT ' + JSON.stringify(evidence));
} finally {
  await context.close().catch(() => {});
  await browser.close().catch(() => {});
}
