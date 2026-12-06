#!/bin/sh
set -eu

if [ "${1:-}" = "--check-image" ]; then
    test "$(id -u)" -ne 0
    test -x /home/runner/run.sh
    test -x /home/runner/config.sh
    test -x /home/runner/bin/Runner.Listener
    gh --version
    exec incus --version
fi

exec /home/runner/run.sh "$@"
