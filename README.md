# incus-ops

incus-ops keeps a native [Incus](https://linuxcontainers.org/incus/) project in sync with Git. It pulls a configured Git ref, validates the snapshot, and uses the Incus API to reconcile OCI application containers, system containers, VMs, and their declared infrastructure. It can correct drift in managed fields even when Git has not changed. It does not require Kubernetes, Docker Compose, or an external database.

## Start here

Install the `incus-ops` operator CLI for Linux or macOS (amd64 or arm64) from the signed CLI OCI index in GHCR. [GitHub Releases](https://github.com/sphr2k/incus-ops/releases) lists versions and changelogs. The signed OCI release record in `ghcr.io/sphr2k/incus-ops-release` ties the source commit to the CLI and management indices. New GitHub releases have no attached binary or JSON assets. [Release verification](docs/architecture/OPERATIONS.md#product-releases) explains what to check before you install or pin a digest. Use `incus-ops --build-info` to identify a binary's version and source revision.

To try the CLI from a checkout, install [mise](https://mise.jdx.dev/) and run this from the repository root:

```sh
cd projects/incus-ops
mise trust
mise install go gotestsum golangci-lint
mise run build
bin/incus-ops validate --project demo ./examples/platform-config
bin/incus-ops render --project demo ./examples/platform-config
```

The commands in this README use the CLI introduced in v0.20.0. This quick start validates and renders a synthetic [platform configuration](docs/architecture/PLATFORM-CONFIGURATION.md) example. Neither command needs an Incus server, a registry login, or provider credentials. Use the same `validate` command with `--git-url` and `--ref` to check a remote Git snapshot.

## Deploy and operate

1. **Prepare the host.** The reference deployment target is Incus 7.7 on Debian 13 with Kairos. See the [Kairos install media](projects/kairos/README.md) and the [tested compatibility matrix](docs/architecture/OPERATIONS.md#beobachtete-kompatibilität). IncusOS is tested separately; results apply to the versions, storage drivers and features listed there.
2. **Define desired state in Git.** Keep real manifests in a private repository and credentials in protected files or an external provider, not in Git. Versioned YAML describes native resources such as `Project`, `Network`, `StoragePool`, `StorageVolume` and `Instance`. `IncusOps` selects the two management instances. Workloads use `Instance.spec.configurationRefs` to attach reusable `Configuration` resources for environment variables and files. [Configuration and material delivery](docs/architecture/CONFIGURATION-DELIVERY.md#1-canonical-model) explains the current configuration API; the [manifest reference](docs/architecture/MANIFESTS.md) also contains older examples, so validate against the release you intend to run.
3. **Review and apply bootstrap.** Start with a trusted Incus HTTPS endpoint. On a fresh Kairos host, `plan api-access` and `apply api-access` can set up that access. Run `incus-ops plan bootstrap` against the pinned server and Git source, then give `incus-ops apply bootstrap` the reviewed revision and plan digest. Apply starts the management roles and hands writes over to one active reconciler. See the [bootstrap prerequisites](docs/architecture/OPERATIONS.md#zielvertrag-für-lokalen-bootstrap-und-übergabe) and use `incus-ops plan bootstrap --help` and `incus-ops apply bootstrap --help` for release-specific flags.
4. **Inspect before changing things.** `status`, `get`, `describe` and `diff` read the [deployment status](docs/architecture/OPERATIONS.md#read-only-deployment-status); `observe` reads native Incus inventory and events. Use `plan lifecycle` to preview lifecycle defaults when changing manifest versions. For an interrupted rollout, see the [management recovery runbook](docs/runbooks/management-recovery.md).

Persistent data lives in native Incus storage. Root replacement, restarts and pruning are governed by the declared [lifecycle and ownership rules](docs/architecture/RECONCILIATION.md); removing a declaration is not a request to delete persistent data. Single-member reconciliation on a clustered server is an [explicit, restricted mode](docs/architecture/OPERATIONS.md#single-member-reconciliation-on-a-cluster). The [multi-member design](docs/architecture/CLUSTER-DEPLOYMENT.md) is not a blanket claim of released cluster support, and incus-ops does not provide automatic failover or workload relocation.

## Runtime roles

| Role | Responsibility |
| --- | --- |
| `reconcile` | Accepts Git snapshots, observes live Incus state and applies managed changes. Keeps a local journal for ownership and operation recovery. |
| `broker` | Enforces workload grants and serves authorized material through binding-specific Unix sockets. It is not an Incus writer. |
| `init` | Delivers authorized configuration to a workload and executes the original application; the OCI image need not be rebuilt to add this support. |

The Linux management OCI image contains `incus-ops-runtime` for the first two roles and `incus-ops-init` for workloads. The operator CLI is distributed separately. Workloads do not need provider credentials to consume material from the broker. The exact management transport and provider ownership depend on the deployment contract: [ADR-032](docs/adr/032-central-material-delivery.md) describes the coordinated move to centralized resolution and member-local brokers, not an automatic migration on upgrade.

## Optional projects and examples

Some integration guides include commands or manifests from earlier releases. Use the CLI help and validate the manifests against your chosen version before deploying them.

- [Monitoring](projects/incus-ops/examples/monitoring/README.md): VictoriaMetrics and Grafana, with Incus and runtime metrics.
- [Dex](projects/dex/README.md): an optional OIDC provider workload with patches for native Incus login.
- [OpenTofu provider](projects/incus-ops/cmd/terraform-provider-incusops/README.md): an alternative bootstrap frontend using the same bootstrap code as the CLI.
- [Kairos host images](projects/kairos/README.md) and [Wireproxy images](projects/wireproxy/): separately built host and ingress components.
- [CI runner image](projects/ci-runner/README.md): GitHub Actions runner with Incus tooling.

## Contributing

The Go module is in [`projects/incus-ops`](projects/incus-ops/). Run `mise run check` there for race-enabled tests and lint. See the [contributor delivery workflow](AGENTS.md#delivery-workflow), [architecture decisions](docs/adr/README.md), and [GitHub Issues](https://github.com/sphr2k/incus-ops/issues).

Licensed under [Apache-2.0](LICENSE). See the [third-party notices](docs/third-party-notices.md) included with the release artifacts.
