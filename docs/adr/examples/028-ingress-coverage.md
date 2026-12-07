# ADR-028 — Coverage and compatibility

This is a synthetic counterpart of the existing five-host Caddy, OAuth2 Proxy
and Dex deployment. It deliberately contains no private configuration values.
[Manifest example](028-opinionated-ingress.yaml). It illustrates a proposed
API, not an accepted schema or a verified deployment. Issue #219 owns
implementation acceptance.

## Behavior mapping

| Existing behavior | New representation / compiler responsibility |
| --- | --- |
| HTTPS only, h1/h2/h3, strict SNI/Host, wildcard DNS-01 with propagation delay and resolver | IngressProvider.listener; retain persistent Caddy data. No automatic HTTP redirect. |
| Unknown wildcard host | Explicit host routing, 404 when TLS succeeds. |
| Metrics GET/POST on read API allowlist; other routes 404 before auth | Metrics Ingress rule with RE2 and methods; fixed bearer miss semantics. |
| X-Id-Token as bearer, no cookie, missing token 401 | OIDCBearer tokenHeader, compiler creates isolated auth subrequest. |
| External Cloudflare OIDC issuer, RS256, no login fallback, allowed-email file in tmpfs | ExternalOIDC and OIDCBearer; expected audience clientID, explicit Secret output, generated isolated OAuth2 Proxy. |
| 202 with verified email required; missing email 403 | Fixed bearer contract; never accept caller identity. Strip auth-owned headers and cookies upstream. |
| Metrics upstream DNS resolver | Backend resolvers. |
| Console/Preview separate sessions, client IDs, cookies | Shared console-login policy and ForwardAuthTemplate, independent Ingress.auth.forwardAuth bindings and generated runtimes. |
| Explicit Dex authorization/token/JWKS/userinfo endpoints | AuthProvider.dex.endpoints. |
| Scope with Incus audience; Workspace group and email domain; S256 and nonce; secure host cookies, 30m lifetime, 3m refresh | OIDCLogin policy, fixed adapter security options and per-host cookie name. |
| OAuth2 start/callback/sign-out; no caller Authorization to auth | Fixed reserved endpoints and compiler header handling. |
| Console/Preview landing paths, logout, signed-out body, other /oidc/ denied | Public terminal rules; match exact slash semantics; no public origin proxy. |
| Browser GET /ui/ login redirect, preserve original URI; other unauthorized 401 | loginRedirect; safe local return URI. |
| 202 with access token required; refresh Set-Cookie copied | requireAccessToken and fixed auth-result handling; no fall-through on missing token. |
| Console catch-all to Incus origin; Preview /ui/ to preview app and /1.0 segment match to Incus; otherwise 404 after auth | Ordered route rules, fixed login miss semantics. |
| Preview UI receives no credentials; Incus gets trusted token, not original Authorization/Cookie/Incus ID token | Ingress.auth.forwardAccessToken grants the named rule AND backend; backend header removals and fixed credential isolation. |
| Incus upstream TLS server name, pinned CA, preserve Host | Incus backend TLS and requestHeaders. |
| Cache-Control no-store; only successful CSS/JS UI asset compression | responseHeaders and compression. |
| Dex direct ingress and resolver | Public Ingress, catch-all backend. |
| HA client certificate optional but verified by dedicated CA, otherwise browser session | Host TLS VerifyIfPresented, login acceptVerifiedClientCertificate. Reject invalid certificate at handshake. |
| HA OAuth endpoints before device bypass; GET Accept text/html redirects to root, other unauthorized 401 | Reserved endpoints then login policy with header selector and fixed return path. |
| HA app receives its own auth and cookies but not ingress session cookie/fragments/CSRF | Fixed session-cookie removal; preserve unrelated headers and cookies. |
| HA browser and native app/WebSocket | Preserve HTTP upgrades, streaming, native application auth; integration verification. |
| Dex SQLite, retained signing keys and refresh state | Existing Dex Instance + retained volume, native config.storage. |
| Dex native Incus public client, LAN callback, device callback and public callback | Native staticClients with public client and all redirect URIs. |
| Separate confidential console and preview clients; cross-client audience | Generated client registrations; explicit native trustedPeers; HA receives no Incus audience grant. |
| Dex Workspace connector scopes, allowedGroups, current email-verification exception | Reviewed native connector block + typed credential refs; restricted upstream Access policy remains external prerequisite. |
| Dex 5m ID token, 30m absolute refresh lifetime; auth code, refresh, device grants; global PKCE off | Native expiry/oauth2; preserve pinned patched image. Browser clients independently require S256. |
| Incus native CLI device login, LAN browser, audience and group scriptlet | Existing Incus server OIDC configuration and authorization remain outside ingress compiler. No automatic server changes. |
| Existing DNS publication, transport and preview container | Existing Instance DNS, platform templates and ADR-027; no new DNS publication semantics. |

## Explicit differences requiring migration approval

HA currently shares the console OAuth2 Proxy and confidential Dex client
while cookies are scoped by host. The proposal generates an independent HA
client, cookie secret and instance, without the Incus audience. Register it
and verify the HA browser and device flows before changing the old route.
No automatic cutover. Cookie names and credentials in the example are
synthetic; retain existing names and compatible credentials where possible,
and disclose expected re-login. Do not copy Dex signing state or recreate
its retained volume.

The proposed raw-path rejection and reserved auth endpoint handling may be
stricter than the Caddyfile. Verify the differences; no implicit relaxation
for compatibility. Auth transport failures produce 503 rather than leaking
upstream auth content. Caddy admin-off remains the first migration mode;
local Unix socket reload is gated by a separate activation proof.

## Fixture dependencies

The six new resource kinds, Caddy/Dex Instances and persistent volumes are
shown in the example. Existing Network edge, pool workloads, SecretProvider
doppler, CA File origin-ca and device-ca, preview UI, HA and Metrics origins
are supplied by the deployment. DNS publication is still a native Instance
setting. Required logical Secret outputs:

| Secret | Outputs |
| --- | --- |
| edge-dns | token |
| dex-upstream | client-id, client-secret |
| console-auth | client-secret, cookie-secret |
| preview-auth | client-secret, cookie-secret |
| ha-auth | client-secret, cookie-secret |
| metrics-auth | client-secret, cookie-secret, allowed-email |

Secrets may be produced via existing extraction/templates; no secret values
are included. Generated File names edge-caddy-config and dex-provider-config
are resolved at compile time. The Dex Instance explicitly grants only the
referenced connector and generated client secrets. The compiler verifies
that each required grant exists and matches the actual Secret output, and
does not synthesize privileges on an authored Instance. Use stable generated
config variable names derived from canonical client/connector identifiers,
reject collisions, and verify native expansion or the private launch artifact
mechanism before runtime acceptance.

## Verification model

Compare observable requests against the current pinned stack, not merely
rendered text or YAML parse success. Cover a member and nonmember, wrong
issuer/audience, expired and missing tokens, caller identity spoofing, a
202 without access token/identity, missing or invalid cert, HA certificate
and browser paths, multiple Set-Cookie values, refresh, logout, origin
headers, backend TLS trust and unknown hosts. Check raw ambiguous paths
(including encoded slash, dot segments, mixed case, trailing slash and
double escaping) with both proxy and origin. Exercise HTTP/1.1, HTTP/2,
HTTP/3 and WebSocket upgrades. Verify native Incus CLI device login and TLS
recovery access; ensure the existing Dex data is retained.

Inject failures: duplicate host/client, generated name collision, missing rule
or mismatched token grant, same-name backend retargeting, effective CA and
route match changes, unready issuer, unavailable auth runtime, credential
mismatch, activation
failure, interrupted reconciliation, deliberate route/permission revocation
and attempted rollback. A rejected candidate must not replace active config;
an accepted revocation must not restore revoked access. Inspect actual
runtime configuration identity and status, not merely a successful restart.
Verify candidate expansion precedes full graph validation and atomic publication;
reject incomplete graphs without advancing ActiveRevision. Runtime address
resolution and auth readiness must not mutate the accepted desired snapshot.

The example can be parsed and reference-checked before implementation.
Schema validation, Caddy JSON adaptation, OAuth2 Proxy/Dex compatibility,
native activation and runtime equivalence cannot be claimed from this
design-only fixture.
