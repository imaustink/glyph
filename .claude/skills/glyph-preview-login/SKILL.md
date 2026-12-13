---
name: glyph-preview-login
description: Sign in to a Glyph PR preview environment (https://pr-<n>.glyph-preview.kurpuis.com) as the glyph-agent user, to test or screenshot a PR's change in the real deployed app while logged in. Use when verifying a Glyph pull request in its preview, or whenever a preview page needs an authenticated session.
---

# Signing in to a Glyph PR preview

Every open same-repo Glyph PR labeled `preview` gets its own deployment at
`https://pr-<number>.glyph-preview.kurpuis.com`, with its own database seeded
with a "Glyph Demo" workspace (notes, tasks, boards, templates). Sign-in is
Pocket ID, which uses passkeys only. You sign in as the `glyph-agent` user,
whose passkey you never hold: in an aktis agent pod, aktis's egress proxy
signs in to Pocket ID for you.

## Sign in

From the root of a glyph checkout, after `pnpm install`:

```sh
node scripts/preview-login.mjs <pr-number>
```

On success it prints, on stderr, who you're signed in as, and saves a
Playwright storageState to `.preview-auth/pr-<n>.json`. That file is
gitignored and readable only by you. Then reuse the session:

```js
const context = await browser.newContext({ storageState: '.preview-auth/pr-123.json' });
```

For the API or curl, add `--print-cookie-header`, which prints
`Cookie: glyph_session=...` on stdout. Writes under `/api/v1` (anything
but GET, HEAD or OPTIONS) also need an `X-Requested-With` header with any
value, or they get 403 "missing CSRF header":

```sh
curl -H "$(node scripts/preview-login.mjs 123 --print-cookie-header)" \
  -H 'X-Requested-With: fetch' https://pr-123.glyph-preview.kurpuis.com/api/v1/...
```

In an aktis agent pod, the Pocket ID sign-in comes from aktis's egress proxy:
it holds glyph-agent's passkey, signs in to Pocket ID itself, and adds the
Pocket ID session to the browser's requests. The browser arrives signed in,
and the script only confirms the account ("Sign in") on Pocket ID. You need
no credential of your own.

`GLYPH_AGENT_PASSKEY` (the passkey as JSON) is a legacy fallback for pods
not yet on the proxy: when it is set, the script loads it into a Chromium
virtual authenticator instead. It uses the system Chromium (`CHROME_BIN`).
If sign-in fails either way, say so and stop; don't try another way in.

## Before you sign in

- **Is the preview up?** It comes up a few minutes after CI passes for the
  PR's latest push. Check with
  `curl -s -o /dev/null -w '%{http_code}' https://pr-<n>.glyph-preview.kurpuis.com/`.
  A 404 or TLS error means it isn't deployed (yet), or the PR isn't labeled
  `preview`.
- **Which commit?** The preview runs the PR's head commit. After a push, wait
  for CI before trusting what you see.

## Rules

- **Previews only.** glyph-agent can't sign in to production
  (glyph.kurpuis.com), and you must not try.
- **Treat the session as a secret.** Never print the storageState file or
  the cookie (or `GLYPH_AGENT_PASSKEY`, where it is still set) into logs, PR
  comments or chat, and never commit `.preview-auth/`.
- **Data is disposable.** Each preview's database is deleted with the
  preview. Edit freely, but anything you create exists only in that preview.
- **Failures:**
  - "not allowed to access this service": glyph-agent isn't in the Pocket ID
    `glyph-preview-users` group.
  - "Pocket ID wants a passkey" / stuck at Pocket ID's "Authenticate"
    prompt: the egress proxy didn't supply a Pocket ID session. Its sign-in
    failed, or its copy of the passkey is revoked or stale (with the legacy
    `GLYPH_AGENT_PASSKEY`: that passkey was revoked or rotated). An operator
    re-enrolls it with `scripts/preview-agent-enroll.mjs --replace`, which
    stores the new passkey in Vault (`secret/aktis/glyph-agent-passkey`) and
    the `aktis/glyph-agent-passkey` Secret before it revokes the old one.
  - Report either; don't work around it.
