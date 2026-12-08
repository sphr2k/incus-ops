# ADR-030 — Modular control plane and explicit reconciliation ownership

Status: Accepted design direction (2026-12-08); implementation staged under epic #306. This is a target architecture, not a claim of implemented behavior or approval to migrate production ingress. Extends ADR-002, ADR-004, ADR-005, ADR-006, ADR-008–011, ADR-020 and ADR-025. Supersedes the proposed separate manifest/secret projection controllers in ADR-029; no decision between ingress alternatives is implied.

## Context

Incus-Ops integrates native Incus resources, OCI and disk image lifecycle, GitOps, workload credentials, DNS, discovery, retained state, management handoff and external bootstrap. Planned certificates and native Gateway API bundles add independent renewal and activation lifecycles. The existing engine already has a verified snapshot, observer, native QController, broker policy, DNS, health and scrape discovery; broker projections, startup secret files and refresh-triggered restart already exist. Avoid accumulating independent controllers for each output format, duplicated native writers, or a parallel secret/authorization system. CLI and OpenTofu must share semantics without importing a running COSI runtime.

## Decision

Keep one Go codebase/module, version and release pipeline; two permanent management OCI instances; the existing reconcile, broker and bounded init roles. Temporary operation workers and external CLI/OpenTofu clients are not permanent management roles. Envoy Gateway, Dex and monitoring are ordinary managed workloads. COSI is an embedded orchestration engine, not a public resource API, workflow DSL, durable database or secret store.

A controller exists where an independently changing desired/observed state, exclusive output ownership, failure/retry boundary or external side-effect lifecycle warrants one. Manifest kinds, Go packages, COSI controllers and OS processes are different axes. Pure transformations, format conversion and provider calls are functions/services/adapters, not automatically controllers. Prefer a modular monolith; introduce a process boundary only for a demonstrated trust, availability or fault-isolation need.

### Runtime roles and dependencies

| Role | Authority and responsibility | Exclusions |
| --- | --- | --- |
| External CLI / OpenTofu | Validate, plan, status; explicit bootstrap/recovery and management handoff authorization | No autonomous competing writer, no COSI requirement, no secret values in plan/state |
| Reconcile | Accepted desired state, scheduling, dependency and operation ownership, native and external resource lifecycle | No provider bootstrap token ownership, no application request routing, no secret-bearing public status |
| Broker | Provider credentials, authorized resolution, grants enforcement, cache and refresh, scoped management credential channels | No Git polling, native workload mutation, certificate issuance or gateway config ownership |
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
| ConfigurationDelivery | explicit target delivery intent, accepted revision, material readiness/generation, authorization | publication and activation of independently updated target configuration scope; one writer per scope |
| DNSController | accepted DNS intent, scoped credential and observation | owned published DNS records and status, never ACME challenge records |
| CertificateController | accepted explicit certificate intent, scoped management credential, time/storage observation | private certificate material lifecycle and metadata-only status |
| ScrapeDiscoveryController | accepted targets, fresh observed network state and coverage | desired discovery data; use common delivery primitives where appropriate without transferring discovery semantics |
| HealthController / StatusPublisher | current observations and action/activation evidence | health and sanitized status; no lifecycle mutation |

This table specifies ownership, not a requirement for each row to become a distinct COSI registration. The current native QController remains a valid dispatch point for independent native resource handlers. Existing static file staging, binding and restart orchestration can stay with native lifecycle when coupled to launch/rebuild. Keep one owner of each mount, path, native field and external effect; no overlapping writers between configuration delivery, native resource lifecycle and scrape discovery. Reject overlaps before activation or explicitly transfer ownership through a reviewed migration.

Current source inspection: engine/runtime.go registers source, observer, health, broker policy, DNS, scrape discovery and native QController; engine/source.go couples Git admission with management coordination; engine/queue.go dispatches native resources, bindings, retained/pruned resources and file GC. Existing broker/projection.go, policy/projection.go, initwrap/files.go, engine/files.go and engine/secret_refresh.go supply the foundation. The target must evolve these paths rather than introduce duplicates.

### COSI and durable state

Use typed, bounded DTOs with exclusive output ownership and stable project-scoped identity. Desired state originates in the accepted immutable Git snapshot; observed state is authoritative only when read back from its owner (Incus REST, broker ACK, provider state, storage or consumer application). COSI is reconstructable scheduling/dependency state; existing journal owns durable side effects, approvals, high-water marks and recovery. No new database or public COSI endpoint. Never store secret values, private keys or secret-derived unkeyed digests in public DTOs/status/journal. Use opaque material version identifiers and sanitized reason codes.

Controllers consume revision-scoped inputs; distinguish fetched, accepted, projected, applied and converged. Include incarnation identity, desired revision, material generation and observation freshness where applicable. A new certificate or secret version may advance independently of Git. Map dependency events to affected resource keys; use QControllers for independent per-key work, bounded queue/concurrency, cancellation and backoff. Long ACME/import work must not hold global snapshot locks or exhaust native reconciliation capacity. Serialize conflicting writes with per-key ownership/operation admission; do not assume queue isolation alone prevents races. Before each side effect verify accepted revision, authorization, coverage and current operation identity. Reobserve interrupted or superseded operations; journal intents before non-idempotent effects. Do not prune on incomplete coverage or failed source. Independent resources progress unless a deliberate global management/security fence applies.

Management handoff must preserve the exact predecessor/successor revision and existing journal identity. Separate candidate admission from durable execution without circular dependencies: validate candidate and authorize handoff, fence ordinary writers, stage and execute handoff via existing coordinator/worker, verify successor and activate only the exact authorized revision, resume normal polling. Keep invalid candidates inactive and retain the established recovery contract; no source controller silently accepting unapproved management changes.

### Configuration delivery and certificate lifecycle

See [Configuration delivery contract](../architecture/CONFIGURATION-DELIVERY.md). Separate source (Git File, broker output, certificate, generated discovery), medium (env, file/mount, resource bundle), and activation (startup, authorized restart, proven live update). Secret resolution and authorization remain in the broker; serialization into a consumer-specific format is an adapter. No separate SecretProjectionController, ManifestProjectionController, or gateway controller in Incus-Ops. For a live bundle a single publisher owns the full target scope, tracks coherent activation and fences revocation. Startup-only delivery can remain part of native lifecycle. Do not move secret material to the public content-addressed file store.

CertMagic is an independent CertificateController within reconcile: DNS-01 only, explicitly authorized wildcard SANs (apex only if explicit), no HTTP-01, TLS-ALPN-01, listener, on-demand issuance or TLS termination. Broker-scoped ACME credential authorization, retained private account/key storage, per-key renewal and sanitized status/material generation. No issuance based on observed hosts. Keep ACME TXT challenge ownership separate from DNS publication. Renewal during stale Git/coverage must follow an explicit approved maintenance policy; until defined, existing write fences apply. Expiry or provider failure is observable; no silent issuance fallback. Certificate delivery is consumer-authorized and never exports ACME account keys or DNS credentials.

### Failure and migration rules

Do not replace proven native or startup paths merely to achieve a prettier package layout. Preserve compatibility, native ownership, retained data and broker policy/ACK/revocation. Prefer restart activation where hot reload cannot be proven coherent. Fail closed on missing policy/secret or unsupported security behavior; last-known-good retention is valid only if still authorized and usable. A rollback must never restore revoked access. Secret bytes already delivered cannot be recalled; enforce revocation through the applicable consumer fence or shutdown policy. Consumer readback must distinguish staged bytes from effective configuration; a running process or successful file write is not convergence.

## Alternatives and consequences

- Service per domain: better isolation in principle but unnecessary deployment, IPC and failure complexity absent evidence; rejected by default.
- Controller per resource or projection format: splits a shared activation transaction across writers; rejected.
- Single imperative apply loop: simple initially but poor scheduling/failure separation; retain COSI.
- Big-bang package reorganization: churn and regression risk; evolve boundaries incrementally under existing tests and protected CI.

Independent work packages are tracked under #306, with #307 (management handoff), #308 (domain/native reconciliation), #309 (configuration delivery), #310 (certificate lifecycle) and #282 (gateway evaluation). Existing #266/#250/#153/#264 remain authoritative for their respective scope. ADR-029 must use this model if selected. Implementation and actual deployment acceptance are not implied by this ADR.
