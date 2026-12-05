#!/bin/sh
set -eu

image=${1:?Dex image reference required}
config_dir=$(mktemp -d)
container=
cleanup() {
  if [ -n "$container" ]; then
    docker rm -fv "$container" >/dev/null
  fi
  rm -rf "$config_dir"
}
trap cleanup EXIT
cat > "$config_dir/config.yaml" <<'YAML'
issuer: http://127.0.0.1:5556
storage:
  type: sqlite3
  config:
    file: /var/dex/dex.db
web:
  http: 0.0.0.0:5556
oauth2:
  grantTypes: [authorization_code, urn:ietf:params:oauth:grant-type:device_code]
staticClients:
  - id: incus
    name: Incus
    public: true
    redirectURIs: [http://127.0.0.1/callback, /device/callback]
connectors:
  - type: mockCallback
    id: fixture
    name: Fixture
YAML
container=$(docker run -d -v /var/dex \
  --mount "type=bind,source=$config_dir/config.yaml,target=/etc/dex/fixture.yaml,readonly" \
  "$image" dex serve /etc/dex/fixture.yaml)
fetch() {
  docker exec "$container" wget -qO- "http://127.0.0.1:5556/$1"
}
check() {
  for _ in 1 2 3 4 5 6 7 8; do
    if discovery=$(fetch ".well-known/openid-configuration" 2>/dev/null); then
      printf '%s\n' "$discovery" |
        jq -e '(.device_authorization_endpoint | type == "string") and (.authorization_endpoint | type == "string")' >/dev/null || return 1
      docker exec "$container" test -s /var/dex/dex.db
      return
    fi
    sleep 1
  done
  return 1
}
key_ids() {
  response=$(fetch "keys") || return 1
  printf '%s\n' "$response" | jq -ce '[.keys[].kid] | sort | select(length > 0)'
}
check || { docker logs "$container"; exit 1; }
before=$(key_ids)
docker restart "$container" >/dev/null
check || { docker logs "$container"; exit 1; }
test "$(key_ids)" = "$before"
printf '%s\n' 'Dex discovery and SQLite signing-key persistence passed'
