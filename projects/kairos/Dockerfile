FROM debian:13@sha256:3cda3ca472ce45507a5109c6a3907093e24d9ae67d55954c9a07a45665dafba2 AS kairos-base

ARG DEBIAN_FRONTEND=noninteractive
ARG KAIROS_VERSION=v0.1.0

RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.7.0@sha256:ddce7e8b176be66d40c21ab58200c62c84d42907cec2f5bbf53a774ddd702421,src=/kairos-init,dst=/kairos-init \
    /kairos-init --version "$KAIROS_VERSION"

RUN <<'SH'
set -eu
apt-get update
apt-get install -y --no-install-recommends jq nftables curl ca-certificates
apt-get clean

# nft initializes Netlink even for --version, unsupported by QEMU user emulation.
# Exercise it in the native ingress smoke; keep the cross-build check static.
test -x /usr/sbin/nft
/usr/bin/jq --version
test -x /usr/lib/systemd/systemd-networkd
test -x /usr/lib/systemd/systemd-networkd-wait-online
test -z "$(command -v podman || true)"
test ! -e /usr/lib/systemd/system-generators/podman-system-generator

# The image ships no AppArmor package. A stray SysV script makes systemd run apparmor.service without
# its initscript functions and drop haveged.service through an ordering cycle, so keep both absent.
test ! -e /etc/init.d/apparmor
test ! -e /usr/lib/systemd/system/apparmor.service
test ! -e /lib/apparmor
# dpkg lists referenced but never installed packages with exit 0, so match the installed state.
! dpkg-query -W -f='${Status}\n' apparmor 2>/dev/null | grep -q ' installed$'
SH

COPY --chmod=0755 upgrade/kairos-upgrade /usr/libexec/kairos-upgrade
COPY upgrade/kairos-upgrade.service upgrade/kairos-upgrade.timer upgrade/kairos-upgrade-boot-check.service /usr/lib/systemd/system/
ARG TARGETARCH
RUN --mount=type=bind,source=upgrade,target=/tmp/upgrade \
    bash /tmp/upgrade/install-verifiers "$TARGETARCH" /usr/libexec/kairos-verifiers && \
    /usr/libexec/kairos-verifiers/gh --version && /usr/libexec/kairos-verifiers/oras version && \
    bash -n /usr/libexec/kairos-upgrade

RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.7.0@sha256:ddce7e8b176be66d40c21ab58200c62c84d42907cec2f5bbf53a774ddd702421,src=/kairos-init,dst=/kairos-init \
    /kairos-init validate

FROM kairos-base AS ingress

FROM kairos-base AS incus

ARG TARGETARCH
ARG INCUS_VERSION_AMD64=1:7.7-debian13-202612010029
ARG INCUS_VERSION_ARM64=1:7.7-debian13-202612010328

RUN set -eux; \
    case "$TARGETARCH" in amd64) qemu_arch=x86_64; INCUS_VERSION=$INCUS_VERSION_AMD64 ;; arm64) qemu_arch=aarch64; INCUS_VERSION=$INCUS_VERSION_ARM64 ;; *) exit 1 ;; esac; \
    test "$(dpkg --print-architecture)" = "$TARGETARCH"; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl gpg btrfs-progs; \
    install -d -m 0755 /etc/apt/keyrings; \
    curl -fsSL https://pkgs.zabbly.com/key.asc -o /etc/apt/keyrings/zabbly.asc; \
    gpg --batch --show-keys --with-colons /etc/apt/keyrings/zabbly.asc | grep -Fx 'fpr:::::::::4EFC590696CB15B87C73A3AD82CC8797C838DCFD:'; \
    printf '%s\n' "deb [arch=$TARGETARCH signed-by=/etc/apt/keyrings/zabbly.asc] https://pkgs.zabbly.com/incus/stable trixie main" > /etc/apt/sources.list.d/zabbly-incus.list; \
    apt-get update; \
    apt-get install -y "incus=$INCUS_VERSION" "incus-base=$INCUS_VERSION" "incus-client=$INCUS_VERSION" "incus-ui-canonical=$INCUS_VERSION" wireguard-tools openvswitch-switch ovn-host ovn-central; \
    systemctl disable ovn-central.service ovn-northd.service; \
    install -d -m 0755 /var/lib/incus; \
    systemctl enable incus.socket; \
    incus_release=${INCUS_VERSION#*:}; \
    test "$(incus --version)" = "${incus_release%%-*}"; \
    test -x "/opt/incus/bin/qemu-system-$qemu_arch"; \
    test -s /opt/incus/ui/index.html; \
    test -z "$(command -v k3s || true)"; \
    apt-get clean

RUN --mount=type=bind,from=quay.io/kairos/kairos-init:v4.7.0@sha256:ddce7e8b176be66d40c21ab58200c62c84d42907cec2f5bbf53a774ddd702421,src=/kairos-init,dst=/kairos-init \
    /kairos-init validate
