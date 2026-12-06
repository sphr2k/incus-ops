FROM debian:13@sha256:3cda3ca472ce45507a5109c6a3907093e24d9ae67d55954c9a07a45665dafba2 AS kairos-base

ARG DEBIAN_FRONTEND=noninteractive
ARG KAIROS_VERSION=v0.1.0

RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.7.0@sha256:ddce7e8b176be66d40c21ab58200c62c84d42907cec2f5bbf53a774ddd702421,src=/kairos-init,dst=/kairos-init \
    /kairos-init --version "$KAIROS_VERSION"

FROM kairos-base AS ingress

RUN <<'SH'
set -eu
apt-get update
apt-get install -y --no-install-recommends podman crun netavark aardvark-dns
apt-get clean

fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
printf '%s\n' '[Container]' 'Image=docker.io/library/busybox:1' 'Exec=true' > "$fixture/smoke.container"
QUADLET_UNIT_DIRS="$fixture" /usr/lib/systemd/system-generators/podman-system-generator --dryrun > "$fixture/result"
grep -E '^ExecStart=/usr/bin/podman run .*docker\.io/library/busybox:1 true$' "$fixture/result"
SH

RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.7.0@sha256:ddce7e8b176be66d40c21ab58200c62c84d42907cec2f5bbf53a774ddd702421,src=/kairos-init,dst=/kairos-init \
    /kairos-init validate

FROM kairos-base AS incus

ARG INCUS_VERSION=1:7.7-debian13-202612010029

RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl gpg btrfs-progs; \
    install -d -m 0755 /etc/apt/keyrings; \
    curl -fsSL https://pkgs.zabbly.com/key.asc -o /etc/apt/keyrings/zabbly.asc; \
    gpg --batch --show-keys --with-colons /etc/apt/keyrings/zabbly.asc | grep -Fx 'fpr:::::::::4EFC590696CB15B87C73A3AD82CC8797C838DCFD:'; \
    printf '%s\n' 'deb [arch=amd64 signed-by=/etc/apt/keyrings/zabbly.asc] https://pkgs.zabbly.com/incus/stable trixie main' > /etc/apt/sources.list.d/zabbly-incus.list; \
    apt-get update; \
    apt-get install -y "incus=$INCUS_VERSION" "incus-base=$INCUS_VERSION" "incus-client=$INCUS_VERSION" "incus-ui-canonical=$INCUS_VERSION"; \
    install -d -m 0755 /var/lib/incus; \
    systemctl enable incus.socket; \
    incus_release=${INCUS_VERSION#*:}; \
    test "$(incus --version)" = "${incus_release%%-*}"; \
    test -x /opt/incus/bin/qemu-system-x86_64; \
    test -s /opt/incus/ui/index.html; \
    test -z "$(command -v k3s || true)"; \
    apt-get clean

RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.7.0@sha256:ddce7e8b176be66d40c21ab58200c62c84d42907cec2f5bbf53a774ddd702421,src=/kairos-init,dst=/kairos-init \
    /kairos-init validate
