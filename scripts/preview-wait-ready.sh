#!/usr/bin/env bash
# Wait until a PR's preview is serving a given commit, over plain HTTPS (no
# cluster access). Used by ci.yml's announce-preview job before it posts the
# link.
#
#   scripts/preview-wait-ready.sh PR_NUMBER TREE_HASH
#
# "Ready" means both:
#   * the frontend serves this build: SvelteKit's /_app/version.json reports
#     TREE_HASH (build-images.yml passes the tree hash as APP_VERSION), and
#   * the API answers: /auth/me returns 401 when signed out (an API that is
#     down or still starting gives 502/503/504 from Traefik instead).
#
# Exits 0 when ready, 1 on timeout.
# Env: PREVIEW_TIMEOUT_SECONDS (900), POLL_SECONDS (10),
#      PREVIEW_DOMAIN (glyph-preview.kurpuis.com), CURL (curl).
set -euo pipefail

PR="${1:?usage: $0 PR_NUMBER TREE_HASH}"
TREE="${2:?usage: $0 PR_NUMBER TREE_HASH}"
TIMEOUT="${PREVIEW_TIMEOUT_SECONDS:-900}"
POLL="${POLL_SECONDS:-10}"
DOMAIN="${PREVIEW_DOMAIN:-glyph-preview.kurpuis.com}"
CURL="${CURL:-curl}"
URL="https://pr-$PR.$DOMAIN"

start=$SECONDS
version="" api=""
while :; do
  version="$($CURL -fsS --max-time 10 "$URL/_app/version.json" 2>/dev/null \
    | sed -n 's/.*"version" *: *"\([^"]*\)".*/\1/p' || true)"
  api="$($CURL -s -o /dev/null -w '%{http_code}' --max-time 10 "$URL/auth/me" 2>/dev/null || true)"
  if [[ "$version" == "$TREE" && "$api" == "401" ]]; then
    echo "✓ $URL is serving $TREE"
    exit 0
  fi
  if (( SECONDS - start >= TIMEOUT )); then
    echo "✗ $URL not ready after ${TIMEOUT}s (frontend version '${version:-none}', want $TREE; /auth/me ${api:-no answer}, want 401)" >&2
    exit 1
  fi
  echo "▸ waiting: frontend '${version:-none}', /auth/me ${api:-no answer}"
  sleep "$POLL"
done
