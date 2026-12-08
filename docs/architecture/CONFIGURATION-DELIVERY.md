# Configuration delivery

Target design under [ADR-030](../adr/030-modular-control-plane.md), epic #306 and implementation #309. Certificate lifecycle is #310; Envoy-specific proof is #282. This contract does not introduce an implemented manifest kind or change production behavior.

## Existing paths and intended ownership

| Existing or planned path | Material authority | Delivery and activation owner |
| --- | --- | --- |
| Git File | Accepted snapshot | Native ResourceReconciler stages content-addressed read-only mounts; restart/rebuild policy unchanged |
| secretEnv / secret file | Broker policy and authorized resolution | Native ResourceReconciler manages binding/start; init fetches and materializes in consumer context |
| Secret refresh | Broker detects output changes and provides a scoped startup receipt | Native lifecycle consumes journaled refresh claim and restarts if authorized |
| Scrape discovery | ScrapeDiscoveryController derives target list from accepted intent and fresh observations | Existing discovery publisher; may reuse common delivery primitives, never duplicate path ownership |
| Certificate | CertificateController and protected storage | Authorized consumer materialization; configuration delivery owns activation |
| Independently updated bundle | Accepted native objects, explicit material references, provider-specific metadata | ConfigurationDelivery owns the complete target scope and verifies activation |

These are separate axes: source, medium and activation strategy. Do not equate Secret output templates with workload-file layout or consumer-specific serialization. Existing broker projection transforms selected provider outputs and enforces grants; it is not a generic filesystem publisher. A Kubernetes-compatible Secret is one target format, not a second secret authority or a new controller.

## Declarative and internal contract

Use existing Instance, File, Secret, SecretProvider, broker binding, and native desired graph conventions. A future bundle declaration must explicitly identify target workload and scope, ordered or keyed source references, format, destination, activation strategy and required dependency/grant. Exact public API shape is subject to #309 review; do not prematurely require new resource kinds. Native Gateway API documents remain authored in Git unchanged and explicitly selected from the verified snapshot; no ingress DSL. A typed adapter validates namespace/name/key mappings and constructs resource bytes only where necessary. Reject literal credentials in authored native Secret objects. No arbitrary path interpolation, implicit cross-project references, generic templating language or execution of authored code.

Internal desired delivery intent identifies project, target incarnation, destination ownership, accepted revision, explicit source references and activation semantics. Material readiness contains only opaque version identifiers, scope, validity and sanitized reason codes. An applied record identifies target incarnation, accepted revision, material generation(s), activation identity and fresh verification. Status separates pending dependency, staged, activation pending, applied, rejected, revoked, stale and unknown. Never infer successful activation from staged files, a successful reload call, container Running or a broker ACK alone.

## Trust and data flow

1. Shared validation admits the candidate without fetching secret values. BrokerPolicyController publishes explicit scoped grants; broker ACK verifies exact policy revision and binding. A separate management grant is needed for certificate issuance; it does not authorize distribution of that certificate.
2. Configuration delivery resolves dependencies using COSI metadata. It must not place material in COSI or the journal, nor publish a secret hash that can be used to guess a low-entropy value.
3. At the authorized consumer boundary, materialize broker outputs via the existing per-binding capability. Extend the bounded init/consumer mechanism only as required for structured bundles. Reconcile does not become an alternative secret proxy. For certificates, use a separately authorized target-specific material delivery mechanism from private certificate storage; no consumer access to ACME account state, provider credentials or unrelated private keys. The exact secure transfer mechanism is an implementation gate, not an existing capability.
4. Materialize secret-bearing files in private consumer storage (prefer tmpfs; verify mount order, UID/GID, access and crash behavior on pinned Incus). Non-secret files can use existing managed storage. Secret-bearing bundle bytes are never staged in public content-addressed File volumes, Git, native Instance.Config, command arguments, provider logs, status or operation journal. Base64 is not protection.
5. The exclusive target-scope writer stages a complete candidate, validates it and activates using the selected strategy. Separate producer/controller intents do not imply separate writers to an active directory.
6. Observe consumer-specific applied state. Report sanitized activation identity and freshness through existing deployment status/telemetry.

The broker remains responsible for authorization, resolution, refresh and revocation enforcement at its delivery boundary. The native ResourceReconciler remains the sole owner of Incus lifecycle, mount changes and power/rebuild operations. A ConfigurationDelivery restart request must go through that existing fenced lifecycle path, not independently stop/start the same instance. A target-scoped bounded worker may be justified for activation; no permanent helper service by default.

## Activation modes and recovery

Startup uses the existing launch contract and init. Restart uses a fenced, journaled operation with explicit restart authorization, current policy ACK and target incarnation. Stage and verify dependencies before disturbing a running workload. Live activation requires evidence from the consumer implementation: coherent publication, observation of applied generation, credential/path isolation, rotation, deletion and recovery. No assumption that per-file rename, directory rename, watch notification, xDS ACK or a successful parse implies atomic end-to-end activation. If the consumer cannot safely apply live bundles, use verified restart activation or block the feature.

Keep the accepted Git revision separate from the current material generation. Refresh and certificate renewal can produce a new candidate on an unchanged commit. Cancel stale work, check current source, grant, incarnation and coverage before each side effect, serialize per target scope and reobserve interrupted operations. Record only non-secret operation identity and phase in the journal. Recover from the last authorized state; if private material must be fetched again, do so via the current authorization, not by reading a secret-bearing operation log. Retain the last working bundle only when all its authorizations remain current. A failed candidate never broadens access. Explicit revocation fences affected requests/consumer before reporting completion; already delivered bytes cannot be recalled. No rollback to a revoked credential or policy. Stale source, unavailable broker, certificate expiry, partial watcher reads and missing consumer observation need explicit failure semantics.

## Envoy Gateway application (proposed)

Native GatewayClass, Gateway, HTTPRoute, Backend and supported policy resources are passed unchanged to the standalone File Provider. Secret/CA objects and TLS chain/key are materialized from explicit authorized references. One bundle scope owns related routes, policies, dependencies and removals. Separate xDS control-plane TLS from public wildcard certificates. Envoy Gateway owns translation and xDS; Incus-Ops observes applied configuration and actual request behavior. Gate adoption on #282's security parity, including route/backend-bound token export, mTLS-or-OIDC, browser/API distinctions, path handling and revocation. No production cutover implied.

## Verification and migration

Acceptance belongs to #309/#310/#282, not this document. Test existing startup and non-secret File compatibility, scoped secret delivery, distinct non-root UIDs/GIDs, path collision/symlink/mount safety, no secret disclosure, coherent publication, independent progress, stale revision and incarnation fencing, refresh/renewal without Git change, crash recovery, revoked/retired bundle removal and actual consumer activation. Use disposable pinned Incus and protected CI; do not replace existing delivery paths until equivalence is proven. Coordinate #153, #260, #264 and #266.
