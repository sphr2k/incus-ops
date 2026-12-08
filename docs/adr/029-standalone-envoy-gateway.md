# ADR-029 — Standalone Envoy Gateway and native resource projection

Status: Proposed alternative to ADR-028 (PR #225) and #219. Evaluation: #282. No supersession or production migration is authorized.

## Context

The proposed Caddy compiler coordinates routing, TLS, Dex and separate OAuth2 Proxy instances. An alternative is to delegate routing and policy translation to an existing Gateway API implementation without introducing Kubernetes. Preserve the observable security contract in PR #225, not its implementation-specific resource kinds.

## Proposed decision

Run pinned Envoy Gateway and Envoy in an ordinary Incus OCI instance using the upstream File and Host providers. No Kubernetes API server, systemd, custom ingress DSL, custom xDS control plane or generated OAuth2 Proxy instances. Keep ADR-027 transport and existing Instance lifecycle.

Authors write native GatewayClass, Gateway, HTTPRoute, Backend and Envoy policy resources directly in Git. Incus-Ops projects these unchanged from its verified snapshot into the workload's resource directory. Prefer stable internal DNS names in native Backend objects; only introduce dynamic discovery if needed and proven against ADR-004 observations. Native Gateway API precedence applies; compare it explicitly to ADR-028.

### Runtime roles and structural boundaries

The agreed general architecture is ADR-030 (PR #311), epic #306. It supersedes the earlier proposed independent manifest and secret projection controllers in this ADR. Follow the generic controller and data-flow contract, not a separate ingress-specific control plane.

The existing reconcile and broker OCI instances remain the only permanent management roles. CertMagic runs in the independent CertificateController inside reconcile. ConfigurationDelivery coordinates independently updated target resource bundles, using broker-authorized consumer materialization, format adapters and one exclusive publisher per target scope. Native ResourceReconciler owns Instance lifecycle, mount changes and restarts; any restart request follows its existing fenced lifecycle. Envoy Gateway owns Gateway API translation and xDS, as an ordinary managed OCI workload. There is no Incus-Ops GatewayController, separate SecretProjectionController, ManifestProjectionController, or additional permanent publisher service.

Keep metadata-only typed COSI state and existing journal semantics, per-key bounded scheduling, revision/incarnation/material-generation fencing, current broker policy authorization and single-writer activation. Provider-specific formats are adapters; secret resolution remains in the broker. Scope and verification for the generic delivery and certificate lifecycle are #309 and #310; #282 owns the Envoy-specific proof. ADR-030 and its Configuration Delivery contract are proposed in a separate PR #311 and must be integrated first or reconciled in the same reviewed design change.

### Certificate management

Integrate CertMagic as a module of the existing reconciler, not a new permanent role. Explicit certificate declarations select allowed DNS names, issuer, DNS provider and scoped broker credential. Initially support ACME DNS-01 with Cloudflare and explicitly declared wildcard names only (apex only when explicitly authorized). Never issue per-route certificates automatically; this avoids exposing individual service names in certificate transparency logs. Persist protected ACME account and certificate state in retained storage with appropriate locking, backup and recovery. Use the library's issuance and renewal lifecycle; expose sanitized expiry and renewal status. Project the certificate chain and matching key as a native TLS Secret. Keep the last valid certificate on transient renewal failure; alert before expiry. Internal Envoy Gateway/xDS TLS is a separate lifecycle, bootstrapped and rotated with the pinned upstream mechanism.

### Configuration delivery and projection

A typed, explicitly authorized mapping binds existing broker Secret outputs to destination workload, resource namespace/name/type and key. Native resource references are unchanged. Project only needed Kubernetes-compatible Secret objects, e.g. OIDC client-secret and TLS tls.crt/tls.key; CA ConfigMaps may use ordinary non-secret projection. No generic arbitrary secret interpolation or implicit privilege grant. Reuse ADR-008/009/010 authorization and acknowledgments; resolve at the authorized consumer boundary, not in Git, COSI, journal or logs. Use private runtime storage (tmpfs where supported), restrictive permissions and explicit ownership; base64 is not encryption. Certificate outputs follow equivalent target authorization. Do not grant the gateway the Cloudflare token or ACME account key.

One ConfigurationDelivery publisher owns the complete target resource set. Restart activation is the initial fallback if safe live activation cannot be proven; native lifecycle remains the sole owner of power and rebuild operations. Stage and validate candidate resources and references before publication. Prove coherent updates with the actual file watcher, including deletion, credential rotation and restart; a directory rename is not assumed to be transactional. Verify xDS acceptance and data-plane behavior, not just file write success. If safe activation cannot be proven, stop evaluation or use an explicitly reviewed fail-closed activation mechanism. Never activate a route without its required policy or restore revoked authorization during rollback. Preserve existing journal and active revision semantics; no secret-bearing status.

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
- ADR-003, ADR-004, ADR-008, ADR-018, ADR-027; ADR-030 (PR #311), epic #306, #309, #310; PR #225 and issues #219, #282.
