#!/usr/bin/env bash
# Manual deploy of the tip of origin/main — a fallback for when CD
# (.github/workflows/cd.yml) can't run. Prefer re-running CD:
#
#   gh workflow run cd.yml --ref main
#
# This does what CD does, with the same guard rails:
#   * it only ships the exact tip of origin/main, from a clean tree, so it can
#     never roll production back to an older schema than it already has;
#   * it refuses while a CD run is queued or in progress (it can't take part
#     in CD's concurrency lock, so it checks instead — needs `gh`);
#   * images are tagged by git tree hash, like CD, so the tag changes with
#     the content and pullPolicy IfNotPresent can't serve a stale :latest;
#   * it releases the same way CD does: tag the images sha-<commit>, then
#     fast-forward the `production` branch to the commit. Argo CD (the `glyph`
#     Application in the homelab repo) tracks `production` and deploys it,
#     migrate Sync hook first. Nothing is rolled back automatically: the
#     migrations have already applied. A failed sync or rollout leaves the old
#     pods serving; see docs/runbooks/migrations.md to recover.
#
# Production values live in the homelab repo and Argo CD reads them from
# there; this script never needs them. Never `helm upgrade` production by
# hand: Argo CD owns the release and would revert it.
set -euo pipefail

REGISTRY="docker.io/blackmarket"
BUILD_ONLY=false

usage() {
  echo "Usage: $0 [--build-only]"
  echo "  --build-only    build and push any missing images; don't release"
  exit 1
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --build-only) BUILD_ONLY=true; shift ;;
    -h|--help) usage ;;
    *) echo "Unknown option: $1"; usage ;;
  esac
done

die() { echo "✗ $*" >&2; exit 1; }

cd "$(git rev-parse --show-toplevel)"

# ── Guards ────────────────────────────────────────────────────────────────────
# Untracked files count: the frontend (`COPY . .`) and collab images are built
# from the working tree, so an untracked file could change an image whose
# tree-hash tag says it didn't. The default values-production.yaml is
# gitignored (and dockerignored), so it doesn't trip this.
if [[ -n "$(git status --porcelain)" ]]; then
  die "the working tree has uncommitted changes; deploy only what is on origin/main."
fi
echo "▸ Fetching origin/main..."
git fetch -q origin main
head="$(git rev-parse HEAD)"
tip="$(git rev-parse origin/main)"
if [[ "$head" != "$tip" ]]; then
  die "HEAD ($head) is not the tip of origin/main ($tip). Check out origin/main first."
fi

if ! $BUILD_ONLY; then
  if command -v gh >/dev/null 2>&1; then
    active="$(gh run list --workflow cd.yml --limit 20 --json status --jq '.[].status' 2>/dev/null \
      | grep -E '^(in_progress|queued|waiting|pending|requested)$' || true)"
    if [[ -n "$active" ]]; then
      die "a CD run is queued or in progress; let it finish (or cancel it) instead of racing it."
    fi
  else
    echo "! gh not found — can't check for a running CD deploy. Make sure none is running."
  fi
fi

TAG="$(git rev-parse 'HEAD^{tree}')"
echo "▸ Deploying tree $TAG (commit $head)"

# ── Build & push any image missing from the registry (same matrix as CD) ──────
build_if_missing() {
  local image="$1" dockerfile="$2" context="$3"; shift 3
  local ref="$REGISTRY/glyph-$image:$TAG"
  if docker manifest inspect "$ref" >/dev/null 2>&1; then
    echo "▸ $ref already in registry"
    return
  fi
  echo "▸ Building $ref..."
  docker build "$@" -t "$ref" -f "$dockerfile" "$context"
  docker push "$ref"
}
build_if_missing frontend Dockerfile . --build-arg VITE_STORAGE_MODE=api --build-arg VITE_API_URL=
build_if_missing api api/Dockerfile api/
build_if_missing collab collab/Dockerfile .

$BUILD_ONLY && { echo "✓ Images pushed"; exit 0; }

# ── Release ────────────────────────────────────────────────────────────────────
# Argo CD names the images by the commit it syncs (sha-<commit>), so alias the
# tree-hash images to that before production can point at the commit.
for image in frontend api collab; do
  docker buildx imagetools create -t "$REGISTRY/glyph-$image:sha-$head" "$REGISTRY/glyph-$image:$TAG"
done
echo "▸ Moving production to $head"
# Not --force: a push that isn't a fast-forward is refused, so this can never
# move production back to an older commit.
git push origin "$head:refs/heads/production"
echo "✓ production is $head; Argo CD deploys it (https://argocd.kurpuis.com/applications/argocd/glyph)"
