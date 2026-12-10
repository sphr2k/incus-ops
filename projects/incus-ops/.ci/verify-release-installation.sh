#!/usr/bin/env bash
set -euo pipefail

version=${VERSION:?}
source=${SOURCE:?}
[[ "$version" =~ ^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$ && "$source" =~ ^[a-f0-9]{40}$ ]]
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
plugin="$PWD/.mise-oci"

gh release verify "$version" --repo "$GITHUB_REPOSITORY"
gh release download "$version" --repo "$GITHUB_REPOSITORY" --dir "$work" --pattern release.json
gh release verify-asset "$version" "$work/release.json" --repo "$GITHUB_REPOSITORY"
# Recover the reviewed workflow pin from the exact published source, including
# when the proof is retried after main has adopted a different shared CI pin.
workflows=".github/workflows"
build_workflow=$(gh api "repos/$GITHUB_REPOSITORY/contents/$workflows?ref=$source" --jq '
  if any(.[]; .name == "incus-ops-release.yml") then "incus-ops-release.yml"
  else "incus-ops-build.yml" end')
trusted_revision=$(gh api "repos/$GITHUB_REPOSITORY/contents/$workflows/$build_workflow?ref=$source" --jq .content |
  base64 --decode |
  sed -nE 's#^ +uses: sphr2k/ci/\.github/workflows/go-(cli|product)\.yml@([0-9a-f]{40})[[:space:]]*$#\2#p')
if [[ ! "$trusted_revision" =~ ^[0-9a-f]{40}$ ]]; then
  echo "Expected exactly one pinned CLI builder in $build_workflow at $source." >&2
  exit 1
fi

bash "$(dirname "$0")/install-release-cli" "$work/release.json" "$version" "$source" \
  "$trusted_revision" "$work/install" "$plugin" >/dev/null
digest=$(jq -er '.artifacts.cli.digest' "$work/release.json")

evidence=${INSTALLER_EVIDENCE_DIRECTORY:?Expected the qualification output directory}
mkdir -p "$evidence"
cp -- "$work/release.json" "$evidence/release.json"
jq -n --arg version "$version" --arg source "$source" --arg digest "$digest" '{
  version: $version, sourceRevision: $source, cliDigest: $digest, result: "passed"
}' > "$evidence/predicate.json"
