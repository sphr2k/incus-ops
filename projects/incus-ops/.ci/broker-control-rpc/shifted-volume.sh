set -euo pipefail

curl -fsSL https://pkgs.zabbly.com/key.asc -o "$RUNNER_TEMP/incus.asc"
test "$(gpg --batch --show-keys --with-colons "$RUNNER_TEMP/incus.asc" | awk -F: '$1=="fpr" {print $10; exit}')" = 4EFC590696CB15B87C73A3AD82CC8797C838DCFD
sudo install -m 644 "$RUNNER_TEMP/incus.asc" /etc/apt/keyrings/zabbly-incus.asc
echo 'deb [signed-by=/etc/apt/keyrings/zabbly-incus.asc] https://pkgs.zabbly.com/incus/stable noble main' | sudo tee /etc/apt/sources.list.d/zabbly-incus.list >/dev/null
sudo apt-get update -qq
incus_version=1:7.7-ubuntu24.04-202612010031
sudo apt-get install -y --no-install-recommends \
  "incus=$incus_version" "incus-base=$incus_version" "incus-client=$incus_version"
sudo incus admin waitready --timeout 30
sudo incus admin init --minimal

incus() { sudo incus "$@"; }
incus query /1.0 | jq -e '
  [.environment.server_version, .environment.kernel_version, .environment.kernel_architecture],
  (.api_extensions | index("container_disk_shift") != null)
'
pool=$(incus profile device get default root pool)
incus storage show "$pool" | grep '^driver:'
incus storage volume create "$pool" ops-control security.shifted=true
for name in broker reconciler workload; do
  incus init images:alpine/3.25 "$name" -c security.idmap.isolated=true
done
incus config device add broker control disk pool="$pool" source=ops-control path=/ops-broker-control
incus config device add reconciler control disk pool="$pool" source=ops-control path=/ops-broker-control readonly=true
incus start broker reconciler workload
for name in broker reconciler; do
  incus file push "$RUNNER_TEMP/incus-ops-runtime" "$name/usr/local/bin/incus-ops" --mode=0755
done
broker_map=$(incus exec broker -- cat /proc/self/uid_map)
reconciler_map=$(incus exec reconciler -- cat /proc/self/uid_map)
test "$broker_map" != "$reconciler_map"
incus exec broker -- install -d -o 65532 -g 65532 -m 0700 /ops-state /ops-socket /ops-credentials
incus exec broker -- chown 65532:65532 /ops-broker-control
incus exec broker -- chmod 0700 /ops-broker-control
incus file push "$RUNNER_TEMP/apply-policy" reconciler/usr/local/bin/apply-policy --mode=0755
epoch=52679d4c-686d-4c36-abb8-4276c45f9c5e
incus exec broker --user 65532 --group 65532 -- sh -c 'incus-ops broker run -control-dir /ops-broker-control -state-dir /ops-state -socket-dir /ops-socket -credentials-dir /ops-credentials -initialize-state -epoch "$1" </dev/null >/tmp/broker.log 2>&1 & echo $! >/tmp/broker.pid' sh "$epoch"
for try in $(seq 1 30); do
  if incus exec broker -- test -S /ops-broker-control/control.sock; then
    break
  fi
  sleep 1
done
incus exec broker -- test -S /ops-broker-control/control.sock || { incus exec broker -- cat /tmp/broker.log; exit 1; }
incus exec reconciler --user 65532 --group 65532 -- apply-policy /ops-broker-control/control.sock "$epoch"
incus exec reconciler --user 65532 --group 65532 -- incus-ops broker ready -control-dir /ops-broker-control -epoch "$epoch"
incus exec reconciler -- mkdir -p /ko-app
incus file push "$RUNNER_TEMP/incus-ops-runtime" reconciler/ko-app/incus-ops --mode=0755
incus config set core.https_address 127.0.0.1:8443
tls_dir=$(mktemp -d)
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
  -subj /CN=incus-rpc-fixture -keyout "$tls_dir/client.key" -out "$tls_dir/client.crt"
incus config trust add-certificate "$tls_dir/client.crt" --restricted --projects default
sudo cat /var/lib/incus/server.crt > "$tls_dir/server.crt"
"$RUNNER_TEMP/probe-broker" "$tls_dir" "$epoch"
if [[ "${SCENARIO:-}" == status || "${RUN_VOLUME_LIFECYCLE:-}" == 1 ]]; then
  lifecycle_tls=$(mktemp -d)
  cp "$tls_dir/server.crt" "$lifecycle_tls/server.crt"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
    -subj /CN=incus-volume-fixture -keyout "$lifecycle_tls/client.key" -out "$lifecycle_tls/client.crt"
  incus config trust add-certificate "$lifecycle_tls/client.crt"
  INCUS_VOLUME_FIXTURE_TLS="$lifecycle_tls" go test -count=1 -run '^Test(VolumeLifecycle|ManifestMappingConsumer)OnIncus$' -v ./internal/engine
fi
if [[ "${SCENARIO:-}" == status ]]; then
  INCUS_VOLUME_FIXTURE_TLS="$lifecycle_tls" go test -count=1 -run '^TestRuntimeAddressesOnIncus$' -v ./internal/observer
  bash .ci/broker-control-rpc/scraper-compatibility.sh
fi
if incus exec reconciler -- touch /ops-broker-control/write-probe; then
  echo 'Unexpectedly wrote through the reconciler mount' >&2
  exit 1
fi
if incus exec reconciler --user 65531 --group 65531 -- incus-ops broker ready -control-dir /ops-broker-control -epoch "$epoch"; then
  echo 'Unexpected socket access by unrelated UID' >&2
  exit 1
fi
incus exec workload -- test ! -e /ops-broker-control
# The broker serves no management credential: it holds no provider token.
incus exec broker -- sh -c 'test "$(stat -c %a /ops-broker-control/control.sock)" = 660; test ! -e /ops-broker-control/dns-credential.sock'
incus exec broker -- sh -c 'for f in /proc/net/tcp /proc/net/tcp6; do if test -r "$f"; then awk '"'"'$4 == "0A" {exit 1}'"'"' "$f" || exit $?; fi; done'
echo 'Verified broker RPC, read-only shifted mount, different user namespaces, unrelated UID denial, workload isolation and absence of a TCP listener.'

incus exec broker -- sh -c 'kill -KILL "$(cat /tmp/broker.pid)"'
incus exec broker -- test -S /ops-broker-control/control.sock
if incus exec reconciler --user 65532 --group 65532 -- incus-ops broker ready -control-dir /ops-broker-control -epoch "$epoch"; then
  echo 'Unexpectedly ready after broker crash' >&2
  exit 1
fi
incus exec broker --user 65532 --group 65532 -- sh -c 'incus-ops broker run -control-dir /ops-broker-control -state-dir /ops-state -socket-dir /ops-socket -credentials-dir /ops-credentials -epoch "$1" </dev/null >/tmp/broker.log 2>&1 & echo $! >/tmp/broker.pid' sh "$epoch"
for try in $(seq 1 30); do
  if incus exec reconciler --user 65532 --group 65532 -- incus-ops broker ready -control-dir /ops-broker-control -epoch "$epoch"; then
    echo 'Verified stale socket recovery and restored readiness from private broker state.'
    exit 0
  fi
  sleep 1
done
incus exec broker -- cat /tmp/broker.log
exit 1
