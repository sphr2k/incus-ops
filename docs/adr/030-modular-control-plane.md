# ADR-030 — Modular control plane and explicit reconciliation ownership

> [ADR-032](032-central-material-delivery.md) updates provider and material ownership and the reconciler-to-broker transport. ADR-031 defines cluster role cardinality and placement.

Status: Accepted design direction (2026-12-08); implementation staged under epic #306. This is a target architecture, not a claim of implemented behavior or approval to migrate production ingress. Extends ADR-002, ADR-004, ADR-005, ADR-006, ADR-008–011, ADR-020 and ADR-025. Supersedes the proposed separate manifest/secret projection controllers in ADR-029; ADR-029 is the selected ingress design direction, subject to #282 evaluation; the two custom Caddy ingress proposals (PR #220/#225, #219) are retired. This does not authorize production adoption.

## Context

Incus-Ops integrates native Incus resources, OCI and disk image lifecycle, GitOps, workload credentials, DNS, discovery, retained state, management handoff and external bootstrap. Planned certificates and native Gateway API bundles add independent renewal and activation lifecycles. The existing engine already has a verified snapshot, observer, native QController, broker policy, DNS, health and scrape discovery; broker projections, startup secret files and refresh-triggered restart already exist. Avoid accumulating independent controllers for each output format, duplicated native writers, or a parallel secret/authorization system. CLI and OpenTofu must share semantics without importing a running COSI runtime.

## Decision

Keep one Go codebase/module, version and release pipeline; two permanent management OCI instances; the existing reconcile, broker and bounded init roles. Temporary operation workers and external CLI/OpenTofu clients are not permanent management roles. Envoy Gateway, Dex and monitoring are ordinary managed workloads. COSI is an embedded orchestration engine, not a public resource API, workflow DSL, durable database or secret store.

A controller exists where an independently changing desired/observed state, exclusive output ownership, failure/retry boundary or external side-effect lifecycle warrants one. Manifest kinds, Go packages, COSI controllers and OS processes are different axes. Pure transformations, format conversion and provider calls are functions/services/adapters, not automatically controllers. Prefer a modular monolith; introduce a process boundary only for a demonstrated trust, availability or fault-isolation need.

### Runtime roles and dependencies

| Role | Authority and responsibility | Exclusions |
| --- | --- | --- |
| External CLI / OpenTofu | Validate, plan, status; explicit bootstrap/recovery and management handoff authorization. OpenTofu is the only writer of projects, pools, networks, ACLs, profiles and cluster configuration ([ADR-006 amendment](006-ownership.md#amendment-2026-12-12-infrastructure-ownership-boundary)) | No writes to workload resources, no COSI requirement, no secret values in plan/state |
| Reconcile | Accepted desired state, scheduling, dependency and operation ownership, workload and external resource lifecycle; read-only verification of referenced infrastructure | No provider bootstrap token ownership, no application request routing, no secret-bearing public status |
| Broker | Provider credentials, authorized sensitive-material resolution and certificate export, grants enforcement, cache and refresh, scoped management credential channels | No Git polling, native workload mutation, certificate issuance or gateway config ownership |
| Init | Verify launch contract, fetch only bound outputs, private env/file materialization, exec | No permanent supervisor, COSI, Incus API, provider SDK or arbitrary secret access |
| Bounded workers | Execute explicitly fenced image/import/handoff or other approved operation | No independent desired state or second permanent controller |
| Managed consumers | Apply their own configuration and report effective behavior | No management-role privilege by default |

Reconciler and broker remain independently restartable. Broker can serve its current authorized policy while reconcile is unavailable subject to existing policy; this is not immediate revocation on an unseen Git change. No new permanent sidecar for routine configuration delivery. Do not equate logical controller separation with security isolation: the trusted reconciler is a broad Incus management principal. Existing handoff and runtime role identity rules remain binding.

### Layering and dependency direction

- Declarative API: native manifest schema, strict decoding, defaults, references and shared validation; no network writes.
- Domain core: deterministic graph compilation, effective desired configuration, plan/diff, ownership, authorization decisions and domain operations. Pure decisions separate from side-effect execution. Reuse in CLI, OpenTofu and runtime; do not broaden #266 beyond its authorized management subset.
- Runtime orchestration: composition root registers COSI controllers, maps input events to keys, gates mutations, coordinates retries and durable recovery. Thin controllers call narrow domain interfaces; no direct controller-to-controller imperative orchestration.
- Domain services and adapters: native Incus operations, DNS records, CertMagic, credential channels, file/bundle activation and discovery. Keep I/O behind consumer-owned interfaces and test seams; provider code does not become a second reconciler.
- Status/telemetry: read-only aggregation of accepted intent, current observations and action evidence. No competing authority.

Packages may remain in their current locations while boundaries are established. The existing manifest, ownership, reconcile, management, policy, journal, engine, observer, broker, initwrap and adapter packages are starting points, not a prescribed rename. Keep the executable dependency boundaries from ADR-002: init remains minimal; CLI need not link certificate/gateway runtime providers; runtime may import domain core, not CLI or Tofu presentation code. Do not create a generic plugin framework or a second model of native Incus objects.

### Logical controller ownership

| Controller / boundary | Inputs | Exclusive output / side effect |
| --- | --- | --- |
| GitSnapshotController | Git source, candidate validation, handoff disposition | accepted snapshot and source freshness; sole activation authority including exact authorized successor path |
| IncusObserverController | official Incus REST, lifecycle events, bounded refresh | typed native observations and coverage; read-only |
| ManagementLifecycle | validated candidate, current management identity, persisted handoff plan | special management-role handoff and recovery; fenced against ordinary writes |
| ResourceReconciler | accepted native graph, observations, coverage, dependencies, broker ACK | owned native resource operations and action status; typed domain handlers |
| BrokerPolicyController | accepted bindings, identity/management grant intent | complete non-secret policy publication, matching ACK/status; broker alone enforces |
| ConfigurationController | effective per-Instance Configuration projections, accepted revision, material readiness/generation, authorization | exclusive configuration intent/status and coalesced restart intent; authorized materializer publishes target scope. **Not a registered controller:** the responsibility is logical. Activation is decided in the native resource path; a separate intent/status resource pair had no consumer and was removed (#433). Changed-scope activation and evidence-based status are tracked in #434 and #436 |
| DNSController | accepted DNS intent, scoped credential and observation | owned published DNS records and status, never ACME challenge records |
| CertificateController | accepted explicit certificate intent, scoped management credential, time/storage observation | private certificate material lifecycle and metadata-only status |
| ScrapeDiscoveryController | accepted targets, fresh observed network state and coverage | desired discovery data; use common delivery primitives where appropriate without transferring discovery semantics |
| HealthController / StatusPublisher | current observations and action/activation evidence | health and sanitized status; no lifecycle mutation |

This table specifies ownership, not a requirement for each row to become a distinct COSI registration. The current native QController remains a valid dispatch point for independent native resource handlers. Existing internal staging, binding and restart primitives can be reused; the new public API has no legacy paths. Native lifecycle owns mounts and power operations. Keep one owner of each mount, path, native field and external effect; no overlapping writers between configuration delivery, native resource lifecycle and scrape discovery. Reject overlaps before activation or explicitly transfer ownership through a reviewed migration.

#### Implemented ownership versus this target

Verified against source on 2026-12-10 for [#401](https://github.com/sphr2k/incus-ops/issues/401). The runtime registers the source, observer, health, broker policy, DNS, certificate and scrape-discovery controllers and one native QController. The status publisher runs beside them. The table above stays the target; these rows differ today:

| Responsibility | Implemented | Gap and owner |
| --- | --- | --- |
| ConfigurationController | No registered controller and no intent or status resource. The native queue stages configuration and decides activation. | Activation by changed scope [#434](https://github.com/sphr2k/incus-ops/issues/434), static-file activation [#435](https://github.com/sphr2k/incus-ops/issues/435), evidence-based status [#436](https://github.com/sphr2k/incus-ops/issues/436), single compilation path [#437](https://github.com/sphr2k/incus-ops/issues/437) |
| Material authority (ADR-032 replaces the provider ownership stated here) | The reconciler holds every provider credential, resolves workload material, DNS tokens and registry credentials and pushes workload material to one push-only broker over the existing control connection. Member-scoped publication for clusters exists but has no production caller. | Cluster dispatch [#440](https://github.com/sphr2k/incus-ops/issues/440) |
| HealthController / StatusPublisher | Publishes native and management evidence. Certificate, Configuration and SecretProvider entries report acceptance, not lifecycle. | [#441](https://github.com/sphr2k/incus-ops/issues/441) |

Git admission remains coupled with management coordination in the source controller, and the native queue dispatches native resources, bindings, retained or pruned resources and file collection. The target must evolve these paths rather than introduce duplicates.

### COSI and durable state

Use typed, bounded DTOs with exclusive output ownership and stable project-scoped identity. Desired state originates in the accepted immutable Git snapshot; observed state is authoritative only when read back from its owner (Incus REST, broker ACK, provider state, storage or consumer application). COSI is reconstructable scheduling/dependency state; existing journal owns durable side effects, approvals, high-water marks and recovery. No new database or public COSI endpoint. Never store secret values, private keys or secret-derived unkeyed digests in public DTOs/status/journal. Use opaque material version identifiers and sanitized reason codes.

Controllers consume revision-scoped inputs; distinguish fetched, accepted, projected, applied and converged. Include incarnation identity, desired revision, material generation and observation freshness where applicable. A new certificate or secret version may advance independently of Git. Map dependency events to affected resource keys; use QControllers for independent per-key work, bounded queue/concurrency, cancellation and backoff. Long ACME/import work must not hold global snapshot locks or exhaust native reconciliation capacity. Serialize conflicting writes with per-key ownership/operation admission; do not assume queue isolation alone prevents races. Before each side effect verify accepted revision, authorization, coverage and current operation identity. Reobserve interrupted or superseded operations; journal intents before non-idempotent effects. Do not prune on incomplete coverage or failed source. Independent resources progress unless a deliberate global management/security fence applies.

Management handoff must preserve the exact predecessor/successor revision and existing journal identity. Separate candidate admission from durable execution without circular dependencies: validate candidate and authorize handoff, fence ordinary writers, stage and execute handoff via existing coordinator/worker, verify successor and activate only the exact authorized revision, resume normal polling. Keep invalid candidates inactive and retain the established recovery contract; no source controller silently accepting unapproved management changes.

### Configuration delivery and certificate lifecycle

[Configuration and material delivery](../architecture/CONFIGURATION-DELIVERY.md) is the normative clean-break API contract. Instance.spec.configurationRefs is the sole authored application configuration path. Configuration is consumer-independent, with env and files maps; direct value/valueFrom, gitPath (file or directory), secretRef (provider/key), certificateRef, structured YAML/JSON and tree composition. No global root, separate File/Secret/SecretBinding resource, separate source aliases, Instance.files/secretEnv/secretRefresh or compatibility decoding. Env always restarts; each file/tree defaults to Restart, with explicit Live opt-in. The ConfigurationController plans and observes per Instance incarnation; the ResourceReconciler alone performs native mounts and power/restart, coalescing changes. Init or bounded materializer publishes authorized material; no new permanent process. Live publication does not by itself prove application reload.

Broker is the single sensitive-material delivery authority: external provider resolution, private refresh comparison (provider default 15 minutes, batched reads) and explicitly authorized certificate chain/key export. It does not own application configuration, certificate issuance, mounts or power. Scope exact consumer, provider/key, purpose and destination; independent operator policy and protected management credentials prevent direct references from widening grants. All metadata-only COSI and journal rules continue to apply. No separate SecretProjectionController, ManifestProjectionController, gateway controller or consumer-specific projection format. Native foreign manifests and their reference semantics are owned by the consumer, not Incus-Ops. Gateway-specific security and live observation proof remains #282.

CertMagic is an independent CertificateController within reconcile: DNS-01 only, explicitly authorized wildcard SANs (apex only if explicit), no HTTP-01, TLS-ALPN-01, listener, on-demand issuance or TLS termination. Broker-scoped ACME authorization, retained private account/key storage, per-key renewal and sanitized status/material generation. CertMagic generates the TLS private key and CSR in the CertificateController; the broker is a delivery authority, not a KMS or CSR signer. No issuance based on observed hosts. Keep ACME TXT challenge ownership separate from DNS publication. Only explicitly exported certificate chain/key enter broker delivery; never the ACME account key or entire CertMagic storage. Renewal during stale Git/coverage obeys existing fences until an explicit maintenance policy is approved. Expiry or provider failure is observable; no silent issuance fallback.

### Failure and migration rules

Reuse proven internal primitives, not legacy API paths. No backwards compatibility for the replaced manifest and runtime contracts. Coordinate an explicit cutover of manifests, fixtures, broker policy/wire and durable state; preserve native ownership, retained data, role identity and revocation/high-water safety. No automatic startup migration, compatibility decoder or parallel writer. An explicit approval and checkpoint/recovery plan are required for incompatible production cutover. Restart is the default for files; block unsupported Live rather than silently changing the requested mode. Fail closed on missing policy/secret or unsupported security behavior; last-known-good retention is valid only if still authorized and usable. A rollback must never restore revoked access. Secret bytes already delivered cannot be recalled; enforce revocation through the applicable consumer fence or shutdown policy. Consumer readback must distinguish staged bytes from effective configuration; a running process or successful file write is not convergence.

## Alternatives and consequences

- Service per domain: better isolation in principle but unnecessary deployment, IPC and failure complexity absent evidence; rejected by default.
- Controller per resource or projection format: splits a shared activation transaction across writers; rejected.
- Single imperative apply loop: simple initially but poor scheduling/failure separation; retain COSI.
- Big-bang package reorganization: churn and regression risk; evolve internal boundaries under protected CI, then make the explicitly coordinated breaking API cutover without a compatibility layer.

Independent work packages are tracked under #306, with #307 (management handoff), #308 (domain/native reconciliation), #309 (configuration delivery), #310 (certificate lifecycle) and #282 (gateway evaluation). Existing #266/#250/#153/#264 remain authoritative for their respective scope. ADR-029 must use this model; adoption is gated by #282. Retired ADR-028 proposals are historical coverage references only. Implementation and actual deployment acceptance are not implied by this ADR.
