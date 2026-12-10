# ADR-036 — Unified Ingress authoring for native gateway routes

**Status:** Proposed. [#407](https://github.com/sphr2k/incus-ops/issues/407) tracks the API, implementation and qualification. This ADR does not authorize a production migration or assert support for a transport variant.

## Context

[ADR-029](029-standalone-envoy-gateway.md) keeps Envoy Gateway responsible for routing and policy enforcement. [ADR-034](034-manifest-mapping.md) lets native route documents live beside the app they expose. Co-location solves ownership in Git, but authors still have to connect the listener, routes, auth policies and credential handling by hand. The useful idea from historical [PR #225](https://github.com/sphr2k/incus-ops/pull/225) was to author that exposure as a unit, not to operate a custom proxy stack.

## Decision

Introduce one project-scoped `incus-ops.io/v1alpha1` **`Ingress`** kind for app-owned incoming traffic. It binds to one existing Gateway listener and selects exactly one variant: `http`, `tcp`, `udp`, or `tlsPassthrough`. This is not the Kubernetes `Ingress` API. HTTP/3 is HTTP here; enabling it is listener infrastructure, not a UDP route.

| Variant | Claim within the target listener | Native output |
| --- | --- | --- |
| `http` | One exact hostname with one or more named routes | `HTTPRoute` and route-scoped policies |
| `tcp` / `udp` | The entire compatible listener | `TCPRoute` / `UDPRoute` |
| `tlsPassthrough` | One exact SNI hostname; TLS terminates at the backend | `TLSRoute` |

`spec.manifestMappingRef` selects a same-project `ManifestMapping`. `spec.listenerRef` identifies the native Gateway by namespace, name and required listener `sectionName`. The Gateway reference is in the foreign document namespace, not the Incus project namespace. Initial authoring uses one native namespace per Ingress, taken from this reference; generated objects and their named refs stay in that namespace. TCP and UDP on the same numeric port use distinct listeners and Ingress objects. Distinct SNI names can share a passthrough listener. Gate each variant on the supported standalone Envoy Gateway release and route/backend combination; do not lower an unsupported variant to another protocol.

### HTTP and credentials

- `http.routes` is a map keyed by the emitted `HTTPRoute` name. Every route explicitly selects `auth: "None"` or an entry in `http.authProfiles`. `None` means no gateway authentication on that route, not that the origin accepts unauthenticated requests. It is not a request to override an inherited native policy; reject conflicting policy attachments for a managed route.
- A route uses either a `backendRef` shortcut for a `/` catch-all to an existing native Envoy Backend, or native Gateway API `rules`. Keep native matches, rule order, filters, direct-response and redirect mechanisms, and backend references. Do not define a second precedence algorithm, filter DSL, or middleware graph. A named profile can bind multiple routes on the host without creating separate browser sessions by construction. A route may also request an explicit `requestTimeout`, which generates a route-targeted `BackendTrafficPolicy`.
- Profiles are local, named discriminated variants: browser `oidc`, `jwt` with issuer/audience and claim authorization, `apiKey`, or verified-client-certificate `mtls`. An OIDC profile explicitly selects the issuer/endpoints, client ID and projected consumer Secret. The callback is derived from the HTTPS host and callback path; validate it against the chosen Dex registration in the deployment's CI, without changing registrations. For mTLS, the operator owns client CA and validation on the listener; the route policy requires a verified client certificate and does not fall back to OIDC. No free-form auth composition.
- Authentication at the listener or route does not authorize credential transfer to an origin. OIDC audience is not permission to forward a token. Forwarding requires a separate binding to a named route **and** native backend identity. Envoy currently enables access-token forwarding on the whole OIDC policy. Only emit it when the policy's complete set of proxy destinations is statically known and exactly authorized by the bindings; reject broader scope rather than silently forwarding or splitting a shared session. A shared UI/API policy with different token needs requires pinned data-plane proof of a narrower implementation, or an explicitly approved redesign. Do not infer safety from a request-header removal alone. Native request credential injection stays a separate, explicit filter reference.

### Admission, delivery and ownership

`Ingress` is a typed source resource, not a controller or a native Incus object. After rendering, shared source admission strictly decodes it and expands it deterministically. Local validation, rendering and reconciler admission use the same path. Preserve emitted document identities across file moves and authoring-only migrations. Require generated non-sensitive documents to match the selected mapping **uniquely** under ADR-034; do not bypass label selectors or fall back to another mapping. Check the referenced listener and protocol in that consumer's native bundle. Reject duplicate output identities and overlapping host/listener claims against both other Ingress objects and authored native routes in the same consumer, including wildcard or unspecified native host bindings. Disjoint native routes can coexist; collision checks are not a general Gateway API interpreter.

An Ingress owns its emitted routes and policy bindings, not the Gateway, Backends, standalone proxy process, certificate issuance, DNS, or secret authorization. Put listener and shared infrastructure with the Gateway; keep the Ingress beside its app. Native Backends, origin TLS policies, credential filters and application-specific responses remain first-class inputs, not nested copies. `Configuration` retains sole ownership of the delivered file tree; `Instance.configurationRefs` associates it with the consumer. Envoy still owns Gateway API policy semantics, xDS, and runtime acceptance. No OAuth2 Proxy, new controller, second writer or provider plugin framework.

A native Secret *name* used by an OIDC or API-key policy is safe to project with the policy; its value is not. A JWT claim match based on a private value instead produces a structured policy template. Project it only via an explicit `Configuration` tree entry referencing the same-project Ingress and policy by name, in the same consumer tree as the mapped routes. Send the value reference through existing broker authorization and materialization, never through `ManifestMapping`. Require one projection for each such policy and reject missing, duplicate, or mismatched bindings. Check collisions across both file branches by native document identity. No value resolution during render, no new grants, and no secret-bearing public output or state. Route/policy intent is admitted together; consumer acceptance and fail-closed behavior still need data-plane evidence.

## Alternatives

- **Native documents plus templates only:** no public API change, but templates do not give the app a stable exposure identity or check ownership across routes and policies.
- **Separate kinds per protocol:** clean individual schemas, but duplicate binding, collision and delivery contracts. A strict union preserves the schema distinctions under one kind.
- **Revive the Caddy compiler or wrap the entire Gateway API:** gives a broader authoring surface at the cost of duplicating routing semantics, policy evaluation or workload lifecycle. Keep native rules and Envoy ownership instead.

## Consequences

This extends ADR-029's native-only *authoring* decision with an opt-in typed source; it preserves ADR-029's runtime boundary and ADR-034's native passthrough and material-delivery contract. [Synthetic authoring examples](examples/036-ingress-authoring.md) show the common case and the less obvious ownership boundaries. HTTP coverage means every current route is expressible, not that all referenced native objects disappear. Migration must compare the complete effective native bundle and distinguish authoring changes from intentional security changes. [#407](https://github.com/sphr2k/incus-ops/issues/407) owns qualification and evidence; production cutover belongs to the deployment repository.
