#!/usr/bin/env bash
set -euo pipefail

version=${VERSION:?}
source=${SOURCE:?}
[[ "$version" =~ ^v(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$ && "$source" =~ ^[a-f0-9]{40}$ ]]
repo="ghcr.io/${GITHUB_REPOSITORY,,}-cli"
signer=sphr2k/ci/.github/workflows/go-cli.yml
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
archive=incus-ops_linux_amd64.tar.gz
plugin="$PWD/.mise-oci"

gh release verify "$version" --repo "$GITHUB_REPOSITORY"
gh release download "$version" --repo "$GITHUB_REPOSITORY" --dir "$work" \
  --pattern release.json --pattern "$archive"
for asset in release.json "$archive"; do
  gh release verify-asset "$version" "$work/$asset" --repo "$GITHUB_REPOSITORY"
done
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

digest=$(jq -er --arg version "$version" --arg source "$source" --arg repo "$repo" \
  --arg signer "$signer" --arg trusted "$trusted_revision" '
  select(.schemaVersion == 1 and .version == $version and .sourceRevision == $source)
  | .artifacts.cli | select(.repository == $repo and .signer.workflow == $signer and .signer.revision == $trusted)
  | .digest | select(test("^sha256:[a-f0-9]{64}$"))' "$work/release.json")

# Keep the plugin and installed CLI isolated. The workflow already puts its
# lock-verified oras and cosign executables on PATH for the plugin to use.
command -v oras >/dev/null
command -v cosign >/dev/null
export MISE_DATA_DIR="$work/mise-data" MISE_YES=1
mise --cd "$work" plugins link oci "$plugin"
cat > "$work/mise.toml" <<CONFIG
[tools]
"oci:incus-ops" = { version = "${version#v}", repository = "$repo", tag_prefix = "v", digest = "$digest", issuer = "https://token.actions.githubusercontent.com", subject = "https://github.com/$signer@$trusted_revision" }
CONFIG
mise --cd "$work" trust
mise --cd "$work" install
mise --cd "$work" exec -- incus-ops --build-info | jq -e --arg version "$version" --arg source "$source" \
  '.name == "incus-ops" and .version == $version and .sourceRevision == $source'
member=$(tar -tzf "$work/$archive")
[[ "$member" == incus-ops || "$member" == ./incus-ops ]]
tar -xOzf "$work/$archive" "$member" > "$work/archive-executable"
cmp "$work/archive-executable" "$(mise --cd "$work" which incus-ops)"

evidence=${INSTALLER_EVIDENCE_DIRECTORY:?Expected the qualification output directory}
mkdir -p "$evidence"
cp -- "$work/release.json" "$evidence/release.json"
jq -n --arg version "$version" --arg source "$source" --arg digest "$digest" '{
  version: $version, sourceRevision: $source, cliDigest: $digest, result: "passed"
}' > "$evidence/predicate.json"
