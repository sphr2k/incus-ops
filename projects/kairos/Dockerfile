FROM debian:13@sha256:3cda3ca472ce45507a5109c6a3907093e24d9ae67d55954c9a07a45665dafba2 AS kairos-base

ARG DEBIAN_FRONTEND=noninteractive
ARG KAIROS_VERSION=v0.1.0

RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.7.0@sha256:ddce7e8b176be66d40c21ab58200c62c84d42907cec2f5bbf53a774ddd702421,src=/kairos-init,dst=/kairos-init \
    /kairos-init --version "$KAIROS_VERSION"

RUN <<'SH'
set -eu
apt-get update
apt-get install -y --no-install-recommends jq nftables
apt-get clean

/usr/sbin/nft --version
/usr/bin/jq --version
test -x /usr/lib/systemd/systemd-networkd
test -x /usr/lib/systemd/systemd-networkd-wait-online
test -z "$(command -v podman || true)"
test ! -e /usr/lib/systemd/system-generators/podman-system-generator
SH

COPY --chmod=0755 upgrade/kairos-upgrade /usr/libexec/kairos-upgrade
COPY upgrade/kairos-upgrade.service upgrade/kairos-upgrade.timer upgrade/kairos-upgrade-boot-check.service /usr/lib/systemd/system/
ADD --chmod=0755 --checksum=sha256:318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6 https://github.com/sigstore/cosign/releases/download/v3.1.6/cosign-linux-amd64 /usr/libexec/kairos-upgrade-cosign
RUN /usr/libexec/kairos-upgrade-cosign version && bash -n /usr/libexec/kairos-upgrade

RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.7.0@sha256:ddce7e8b176be66d40c21ab58200c62c84d42907cec2f5bbf53a774ddd702421,src=/kairos-init,dst=/kairos-init \
    /kairos-init validate

FROM kairos-base AS ingress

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
