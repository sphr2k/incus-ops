#!/usr/bin/env bash
set -euo pipefail

fixture=$(mktemp -d)
network="incus-ops-ingress-${fixture##*.}"
gateway="envoyproxy/gateway@sha256:c2243d43518bed91d3ed8c2db849a4b7a14ac9b96eb019f2ab104bb1ca8572b1"
envoy="envoyproxy/envoy@sha256:09ca6f2140a61ad8df11779a4a30d52b48433d444466328494f9188c9c35eded"
python="python@sha256:9ef1a599f863231c3d91e941389bfdc4a2d6070557243d54df1a4e57015b960e"

cleanup() {
  local result=$?
  if (( result != 0 )); then
    docker logs --tail 120 "$network-gateway" 2>/dev/null || true
    docker logs --tail 80 "$network-origin" 2>/dev/null || true
  fi
  docker rm -f "$network-gateway" "$network-origin" "$network-binary" >/dev/null 2>&1 || true
  docker network rm "$network" >/dev/null 2>&1 || true
  docker volume rm "$network-certs" >/dev/null 2>&1 || true
  rm -rf "$fixture"
}
trap cleanup EXIT

# All keys and tokens are created for this disposable network.
chmod 777 "$fixture"
mkdir "$fixture/resources" "$fixture/certs"
cp .ci/ingress/{standalone.yaml,traffic.py} "$fixture/"
INCUS_OPS_INGRESS_FIXTURE_DIR="$fixture/resources" go test ./internal/manifest -run '^TestIngressStandaloneFixture$' -count=1
openssl req -x509 -nodes -newkey rsa:2048 -days 1 -subj '/CN=Ingress fixture CA' \
  -addext 'subjectKeyIdentifier=hash' -addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign,cRLSign' \
  -keyout "$fixture/ca.key" -out "$fixture/ca.pem" 2>/dev/null
for subject in server client; do
  openssl req -new -nodes -newkey rsa:2048 -subj "/CN=$subject" \
    -keyout "$fixture/$subject.key" -out "$fixture/$subject.csr" 2>/dev/null
  printf '%s\n' 'subjectAltName=DNS:*.example.test' 'basicConstraints=critical,CA:FALSE' \
    'authorityKeyIdentifier=keyid:always' 'subjectKeyIdentifier=hash' > "$fixture/$subject.ext"
  openssl x509 -req -in "$fixture/$subject.csr" -CA "$fixture/ca.pem" -CAkey "$fixture/ca.key" \
    -CAcreateserial -days 1 -extfile "$fixture/$subject.ext" -out "$fixture/$subject.pem" 2>/dev/null
done
# The container runs unprivileged. These are synthetic, short-lived test keys.
chmod a+r "$fixture/server.key" "$fixture/client.key"
python3 .ci/ingress/traffic.py prepare "$fixture"

docker network create "$network" >/dev/null
docker run -d --name "$network-origin" --network "$network" \
  --network-alias origin --network-alias login.example.test -v "$fixture:/fixture:ro" \
  "$python" python /fixture/traffic.py origin /fixture >/dev/null
# Keep container-owned certificate subdirectories on a disposable volume.
docker volume create "$network-certs" >/dev/null
docker run --rm -v "$network-certs:/certs" "$python" chmod 777 /certs
docker run --rm -v "$fixture:/fixture" -v "$network-certs:/fixture/certs" "$gateway" certgen --local --config-home /fixture
docker create --name "$network-binary" "$envoy" >/dev/null
mkdir -p "$fixture/envoy-versions/1.40.2/bin"
docker cp "$network-binary:/usr/local/bin/envoy" "$fixture/envoy-versions/1.40.2/bin/envoy"
docker run -d --name "$network-gateway" --network "$network" --network-alias edge \
  -v "$fixture:/fixture" -v "$network-certs:/fixture/certs" -v "$fixture/ca.pem:/etc/ssl/certs/ca-certificates.crt:ro" \
  "$gateway" server --config-path /fixture/standalone.yaml >/dev/null
docker run --rm --network "$network" -v "$fixture:/fixture:ro" "$python" \
  python /fixture/traffic.py probe /fixture
