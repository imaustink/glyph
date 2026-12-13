#!/usr/bin/env node
// Enroll (or rotate) the software passkey of the `glyph-agent` Pocket ID
// user, the identity agents use to sign in to PR previews
// (scripts/preview-login.mjs). Run by an operator, not by agents.
//
//   node scripts/preview-agent-enroll.mjs --context <homelab kube context> [--replace]
//
// 1. Mints a one-time sign-in code for glyph-agent with Pocket ID's admin API
//    (STATIC_API_KEY, read from the pocket-id-secrets Secret) and redeems it
//    in a headless Chromium with a virtual authenticator.
// 2. Registers a new passkey on that authenticator and exports it (private
//    key included).
// 3. Writes it to Vault (KV v2 mount `secret`, path aktis/glyph-agent-passkey,
//    key credential.json), the source of truth, and reads it back to check.
//    If that fails, the script stops: the Secret and old passkeys are left
//    alone (the new passkey stays registered but unused; the next --replace
//    removes it).
// 4. Writes it to the Secret aktis/glyph-agent-passkey too, so aktis's egress
//    proxy (which reads it there to sign agents' browsers in to Pocket ID)
//    picks it up now instead of on the ExternalSecret's next refresh. It is
//    not mounted into agent pods.
// 5. With --replace, deletes glyph-agent's other passkeys, but only after
//    steps 3 and 4 succeeded, so neither Vault nor the Secret can be left
//    holding a revoked credential. Without --replace, the script refuses if
//    glyph-agent already has a passkey.
//
// Nothing secret is printed or written to disk. Needs kubectl access to the
// homelab cluster, the vault CLI signed in with write access to
// secret/aktis/glyph-agent-passkey (VAULT_ADDR, VAULT_TOKEN or a token
// helper), and Chromium (CHROME_BIN, or Playwright's).
import { chromium } from '@playwright/test';
import { execFileSync } from 'node:child_process';

const POCKET_ID = 'https://pocket-id.kurpuis.com';
const AGENT = 'glyph-agent';
const SECRET_NS = 'aktis';
const SECRET = 'glyph-agent-passkey';
const VAULT_MOUNT = 'secret';
const VAULT_PATH = 'aktis/glyph-agent-passkey';

const args = process.argv.slice(2);
const ctxIdx = args.indexOf('--context');
const context = ctxIdx >= 0 ? args[ctxIdx + 1] : null;
const replace = args.includes('--replace');
if (!context) {
  console.error('usage: node scripts/preview-agent-enroll.mjs --context <homelab kube context> [--replace]');
  process.exit(2);
}

const kubectl = (a, input) => execFileSync('kubectl', ['--context', context, ...a],
  { encoding: 'utf8', input, stdio: [input === undefined ? 'ignore' : 'pipe', 'pipe', 'inherit'] });
// `key=-` makes vault read the value from stdin, so it never appears in argv.
const vault = (a, input) => execFileSync('vault', a,
  { encoding: 'utf8', input, stdio: [input === undefined ? 'ignore' : 'pipe', 'pipe', 'inherit'] });
const apiKey = Buffer.from(kubectl(['-n', 'pocket-id', 'get', 'secret', 'pocket-id-secrets',
  '-o', 'jsonpath={.data.STATIC_API_KEY}']), 'base64').toString();

async function admin(method, path, body) {
  const res = await fetch(`${POCKET_ID}/api/${path}`, {
    method,
    headers: { 'X-API-Key': apiKey, 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  if (!res.ok) throw new Error(`${method} /api/${path}: ${res.status} ${text.slice(0, 200)}`);
  return text ? JSON.parse(text) : null;
}

async function main() {
  const users = await admin('GET', `users?search=${AGENT}&pagination%5Blimit%5D=100`);
  const user = users.data.find(u => u.username === AGENT);
  if (!user) throw new Error(`Pocket ID has no ${AGENT} user (run homelab's pocket-id/provision-glyph.sh)`);
  const existing = await admin('GET', `users/${user.id}/webauthn-credentials`);
  if (existing.length && !replace) {
    throw new Error(`${AGENT} already has ${existing.length} passkey(s); pass --replace to rotate`);
  }

  const { token } = await admin('POST', `users/${user.id}/one-time-access-token`, { ttl: '10m' });
  const browser = await chromium.launch({
    headless: true,
    ...(process.env.CHROME_BIN ? { executablePath: process.env.CHROME_BIN } : {}),
  });
  try {
    const ctx = await browser.newContext();
    const page = await ctx.newPage();
    const cdp = await ctx.newCDPSession(page);
    await cdp.send('WebAuthn.enable');
    const { authenticatorId } = await cdp.send('WebAuthn.addVirtualAuthenticator', {
      options: {
        protocol: 'ctap2', transport: 'internal', hasResidentKey: true,
        hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true,
      },
    });

    // Redeem the code the way Pocket ID's own login-code form does. (That
    // form never submits in headless Chromium, so call its endpoint directly
    // from the page, which sets the session cookie.)
    await page.goto(`${POCKET_ID}/login`, { waitUntil: 'domcontentloaded' });
    const status = await page.evaluate(async t => (await fetch(`/api/one-time-access-token/${t}`,
      { method: 'POST', credentials: 'include' })).status, token);
    if (status !== 200) throw new Error(`redeeming the one-time code returned ${status}`);

    await page.goto(`${POCKET_ID}/settings/account`, { waitUntil: 'networkidle' });
    await page.getByRole('button', { name: 'Add Passkey' }).first().click();
    let credentials = [];
    for (let i = 0; i < 40 && credentials.length === 0; i++) {
      await page.waitForTimeout(500);
      ({ credentials } = await cdp.send('WebAuthn.getCredentials', { authenticatorId }));
    }
    if (credentials.length !== 1) throw new Error(`expected 1 new credential, got ${credentials.length}`);
    await page.waitForLoadState('networkidle');

    const after = await admin('GET', `users/${user.id}/webauthn-credentials`);
    const newOnes = after.filter(c => !existing.some(e => e.id === c.id));
    if (newOnes.length !== 1) throw new Error(`Pocket ID shows ${newOnes.length} new passkeys, expected 1`);

    const credentialJson = JSON.stringify({ ...credentials[0], pocketIdUser: AGENT, enrolledAt: new Date().toISOString() });

    // Vault first: it is the source of truth, and the ExternalSecret would
    // revert the k8s Secret to whatever Vault holds. If writing or reading it
    // back fails, stop before touching the Secret or the old passkeys. Don't
    // revoke the new passkey here: the write may have landed anyway, and
    // Vault must never be left holding a revoked credential.
    try {
      vault(['kv', 'put', `-mount=${VAULT_MOUNT}`, VAULT_PATH, 'credential.json=-'], credentialJson);
      const stored = vault(['kv', 'get', `-mount=${VAULT_MOUNT}`, '-field=credential.json', VAULT_PATH]);
      if (stored.trim() !== credentialJson) throw new Error('reading it back returned a different credential');
    } catch (err) {
      throw new Error(`storing the new passkey in Vault ${VAULT_MOUNT}/${VAULT_PATH} failed (${err.message.split('\n')[0]}); the Secret and old passkeys were not touched. Fix Vault access and re-run with --replace`);
    }
    console.error(`stored the new passkey in Vault ${VAULT_MOUNT}/${VAULT_PATH}[credential.json]`);

    // Then the k8s Secret (create or replace), never printing it.
    const secret = {
      apiVersion: 'v1', kind: 'Secret', type: 'Opaque',
      metadata: {
        name: SECRET, namespace: SECRET_NS,
        labels: { 'app.kubernetes.io/part-of': 'glyph-previews' },
        annotations: { 'glyph.kurpuis.com/purpose': `Passkey of the Pocket ID user glyph-agent; aktis's egress proxy uses it to sign agents in to Glyph PR previews. Source of truth: Vault ${VAULT_MOUNT}/${VAULT_PATH}. Rotate: glyph scripts/preview-agent-enroll.mjs --replace.` },
      },
      stringData: { 'credential.json': credentialJson },
    };
    // Server-side apply: client-side apply would copy the private key into the
    // last-applied-configuration annotation, which describe/get -o yaml print.
    // If this fails, Vault already holds the new credential, so the
    // ExternalSecret still delivers it within its refresh interval; but stop
    // here rather than revoke the passkey the egress proxy is using now.
    try {
      kubectl(['apply', '--server-side', '--force-conflicts', '--field-manager=preview-agent-enroll', '-f', '-'], JSON.stringify(secret));
    } catch (err) {
      throw new Error(`Vault has the new passkey, but writing ${SECRET_NS}/${SECRET} failed (${err.message.split('\n')[0]}); old passkeys were not deleted. Re-run with --replace once the ExternalSecret has synced`);
    }
    console.error(`enrolled a passkey for ${AGENT}; stored in Vault ${VAULT_MOUNT}/${VAULT_PATH} and ${SECRET_NS}/${SECRET}[credential.json]`);

    if (replace) {
      for (const c of existing) {
        await admin('DELETE', `users/${user.id}/webauthn-credentials/${c.id}`);
      }
      if (existing.length) console.error(`deleted ${existing.length} old passkey(s)`);
    }
  } finally {
    await browser.close();
  }
}

main().catch(err => {
  console.error(`preview-agent-enroll: ${err.message.split('\n')[0]}`);
  process.exit(1);
});
