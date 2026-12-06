set -euo pipefail

incus() { sudo incus "$@"; }
epoch=3253d115-32b1-476b-bc9f-bdcefa84a61a
incus file push "$RUNNER_TEMP/incus-ops-legacy" broker/usr/local/bin/incus-ops-legacy --mode=0755
incus file push "$RUNNER_TEMP/apply-policy" broker/usr/local/bin/apply-policy --mode=0755
incus exec broker -- install -d -o 65532 -g 65532 -m 0700 /ops-old-policy /ops-old-ack /ops-migrate-state /ops-migrate-socket /ops-broker-control/migration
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
incus exec broker -- chmod 0500 /ops-old-policy
incus exec broker --user 65532 --group 65532 -- sh -c 'incus-ops broker run -control-dir /ops-broker-control/migration -import-policy-dir /ops-old-policy -state-dir /ops-migrate-state -socket-dir /ops-migrate-socket -credentials-dir /ops-credentials -epoch "$1" </dev/null >/tmp/migration.log 2>&1 & echo $! >/tmp/migration.pid' sh "$epoch"
for try in $(seq 1 30); do
  if incus exec reconciler --user 65532 --group 65532 -- incus-ops broker ready -control-dir /ops-broker-control/migration -epoch "$epoch"; then
    break
  fi
  sleep 1
done
incus exec reconciler --user 65532 --group 65532 -- incus-ops broker ready -control-dir /ops-broker-control/migration -epoch "$epoch" || { incus exec broker -- cat /tmp/migration.log; exit 1; }
incus exec broker -- sh -c 'kill -TERM "$(cat /tmp/migration.pid)"'
for try in $(seq 1 30); do
  if incus exec broker -- test ! -e /ops-broker-control/migration/control.sock; then
    break
  fi
  sleep 1
done
incus exec broker -- test ! -e /ops-broker-control/migration/control.sock
if incus exec broker --user 65532 --group 65532 -- timeout 5 incus-ops-legacy broker run -policy-dir /ops-old-policy -ack-dir /ops-old-ack -state-dir /ops-migrate-state -socket-dir /ops-migrate-socket -credentials-dir /ops-credentials -epoch "$epoch" >/tmp/rollback-output 2>&1; then
  echo 'Legacy broker unexpectedly accepted the converted state' >&2
  exit 1
fi
grep -F 'broker high-water state unavailable' /tmp/rollback-output
echo 'Verified legacy policy import and refusal to switch converted high-water state back to files.'
