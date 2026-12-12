#!/usr/bin/env bash
# Stage a management handoff with the previous published release and execute
# it with the current build (#453). Any identity divergence fails the build.
#
# Usage: run.sh [previous-tag]   (from projects/incus-ops)
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
product=$(cd "$here/../.." && pwd)
cd "$product"

tag=${1:-}
if [[ -z "$tag" ]]; then
  # The newest stable release tag. A release under review is not yet tagged.
  tag=$(git ls-remote --tags --refs origin 'refs/tags/v*' | awk '{print $2}' | sed 's#^refs/tags/##' |
    grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -n 1)
fi
[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "no previous release tag" >&2; exit 1; }

work=$(mktemp -d)
previous="$work/previous"
cleanup() {
  git worktree remove --force "$previous" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

git rev-parse -q --verify "refs/tags/$tag^{commit}" >/dev/null ||
  git fetch --quiet --no-tags --depth=1 origin "refs/tags/$tag:refs/tags/$tag"
git worktree add --quiet --detach "$previous" "refs/tags/$tag"

old="$previous/projects/incus-ops/internal/management"
cp "$here/stage_test.go.tmpl" "$old/zz_cross_release_stage_test.go"
if grep -q '^func StagePlan(' "$old"/*.go; then
  cp "$here/stage_current.go.tmpl" "$old/zz_cross_release_fixture_test.go"
else
  cp "$here/stage_legacy.go.tmpl" "$old/zz_cross_release_fixture_test.go"
fi

# A release that changes the manifest format keeps the fixtures of the
# previous format in cross-release-previous for its first successor check;
# the previous release stages them and this build executes the result. Remove
# the directory once a release with the new format is published.
fixtures="$product/internal/management/testdata/cross-release"
if [[ -d "$product/internal/management/testdata/cross-release-previous" ]]; then
  fixtures="$product/internal/management/testdata/cross-release-previous"
fi

staged="$work/staged.json"
echo "Staging fixtures with $tag"
(cd "$previous/projects/incus-ops" &&
  CROSS_RELEASE_FIXTURES="$fixtures" CROSS_RELEASE_OUT="$staged" \
    go test -count=1 -run '^TestCrossReleaseStage$' ./internal/management)
if [[ "$fixtures" == */cross-release-previous ]]; then
  # The format change moves the management identity once; the deployment
  # takes it with the digest change or a fresh bootstrap. Staging with the
  # previous release still has to succeed.
  echo "Manifest format changed: the staged identity is expected to differ; not executing"
  exit 0
fi
echo "Executing the staged handoffs with the current build"
CROSS_RELEASE_IN="$staged" go test -count=1 -run '^TestCrossReleaseExecute$' -v ./internal/management
