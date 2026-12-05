# incus-ops

Pull-based GitOps and runtime secret injection for IncusOS / Incus. **Under development.**

The deployment target is Incus 7.7 on Debian 13 with Kairos. IncusOS has a separate compatibility and acceptance path.

One Go binary, three roles: `reconcile` (COSI), `broker` (Doppler, isolated Unix sockets), `init` (startup injection and exec). Native Incus resource types with versioned Kubernetes-style YAML envelopes; no Kubernetes, Compose dependency, host modifications, or external database.

- [Architecture](docs/architecture/ARCHITECTURE.md)
- [Manifest API](docs/architecture/MANIFESTS.md)
- [Reconciliation](docs/architecture/RECONCILIATION.md)
- [Secrets](docs/architecture/SECRETS.md)
- [Operations and verification](docs/architecture/OPERATIONS.md)
- [Tested platform compatibility](docs/architecture/OPERATIONS.md#beobachtete-kompatibilit%C3%A4t)
- [Sources and evidence](docs/architecture/SOURCES.md)
- [Decision records](docs/adr/README.md)
- [Agent workflow](AGENTS.md)
- [GitHub Issues](https://github.com/sphr2k/incus-ops/issues)

VictoriaMetrics/Grafana, native human OIDC and private MCP portal integration are separate optional workloads/integrations, not required for core runtime. OIDC and MCP are deferred. Real deployment manifests, credentials and network details are private.

incus-ops is licensed under [Apache-2.0](LICENSE). The release image carries [third-party license notices and source references](docs/third-party-notices.md).

## Local tooling and admin client

Install [mise](https://mise.jdx.dev/), then run `mise trust` and `mise install` in this checkout. The Go, native Incus and Doppler clients are version-pinned; `mise.lock` covers Linux and macOS (amd64/arm64).

The admin helper uses the native client, not the incus-ops runtime binary. Authenticate to Doppler and configure the project/config locally once:

```sh
mise exec -- doppler login
mise exec -- doppler setup --project YOUR_ADMIN_PROJECT --config YOUR_CONFIG
mise run incus remote list
mise run incus remote add home https://INCUS_HOST:8443
mise run incus list home:
```

Verify the server fingerprint when adding a remote. The helper fetches only `INCUS_ADMIN_CRT` and `INCUS_ADMIN_KEY` at each invocation, verifies the certificate and matching private key using OpenSSL, and invokes the native client with unchanged arguments and exit status. It requires OpenSSL on PATH. The separate configuration directory defaults to `$XDG_CONFIG_HOME/incus-ops/admin` (or `~/.config/incus-ops/admin`); override with the absolute path in `INCUS_ADMIN_CONF`. Remote configuration and trusted server certificates persist there. The refreshed PEM files also remain there with owner-only permissions (0600, directory 0700); this is not a memory-only credential helper. Use a dedicated directory, not the standard Incus config. A failed fetch or invalid pair blocks the invocation; do not use the raw client as a fallback to cached credentials. The admin credential must never be readable by the runtime broker. Actual project names, credentials and endpoints are local settings, not repository configuration.

For fully direct argument forwarding, including arguments that mise itself might interpret, use `mise exec -- ./scripts/incus-admin ...`. The unwrapped client remains available through `mise exec -- incus ...` without fetching credentials.

Test the wrapper without real credentials using `mise run test:incus-admin`.

## Read-only observer

`reconcile observe` starts the COSI observer and streams coverage changes as JSON. Use a project-restricted client certificate and the independently verified server certificate.

```sh
mise exec -- go run ./cmd/incus-ops reconcile observe \
  -endpoint https://INCUS_HOST:8443 -project PROJECT -pool POOL \
  -server-cert server.crt -client-cert client.crt -client-key client.key
```

## Versioned binary

Build the three roles into one binary using the pinned Go toolchain.

```sh
mise exec -- ./scripts/build v0.0.0-local bin/incus-ops
bin/incus-ops --version
bin/incus-ops reconcile --help
bin/incus-ops broker --help
bin/incus-ops init --help
```

## CI

GitHub Actions uses the [shared Go OCI workflow](https://github.com/sphr2k/ci) via the Copier-generated caller. Run `mise run check` for the template's local Go checks. The OCI binary reports its full source commit with `--version`. To update the template or workflow, follow the shared repo's existing-project adoption instructions and review the new commit pin in `.copier-answers.yml` and the caller.
