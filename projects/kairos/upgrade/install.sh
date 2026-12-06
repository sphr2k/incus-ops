#!/usr/bin/env bash
set -euo pipefail
umask 077

[[ $EUID == 0 && $# == 3 && $(uname -m) == x86_64 ]] ||
    { echo 'Usage on an AMD64 Kairos host: sudo install.sh xps|ingress HOST CURRENT_DIGEST' >&2; exit 2; }
profile=$1
host=$2
initial=$3
[[ $profile == xps || $profile == ingress ]] || exit 2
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
trap 'rm -f -- "$scratch/cosign" "$scratch/config"; rmdir -- "$scratch"' EXIT
printf 'KAIROS_UPGRADE_PROFILE=%s\nKAIROS_UPGRADE_HOST=%s\n' "$profile" "$host" > "$scratch/config"
if [[ -f $config ]]; then
    cmp -s "$config" "$scratch/config" ||
        { echo 'Existing upgrade profile differs. Review before changing it.' >&2; exit 1; }
fi

curl --fail --silent --show-error --location --connect-timeout 10 --max-time 180 \
    https://github.com/sigstore/cosign/releases/download/v3.1.6/cosign-linux-amd64 -o "$scratch/cosign"
printf '%s  %s\n' 318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6 "$scratch/cosign" |
    sha256sum --check --status

install -d -m 0700 "$state_dir"
install -d -m 0755 /usr/local/libexec
install -m 0755 "$scratch/cosign" /usr/local/libexec/kairos-upgrade-cosign
install -m 0755 "$src/kairos-upgrade" /usr/local/libexec/kairos-upgrade
install -m 0600 "$scratch/config" "$config"
for unit in "$src"/kairos-upgrade*.service "$src"/kairos-upgrade.timer; do
    install -m 0644 "$unit" "/etc/systemd/system/${unit##*/}"
done
if [[ ! -e $state_dir/state.json ]]; then
    /usr/local/libexec/kairos-upgrade --initialize "$initial"
fi
/usr/local/libexec/kairos-upgrade --plan
systemctl daemon-reload
systemctl enable kairos-upgrade-boot-check.service
systemctl enable --now kairos-upgrade.timer
