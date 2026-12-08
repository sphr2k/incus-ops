# ADR-029 — Standalone Envoy Gateway and native resource projection

Status: Proposed alternative to ADR-028 (PR #225) and #219. Evaluation: #282. No supersession or production migration is authorized.

## Context

The proposed Caddy compiler coordinates routing, TLS, Dex and separate OAuth2 Proxy instances. An alternative is to delegate routing and policy translation to an existing Gateway API implementation without introducing Kubernetes. Preserve the observable security contract in PR #225, not its implementation-specific resource kinds.

## Proposed decision

Run pinned Envoy Gateway and Envoy in an ordinary Incus OCI instance using the upstream File and Host providers. No Kubernetes API server, systemd, custom ingress DSL, custom xDS control plane or generated OAuth2 Proxy instances. Keep ADR-027 transport and existing Instance lifecycle.

Authors write native GatewayClass, Gateway, HTTPRoute, Backend and Envoy policy resources directly in Git. Incus-Ops projects these unchanged from its verified snapshot into the workload's resource directory. Prefer stable internal DNS names in native Backend objects; only introduce dynamic discovery if needed and proven against ADR-004 observations. Native Gateway API precedence applies; compare it explicitly to ADR-028.

### Runtime roles and structural boundaries (agreed design)

The control plane is a modular monolith, not a collection of new daemons. ADR-002 and ADR-004 remain authoritative: one Go module/release, reconcile and broker as the two permanent management OCI instances, init as the bounded workload launch role. Register the following as distinct logical COSI controllers inside the existing reconcile runtime. Envoy Gateway itself is the external gateway controller, running with Envoy in an ordinary managed OCI workload. Do not introduce a second Gateway API reconciler, custom xDS server, fourth management role, or independent Git polling loop.

| Logical controller | Inputs | Exclusive output / responsibility |
| --- | --- | --- |
| CertificateController | accepted Certificate intent, authorized management credential readiness, timer, private CertMagic storage | certificate lifecycle and sanitized CertificateStatus / material reference |
| ManifestProjectionController | accepted native resource bundle and target identity | validated non-secret projection intent and status |
| SecretProjectionController | accepted explicit binding, broker ACK, certificate material readiness, target identity | authorized secret projection intent and sanitized status |
| Projection publication coordinator | matching manifest/secret intents, target readiness, approved revision | single writer of the complete target resource directory and activation status |
| Existing Instance / Observer controllers | native instance intent and Incus observations | native workload lifecycle and observed native state; no duplicate Incus ownership |

Names and DTOs describe logical boundaries, not a new public schema. Keep provider adapters (CertMagic, DNS-01 and projection format) behind narrow interfaces; isolate packages by responsibility where useful. Register through the existing composition root; no controller-to-controller imperative calls or parallel scheduling framework. Use COSI typed resources and dependency mapping; one exclusive writer per output type. QControllers keyed by certificate identity or target instance incarnation, bounded concurrency, per-item retry/backoff, context cancellation and per-key serialization. A timer or library renewal event invalidates certificate observations; the controller reobserves authoritative private storage before publishing metadata. Do not run network ACME operations inside the global snapshot validation or block unrelated reconciliation. CertMagic is exclusively DNS-01: no HTTP-01, TLS-ALPN-01, listener, on-demand issuance or TLS termination.

The accepted immutable Git snapshot is desired-state authority; COSI is reconstructable scheduling/dependency state; the existing journal records durable side effects and recovery without secret material. Incus REST and actual projection/activation evidence remain authoritative observations. Carry revision, resource identity and generation through dependencies, check current authorization and supersession before every write, and distinguish accepted, projected and actually active. A certificate renewal may advance material generation without changing Git revision. No mutation on stale source/coverage where existing policy prohibits it; explicitly define authorized maintenance/renewal behavior during Git outages and test it rather than silently bypassing policy. Missing dependencies block only affected targets. No pruning based on partial observation. Use the existing status/telemetry path, not a parallel API or database.

The broker remains sole owner of provider bootstrap credentials and authorization. The CertificateController may receive only the scoped DNS management credential through an explicitly authorized existing management channel; no broad provider token or direct Doppler bypass. Keep ACME account and certificate keys in dedicated retained private reconciler storage, not general COSI/File resources or journal. Manifest and secret controllers produce separate intents; only the publication coordinator activates a coherent bundle. Fetch workload secrets at the authorized consumer boundary using the existing broker capability; any required runtime materializer is a bounded target-scoped mechanism, not a new permanent management daemon. The gateway gets only its authorized projected keys, never DNS credentials or ACME account keys. Define how secret rotation and revocation update or fence the live workload; already delivered bytes cannot be recalled. Validate actual permissions, recovery and fail-closed behavior before enabling live projection.

Logical separation is not a process security boundary. A compromised trusted reconciler can affect all its controllers; reconsider separate processes only for a demonstrated privilege or failure isolation requirement. Keep CLI/init free of CertMagic and gateway provider dependencies in accordance with ADR-002. Verify the logical separation in source and controller tests, including independent progress when ACME stalls, duplicate writer rejection, rotation without Git change, crash recovery and stale intent fencing.

### Certificate management

Integrate CertMagic as a module of the existing reconciler, not a new permanent role. Explicit certificate declarations select allowed DNS names, issuer, DNS provider and scoped broker credential. Initially support ACME DNS-01 with Cloudflare and explicitly declared wildcard names only (apex only when explicitly authorized). Never issue per-route certificates automatically; this avoids exposing individual service names in certificate transparency logs. Persist protected ACME account and certificate state in retained storage with appropriate locking, backup and recovery. Use the library's issuance and renewal lifecycle; expose sanitized expiry and renewal status. Project the certificate chain and matching key as a native TLS Secret. Keep the last valid certificate on transient renewal failure; alert before expiry. Internal Envoy Gateway/xDS TLS is a separate lifecycle, bootstrapped and rotated with the pinned upstream mechanism.

### Secret and manifest projection

A typed, explicitly authorized mapping binds existing broker Secret outputs to destination workload, resource namespace/name/type and key. Native resource references are unchanged. Project only needed Kubernetes-compatible Secret objects, e.g. OIDC client-secret and TLS tls.crt/tls.key; CA ConfigMaps may use ordinary non-secret projection. No generic arbitrary secret interpolation or implicit privilege grant. Reuse ADR-008/009/010 authorization and acknowledgments; resolve at the authorized consumer boundary, not in Git, COSI, journal or logs. Use private runtime storage (tmpfs where supported), restrictive permissions and explicit ownership; base64 is not encryption. Certificate outputs follow equivalent target authorization. Do not grant the gateway the Cloudflare token or ACME account key.

One writer owns the complete resource set. Stage and validate candidate resources and references before publication. Prove coherent updates with the actual file watcher, including deletion, credential rotation and restart; a directory rename is not assumed to be transactional. Verify xDS acceptance and data-plane behavior, not just file write success. If safe activation cannot be proven, stop evaluation or use an explicitly reviewed fail-closed activation mechanism. Never activate a route without its required policy or restore revoked authorization during rollback. Preserve existing journal and active revision semantics; no secret-bearing status.

### Identity and policy

Keep Dex native configuration, retained SQLite/signing state, existing Incus public client and device flow. Declare confidential client registrations explicitly and project the same broker outputs to Dex and Envoy Gateway; no implicit trustedPeers or automatic registration. Separate console and preview clients/sessions. Native SecurityPolicy handles OIDC/JWT where equivalent. Do not assume OIDC plus JWT or mTLS policies compose as OR. Preserve route and effective backend bound access-token export, verified origin TLS and approval on grant expansion or retargeting. Prove that preview UI receives no ingress token, metrics bearer checks happen only after route selection, and HA accepts verified client certificate OR OIDC while preserving application credentials. Preserve raw-path safety, redirect/401 behavior, header/cookie isolation, refresh/logout, PKCE/nonce, public issuer and native Incus recovery. Compare all five synthetic hosts against PR #225 coverage; unsupported behavior is a blocker, not a silent relaxation. Prefer native policy constructs; any extension needs separate review.

## Alternatives and consequences

- ADR-028 Caddy/OAuth2 Proxy: mature components and explicit isolation, but requires a custom compiler and workload orchestration.
- Standalone Envoy Gateway: native APIs and upstream translation, fewer auth workloads; adds certificate lifecycle and secure projection responsibilities, and experimental standalone support.
- External ACME OCI workload: simpler controller trust boundary, but extra integration and lifecycle; reconsider if CertMagic integration conflicts with broker boundaries.
- Kubernetes/cert-manager: out of scope.

Upstream explicitly labels standalone experimental and not for production. Pin versions and prove OCI lifecycle, file resource support, DNS, HTTP/3, WebSockets, policy equivalence, secret rotation, ACME staging renewal, control-plane TLS and failure/recovery before selecting this design. No production changes. #282 owns acceptance; #219 and PR #225 remain alternatives pending selection.

## References

- https://gateway.envoyproxy.io/latest/tasks/operations/standalone-deployment-mode/
- https://gateway.envoyproxy.io/docs/tasks/security/oidc/
- https://github.com/caddyserver/certmagic
- ADR-003, ADR-004, ADR-008, ADR-018, ADR-027; PR #225 and issues #219, #282.
