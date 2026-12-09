#!/usr/bin/env bash
set -euo pipefail

mode=${1:-}
[[ "$mode" == --verify || "$mode" == --update ]]
dir=.agents/skills/incus-ops-autopilot
pin="$dir/SOURCE.md"
image=ghcr.io/sphr2k/skills/incus-ops-autopilot
[[ -f "$pin" && ! -L "$pin" && -f "$dir/SKILL.md" && ! -L "$dir/SKILL.md" ]]
[[ $(find "$dir" -mindepth 1 -maxdepth 1 -print | LC_ALL=C sort) == "$(printf '%s\n%s' "$dir/SKILL.md" "$pin")" ]]
version=$(sed -n 's/^version=//p' "$pin")
digest=$(sed -n 's/^digest=//p' "$pin")
[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ && "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
[[ $(oras resolve "$image:$version") == "$digest" ]]
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
auth=()
if [[ -n "${GH_TOKEN:-}" ]]; then auth=(-H "Authorization: Bearer $GH_TOKEN"); fi
curl -fsSL "${auth[@]}" "https://api.github.com/repos/sphr2k/skills/releases/tags/$version" > "$work/release-api.json"
jq -e --arg version "$version" '.tag_name == $version and .draft == false and .prerelease == false and .immutable == true' "$work/release-api.json" > /dev/null
source_revision=$(jq -er '.target_commitish | select(test("^[a-f0-9]{40}$"))' "$work/release-api.json")
url=$(jq -er '[.assets[] | select(.name == "release.json") | .browser_download_url] | if length == 1 then .[0] else error("expected one release record") end' "$work/release-api.json")
[[ "$url" == https://github.com/sphr2k/skills/releases/download/*/release.json ]]
curl -fsSL "$url" > "$work/release.json"
jq -e --arg version "$version" --arg image "$image" --arg digest "$digest" --arg source "$source_revision" '(.version == $version) and (.sourceRevision == $source) and (.artifacts["incus-ops-autopilot"] == {repository:$image,digest:$digest})' "$work/release.json" > /dev/null
cosign verify --certificate-identity 'https://github.com/sphr2k/skills/.github/workflows/release.yml@refs/heads/main' --certificate-oidc-issuer https://token.actions.githubusercontent.com "$image@$digest" > /dev/null
oras manifest fetch "$image@$digest" | jq -e --arg source "$source_revision" '.artifactType == "application/vnd.sphr2k.skill.v1" and .annotations["org.opencontainers.image.source"] == "https://github.com/sphr2k/skills" and .annotations["org.opencontainers.image.revision"] == $source and (.layers | length == 1 and .[0].annotations["org.opencontainers.image.title"] == "SKILL.md")' > /dev/null
oras pull "$image@$digest" -o "$work/artifact"
[[ -f "$work/artifact/SKILL.md" && ! -L "$work/artifact/SKILL.md" ]]
if [[ "$mode" == --update ]]; then
  cp "$work/artifact/SKILL.md" "$dir/SKILL.md"
else
  cmp "$work/artifact/SKILL.md" "$dir/SKILL.md"
fi
