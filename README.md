# incus-ops

Pull-based GitOps and runtime secret injection for IncusOS / Incus. **Design stage; no implementation or supported release yet.**

One Go binary, three roles: `reconcile` (COSI), `broker` (Doppler, isolated Unix sockets), `init` (startup injection and exec). Native Incus resource types with versioned Kubernetes-style YAML envelopes; no Kubernetes, Compose dependency, host modifications, or external database.

- [Architecture](docs/architecture/ARCHITECTURE.md)
- [Manifest API](docs/architecture/MANIFESTS.md)
- [Reconciliation](docs/architecture/RECONCILIATION.md)
- [Secrets](docs/architecture/SECRETS.md)
- [Operations and verification](docs/architecture/OPERATIONS.md)
- [Sources and evidence](docs/architecture/SOURCES.md)
- [Decision records](docs/adr/README.md)
- [Agent workflow](AGENTS.md)
- [GitHub Issues](https://github.com/sphr2k/incus-ops/issues)

VictoriaMetrics/Grafana, native human OIDC and private MCP portal integration are separate optional workloads/integrations, not required for core runtime. OIDC and MCP are deferred. Real deployment manifests, credentials and network details are private.

The source repository is public. License selection remains pending; public visibility alone is not an open-source license.
