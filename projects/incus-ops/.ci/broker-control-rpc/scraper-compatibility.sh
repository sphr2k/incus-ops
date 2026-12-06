set -euo pipefail

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
base=https://github.com
prom=prometheus-3.5.0.linux-amd64.tar.gz
vm=victoria-metrics-linux-amd64-v1.157.0.tar.gz
curl -fsSL --retry 3 "$base/prometheus/prometheus/releases/download/v3.5.0/$prom" -o "$work/$prom"
curl -fsSL --retry 3 "$base/VictoriaMetrics/VictoriaMetrics/releases/download/v1.157.0/$vm" -o "$work/$vm"
(
  cd "$work"
  sha256sum --check <<SUMS
e811827af26d822afb09a4f28314f61b618b12cff5369835a67f674d8b46f39a  $prom
7b31192da6cf805b8b9244a904b022948e8022a067a822c30cb9f94600d0c387  $vm
SUMS
  tar -xzf "$prom" prometheus-3.5.0.linux-amd64/prometheus
  tar -xzf "$vm" victoria-metrics-prod
)
INCUS_TEST_PROMETHEUS="$work/prometheus-3.5.0.linux-amd64/prometheus" \
INCUS_TEST_VICTORIAMETRICS="$work/victoria-metrics-prod" \
  go test -count=1 -run '^TestPinnedScraperFileDiscovery$' -v ./internal/scrapediscovery
