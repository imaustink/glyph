#!/usr/bin/env bash
# Create or update a PR's single preview comment (the one starting with the
# <!-- glyph-preview --> marker). Used by preview.yml ("deploying") and
# ci.yml's announce-preview job ("ready" / "didn't come up").
#
#   scripts/preview-comment.sh PR_NUMBER BODY
#
# Env: GH_TOKEN, GH_REPO (owner/name). Needs `gh`.
set -euo pipefail

PR="${1:?usage: $0 PR_NUMBER BODY}"
BODY="${2:?usage: $0 PR_NUMBER BODY}"
: "${GH_REPO:?GH_REPO (owner/name) is required}"
MARKER='<!-- glyph-preview -->'

body="$MARKER
$BODY"

existing="$(gh api "repos/$GH_REPO/issues/$PR/comments" --paginate \
  --jq ".[] | select(.body | startswith(\"$MARKER\")) | .id" | head -n1)"
if [[ -z "$existing" ]]; then
  gh api "repos/$GH_REPO/issues/$PR/comments" -f body="$body" >/dev/null
else
  gh api -X PATCH "repos/$GH_REPO/issues/comments/$existing" -f body="$body" >/dev/null
fi
