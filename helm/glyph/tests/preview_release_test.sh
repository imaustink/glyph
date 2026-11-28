# shellcheck shell=bash
# Previews are gated on a branch: scripts/preview-release.sh (ci.yml's
# release-preview job) points preview/pr-<n> at the head commit once its
# images exist, and the preview ApplicationSet (homelab) renders that branch.

# _release_repo HEAD_REPORTED_BY_GH — a clone with a bare origin, plus a fake
# gh whose `pr view` reports the PR's current head.
_release_repo() {
  local g=(git -c user.name=t -c user.email=t@example.com -c init.defaultBranch=main)
  "${g[@]}" init -q --bare "$WORK/origin.git"
  "${g[@]}" init -q "$WORK/repo"
  REPO="$WORK/repo"
  echo one >"$REPO/f"
  "${g[@]}" -C "$REPO" add -A
  "${g[@]}" -C "$REPO" commit -q -m one
  "${g[@]}" -C "$REPO" remote add origin "$WORK/origin.git"
  "${g[@]}" -C "$REPO" push -q origin HEAD:main 2>/dev/null
  GITC=("${g[@]}" -C "$REPO")
  mkdir -p "$WORK/bin"
  cat >"$WORK/bin/gh" <<EOF
#!/bin/sh
cat "$WORK/gh-head"
EOF
  chmod +x "$WORK/bin/gh"
}

_preview_branch() { git --git-dir "$WORK/origin.git" rev-parse -q --verify refs/heads/preview/pr-42 || true; }

_run_release() {
  set +e
  OUT="$(cd "$REPO" && PATH="$WORK/bin:$PATH" bash "$REPO_ROOT/scripts/preview-release.sh" "$@" 2>&1)"
  STATUS=$?
  set -e
}

test_preview_release_points_the_branch_at_the_head() {
  _release_repo
  local head; head="$("${GITC[@]}" rev-parse HEAD)"
  echo "$head" >"$WORK/gh-head"
  _run_release 42 "$head"
  assert_ok
  assert_eq "$(_preview_branch)" "$head" "preview/pr-42 -> head"
}

# A rebased PR: the new head isn't a descendant of the old one.
test_preview_release_follows_a_rebase() {
  _release_repo
  local first; first="$("${GITC[@]}" rev-parse HEAD)"
  echo "$first" >"$WORK/gh-head"
  _run_release 42 "$first"
  "${GITC[@]}" commit -q --amend -m "rewritten"
  local rebased; rebased="$("${GITC[@]}" rev-parse HEAD)"
  echo "$rebased" >"$WORK/gh-head"
  _run_release 42 "$rebased"
  assert_ok
  assert_eq "$(_preview_branch)" "$rebased" "moved sideways to the rebased head"
}

# A slow run for an older push must not move the preview back.
test_preview_release_skips_a_superseded_commit() {
  _release_repo
  local old; old="$("${GITC[@]}" rev-parse HEAD)"
  echo "$(printf 'f%.0s' {1..40})" >"$WORK/gh-head"
  _run_release 42 "$old"
  assert_ok
  assert_contains "$OUT" 'has moved on' "says why"
  assert_eq "$(_preview_branch)" "" "branch untouched"
}

test_preview_release_rejects_bad_arguments() {
  _release_repo
  echo x >"$WORK/gh-head"
  _run_release "42; rm -rf /" "$(printf 'a%.0s' {1..40})"
  assert_render_fails 'must be numeric'
  _run_release 42 "main"
  assert_render_fails 'full SHA'
}

_ci_job() { awk -v j="  $1:" '$0 == j {on=1; next} on && /^  [a-z]/ {on=0} on' "$REPO_ROOT/.github/workflows/ci.yml" | grep -vE '^[[:space:]]*#' || true; }

test_ci_releases_the_preview_only_after_its_images() {
  local j; j="$(_ci_job release-preview)"
  assert_contains "$j" 'needs: build-preview-image' "after the images are pushed"
  assert_contains "$j" 'scripts/preview-release\.sh' "moves preview/pr-<n>"
  assert_contains "$j" 'contents: write' "can push the branch"
  assert_contains "$j" 'runs-on: ubuntu-latest' "GitHub-hosted"
}

test_no_workflow_needs_the_cluster_for_previews() {
  local f; f="$(grep -vhE '^[[:space:]]*#' "$REPO_ROOT"/.github/workflows/ci.yml "$REPO_ROOT"/.github/workflows/preview*.yml)"
  assert_not_contains "$f" 'arc-runner-set|kubectl|restart-preview' "no in-cluster runner, no kubectl"
}

test_preview_cleanup_deletes_the_branch_on_close() {
  local f; f="$(cat "$REPO_ROOT/.github/workflows/preview-cleanup.yml")"
  assert_contains "$f" 'types: \[closed\]' "on close"
  assert_contains "$f" 'git/refs/heads/preview/pr-\$PR' "deletes preview/pr-<n>"
}
