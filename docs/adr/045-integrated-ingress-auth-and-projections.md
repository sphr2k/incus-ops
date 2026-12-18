# ADR-045 — Integrated Ingress authentication patterns and Dex/DNS/credential projections

**Status:** Proposed ([#687](https://github.com/sphr2k/incus-ops/issues/687): [#683](https://github.com/sphr2k/incus-ops/issues/683), [#684](https://github.com/sphr2k/incus-ops/issues/684), [#685](https://github.com/sphr2k/incus-ops/issues/685), [#686](https://github.com/sphr2k/incus-ops/issues/686)). Extends [ADR-029](029-standalone-envoy-gateway.md), [ADR-034](034-manifest-mapping.md), and [ADR-036](036-unified-ingress.md) without introducing new runtime roles or a dedicated Dex CRD.

## Context

[ADR-029](029-standalone-envoy-gateway.md) replaced the retired Caddy + OAuth2-Proxy compiler proposal with standalone Envoy Gateway as an ordinary managed OCI workload. [ADR-036](036-unified-ingress.md) introduced the typed `Ingress` source resource so routes and auth policies can live beside the workload they expose.

Production rollouts of multi-client workloads (such as an OIDC-protected management dashboard alongside API-key endpoints, and an AI bot serving both a stateful cookie-authenticated browser UI and a header/Bearer-authenticated mobile/desktop app on the same hostname) exposed four remaining gaps between single-resource workload authoring and actual operational wiring:

1. **Whole-header `Cookie` stripping breaks stateful web origins behind OIDC ([#683](https://github.com/sphr2k/incus-ops/issues/683)):**
   On any hostname where at least one route selects `oidc`, ADR-036 attaches `RequestHeaderModifier: remove: ["Cookie"]` to every route on that host so Envoy Gateway's hostname-scoped OIDC cookies (`OauthHMAC-*`, `IdToken-*`, `AccessToken-*`, `RefreshToken-*`) never leak to the origin. That works for stateless or header-injected origins (`incus`, `cliproxy-dashboard`, `clirelay-dashboard`), but breaks web applications that maintain their own cookie-backed browser session (e.g. `better-auth.session_token` with `credentials: "include"`).
2. **Dual `OIDC + API-Key` exposure and gateway credential wiring are split and repetitive ([#684](https://github.com/sphr2k/incus-ops/issues/684)):**
   Serving browser traffic via Dex OIDC while letting mobile/desktop clients authenticate with `X-Api-Key` (keeping their own `Authorization: Bearer` session token untouched) requires hand-authoring two `HTTPRoute` entries with regex header matching (`X-Api-Key: .+`), manually stripping `X-Api-Key` before proxying, and hand-authoring Kubernetes `v1/Secret` fragments inside the central Gateway `Configuration`.
3. **Dex OIDC `redirectURIs` require manual duplication ([#685](https://github.com/sphr2k/incus-ops/issues/685)):**
   Even when Dex runs as a GitOps-managed `Instance` + `Configuration`, every OIDC `Ingress` requires manually repeating `https://<hostname><callbackPath>` in Dex's `staticClients[].redirectURIs`. Omitting that edit produces `Unregistered redirect url` at login time. Conversely, adding a dedicated `kind: Dex` controller/CRD would violate ADR-029 and ADR-030 by coupling `incus-ops` to a single identity provider's full schema and lifecycle.
4. **Public `Ingress` hostnames require duplicate DNS declarations ([#686](https://github.com/sphr2k/incus-ops/issues/686)):**
   Every `http` or `tlsPassthrough` `Ingress` hostname must be repeated under `Instance.spec.dns` on the Gateway `Instance`, leaving routes active without a DNS record whenever the central list is forgotten.

## Decision

Keep `reconcile` and `broker` as the only permanent runtime roles, keep Envoy Gateway and Dex as ordinary managed `Instance` + `Configuration` workloads, and close all four gaps through deterministic source/configuration projections from `Ingress`:

### 1. Selective gateway cookie stripping on OIDC hosts ([#683](https://github.com/sphr2k/incus-ops/issues/683))

- Keep `cookieIsolation: "StripAll"` (whole-header `Cookie` removal across the OIDC host) as the default.
- Add opt-in `cookieIsolation: "StripGatewayOnly"` on `Ingress.spec.http.authProfiles.<name>.oidc` (with optional per-route override where multiple origins share a host).
- `"StripGatewayOnly"` lowers to a deterministic Envoy Gateway native filter (qualified against the pinned Envoy Gateway / Envoy release) that parses inbound `Cookie` pairs, removes Envoy Gateway's OIDC cookies (`OauthHMAC-*`, `IdToken-*`, `AccessToken-*`, `RefreshToken-*`), forwards remaining application cookies intact, and removes the `Cookie` header completely when no application cookies remain.
- **Invariant:** Gateway OIDC session cookies never reach an origin under either mode; malformed cookie segments fail closed by stripping the offending or ambiguous gateway cookie material.

### 2. First-class `OIDC + API-Key` dual auth and `ingressGeneratedRef` secret projection ([#684](https://github.com/sphr2k/incus-ops/issues/684))

- **Declarative API-key bypass on OIDC routes:**
  Allow an `oidc` profile or route to name an `apiKey` bypass profile (`apiKeyBypass: "<apiKey-profile>"`). Compilation deterministically emits:
  1. A higher-precedence `HTTPRoute` matching presence of any declared header in the `apiKey` profile, bound to `apiKeyAuth`, stripping the consumed API-key header(s) before proxying while preserving upstream `Authorization` (e.g. application `Bearer` tokens).
  2. The browser `oidc` fallback route on the same path/backend rules.
- ** Inbound API-key hygiene:**
  Routes using an `apiKey` profile strip their consumed `apiKey.headers` before proxying by default (`forwardCredentials: false`), matching OIDC session-cookie hygiene unless explicit forwarding is requested.
- **Direct `secretRef` credentials & mapping-scoped Gateway projection:**
  Allow `apiKey` and `oidc` profiles in `Ingress` to declare credentials via `valueFrom.secretRef` directly:

```yaml
authProfiles:
  app-apikey:
    apiKey:
      headers: ["X-Api-Key"]
      credentials:
        app-key:
          valueFrom:
            secretRef:
              provider: "doppler"
              key: "APP_API_KEY"
  app-oidc:
    oidc:
      issuer: "https://dex.example.test"
      authorizationEndpoint: "https://dex.example.test/auth"
      tokenEndpoint: "https://dex.example.test/token"
      backendRef: { name: "dex" }
      clientID: "web-ingress"
      clientSecret:
        valueFrom:
          secretRef:
            provider: "doppler"
            key: "WEB_INGRESS_OIDC_CLIENT_SECRET"
      cookieIsolation: "StripGatewayOnly"
      apiKeyBypass: "app-apikey"
```

  In the Gateway `Configuration` tree, a single mapping-scoped structured entry materializes all broker-authorized sensitive documents (`v1/Secret` objects and private-claim `SecurityPolicy` templates) emitted by `Ingress` resources targeting that `ManifestMapping`:

```yaml
files:
  "/dev/shm/envoy-gateway/resources":
    activation: "Restart"
    tree:
      native:
        manifestMappingRef:
          name: "envoy-native"
      generated:
        ingressGeneratedRef:
          manifestMappingRef:
            name: "envoy-native"
```

  Authorization remains 100% static and revision-fenced: `Instance -> Configuration -> ingressGeneratedRef(ManifestMapping) <- Ingress -> SecretRef(SecretProvider)`. Secret values never appear in `incus-ops render` or in `native` mapped documents. Existing explicit `credentialRefs`, `clientSecretRef`, and per-policy `ingressPolicyRef` remain valid when fine-grained sharing (such as a shared OIDC client secret across many Ingresses) is preferred.

### 3. Projecting `Ingress` OIDC callbacks into Dex's `Configuration` ([#685](https://github.com/sphr2k/incus-ops/issues/685))

- **No `kind: Dex` resource:** Dex is a singleton identity workload per deployment, whereas `Ingress` abstracts dozens of routes. Keeping Dex as an ordinary `Instance` + `Configuration` avoids coupling `incus-ops` to Dex connector schemas, storage backends, or upgrade lifecycles.
- **Structured callback projection:** Within a structured `json` or `yaml` file in `Configuration.spec.files` (such as `/dev/shm/dex/config.json`), a `staticClients` entry can project callbacks from same-project `Ingress` OIDC profiles matching `(issuer, clientID)` alongside any static non-Ingress URIs (such as `/device/callback`):

```yaml
"redirectURIs":
  oidcCallbacksFrom:
    issuer: "https://dex.example.test"
    clientID: "web-ingress"
    extraRedirectURIs:
      - "https://cp.example.test/oauth2/callback"
```

- **Compile-time validation and deterministic output:**
  - Derives `https://<hostname><callbackPath>` from every same-project `Ingress` `oidc` profile matching `issuer` and `clientID`, merges `extraRedirectURIs`, deduplicates, and sorts lexicographically.
  - When any `Configuration` in the project declares `oidcCallbacksFrom` for `issuer`, `incus-ops validate` and Git admission reject any `Ingress` `oidc` profile targeting that `issuer` whose `clientID` has no matching `oidcCallbacksFrom` consumer in the project.
  - Adding or removing an OIDC `Ingress` updates Dex's compiled `Configuration` digest and triggers Dex's normal fenced `Restart` delivery automatically.

### 4. Co-located DNS publication on `Ingress` ([#686](https://github.com/sphr2k/incus-ops/issues/686))

- `Ingress` (`http` and `tlsPassthrough` variants, which claim an exact hostname) may declare an optional `dnsProviderRef: { name: "<dns-provider>" }`.
- During `Set` validation and DNS compilation, `Ingress` DNS claims lower into the same DNS publication set as `Instance.spec.dns`, requiring the `Ingress`'s `ManifestMapping` to be consumed by at least one non-management Gateway `Instance`.
- All existing `DNSProvider` rules apply unchanged: `allowedDomains` scope, zone boundary, `target` and `owner` presence, `A`/`AAAA`/`CNAME` collision rejection, and `incus-ops:<hash>` Cloudflare record ownership and pruning.

## Consequences

- **Single-file workload exposure:** Deploying or retiring an app with public DNS, browser OIDC (with or without stateful origin cookies), and mobile/desktop API-key bypass requires editing only the workload's own manifest file (plus its secrets in the `SecretProvider`), with zero boilerplate edits to central `envoy-gateway` or `dex` manifests.
- **No new control-plane roles or provider CRDs:** Envoy Gateway and Dex remain ordinary OCI `Instance` workloads reconciled through the existing `Configuration` and `Broker` pipelines.
- **Compile-time failure instead of runtime login/DNS surprises:** Missing Dex `clientID` bindings, DNS collisions, and invalid auth combinations fail `incus-ops validate` before commit rather than surfacing as `Unregistered redirect url` or unresolvable hostnames after rollout.
