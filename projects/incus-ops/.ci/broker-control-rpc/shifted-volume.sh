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
incus network create rpc-fixture ipv4.address=auto ipv4.nat=false ipv6.address=none
incus storage volume create "$pool" ops-control security.shifted=true
for name in broker reconciler workload; do
  # Alpine configures DHCP on its primary interface during boot.
  incus init images:alpine/3.22 "$name" --network rpc-fixture -c security.idmap.isolated=true
done
incus config device add broker control disk pool="$pool" source=ops-control path=/ops-broker-tls
incus config device add reconciler control disk pool="$pool" source=ops-control path=/ops-broker-tls readonly=true
incus start broker reconciler workload
for name in broker reconciler; do
  incus file push "$RUNNER_TEMP/incus-ops-runtime" "$name/usr/local/bin/incus-ops" --mode=0755
done
broker_map=$(incus exec broker -- cat /proc/self/uid_map)
reconciler_map=$(incus exec reconciler -- cat /proc/self/uid_map)
test "$broker_map" != "$reconciler_map"
deployment=45bb6db2-e9c2-48f2-a4ef-06ccf1de0a11
member=8456db1f-6a5e-4457-a229-5f128b1a0280
epoch=52679d4c-686d-4c36-abb8-4276c45f9c5e
incus exec broker -- install -d -o 65532 -g 65532 -m 0700 /ops-state /ops-state/private /ops-socket /ops-broker-tls/broker
incus exec broker -- install -d -m 0755 /ops-broker-tls/reconciler
incus exec reconciler -- install -d -o 65532 -g 65532 -m 0700 /ops-reconciler-control
incus file push "$RUNNER_TEMP/apply-policy" reconciler/usr/local/bin/apply-policy --mode=0755
key=/ops-reconciler-control/reconciler.key
pin=$(incus exec reconciler --user 65532 --group 65532 -- apply-policy key "$key" "$deployment")
incus exec broker -- sh -c 'umask 022; printf "%s\n" "$1" > /ops-broker-tls/reconciler/pins' sh "$pin"

broker_address() {
  incus query /1.0/instances/broker/state | jq -er '
    [.network.eth0.addresses[]? | select(.family=="inet" and .scope=="global") | .address] |
    select(length==1) | .[0]
  '
}
for try in $(seq 1 30); do
  if address=$(broker_address); then
    break
  fi
  sleep 1
done
if [[ -z "${address:-}" ]]; then
  echo 'The broker primary interface did not obtain a fixture bridge address.' >&2
  incus exec broker -- ip address show dev eth0
  exit 1
fi
origin="https://$address:7443"
start_broker() {
  incus exec broker --user 65532 --group 65532 -- sh -c '
    incus-ops broker run -control-listen "$1:7443" -control-deployment "$2" -control-member "$3" \
      -control-self-signed-key /ops-state/private/broker-control.pem -control-self-signed-cert /ops-broker-tls/broker/cert.pem \
      -control-reconciler-pins /ops-broker-tls/reconciler/pins -state-dir /ops-state -socket-dir /ops-socket \
      -initialize-state -epoch "$4" </dev/null >/tmp/broker.log 2>&1 &
    echo $! >/tmp/broker.pid
  ' sh "$address" "$deployment" "$member" "$epoch"
}
start_broker
for try in $(seq 1 30); do
  if broker_pin=$(incus exec reconciler --user 65532 --group 65532 -- apply-policy pin /ops-broker-tls/broker/cert.pem "$deployment" "$member"); then
    break
  fi
  sleep 1
done
test -n "$broker_pin" || { incus exec broker -- cat /tmp/broker.log; exit 1; }
ready() {
  incus exec reconciler --user "$1" --group "$1" -- incus-ops broker ready \
    -control-url "$origin" -control-deployment "$deployment" -control-member "$member" \
    -control-self-signed-key "$key" -control-broker-pin "$broker_pin" -epoch "$epoch"
}
for try in $(seq 1 30); do
  if incus exec reconciler --user 65532 --group 65532 -- apply-policy tcp "$origin" "$deployment" "$member" "$key" "$broker_pin" "$epoch"; then
    break
  fi
  sleep 1
done
ready 65532 || { incus exec broker -- cat /tmp/broker.log; exit 1; }
incus exec reconciler -- mkdir -p /ko-app
incus file push "$RUNNER_TEMP/incus-ops-runtime" reconciler/ko-app/incus-ops --mode=0755
incus config set core.https_address 127.0.0.1:8443
tls_dir=$(mktemp -d)
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 1 \
  -subj /CN=incus-rpc-fixture -keyout "$tls_dir/client.key" -out "$tls_dir/client.crt"
incus config trust add-certificate "$tls_dir/client.crt" --restricted --projects default
sudo cat /var/lib/incus/server.crt > "$tls_dir/server.crt"
"$RUNNER_TEMP/probe-broker" "$tls_dir" "$epoch" "$origin" "$deployment" "$member" "$broker_pin"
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
if incus exec reconciler -- touch /ops-broker-tls/write-probe; then
  echo 'Unexpectedly wrote through the read-only exchange mount' >&2
  exit 1
fi
if ready 65531; then
  echo 'Unexpected broker access by unrelated UID' >&2
  exit 1
fi
incus exec workload -- test ! -e /ops-broker-tls
incus exec broker -- test ! -e /ops-broker-control/control.sock
echo 'Verified pinned mTLS policy, read-only shifted exchange, distinct user namespaces, unrelated UID denial and workload isolation.'

incus exec broker -- sh -c 'kill -KILL "$(cat /tmp/broker.pid)"'
if ready 65532; then
  echo 'Unexpectedly ready after broker crash' >&2
  exit 1
fi
start_broker
for try in $(seq 1 30); do
  if ready 65532; then
    echo 'Verified pinned broker restart with the retained key and policy state.'
    exit 0
  fi
  sleep 1
done
incus exec broker -- cat /tmp/broker.log
exit 1
