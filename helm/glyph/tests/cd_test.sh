# shellcheck shell=bash
# DI-17 — CD (.github/workflows/cd.yml). Production is an Argo CD Application
# tracking the `production` branch; CD builds the merge commit's images and
# then fast-forwards `production` to it. It never touches the cluster.

# `|| true`: run.sh is `set -e`, and grep exits 1 when a job is missing; that
# must fail the test's assertions, not abort the whole suite.
_cd() { grep -vE '^[[:space:]]*#' "$REPO_ROOT/.github/workflows/cd.yml" || true; }
_cd_job() { awk -v j="  $1:" '$0 == j {on=1; next} on && /^  [a-z]/ {on=0} on' "$REPO_ROOT/.github/workflows/cd.yml" | grep -vE '^[[:space:]]*#' || true; }

test_cd_builds_the_merge_commit_and_tags_it_by_commit() {
  local j; j="$(_cd_job build)"
  assert_contains "$j" 'uses: \./\.github/workflows/build-images\.yml' "the shared image build"
  assert_contains "$j" 'extra-tag: sha-\$\{\{ github\.sha \}\}' "tagged sha-<commit>, the tag Argo CD looks for"
  assert_not_contains "$j" 'ref:' "built from the merge commit itself"
}

test_cd_releases_only_after_the_images_exist() {
  local j; j="$(_cd_job release)"
  assert_contains "$j" 'needs: build' "release waits for the build"
  assert_contains "$j" 'git push origin "\$GITHUB_SHA:refs/heads/production"' "fast-forwards production"
  assert_not_contains "$j" '(--force|\+\$GITHUB_SHA| -f )' "never forced, so production can't move backwards"
  assert_contains "$j" 'contents: write' "can push the branch"
}

test_cd_never_touches_the_cluster() {
  local f; f="$(_cd)"
  for tool in kubectl helm argocd; do
    assert_not_contains "$f" "(^|[[:space:]])$tool([[:space:]]|$)" "no $tool"
  done
  assert_not_contains "$f" 'arc-runner-set' "no self-hosted runner with cluster credentials"
}

test_cd_serialises_releases() {
  local f; f="$(_cd)"
  assert_contains "$f" 'group: cd-deploy' "one release at a time"
  assert_contains "$f" 'cancel-in-progress: false' "queued, not cancelled"
}

test_cd_does_not_restart_rollouts() {
  local f; f="$(cat "$REPO_ROOT/.github/workflows/cd.yml")"
  assert_not_contains "$f" 'rollout restart' "tree-hash tags already roll the pods; a restart rolls the API twice"
}

# Review (PR #46): an automatic rollback after a failed release crash-loops
# the API. Neither CD nor the manual fallback may roll back.
test_cd_does_not_roll_back_automatically() {
  local f; f="$(grep -vE '^[[:space:]]*#' "$REPO_ROOT/.github/workflows/cd.yml" "$REPO_ROOT/scripts/deploy.sh")"
  assert_not_contains "$f" 'rollback' "no scripted rollback"
  assert_not_contains "$f" '--atomic' "no automatic rollback"
}

# Migrations reach the chart through the helm/glyph/migrations symlink, so
# Argo CD renders them straight from git; nothing may copy over it.
test_chart_migrations_are_a_symlink_to_api_migrations() {
  local l; l="$(readlink "$REPO_ROOT/helm/glyph/migrations" || true)"
  assert_eq "$l" "../../api/migrations" "helm/glyph/migrations -> ../../api/migrations"
  local f; f="$(cat "$REPO_ROOT/.github/workflows/cd.yml" "$REPO_ROOT/scripts/deploy.sh")"
  assert_not_contains "$f" 'cp -r api/migrations' "no deploy-time copy that would replace the symlink"
}
