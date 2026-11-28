#!/usr/bin/env bash
# Release a PR's preview: point the branch preview/pr-<n> at COMMIT, whose
# images (sha-COMMIT) CI has just pushed. The preview ApplicationSet (homelab)
# renders whatever that branch points at. Used by ci.yml's release-preview job.
#
#   scripts/preview-release.sh PR_NUMBER COMMIT
#
# Skips (exit 0) when the PR's head has moved on since COMMIT, so a slow run
# for an older push never moves the preview back. Forced otherwise: a rebased
# PR moves the branch sideways.
#
# Env: GH_TOKEN (gh), GIT_REMOTE (origin). Needs gh and git.
set -euo pipefail

PR="${1:?usage: $0 PR_NUMBER COMMIT}"
COMMIT="${2:?usage: $0 PR_NUMBER COMMIT}"
REMOTE="${GIT_REMOTE:-origin}"
[[ "$PR" =~ ^[0-9]+$ ]] || { echo "✗ PR number must be numeric, got '$PR'" >&2; exit 1; }
[[ "$COMMIT" =~ ^[0-9a-f]{40}$ ]] || { echo "✗ COMMIT must be a full SHA, got '$COMMIT'" >&2; exit 1; }

head="$(gh pr view "$PR" --json headRefOid --jq .headRefOid)"
if [[ "$head" != "$COMMIT" ]]; then
  echo "▸ PR #$PR has moved on to $head; not releasing $COMMIT"
  exit 0
fi

echo "▸ preview/pr-$PR -> $COMMIT"
git push --force "$REMOTE" "$COMMIT:refs/heads/preview/pr-$PR"
