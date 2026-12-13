set -euo pipefail

incus() { sudo incus "$@"; }
epoch=3253d115-32b1-476b-bc9f-bdcefa84a61a
incus file push "$RUNNER_TEMP/incus-ops-legacy" broker/usr/local/bin/incus-ops-legacy --mode=0755
incus file push "$RUNNER_TEMP/apply-policy" broker/usr/local/bin/apply-policy --mode=0755
incus exec broker -- install -d -o 65532 -g 65532 -m 0700 /ops-old-policy /ops-old-ack /ops-migrate-state /ops-migrate-socket /ops-credentials /ops-migrate-control
incus exec broker --user 65532 --group 65532 -- apply-policy /ops-old-policy/policy.json "$epoch" legacy
incus exec broker --user 65532 --group 65532 -- sh -c 'incus-ops-legacy broker run -policy-dir /ops-old-policy -ack-dir /ops-old-ack -state-dir /ops-migrate-state -socket-dir /ops-migrate-socket -credentials-dir /ops-credentials -initialize-state -epoch "$1" </dev/null >/tmp/migration.log 2>&1 & echo $! >/tmp/migration.pid' sh "$epoch"
for try in $(seq 1 30); do
  if incus exec broker -- test -f /ops-old-ack/ack.json; then
    break
  fi
  sleep 1
done
incus exec broker -- test -f /ops-old-ack/ack.json || { incus exec broker -- cat /tmp/migration.log; exit 1; }
incus exec broker -- sh -c 'kill -TERM "$(cat /tmp/migration.pid)"'
for try in $(seq 1 30); do
  if incus exec broker -- test ! -e /ops-old-ack/ack.json; then
    break
  fi
  sleep 1
done
incus exec broker -- test ! -e /ops-old-ack/ack.json
if incus exec broker --user 65532 --group 65532 -- timeout 5 incus-ops broker run \
  -control-listen 127.0.0.1:7444 \
  -control-deployment 45bb6db2-e9c2-48f2-a4ef-06ccf1de0a11 -control-member 8456db1f-6a5e-4457-a229-5f128b1a0280 \
  -control-self-signed-key /ops-migrate-control/key.pem -control-self-signed-cert /ops-migrate-control/cert.pem \
  -control-reconciler-pins /ops-broker-tls/reconciler/pins \
  -state-dir /ops-migrate-state -socket-dir /ops-migrate-socket -epoch "$epoch" >"$RUNNER_TEMP/legacy-state-output" 2>&1; then
  echo 'Candidate broker unexpectedly accepted the legacy file state' >&2
  exit 1
fi
grep -F 'broker high-water state unavailable' "$RUNNER_TEMP/legacy-state-output" || {
  cat "$RUNNER_TEMP/legacy-state-output" >&2
  exit 1
}
echo 'Verified the candidate rejects persisted file-transport high-water state.'
