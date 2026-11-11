#!/usr/bin/env node
// Third-party Agent authorization e2e: run an OAuth 2.1 authorization-code +
// PKCE flow for the registered `agent_oauth` application, sign in as the
// dedicated test user, grant consent, and write the authorization code and
// code verifier to a 0600 file. The token exchange is performed by
// organization_e2e.py so no secret or token crosses this process.
//
// The access token returned by the code exchange is intentionally not used:
// Logto requires a refresh-token exchange with organization_id to mint an
// organization-scoped API token.
import { readFileSync, writeFileSync, chmodSync } from 'node:fs';
import { createHash, randomBytes } from 'node:crypto';
import { createRequire } from 'node:module';

const require = createRequire(new URL('../../../web/package.json', import.meta.url));
const { chromium } = require('playwright-core');

const BASE = process.env.DRIVE_E2E_BASE_URL || 'https://drive.localhost';
const CHROME = process.env.DRIVE_E2E_CHROME || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';
const USER_FILE = process.env.DRIVE_E2E_USER_FILE || '/tmp/drive-e2e/user.json';
const SECRETS = process.env.DRIVE_E2E_SECRETS || 'deploy/v2/secrets';
const OUTPUT = process.env.DRIVE_E2E_AGENT_CODE_FILE || '/tmp/drive-e2e/agent-code.json';
const TIMEOUT = Number(process.env.DRIVE_E2E_TIMEOUT_MS || 180000);
const REDIRECT = BASE + '/drive/agent/callback';
const RESOURCE = BASE + '/v2';
const SCOPE = 'openid profile offline_access urn:logto:scope:organizations drive.read';

function fail(message) {
  console.error('E2E_AGENT_FAIL', message);
  process.exit(1);
}
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));

function b64url(buffer) {
  return buffer.toString('base64url');
}
function readPrivateJson(path) {
  return JSON.parse(readFileSync(path, 'utf8'));
}

const user = readPrivateJson(USER_FILE);
const app = readPrivateJson(`${SECRETS}/logto-app-secrets.json`).apps.agent_oauth;
if (!app?.client_id) fail('agent_oauth client_id missing');

const verifier = b64url(randomBytes(48));
const challenge = b64url(createHash('sha256').update(verifier).digest());
const state = b64url(randomBytes(24));
const nonce = b64url(randomBytes(16));

const auth = new URL(BASE + '/oidc/auth');
auth.searchParams.set('client_id', app.client_id);
auth.searchParams.set('redirect_uri', REDIRECT);
auth.searchParams.set('response_type', 'code');
auth.searchParams.set('scope', SCOPE);
auth.searchParams.set('state', state);
auth.searchParams.set('nonce', nonce);
auth.searchParams.set('code_challenge', challenge);
auth.searchParams.set('code_challenge_method', 'S256');
auth.searchParams.set('resource', RESOURCE);
auth.searchParams.set('prompt', 'consent');

const browser = await chromium.launch({
  executablePath: CHROME,
  headless: true,
  args: ['--no-sandbox', '--disable-dev-shm-usage', '--ignore-certificate-errors'],
});
const context = await browser.newContext({ ignoreHTTPSErrors: true, locale: 'zh-CN' });
const page = await context.newPage();
page.setDefaultTimeout(TIMEOUT);

try {
  await page.goto(auth.toString(), { waitUntil: 'domcontentloaded' });
  await page.waitForSelector('input', { timeout: 60000 });
  const email = page.locator('input[name="email"], input[name="username"], input[name="identifier"], input[type="email"]').first();
  await email.waitFor({ state: 'visible' });
  await email.fill(user.username || user.email);
  const password = page.locator('input[type="password"]').first();
  if (!(await password.isVisible().catch(() => false))) {
    await email.press('Enter');
  }
  await password.waitFor({ state: 'visible', timeout: 60000 });
  await password.fill(user.password);
  const submit = page.locator('button[type="submit"], button:has-text("Sign in"), button:has-text("Sign In"), button:has-text("登录")').first();
  if (await submit.count() && await submit.isVisible().catch(() => false)) await submit.click();
  else await password.press('Enter');

  // Third-party consent. Logto may ask for the organization in a second step;
  // this flow requests a user-delegated refresh token and chooses the
  // organization during the refresh exchange instead.
  let approved = false;
  for (let attempt = 0; attempt < 40; attempt++) {
    const url = new URL(page.url());
    if (url.origin === new URL(BASE).origin && url.pathname === '/drive/agent/callback') break;
    const authorize = page.locator('button:has-text("Authorize"), button:has-text("Allow"), button:has-text("同意"), button:has-text("授权")').first();
    if (await authorize.count() && await authorize.isVisible().catch(() => false)) {
      await authorize.click().catch(() => {});
      approved = true;
    }
    await sleep(500);
  }
  await page.waitForURL(url => url.pathname === '/drive/agent/callback', { timeout: 60000 });
  const result = new URL(page.url());
  if (result.searchParams.get('state') !== state) fail('authorization state mismatch');
  const error = result.searchParams.get('error');
  if (error) fail(`authorization failed: ${error} ${result.searchParams.get('error_description') || ''}`.trim());
  const code = result.searchParams.get('code');
  if (!code) fail('authorization code missing');

  writeFileSync(OUTPUT, JSON.stringify({
    code, code_verifier: verifier, redirect_uri: REDIRECT, resource: RESOURCE,
    scope: SCOPE, state, consent_clicked: approved,
  }), { mode: 0o600 });
  chmodSync(OUTPUT, 0o600);
  console.log('E2E_AGENT_RESULT ' + JSON.stringify({ consentClicked: approved, callback: 'ok', stateMatched: true }));
} finally {
  await context.close().catch(() => {});
  await browser.close().catch(() => {});
}
