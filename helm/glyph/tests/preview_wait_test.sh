# shellcheck shell=bash
# scripts/preview-wait-ready.sh (ci.yml's announce-preview job posts the
# preview link only once this says the preview serves the PR's build) and
# scripts/preview-comment.sh (the one marker comment it edits).

# _fake_curl VERSION_JSON AUTH_ME_CODE [READY_AFTER_CALLS]
#   Serves VERSION_JSON for /_app/version.json and AUTH_ME_CODE for /auth/me.
#   With READY_AFTER_CALLS, the first N version requests get the old build.
_fake_curl() {
  mkdir -p "$WORK/bin"
  printf '%s\n' "$1" >"$WORK/version"
  printf '%s\n' "$2" >"$WORK/authme"
  printf '%s\n' "${3:-0}" >"$WORK/ready-after"
  : >"$WORK/n"
  cat >"$WORK/bin/curl" <<EOF
#!/bin/sh
echo "curl \$*" >>"$WORK/calls"
case "\$*" in
  *"/_app/version.json"*)
    echo x >>"$WORK/n"
    if [ "\$(wc -l <"$WORK/n")" -le "\$(cat "$WORK/ready-after")" ]; then
      echo '{"version":"oldtree"}'
    else
      cat "$WORK/version"
    fi ;;
  *"/auth/me"*) printf '%s' "\$(cat "$WORK/authme")" ;;
esac
EOF
  chmod +x "$WORK/bin/curl"
  : >"$WORK/calls"
}

_run_wait() {
  set +e
  OUT="$(PATH="$WORK/bin:$PATH" POLL_SECONDS=0 PREVIEW_TIMEOUT_SECONDS="${PREVIEW_TIMEOUT_SECONDS:-2}" \
    bash "$REPO_ROOT/scripts/preview-wait-ready.sh" 42 tree123 2>&1)"
  STATUS=$?
  set -e
  CALLS="$(cat "$WORK/calls")"
}

test_preview_wait_ready_when_build_and_api_are_up() {
  _fake_curl '{"version":"tree123"}' 401
  _run_wait
  assert_ok
  assert_contains "$CALLS" 'https://pr-42\.glyph-preview\.kurpuis\.com/_app/version\.json' "checks the frontend build"
  assert_contains "$CALLS" 'https://pr-42\.glyph-preview\.kurpuis\.com/auth/me' "checks the API"
}

test_preview_wait_keeps_polling_until_the_new_build_serves() {
  _fake_curl '{"version":"tree123"}' 401 3
  _run_wait
  assert_ok
  assert_eq "$(wc -l <"$WORK/n" | tr -d ' ')" "4" "polled past the old build"
}

test_preview_wait_times_out_on_the_old_build() {
  _fake_curl '{"version":"oldtree"}' 401
  PREVIEW_TIMEOUT_SECONDS=1 _run_wait
  assert_render_fails "frontend version 'oldtree', want tree123"
}

# Traefik answers 502/503 while the API is down or starting.
test_preview_wait_times_out_while_the_api_is_down() {
  _fake_curl '{"version":"tree123"}' 503
  PREVIEW_TIMEOUT_SECONDS=1 _run_wait
  assert_render_fails '/auth/me 503, want 401'
}

# _fake_gh EXISTING_COMMENT_ID — logs calls; the comments list returns the id
# (empty = no preview comment yet).
_fake_gh() {
  mkdir -p "$WORK/bin"
  cat >"$WORK/bin/gh" <<EOF
#!/bin/sh
printf 'gh' >>"$WORK/calls"; for a in "\$@"; do printf ' [%s]' "\$a" >>"$WORK/calls"; done; echo >>"$WORK/calls"
case "\$*" in
  *"--paginate"*) [ -n "$1" ] && echo "$1" ;;
esac
exit 0
EOF
  chmod +x "$WORK/bin/gh"
  : >"$WORK/calls"
}

_run_comment() {
  set +e
  OUT="$(PATH="$WORK/bin:$PATH" GH_REPO=o/r bash "$REPO_ROOT/scripts/preview-comment.sh" 42 "hello" 2>&1)"
  STATUS=$?
  set -e
  CALLS="$(cat "$WORK/calls")"
}

test_preview_comment_creates_the_marker_comment() {
  _fake_gh ""
  _run_comment
  assert_ok
  assert_contains "$CALLS" '\[repos/o/r/issues/42/comments\] \[-f\] \[body=<!-- glyph-preview -->' "posts a new marker comment"
  assert_not_contains "$CALLS" 'PATCH' "nothing to edit"
}

test_preview_comment_edits_the_existing_one() {
  _fake_gh 777
  _run_comment
  assert_ok
  assert_contains "$CALLS" '\[-X\] \[PATCH\] \[repos/o/r/issues/comments/777\]' "edits the existing comment"
  assert_eq "$(grep -c -- '-f\] \[body=' <<<"$CALLS")" "1" "exactly one write"
}

# preview.yml: the comment carries no link until the wait has succeeded, and a
# newer push cancels a run still waiting on the previous one.
test_preview_workflow_links_only_after_the_preview_is_up() {
  local f; f="$(cat "$REPO_ROOT/.github/workflows/preview.yml")"
  local deploying; deploying="$(grep -m1 'deploying' <<<"$f" || true)"
  assert_not_contains "$deploying" 'glyph-preview\.kurpuis\.com|\$url' "the deploying comment has no link"
  local wait_line link_line
  wait_line="$(grep -n 'scripts/preview-wait-ready\.sh' <<<"$f" | head -1 | cut -d: -f1 || true)"
  link_line="$(grep -n 'Preview:\*\* \$url' <<<"$f" | head -1 | cut -d: -f1 || true)"
  if [[ -z "$wait_line" || -z "$link_line" || "$link_line" -le "$wait_line" ]]; then
    _fail "the link must be posted after preview-wait-ready.sh (wait at line ${wait_line:-none}, link at ${link_line:-none})"
  fi
  assert_contains "$f" 'cancel-in-progress: true' "a newer push cancels the stale wait"
}
