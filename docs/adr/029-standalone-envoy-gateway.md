# ADR-029 — Standalone Envoy Gateway and native resource projection

Status: Selected ingress design direction, subject to evaluation #282 and ADR-030 / PR #311. Supersedes the retired custom ingress proposals PR #220 and PR #225 (ADR-028); #219 is closed as not planned. No production migration is authorized.

## Context

The proposed Caddy compiler coordinates routing, TLS, Dex and separate OAuth2 Proxy instances. The selected direction is to delegate routing and policy translation to an existing Gateway API implementation without introducing Kubernetes. Preserve the observable security contract in PR #225, not its implementation-specific resource kinds.

## Proposed decision

Run pinned Envoy Gateway and Envoy in an ordinary Incus OCI instance using the upstream File and Host providers. No Kubernetes API server, systemd, custom ingress DSL, custom xDS control plane or generated OAuth2 Proxy instances. Keep ADR-027 transport and existing Instance lifecycle.

Authors write native GatewayClass, Gateway, HTTPRoute, Backend and Envoy policy resources directly in Git. Incus-Ops projects these unchanged from its verified snapshot into the workload's resource directory. Prefer stable internal DNS names in native Backend objects; only introduce dynamic discovery if needed and proven against ADR-004 observations. Native Gateway API precedence applies; compare it explicitly to ADR-028.

### Runtime roles and structural boundaries

The agreed general architecture is ADR-030 (PR #311), epic #306. It supersedes the earlier proposed independent manifest and secret projection controllers in this ADR. Follow the generic controller and data-flow contract, not a separate ingress-specific control plane.

The existing reconcile and broker OCI instances remain the only permanent management roles. CertMagic runs in the independent CertificateController inside reconcile. ConfigurationController coordinates the canonical per-Instance Configuration API using broker-authorized materialization and one exclusive publisher per target scope. Instance.configurationRefs selects reusable Configuration resources. No legacy File/Secret/SecretBinding or Instance.files/secretEnv/secretRefresh API. Native ResourceReconciler owns Instance lifecycle, mount changes and restarts; any restart request follows its existing fenced lifecycle. Envoy Gateway owns Gateway API translation and xDS, as an ordinary managed OCI workload. There is no Incus-Ops GatewayController, separate SecretProjectionController, ManifestProjectionController, or additional permanent publisher service.

Keep metadata-only typed COSI state and existing journal semantics, per-key bounded scheduling, revision/incarnation/material-generation fencing, current broker policy authorization and single-writer activation. Provider-specific formats are adapters; secret resolution remains in the broker. Scope and verification for the generic delivery and certificate lifecycle are #309 and #310; #282 owns the Envoy-specific proof. ADR-030 and its Configuration Delivery contract are proposed in a separate PR #311 and must be integrated first or reconciled in the same reviewed design change.

### Certificate management

Integrate CertMagic as a module of the existing reconciler, not a new permanent role. Explicit Certificate declarations select allowed DNS names and DNSProvider; CertMagic, DNS-01 and the initial ACME issuer are fixed by ADR-030. Initially support ACME DNS-01 with Cloudflare and explicitly declared wildcard names only (apex only when explicitly authorized). Never issue per-route certificates automatically; this avoids exposing individual service names in certificate transparency logs. Persist protected ACME account and certificate state in retained storage with appropriate locking, backup and recovery. Use the library's issuance and renewal lifecycle, including TLS private key and CSR generation in CertificateController; broker only authorizes and delivers exports, not key generation or CSR signing. Expose sanitized expiry and renewal status. Export only the authorized matching chain and private key via the broker; serialize them as a native TLS Secret using the generic Configuration grammar. Keep the last valid certificate on transient renewal failure; alert before expiry. Internal Envoy Gateway/xDS TLS is a separate lifecycle, bootstrapped and rotated with the pinned upstream mechanism.

### Configuration delivery and projection

Use the canonical Configuration API in ADR-030 and its CONFIGURATION-DELIVERY contract (PR #311), not a Kubernetes-specific projection type. Example:

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: Configuration
metadata:
  name: gateway-resources
spec:
  files:
    /etc/envoy-gateway/resources:
      activation: Live
      tree:
        gateway.yaml:
          valueFrom: {gitPath: assets/gateway/gateway.yaml}
        routes:
          valueFrom: {gitPath: assets/gateway/routes}
        oidc-secret.yaml:
          yaml:
            apiVersion: v1
            kind: Secret
            metadata: {name: console-oidc, namespace: default}
            type: Opaque
            data:
              client-secret:
                valueFrom:
                  secretRef: {provider: workload-secrets, key: CONSOLE_CLIENT_SECRET}
                  encoding: Base64
        tls-secret.yaml:
          yaml:
            apiVersion: v1
            kind: Secret
            metadata: {name: wildcard-tls, namespace: default}
            type: kubernetes.io/tls
            data:
              tls.crt:
                valueFrom:
                  certificateRef: {name: edge-wildcard, part: Chain}
                  encoding: Base64
              tls.key:
                valueFrom:
                  certificateRef: {name: edge-wildcard, part: PrivateKey}
                  encoding: Base64
```

Instance references gateway-resources and its separate bootstrap Configuration. Envoy Gateway and Dex use independently authorized direct provider/key references to the same material. Broker alone authorizes and delivers external secrets and exported certificate material. No Cloudflare token or ACME account key in gateway grants. All sensitive files remain private, never in Git, COSI, journal or shared non-secret storage.

Incus-Ops validates its own references, projection grammar, destinations and grants. It does not interpret foreign Gateway API resources or resolve their internal Secret, Backend or policy references. Envoy Gateway owns that validation and reconciliation, including errors for unresolved references. Delivery success is not application convergence. Prove fail-closed behavior for missing policies/secrets and rejected consumer revisions; no security relaxation just because native reference validation is delegated.

The tree has one owner and one outer destination. Live is explicit opt-in; env always requires Restart, files default Restart. Prove coherent watcher behavior, actual effective config/xDS and requests, deletion, rotation and recovery. No claim that renames are transactional. Block unsupported Live or explicitly change the declaration to Restart, not an automatic fallback. Native ResourceReconciler alone restarts the Instance. Never restore revoked access. Preserve journal, revision and incarnation fences.

### Identity and policy

Keep Dex native configuration, retained SQLite/signing state, existing Incus public client and device flow. Declare confidential client registrations explicitly and project the same broker outputs to Dex and Envoy Gateway; no implicit trustedPeers or automatic registration. Separate console and preview clients/sessions. Native SecurityPolicy handles OIDC/JWT where equivalent. Do not assume OIDC plus JWT or mTLS policies compose as OR. Preserve route and effective backend bound access-token export, verified origin TLS and approval on grant expansion or retargeting. Prove that preview UI receives no ingress token, metrics bearer checks happen only after route selection, and HA accepts verified client certificate OR OIDC while preserving application credentials. Preserve raw-path safety, redirect/401 behavior, header/cookie isolation, refresh/logout, PKCE/nonce, public issuer and native Incus recovery. Compare all five synthetic hosts against PR #225 coverage; unsupported behavior is a blocker, not a silent relaxation. Prefer native policy constructs; any extension needs separate review.

## Historical alternatives and consequences

- Retired ADR-028 Caddy/OAuth2 Proxy proposals (PR #220 and #225): mature components and explicit isolation, but requires a custom compiler and workload orchestration.
- Standalone Envoy Gateway: native APIs and upstream translation, fewer auth workloads; adds certificate lifecycle and secure projection responsibilities, and experimental standalone support.
- External ACME OCI workload: simpler controller trust boundary, but extra integration and lifecycle; reconsider if CertMagic integration conflicts with broker boundaries.
- Kubernetes/cert-manager: out of scope.

Upstream explicitly labels standalone experimental and not for production. Pin versions and prove OCI lifecycle, file resource support, DNS, HTTP/3, WebSockets, policy equivalence, secret rotation, ACME staging renewal, control-plane TLS and failure/recovery before implementation acceptance or production adoption. No production changes. #282 owns acceptance. The closed PR #220 and PR #225 are historical reference only; if the Envoy evaluation fails, record a new explicit decision rather than silently revive either retired proposal.

## References

- https://gateway.envoyproxy.io/latest/tasks/operations/standalone-deployment-mode/
- https://gateway.envoyproxy.io/docs/tasks/security/oidc/
- https://github.com/caddyserver/certmagic
- ADR-003, ADR-004, ADR-008, ADR-018, ADR-027; ADR-030 (PR #311), epic #306, #309, #310; PR #225 and issues #219, #282.
