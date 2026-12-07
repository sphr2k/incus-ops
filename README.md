# incus-ops

Pull-based GitOps and runtime secret injection for IncusOS / Incus. **Under development.**

The deployment target is Incus 7.7 on Debian 13 with Kairos. IncusOS has a separate compatibility and acceptance path.

One Go codebase supports three roles: `reconcile` (COSI), `broker` (Doppler, isolated Unix sockets), `init` (startup injection and exec). Native Incus resource types with versioned Kubernetes-style YAML envelopes; no Kubernetes, Compose dependency, host modifications, or external database.

- [Architecture](docs/architecture/ARCHITECTURE.md)
- [Manifest API](docs/architecture/MANIFESTS.md)
- [Reconciliation](docs/architecture/RECONCILIATION.md)
- [Secrets](docs/architecture/SECRETS.md)
- [Operations and verification](docs/architecture/OPERATIONS.md)
- [Tested platform compatibility](docs/architecture/OPERATIONS.md#beobachtete-kompatibilit%C3%A4t)
- [Sources and evidence](docs/architecture/SOURCES.md)
- [Decision records](docs/adr/README.md)
- [Agent workflow](AGENTS.md)
- [Contributor delivery workflow](AGENTS.md#delivery-workflow)
- [GitHub Issues](https://github.com/sphr2k/incus-ops/issues)

VictoriaMetrics/Grafana, native human OIDC and private MCP portal integration are separate optional workloads/integrations, not required for core runtime. OIDC and MCP are deferred. Real deployment manifests, credentials and network details are private.

incus-ops is licensed under [Apache-2.0](LICENSE). The release image carries [third-party license notices and source references](docs/third-party-notices.md).

## Projects

| Project | Source | GitHub Actions |
| --- | --- | --- |
| Incus Ops | [Go module, examples and acceptance fixtures](projects/incus-ops/) | Incus Ops, Image import KVM |
| Dex | [OIDC workload](projects/dex/README.md) | Dex OCI |
| CI Runner | [GitHub Actions runner with Incus tooling](projects/ci-runner/README.md) | CI runner image |
| Kairos | [Incus installation medium](projects/kairos/README.md) | Kairos install media |

## Local tooling

Install [mise](https://mise.jdx.dev/), then run `mise trust` and `mise install` in `projects/incus-ops`. Run the Go commands below from that directory. `mise.lock` covers Linux and macOS (amd64/arm64).

## Read-only observer

`reconcile observe` starts the COSI observer and streams coverage changes as JSON. Use a project-restricted client certificate and the independently verified server certificate.

```sh
mise exec -- go run ./cmd/incus-ops reconcile observe \
  -endpoint https://INCUS_HOST:8443 -project PROJECT -pool POOL \
  -server-cert server.crt -client-cert client.crt -client-key client.key
```

## Executables

`incus-ops` is the Linux and macOS operator CLI. The Linux management OCI image contains `incus-ops-runtime` for reconcile, broker and management workers, plus `incus-ops-init` for workload launches. All executables expose `--version` and JSON `--build-info`.

```sh
mise exec -- ./scripts/build v0.0.0-local bin/incus-ops
bin/incus-ops --version
bin/incus-ops reconcile --help
mise exec -- ./scripts/build v0.0.0-local bin/incus-ops-runtime incus-ops-runtime
mise exec -- ./scripts/build v0.0.0-local bin/incus-ops-init incus-ops-init
bin/incus-ops-runtime broker --help
bin/incus-ops-init --help
```

## CI

GitHub Actions builds and verifies the CLI and management OCI image through [shared CI](https://github.com/sphr2k/ci). Published releases include a verified `release.json` asset with both OCI digests, platform digests, and native CLI archive checksums. See [release operations](docs/architecture/OPERATIONS.md#product-releases).
