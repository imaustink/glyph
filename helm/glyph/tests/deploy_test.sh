# shellcheck shell=bash
# DI-18 — scripts/deploy.sh, the manual deploy path. It must never ship
# anything but the tip of origin/main, must use the same tree-hash tags as CD
# (not :latest under pullPolicy IfNotPresent), and must release the way CD
# does: tag the images sha-<commit>, then fast-forward `production` (which
# Argo CD tracks), never forcing it and never rolling back on its own.

# _deploy_repo — a throwaway clone (with an origin) holding deploy.sh, plus
# stub docker/helm/kubectl/argocd/gh that log their arguments to $WORK/calls.
_deploy_repo() {
  local g=(git -c user.name=t -c user.email=t@example.com -c init.defaultBranch=main)
  "${g[@]}" init -q --bare "$WORK/origin.git"
  "${g[@]}" init -q "$WORK/repo"
  REPO="$WORK/repo"
  mkdir -p "$REPO/scripts" "$REPO/api/migrations" "$REPO/helm/glyph"
  cp "$REPO_ROOT/scripts/deploy.sh" "$REPO/scripts/deploy.sh"
  : >"$REPO/api/migrations/000001_init.up.sql"
  echo "name: glyph" >"$REPO/helm/glyph/Chart.yaml"
  # The repo's real ignore files, so the fixture can't hide what the real
  # tree would show `git status`.
  cp "$REPO_ROOT/.gitignore" "$REPO/.gitignore"
  cp "$REPO_ROOT/.dockerignore" "$REPO/.dockerignore"
  "${g[@]}" -C "$REPO" add -A
  "${g[@]}" -C "$REPO" commit -q -m init
  # The operator's production values: an untracked local file, created after
  # the commit, where deploy.sh looks for it by default.
  echo "{}" >"$REPO/values-production.yaml"
  "${g[@]}" -C "$REPO" remote add origin "$WORK/origin.git"
  "${g[@]}" -C "$REPO" push -q origin HEAD:main 2>/dev/null
  "${g[@]}" -C "$REPO" branch -q -u origin/main 2>/dev/null || true
  GITC=("${g[@]}" -C "$REPO")

  mkdir -p "$WORK/bin"
  for tool in docker helm kubectl argocd gh; do
    cat >"$WORK/bin/$tool" <<EOF
#!/bin/sh
echo "$tool \$*" >>"$WORK/calls"
case "$tool \$1 \$2" in
  "docker manifest inspect") exit 1 ;;  # nothing in the registry yet
  "gh run list") cat "$WORK/gh-runs" 2>/dev/null ;;
esac
exit 0
EOF
    chmod +x "$WORK/bin/$tool"
  done
  : >"$WORK/calls"
}

# The commit origin's `production` branch points at (empty if none).
_production() { git --git-dir "$WORK/origin.git" rev-parse -q --verify refs/heads/production || true; }

_run_deploy() {
  set +e
  OUT="$(cd "$REPO" && PATH="$WORK/bin:$PATH" POLL_SECONDS=0 bash scripts/deploy.sh "$@" 2>&1)"
  STATUS=$?
  set -e
  CALLS="$(cat "$WORK/calls")"
}

test_deploy_refuses_unless_at_origin_main_tip() {
  _deploy_repo
  echo change >"$REPO/local.txt"
  "${GITC[@]}" add -A
  "${GITC[@]}" commit -q -m "local only"
  _run_deploy
  assert_render_fails 'origin/main'
  assert_not_contains "$CALLS" '^(docker (build|push)|helm|kubectl|argocd)' "nothing built or deployed"
}

test_deploy_refuses_dirty_tree() {
  _deploy_repo
  echo dirty >>"$REPO/helm/glyph/Chart.yaml"
  _run_deploy
  assert_render_fails 'uncommitted'
  assert_not_contains "$CALLS" '^(docker (build|push)|helm|kubectl|argocd)' "nothing built or deployed"
}

# Review (PR #46): an operator may still keep an untracked
# values-production.yaml in the repo root (gitignored); it must not trip the
# dirty-tree guard.
test_deploy_local_values_file_does_not_trip_dirty_guard() {
  _deploy_repo
  _run_deploy
  assert_ok
  assert_not_contains "$OUT" 'uncommitted' "values-production.yaml is not a local change"
}

# The guard stays strict for other untracked files: the frontend image is
# built from `COPY . .` and collab from `COPY src/lib` / `COPY collab`, so an
# untracked file can change an image whose tag (the tree hash) says it didn't.
test_deploy_refuses_untracked_file() {
  _deploy_repo
  mkdir -p "$REPO/src/lib"
  echo "export const x = 1" >"$REPO/src/lib/untracked.ts"
  _run_deploy
  assert_render_fails 'uncommitted'
  assert_not_contains "$CALLS" '^(docker (build|push)|helm|kubectl|argocd)' "nothing built or deployed"
}

# values-production.yaml holds production secrets; with `COPY . .` it would
# otherwise be sent in the frontend build context and land in the builder
# stage.
test_dockerignore_excludes_values_production() {
  local f; f="$(cat "$REPO_ROOT/.dockerignore")"
  assert_contains "$f" '^/?values-production\.yaml$' ".dockerignore keeps the production values out of build contexts"
}

test_deploy_refuses_while_cd_is_running() {
  _deploy_repo
  echo "in_progress" >"$WORK/gh-runs"
  _run_deploy
  assert_render_fails 'CD'
  assert_not_contains "$CALLS" '^(helm|kubectl|argocd)' "nothing deployed"
}

test_deploy_uses_tree_hash_tags_and_releases_the_commit() {
  _deploy_repo
  local tree; tree="$("${GITC[@]}" rev-parse 'HEAD^{tree}')"
  local head; head="$("${GITC[@]}" rev-parse HEAD)"
  _run_deploy
  assert_ok
  assert_not_contains "$CALLS" ':latest' "never :latest"
  assert_contains "$CALLS" "docker push docker.io/blackmarket/glyph-api:$tree" "api pushed under the tree hash"
  assert_contains "$CALLS" "docker push docker.io/blackmarket/glyph-collab:$tree" "collab pushed under the tree hash"
  for img in frontend api collab; do
    assert_contains "$CALLS" "docker buildx imagetools create -t docker.io/blackmarket/glyph-$img:sha-$head docker.io/blackmarket/glyph-$img:$tree" "$img aliased to sha-<commit>"
  done
  assert_eq "$(_production)" "$head" "production fast-forwarded to the commit"
  assert_not_contains "$CALLS" '^(kubectl|helm|argocd)' "never touches the cluster"
  assert_not_contains "$CALLS" 'rollout restart' "no extra restart"
}

# A push that isn't a fast-forward is refused: production can't move back.
test_deploy_never_moves_production_backwards() {
  _deploy_repo
  local old; old="$("${GITC[@]}" rev-parse HEAD)"
  echo next >"$REPO/next.txt"
  "${GITC[@]}" add -A
  "${GITC[@]}" commit -q -m next
  "${GITC[@]}" push -q origin HEAD:main HEAD:production 2>/dev/null
  local newer; newer="$("${GITC[@]}" rev-parse HEAD)"
  # Pretend origin/main went back to the older commit (a force-push), so the
  # tip-of-main guard passes for it.
  "${GITC[@]}" push -q --force origin "$old:main" 2>/dev/null
  "${GITC[@]}" reset -q --hard "$old"
  _run_deploy
  if [[ "$STATUS" -eq 0 ]]; then _fail "expected the release of an older commit to be refused"; fi
  assert_eq "$(_production)" "$newer" "production stays on the newer commit"
}

test_deploy_refusals_leave_production_alone() {
  _deploy_repo
  echo "in_progress" >"$WORK/gh-runs"
  _run_deploy
  assert_render_fails 'CD'
  assert_eq "$(_production)" "" "production not created"
}

# Review (PR #46): same policy as CD, no automatic rollback (see cd_test.sh).
test_deploy_upgrade_does_not_roll_back_automatically() {
  _deploy_repo
  _run_deploy
  assert_ok
  assert_not_contains "$CALLS" '^helm' "no helm upgrade/rollback"
  assert_not_contains "$CALLS" 'rollback' "no scripted rollback"
  local f; f="$(grep -vE '^[[:space:]]*#' "$REPO_ROOT/scripts/deploy.sh")"
  assert_not_contains "$f" 'push (-f|--force)|\+\$head' "the release push is never forced"
}
