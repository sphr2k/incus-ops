#!/bin/sh
set -eu

project_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
revision=75eb19238e10fc4750e7efb05a4031b254b04029
version=v2.46.1
build_dir=$(mktemp -d)
trap 'rm -rf "$build_dir"' EXIT
git -C "$build_dir" init -q
git -C "$build_dir" fetch -q --depth=1 https://github.com/dexidp/dex.git "$revision"
git -C "$build_dir" checkout -q --detach FETCH_HEAD
test "$(git -C "$build_dir" rev-parse HEAD)" = "$revision"
git -C "$build_dir" apply --whitespace=error "$project_dir/incus-access-token.patch"

git -C "$build_dir" apply --whitespace=error "$project_dir/sqlite-refresh.patch"
git -C "$build_dir" apply --whitespace=error "$project_dir/base-images.patch"

if [ "${1:-}" = "--test" ]; then
  cd "$build_dir"
  CGO_ENABLED=1 go test -timeout 2m ./server ./server/tokens \
    -run 'TestOAuth2(Code|Device)Flow|TestAccessTokenHash|TestRefreshTokenFlow'
elif [ "${1:-}" = "--oci-archive" ]; then
  output=${2:?OCI archive path required}
  image=${3:?OCI archive image tag required}
  docker buildx build --tag "$image" --provenance=false --build-arg "VERSION=$version-incus.2" \
    --output "type=oci,dest=$output" "$build_dir"
else
  docker build --build-arg "VERSION=$version-incus.2" "$@" "$build_dir"
fi
