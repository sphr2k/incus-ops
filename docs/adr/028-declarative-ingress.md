# ADR-028 — Declarative ingress and authentication

Status: Proposed.

The [complete synthetic example](examples/028-caddy-dex-o2p.manifests.yaml)
collects the manifests shown below.

## Context and decision

Use versioned Incus Ops manifests to describe HTTP routing, TLS and application
authentication. The target model covers plain proxying, external bearer-token
checks, browser sessions and optional client-certificate authentication.
Routing follows the host, match and backend structure of Gateway API
[HTTPRoute](https://gateway-api.sigs.k8s.io/reference/api-types/httproute/).
The tunnel and TLS and HTTP/3 termination point remain as described in
[ADR-027](027-wireguard-ingress.md).

Start with Caddy as the only IngressProvider implementation. The provider owns
the complete generated JSON for one proxy instance, with one writer as in
[ADR-006](006-ownership.md). An Ingress binds directly to that provider and
explicitly selects any pipeline and authentication policy. Those reusable
resources can be used with more than one provider that supports their behavior.

## Manifest conventions

Follow the versioned `apiVersion`, `kind`, `metadata`, `spec` envelope and shared
strict YAML-to-KYAML validation from [ADR-003](003-native-manifests.md). The
examples below propose `incus-ops.io/v1alpha1` for the new kinds. References
resolve by type and name within the same project and desired-state snapshot.
Optional `sectionName` selects a named listener when needed. Ambiguous
references fail validation. References to reusable resources use objects
such as `pipelineRef: {name: incus-ui}`. Per-use arguments are siblings in
`pipelineParameters`. Under `auth`, `policyRef` selects login behavior. The `forwardAuth`
block configures the generated auth workload and its credential binding.

Omission, defaults and required fields are part of the versioned contract.
An omitted pipeline means direct route matching with a 404 fallback. An auth
binding requires an explicit pipeline that invokes it. Parameters bind only
declared, typed inputs. They cannot inject route actions or provider JSON.
Hosts are a set. Rules and pipeline stages are ordered lists. Rules can have
unique stable names for references. The binding selects one pipeline and one
AuthPolicy. Policies are applied as a whole without inheritance or field
merging.

## Native provider options

Reuse selected upstream configuration types or their native field shapes.
Provider options are explicitly allowed per block and tied to the supported
provider version. A new upstream field is available only after review.
The shared kind-specific manifest decode runs after strict YAML-to-KYAML
normalization. It resolves camelCase keys using the allowed native fields
and their tags. Unknown or colliding names fail validation. Map keys such
as HTTP header names, connector IDs and module names retain their spelling.

- **Caddy.** Render with native Go types. Use the existing DNS-01 shape for
  propagation tuning and the native response matcher shape for compression.
  `IngressBackend.spec.caddy.transport` may expose reviewed transport tuning
  such as `dialTimeout` and `responseHeaderTimeout`. Map manifest names to
  the native JSON tags for these blocks and let Caddy decode their native
  types. Header operations use the `HeaderOps` shape for fields such as
  `set` (lists of values) and `delete`. The renderer owns routing, phase
  order, auth, destinations, credential-bearing headers, TLS trust and
  secret resolution. Native options cannot override these fields or
  install arbitrary handlers. Confirm path matching semantics when mapping
  typed Ingress matches to Caddy.
- **OAuth2 Proxy.** The adapter can use the importable option types and their
  `cfg` tags for reviewed settings such as cookie expiry, refresh and SameSite.
  Render the existing legacy TOML format first. The alpha config format is
  a separate target with its own supported field layout. The adapter owns
  issuer and client binding, callback, secret delivery, auth-check
  behavior and token export. Policy settings such as allowed groups must
  remain visible in the AuthPolicy. A native option that duplicates an
  owned setting is invalid.
- **Dex.** The initial OIDC AuthProvider binds to the existing issuer. A
  future managed Dex profile can preserve native connector and storage
  config shapes. The full command configuration is defined in Dex's
  `package main`, so use the native file format and validate it with the
  supported Dex version. Issuer binding and client registration ownership
  remain explicit, including callback URLs, trusted peers and credentials.

See [Caddy HTTPTransport](https://pkg.go.dev/github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy#HTTPTransport),
[Caddy response encoding](https://caddyserver.com/docs/json/apps/http/servers/routes/handle/encode/),
[OAuth2 Proxy options](https://pkg.go.dev/github.com/oauth2-proxy/oauth2-proxy/v7/pkg/apis/options),
and [Dex command configuration](https://github.com/dexidp/dex/blob/master/cmd/dex/config.go).

## Resource specs

| Kind | Required and optional inputs |
| --- | --- |
| `IngressProvider` | Required `type`, `instanceRef`, and named `listeners`. Initial type is `Caddy`. A listener configures port, HTTPS, HTTP versions, strict SNI/host matching and server TLS. Any HTTP redirect listener is explicit. |
| `Ingress` | Required `providerRef`, `hostnames`, and ordered `rules`. Optional `pipelineRef`, `pipelineParameters`, `auth`, and `tls.clientAuthentication`. The latter governs inbound client certificates for the selected HTTPS host. The initial spec is HTTP routing. Future protocol support requires a typed extension and a provider capability check. |
| `IngressPipeline` | Required ordered `steps`. Optional typed `parameters`, `responseHeaders`, and `compression`. The pipeline controls stage order and shared responses. It provides no provider selection. |
| `AuthProvider` | Required `type: OIDC` and HTTPS `issuer`. An integrated Dex may supply that issuer. External and integrated issuers share the same OIDC contract. The provider contains no per-host client credentials. |
| `ForwardAuthTemplate` | Reusable workload inputs for a managed forward-auth service, initially OAuth2 Proxy. Supplies the pinned image and deployment placement. |
| `AuthPolicy` | Required `type` and the matching typed block. `OIDCLogin` selects an issuer and defines exposed endpoints, auth outcomes and optional scoped credential forwarding. The Ingress binds the policy to a runtime template. `ExternalBearer` selects an auth-check backend and describes the credential and verified identity contract. |
| `IngressBackend` | Required `host`, `port`, and `scheme`. Optional `resolvers`, `requestHeaders`, named cookie removal, origin `tls`, and reviewed `caddy.transport` options. Origin TLS identifies the server name to verify and the trust source. |

TLS settings live on the object that owns the connection. Listener TLS
covers server certificates and ACME DNS-01. Ingress TLS covers client
certificate verification. IngressBackend TLS covers trust and identity for the
outgoing connection. Existing `Instance`, `File`, `Secret`, and
`SecretProvider` resources supply runtime placement, CA files and
credentials. The existing DNS publication contract remains independent of
listener certificate issuance and HTTP host claims.

An Ingress rule has optional `name`, optional `matches`, and one action.
The initial Ingress action uses `backendRefs` with exactly one backend.
Each match combines its conditions, and multiple matches are alternatives.
A rule with no matches is a catch-all. Path types are `Exact`,
`PathPrefix` on segment boundaries, `StartsWith` for a literal prefix such
as `/ui/`, and `RegularExpression`. Matches may include HTTP methods and
typed header matches. The first matching rule wins. Competing claims for
a hostname on the same listener fail validation. A wildcard certificate
claims no HTTP routes.

### Path and match semantics

Routing, public endpoint matching, and path-dependent authorization use
the same request path. Query parameters are excluded from path matching.
`Exact` is case-sensitive and preserves a trailing slash. `PathPrefix`
compares case-sensitive path segments. `StartsWith` is a case-sensitive
literal prefix, including any trailing slash in its value. Regular
expressions use RE2 over the same path.

Inspect the request path before provider cleanup can hide ambiguity.
For path-dependent access control, reject malformed escaping and ambiguous
paths with 400 before matching. Ambiguous forms include encoded path
separators, repeated separators and dot segments, including percent-encoded
forms. Preserve the trailing slash. Default forwarding preserves the
request path and query for admitted requests. Validate that the origin
interprets the admitted path consistently with the access check. Providers
must implement the same contract or reject the binding. Check case,
encoded separators, repeated slashes, dot segments, and trailing slashes
against the pinned Caddy build and the origin. Record any deliberate
difference from the current Caddyfile.

### IngressProvider and IngressBackend

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: IngressProvider
metadata:
  name: public-https
spec:
  type: Caddy
  instanceRef: {name: edge-proxy}
  listeners:
    - name: https
      protocol: HTTPS
      port: 443
      httpVersions: ["1.1", "2", "3"]
      strictSNIHost: true
      tls:
        acme:
          certificateNames: ["*.example.com"]
          dns01:
            provider: cloudflare
            credentialRef: {name: edge-dns, key: token}
            propagationDelay: 45s
            resolvers: [192.0.2.53]
---
apiVersion: incus-ops.io/v1alpha1
kind: IngressBackend
metadata:
  name: console-api
spec:
  host: api.internal.example
  port: 8443
  scheme: HTTPS
  tls:
    serverName: console-origin.example
    caFileRef: {name: console-origin-ca}
  requestHeaders:
    preserveHost: true
    delete: [Cookie, X-Incus-OIDC-idtoken]
---
apiVersion: incus-ops.io/v1alpha1
kind: IngressBackend
metadata:
  name: preview-ui
spec:
  host: preview.internal.example
  port: 8080
  scheme: HTTP
  requestHeaders:
    delete: [Authorization, Cookie]
```

The DNS credential is granted to the Caddy instance using the existing
secret delivery mechanism. DNS-01 resolvers serve certificate issuance.
Backend resolvers serve upstream address resolution. These settings are
independent.

### Ingress and IngressPipeline

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: Ingress
metadata:
  name: incus
spec:
  providerRef: {name: public-https}
  hostnames: [console.example.com]
  pipelineRef: {name: incus-ui}
  pipelineParameters:
    landingPath: /ui/project/default/overview
  auth:
    policyRef: {name: incus-browser}
    forwardAuth:
      templateRef: {name: edge-oauth2-proxy}
      clientSecretRef: {name: console-oidc-client}
      session:
        cookieSecretRef: {name: console-oidc-client, key: cookie-secret}
  rules:
    - name: api
      backendRefs: [{name: console-api}]
---
apiVersion: incus-ops.io/v1alpha1
kind: Ingress
metadata:
  name: incus-preview
spec:
  providerRef: {name: public-https}
  hostnames: [preview.example.com]
  pipelineRef: {name: incus-ui}
  pipelineParameters:
    landingPath: /ui/instances
  auth:
    policyRef: {name: incus-browser}
    forwardAuth:
      templateRef: {name: edge-oauth2-proxy}
      clientSecretRef: {name: preview-oidc-client}
      session:
        cookieSecretRef: {name: preview-oidc-client, key: cookie-secret}
  rules:
    - name: ui
      matches:
        - path: {type: StartsWith, value: /ui/}
      backendRefs: [{name: preview-ui}]
    - name: api
      matches:
        - path: {type: PathPrefix, value: /1.0}
      backendRefs: [{name: console-api}]
---
apiVersion: incus-ops.io/v1alpha1
kind: IngressPipeline
metadata:
  name: incus-ui
spec:
  parameters:
    landingPath: {type: AbsolutePath, required: true}
  responseHeaders:
    set:
      Cache-Control: no-store
  compression:
    path: {type: RegularExpression, value: '^/ui/assets/[^/]+[.](css|js)$'}
    encodings: [zstd, gzip]
    match:
      statusCode: [200]
      headers:
        Content-Type: [text/css*, text/javascript*, application/javascript*]
  steps:
    - publicRules:
        - matches:
            - methods: [GET, HEAD]
              path: {type: Exact, value: /}
            - methods: [GET, HEAD]
              path: {type: Exact, value: /ui}
            - methods: [GET, HEAD]
              path: {type: Exact, value: /ui/}
          redirect:
            status: 302
            locationFrom: {parameter: landingPath}
        - matches:
            - path: {type: Exact, value: /oidc/logout}
          redirect: {status: 303, location: "/oauth2/sign_out?rd=/signed-out"}
        - matches:
            - path: {type: Exact, value: /signed-out}
          respond: {status: 200, body: Abgemeldet}
        - matches:
            - path: {type: StartsWith, value: /oidc/}
          respond: {status: 404}
    - authEndpoints: {}
    - authenticate: {}
    - selectRoute:
        onNoMatch: {status: 404}
    - forwardSelectedRoute: {}
```

Every pipeline step has exactly one typed variant. `publicRules` permits
terminal redirects and responses. `authEndpoints` handles only the policy's
explicit paths and sends them to the bound auth runtime. `authenticate`
either authorizes continuation or returns a terminal denial, challenge,
redirect, or auth-service failure. `selectRoute` evaluates the Ingress
rules and records one route without sending a request upstream.
`forwardSelectedRoute` sends the request to that selected route. A
protected pipeline must authenticate successfully before any application
backend forwarding, even when route selection occurs earlier. The
validator rejects unreachable or ambiguous stages and public rules that
shadow declared auth endpoints. Response headers and compression are typed
response settings.

When an application needs multiple auth methods on one host, extend
named rules with an explicit auth binding. One Ingress continues to own
the host. A pipeline that supports rule-level auth selects a route first,
resolves that rule's policy, authenticates, then forwards. An omitted
rule-level binding uses the Ingress policy. A public application route
requires an explicit declaration. Rules using `OIDCLogin` share the
host's one session runtime and its client binding. Existing auth-first
pipelines retain their order and unauthenticated handling of unmatched
paths. Independent ownership of paths by multiple Ingresses on a host is
a separate extension.

### AuthProvider, ForwardAuthTemplate and AuthPolicy

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: AuthProvider
metadata:
  name: platform-login
spec:
  type: OIDC
  issuer: https://login.example.com
---
apiVersion: incus-ops.io/v1alpha1
kind: ForwardAuthTemplate
metadata:
  name: edge-oauth2-proxy
spec:
  implementation: OAuth2Proxy
  source:
    oci:
      registry: https://ghcr.io
      repository: oauth2-proxy/oauth2-proxy
      digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
  networkRef: {name: edge}
---
apiVersion: incus-ops.io/v1alpha1
kind: AuthPolicy
metadata:
  name: incus-browser
spec:
  type: OIDCLogin
  oidcLogin:
    issuerRef: {name: platform-login}
    pkce: S256
    endpoints: [/oauth2/start, /oauth2/callback, /oauth2/sign_out]
    requireAccessToken: true
    onUnauthorized:
      redirect:
        matches:
          - methods: [GET]
            path: {type: StartsWith, value: /ui/}
        returnTo: OriginalURI
      otherwise: {status: 401}
    forwardAccessToken:
      - ruleName: api
        backendRef: {name: console-api}
```

OAuth2 Proxy implements the OIDC login flow in this deployment. Provision one OAuth2 Proxy instance
per Ingress with an `OIDCLogin` policy and require exactly one public hostname. Each instance has its own client registration, callback URL,
host-scoped cookies and session state. All browser sessions require the
adapter's successful session-check result. An absent
`requireAccessToken` permits a session without access-token export. The
adapter implements session
checks with `GET /oauth2/auth`, strips caller Authorization from its
session and endpoint requests, and preserves session cookies on successful
checks and login challenges. Incus requires a successful check with a
confirmed access token. A successful response without that token ends with
401. The API rule and backend must both match the forwarding grant. A
missing rule or mismatched backend invalidates the binding. The session
adapter inserts the trusted token for that grant. PKCE `S256` is optional
client behavior that must be enforced when configured.

For an external issuer, `auth.forwardAuth.clientSecretRef` binds to an existing
registration. The Secret supplies the logical outputs `client-id` and, for
a confidential client, `client-secret`. The registration must allow the
callback derived from the bound HTTPS listener and the public hostname.
The external issuer owns registration and credential rotation. The
browser-session runtime receives only granted outputs. Caddy JSON and
reconciliation status contain no OIDC client credentials.

### Browser-session settings and runtime ownership

The AuthProvider declares the expected issuer. Use discovery where it
matches the supported deployment. Permit typed endpoint overrides for
existing issuer setups that require them. AuthPolicy declares requested
scopes, PKCE, nonce verification, identity requirements such as group and
email membership, redirect behavior and token export. Document how group
and email requirements combine. Cookie lifetime, refresh and SameSite
can use reviewed OAuth2 Proxy options. Ingress auth binds the client
registration and an independent cookie Secret output
(`auth.forwardAuth.session.cookieSecretRef: {name, key}`). An optional
`auth.forwardAuth.session.cookieName` selects the session cookie name.
The public hostname and listener determine the callback URL and host
cookie scope.

Token export names the token type and grants it to a specific rule and
backend. Confirm the issuer and audience accepted by the origin for the
actual exported token. Dex documents cross-client audience scopes for ID
tokens. The existing Incus route receives the access token from OAuth2
Proxy. Verify the complete login and authenticated Incus API request
before migration. Home Assistant uses its own client with no Incus API
audience and no token export.

**Runtime source.** The proposed authoring model derives an OAuth2 Proxy
workload from each Ingress that binds an `OIDCLogin` policy. The Ingress controller
produces desired Instance and configuration artifacts and reconciles them
through the existing Incus lifecycle and broker. Caddy uses the computed
internal address. These artifacts are generated state and require no
second user-authored Instance manifest in the normal case. Use stable
ownership tied to the source Ingress and expose the workload reference in
read-only status. Explicit adoption is required to reuse an existing
instance. The existing external Metrics auth service is still a separately
managed backend.

The proposed `ForwardAuthTemplate` supplies the runtime implementation,
pinned image, network, and any allowed placement and lifecycle settings.
An Ingress with an `OIDCLogin` policy selects the template explicitly
through `auth.forwardAuth.templateRef`. The policy selects the OIDC
AuthProvider through `oidcLogin.issuerRef`. The validator requires the
`forwardAuth` block for `OIDCLogin` and rejects it for `ExternalBearer`.
Several Ingresses can reference the same policy and template. Each
Ingress still has its own generated workload. The browser-session adapter builds the process configuration,
secret grants and callback binding. The IngressProvider receives the
resolved auth endpoint when rendering Caddy. Instance settings live in
the template.

The example digest and network are illustrative. Reuse existing Instance
field shapes for runtime inputs when they have the same meaning. The exact
allowed placement and lifecycle fields and the adoption shape remain open.
Incus Running and broker ACK establish
infrastructure convergence. Ingress activation additionally checks auth
readiness and issuer reachability. The controller does not grant itself
restart, rebuild, or prune permission through generated resources. See
[reconciliation and ownership](../architecture/RECONCILIATION.md).

## Coverage of the existing ingress

| Case | Required composition and behavior |
| --- | --- |
| Dex | An Ingress with one catch-all IngressBackend and no auth or pipeline. Use the internal resolver declared on that IngressBackend. |
| Metrics | A pipeline orders `selectRoute` with a 404 on miss, `authenticate`, then `forwardSelectedRoute`. Rules allow only the existing read endpoints with GET or POST. `AuthPolicy.spec.externalBearer` requires `backendRef`, `checkPath`, `tokenHeader`, and `identityResponseHeader`. It presents the extracted token as a bearer token without cookies, requires identity from the check response, and returns 401 for a missing token or 403 for missing verified identity after a successful check. The metrics IngressBackend strips auth and identity headers and cookies. |
| Incus and Preview | Both use the pipeline above. An authenticated Preview request outside the UI and API routes receives 404. Compression applies only to matching successful CSS/JS responses. The API IngressBackend preserves Host, strips cookies and the incoming Incus OIDC header, and verifies origin TLS. |
| Home Assistant | `Ingress.spec.tls.clientAuthentication: {mode: VerifyIfPresented, caFileRef: {name: ha-device-ca}}`. Its `OIDCLogin` policy may set `acceptVerifiedClientCertificate: true`, valid only with certificate verification on the bound host. OAuth endpoints precede the auth step. Without a verified certificate, a browser session is required. Its redirect match is a GET accepting HTML, with return path `/`. The application IngressBackend filters only the session cookie and its related fragments. It receives no browser access token. Under the new model this Ingress gets its own OAuth2 Proxy and session. |

### Additional profiles

These manifests complete the routing examples. The existing external
metrics check is declared as an IngressBackend. In the example Home Assistant
uses another existing external OIDC registration.

```yaml
apiVersion: incus-ops.io/v1alpha1
kind: Ingress
metadata:
  name: dex
spec:
  providerRef: {name: public-https}
  hostnames: [login.example.com]
  rules:
    - backendRefs: [{name: dex}]
---
apiVersion: incus-ops.io/v1alpha1
kind: IngressBackend
metadata:
  name: dex
spec:
  host: dex.internal.example
  port: 5556
  scheme: HTTP
  resolvers: [192.0.2.54]
---
apiVersion: incus-ops.io/v1alpha1
kind: Ingress
metadata:
  name: metrics
spec:
  providerRef: {name: public-https}
  hostnames: [metrics.example.com]
  pipelineRef: {name: metrics-authorization}
  auth:
    policyRef: {name: metrics-bearer}
  rules:
    - matches:
        - methods: [GET, POST]
          path:
            type: RegularExpression
            value: '^/api/v1/(query|query_range|query_exemplars|series|labels|label/[^/]+/values|metadata|status/buildinfo)$'
      backendRefs: [{name: metrics}]
---
apiVersion: incus-ops.io/v1alpha1
kind: IngressPipeline
metadata:
  name: metrics-authorization
spec:
  steps:
    - selectRoute:
        onNoMatch: {status: 404}
    - authenticate: {}
    - forwardSelectedRoute: {}
---
apiVersion: incus-ops.io/v1alpha1
kind: AuthPolicy
metadata:
  name: metrics-bearer
spec:
  type: ExternalBearer
  externalBearer:
    backendRef: {name: metrics-auth}
    checkPath: /oauth2/auth
    tokenHeader: X-Id-Token
    identityResponseHeader: X-Auth-Request-Email
---
apiVersion: incus-ops.io/v1alpha1
kind: IngressBackend
metadata:
  name: metrics-auth
spec:
  host: metrics-auth.internal.example
  port: 4180
  scheme: HTTP
---
apiVersion: incus-ops.io/v1alpha1
kind: IngressBackend
metadata:
  name: metrics
spec:
  host: metrics.internal.example
  port: 8428
  scheme: HTTP
  resolvers: [192.0.2.54]
  requestHeaders:
    delete: [Authorization, X-Id-Token, Cookie, X-Metrics-Verified-Email]
---
apiVersion: incus-ops.io/v1alpha1
kind: Ingress
metadata:
  name: homeassistant
spec:
  providerRef: {name: public-https}
  hostnames: [ha.example.com]
  pipelineRef: {name: ha-authorization}
  auth:
    policyRef: {name: ha-browser-or-device}
    forwardAuth:
      templateRef: {name: edge-oauth2-proxy}
      clientSecretRef: {name: ha-oidc-client}
      session:
        cookieSecretRef: {name: ha-oidc-client, key: cookie-secret}
  tls:
    clientAuthentication:
      mode: VerifyIfPresented
      caFileRef: {name: ha-device-ca}
  rules:
    - backendRefs: [{name: homeassistant}]
---
apiVersion: incus-ops.io/v1alpha1
kind: IngressPipeline
metadata:
  name: ha-authorization
spec:
  steps:
    - authEndpoints: {}
    - authenticate: {}
    - selectRoute:
        onNoMatch: {status: 404}
    - forwardSelectedRoute: {}
---
apiVersion: incus-ops.io/v1alpha1
kind: AuthPolicy
metadata:
  name: ha-browser-or-device
spec:
  type: OIDCLogin
  oidcLogin:
    issuerRef: {name: platform-login}
    endpoints: [/oauth2/start, /oauth2/callback, /oauth2/sign_out]
    acceptVerifiedClientCertificate: true
    onUnauthorized:
      redirect:
        matches:
          - methods: [GET]
            headers:
              - {name: Accept, type: Contains, value: text/html}
        returnTo: /
      otherwise: {status: 401}
---
apiVersion: incus-ops.io/v1alpha1
kind: IngressBackend
metadata:
  name: homeassistant
spec:
  host: ha.internal.example
  port: 80
  scheme: HTTP
  resolvers: [192.0.2.54]
  requestCookies:
    removeByNameRegex: '^__Host-ha_session(_[0-9]+|_csrf)?$'
```

The example deployment supplies the referenced edge Instance, CA Files
and credential Secrets separately. Each Secret is resolved by the existing
project-scoped contract.

An IngressBackend can use `requestCookies.removeByNameRegex` for the Home Assistant
cookie filter. The matching and encoding of the request path, redirects, and
cookie parsing must be verified against the old proxy, particularly trailing
slashes and segmented cookies. Browser redirects use host-local return paths.
The OAuth check response and its explicitly copied fields are the input to
identity decisions. Caller-provided identity headers cannot satisfy them.

## Validation, status and activation

Validate shape, types and allowed combinations using the shared strict decoder.
Then validate the project snapshot for reference resolution, hostname conflicts,
policy parameters, capability support and protected paths. The renderer
validates a complete deterministic candidate against the target Caddy build,
modules and file references before activation. Invalid candidates leave the
previous configuration active.

Read-only reconciliation status distinguishes candidate validation, resolved
references, activation and readiness. It identifies the evaluated snapshot,
the active configuration revision, the effective pipeline and auth binding,
and an actionable failure reason. A rejected candidate can coexist with a
healthy previous active revision.

Keep the Caddy admin endpoint disabled. Activate through the existing
instance lifecycle. Read back the active configuration identity and check
readiness before reporting successful activation. Restarting can
interrupt connections. A reload interface requires a separate decision.

On first boot with managed Dex, start Dex and its verified registrations
before activating dependent browser sessions. The IngressProvider can
activate a complete bootstrap configuration that serves the issuer and
returns 503 for protected traffic that depends on unready auth runtimes.
Once OAuth2 Proxy can reach the public issuer and the required auth
checks pass, activate the full candidate. Existing working routes stay
active during updates until a replacement is ready. Both phases use the
same single writer and validated revision model.

Render static registrations declaratively for managed Dex with a stable
client identity per Ingress. The external-issuer contract uses existing
registrations. Rotate client credentials explicitly and preserve the
previous working registration or credential during the verification
window when the issuer supports overlap. Otherwise plan a coordinated
cutover with a verified recovery path. Preserve the cookie secret over
normal updates and restarts. Intentional cookie secret rotation may
require users to sign in again.

Preserve the previous proxy configuration and a compatible auth path
through activation. If activation or readiness fails, restore and verify
the working configuration and dependencies. Report recovery failure
explicitly. A proxy-only rollback cannot recover a credential that the
issuer has already revoked.

## Design review and open boundaries

- [Kubernetes API conventions](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md)
  inform reference names and the desired/observed split.
  [Structural schema guidance](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/)
  and [API validation conventions](https://kubernetes.io/docs/reference/using-api/declarative-validation/)
  inform typed alternatives and explicit list semantics. Incus Ops retains its own decoder and ownership model.
- [Gateway API policy attachment](https://gateway-api.sigs.k8s.io/geps/gep-713/)
  documents the discoverability and precedence costs of overlapping policies.
  Explicit consumer bindings and effective-status reporting address those costs.
  [BackendTLSPolicy](https://gateway-api.sigs.k8s.io/reference/api-types/policy/backendtlspolicy/)
  supports separating origin identity and trust from listener TLS.
- [Envoy Gateway SecurityPolicy and OIDC](https://gateway.envoyproxy.io/latest/api/extension_types/)
  provide precedents for explicit client references, login behavior and optional
  token forwarding. The rule-and-backend grant narrows forwarding to the
  intended application target.
- [AIP-203](https://google.aip.dev/203) and [AIP-180](https://google.aip.dev/180)
  inform required, optional and output-only fields and compatibility for defaults.
  [Flux reconciliation status](https://fluxcd.io/flux/components/kustomize/kustomizations/)
  provides a precedent for separating the evaluated revision from successful apply and health.

The managed Dex profile and forward-auth template still need exact
versioned schemas. Validate adoption, the rollout of the generated
configuration, and retirement of the old Caddyfile under the existing
lifecycle and single-writer rules. Verify path and auth equivalence with
the target builds before migration.

Retain the initial single backend per rule. Add explicit weights only
when a canary needs them, preserving current single-backend semantics
and checking credential grants against each destination. Enable
cross-project references only with explicit grants from the target
owner. Future TCP and TLS routing use protocol-specific rule types and
provider capability checks.

A hand-written Caddyfile can express the current behavior. A semantic manifest
contract retains deterministic rendering and explicit validation across proxy
implementations. A general middleware graph increases the paths that must be
reviewed for auth bypass. Typed phases bound that validation problem.
