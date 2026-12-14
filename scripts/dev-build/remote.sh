#!/usr/bin/env bash
# Runs inside the Run Cloud sandbox restored from the cache snapshot.
#
#   remote.sh build <revision> <build-id> <version> <cli-os> <cli-arch>
#   remote.sh push  <revision> <build-id> <version>
#   remote.sh test  <revision> <test-id> [go test arguments...]
#
# The snapshot provides Go, crane and the Go caches under /opt/bench. The push
# phase reads the registry token from DEV_BUILD_REGISTRY_TOKEN and prints one
# JSON line with the index digest as its last stdout line.
set -euo pipefail

phase=$1 rev=$2 id=$3 version=$4
bench=/opt/bench
out="$bench/build-$id"
registry=ghcr.io/sphr2k/incus-ops
tag="dev-${rev:0:7}"
base=cgr.dev/chainguard/static@sha256:218b3cb8fca3cd3a092905bf31228eaa4f1f9e5c3034ebfb3939e2661b2fec44
export PATH="$bench/go/bin:$bench/bin:$PATH"

if [[ "$phase" == test ]]; then
    shift 3
    rm -rf "$out"
    mkdir -p "$out/src" "$out/tmp"
    tar -xzf "$bench/dev-source-$id.tar.gz" -C "$out/src"
    rm -f "$bench/dev-source-$id.tar.gz"
    export GOCACHE="$bench/cache/build" GOMODCACHE="$bench/cache/mod"
    export GOTMPDIR="$out/tmp" TMPDIR="$out/tmp" GOTOOLCHAIN=auto GOFLAGS="-buildvcs=false"
    cd "$out/src/projects/incus-ops"
    (( $# )) || set -- -short ./...
    echo "revision=$rev nproc=$(nproc): go test $*" >&2
    start=$(date +%s)
    # The log keeps failures and package lines, not passing tests.
    go test "$@" > "$out/test.log" 2>&1 || true
    grep -vE '^(=== (RUN|PAUSE|CONT|NAME)|--- PASS|PASS$|go: downloading)' "$out/test.log" | grep -vE '^\s+--- PASS' >&2 || true
    echo "go test finished in $(($(date +%s) - start))s" >&2
    # Package lines on stdout: the runner decides the outcome from them.
    grep -E '^(ok|FAIL|\?)[[:space:]]' "$out/test.log" || true
    exit 0
fi

if [[ "$phase" == build ]]; then
    cli_os=$5 cli_arch=$6
    rm -rf "$out"
    mkdir -p "$out/src" "$out/tmp"
    tar -xzf "$bench/dev-source-$id.tar.gz" -C "$out/src"
    rm -f "$bench/dev-source-$id.tar.gz"
    export GOCACHE="$bench/cache/build" GOMODCACHE="$bench/cache/mod"
    export GOTMPDIR="$out/tmp" TMPDIR="$out/tmp"
    export GOTOOLCHAIN=auto GOFLAGS="-buildvcs=false -p=1" RELEASE_SOURCE_REVISION="$rev"
    mkdir -p "$GOCACHE" "$GOMODCACHE"
    cd "$out/src/projects/incus-ops"
    echo "revision=$rev version=$version nproc=$(nproc) cache_mb=$(du -sm "$GOCACHE" "$GOMODCACHE" | awk '{print $1}' | paste -sd,)" >&2
    start=$(date +%s)
    pids=()
    for arch in arm64 amd64; do
        GOOS=linux GOARCH="$arch" ./scripts/build-runtime-payload "$version" "$out/$arch/ko-app" >&2 &
        pids+=("$!")
    done
    GOOS="$cli_os" GOARCH="$cli_arch" ./scripts/build "$version" "$out/cli" incus-ops >&2 &
    pids+=("$!")
    failure=0
    for pid in "${pids[@]}"; do wait "$pid" || failure=1; done
    [[ "$failure" -eq 0 ]] || { echo "go build failed" >&2; exit 1; }
    gzip -c "$out/cli" > "$out/cli.gz"
    seconds=$(($(date +%s) - start))
    echo "go build finished in ${seconds}s" >&2
    echo "{\"build_seconds\": $seconds}"
    exit 0
fi

[[ "$phase" == push ]] || { echo "unknown phase $phase" >&2; exit 2; }
export DOCKER_CONFIG="$out/docker"
trap 'rm -rf "$DOCKER_CONFIG"' EXIT
mkdir -m 700 "$DOCKER_CONFIG"
cd "$out/src/projects/incus-ops"
# The image layout matches the released management image: the runtime, its
# compatible /ko-app/incus-ops entry, the init with its digest and the notices.
python3 - "$out" <<'PYTHON'
import json, os, sys, tarfile
from pathlib import Path

out = Path(sys.argv[1])
config = Path(os.environ["DOCKER_CONFIG"]) / "config.json"
config.write_text(json.dumps({"auths": {"ghcr.io": {"registrytoken": os.environ["DEV_BUILD_REGISTRY_TOKEN"]}}}))
config.chmod(0o600)
for arch in ("arm64", "amd64"):
    with tarfile.open(out / f"{arch}.tar", "w") as tar:
        for directory in ("ko-app", "var", "var/run", "var/run/ko"):
            entry = tarfile.TarInfo(directory)
            entry.type = tarfile.DIRTYPE
            entry.mode = 0o755
            tar.addfile(entry)
        for binary in ("incus-ops-runtime", "incus-ops-init", "incus-ops-init.sha256"):
            source = out / arch / "ko-app" / binary
            entry = tarfile.TarInfo("ko-app/" + binary)
            entry.mode = 0o644 if binary.endswith(".sha256") else 0o755
            entry.size = source.stat().st_size
            with source.open("rb") as handle:
                tar.addfile(entry, handle)
        link = tarfile.TarInfo("ko-app/incus-ops")
        link.type = tarfile.LNKTYPE
        link.linkname = "ko-app/incus-ops-runtime"
        link.mode = 0o755
        tar.addfile(link)
        tar.add("cmd/incus-ops/kodata/third-party-notices.tar.gz", arcname="var/run/ko/third-party-notices.tar.gz")
PYTHON
unset DEV_BUILD_REGISTRY_TOKEN
for arch in arm64 amd64; do
    crane append --platform "linux/$arch" -b "$base" -f "$out/$arch.tar" -t "$registry:$tag-$arch" >&2
    crane mutate "$registry:$tag-$arch" --entrypoint /ko-app/incus-ops-runtime --user 65532:65532 --workdir / \
        -l "org.opencontainers.image.version=$version" -l "org.opencontainers.image.revision=$rev" \
        -l org.opencontainers.image.source=https://github.com/sphr2k/incus-ops -t "$registry:$tag-$arch" >&2
done
crane index append -m "$registry:$tag-arm64" -m "$registry:$tag-amd64" -t "$registry:$tag" >&2
digest=$(crane digest "$registry:$tag")
# Read the pushed index back: both platforms, each with this version and revision.
crane manifest "$registry@$digest" > "$out/index.json"
for arch in arm64 amd64; do
    crane config --platform "linux/$arch" "$registry@$digest" > "$out/config-$arch.json"
done
python3 - "$out" "$version" "$rev" "$digest" <<'PYTHON'
import json, sys
from pathlib import Path

out, version, revision, digest = Path(sys.argv[1]), *sys.argv[2:]
index = json.loads((out / "index.json").read_text())
platforms = sorted(f"{m['platform']['os']}/{m['platform']['architecture']}" for m in index["manifests"])
if platforms != ["linux/amd64", "linux/arm64"]:
    sys.exit(f"index platforms are {platforms}")
for arch in ("arm64", "amd64"):
    config = json.loads((out / f"config-{arch}.json").read_text())
    labels = config["config"]["Labels"]
    observed = (config["architecture"], labels["org.opencontainers.image.version"], labels["org.opencontainers.image.revision"])
    if observed != (arch, version, revision):
        sys.exit(f"linux/{arch} image reports {observed}")
print(f"verified {', '.join(platforms)} at {digest}", file=sys.stderr)
print(json.dumps({"digest": digest}))
PYTHON
