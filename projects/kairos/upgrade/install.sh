#!/usr/bin/env bash
set -euo pipefail
umask 077

[[ $EUID == 0 && $# == 3 ]] ||
    { echo 'Usage on an AMD64/ARM64 Kairos host: sudo install.sh xps|ingress HOST CURRENT_DIGEST' >&2; exit 2; }
case "$(uname -m)" in
    x86_64) arch=amd64; checksum=318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6 ;;
    aarch64) arch=arm64; checksum=bbb2ebc765f483cf9fac42da8763dddc2b55b350ee12ea0c44a520a6d6d52334 ;;
    *) echo 'Unsupported host architecture.' >&2; exit 2 ;;
esac
profile=$1
host=$2
initial=$3
[[ $profile == xps || $profile == ingress ]] || exit 2
[[ $profile != ingress || $arch == amd64 ]] || { echo 'Ingress requires AMD64.' >&2; exit 2; }
[[ $host =~ ^[a-zA-Z0-9][a-zA-Z0-9.-]*$ && $host == "$(hostname)" ]] || exit 2
[[ $initial =~ ^sha256:[0-9a-f]{64}$ ]] || exit 2

for path in /usr/local /var/lib/kairos /etc/systemd /etc/sysconfig; do
    findmnt --mountpoint "$path" >/dev/null ||
        { printf 'Expected a persistent Kairos mount at %s.\n' "$path" >&2; exit 1; }
done
src=$(cd -- "$(dirname -- "$0")" && pwd)
config=/etc/sysconfig/kairos-upgrade
state_dir=/var/lib/kairos/upgrade
scratch=$(mktemp -d)
trap 'rm -f -- "$scratch/cosign" "$scratch/config" "$scratch/unit"; rmdir -- "$scratch"' EXIT
printf 'KAIROS_UPGRADE_PROFILE=%s\nKAIROS_UPGRADE_HOST=%s\n' "$profile" "$host" > "$scratch/config"
if [[ -f $config ]]; then
    cmp -s "$config" "$scratch/config" ||
        { echo 'Existing upgrade profile differs. Review before changing it.' >&2; exit 1; }
fi

image_updater=/usr/libexec/kairos-upgrade
unit_dir=/usr/lib/systemd/system
persistent_unit_dir=/etc/systemd/system
units=(kairos-upgrade.service kairos-upgrade-boot-check.service kairos-upgrade.timer)

if systemctl is-active --quiet kairos-upgrade.service; then
    echo 'Wait for the current upgrade service to finish.' >&2
    exit 1
fi

install -d -m 0700 "$state_dir"
install -m 0600 "$scratch/config" "$config"

if [[ -x $image_updater ]]; then
    for unit in "${units[@]}"; do
        test -f "$unit_dir/$unit"
    done
    test -x /usr/libexec/kairos-upgrade-cosign
    updater=$image_updater
else
    curl --fail --silent --show-error --location --connect-timeout 10 --max-time 180 \
        "https://github.com/sigstore/cosign/releases/download/v3.1.6/cosign-linux-$arch" -o "$scratch/cosign"
    printf '%s  %s\n' "$checksum" "$scratch/cosign" |
        sha256sum --check --status

    updater=/usr/local/libexec/kairos-upgrade
    install -d -m 0755 /usr/local/libexec
    install -m 0755 "$scratch/cosign" "${updater}-cosign"
    install -m 0755 "$src/kairos-upgrade" "$updater"
    for unit in "${units[@]}"; do
        sed 's|^ExecStart=/usr/libexec/|ExecStart=/usr/local/libexec/|' "$src/$unit" > "$scratch/unit"
        install -m 0644 "$scratch/unit" "$persistent_unit_dir/$unit"
    done
fi

if [[ ! -e $state_dir/state.json ]]; then
    "$updater" --initialize "$initial"
fi
"$updater" --plan

if [[ $updater == "$image_updater" ]]; then
    legacy_files=(
        "$persistent_unit_dir/kairos-upgrade.service"
        "$persistent_unit_dir/kairos-upgrade-boot-check.service"
        "$persistent_unit_dir/kairos-upgrade.timer"
        /usr/local/libexec/kairos-upgrade /usr/local/libexec/kairos-upgrade-cosign
    )
    archive=
    for file in "${legacy_files[@]}"; do
        [[ -e $file ]] || continue
        if [[ -z $archive ]]; then
            systemctl stop kairos-upgrade.timer
            archive=$(mktemp -d "$state_dir/legacy-updater.XXXXXXXX")
        fi
        mv -T -- "$file" "$archive/${file##*/}"
    done
    systemctl daemon-reload
    systemctl reenable kairos-upgrade-boot-check.service kairos-upgrade.timer
    systemctl start kairos-upgrade.timer
else
    systemctl daemon-reload
    systemctl enable kairos-upgrade-boot-check.service
    systemctl enable --now kairos-upgrade.timer
fi
