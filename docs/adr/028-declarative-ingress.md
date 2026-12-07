# ADR-028 — Opinionated ingress and identity configuration

Status: Proposed alternative to PR #220. Design only; #219 remains the
implementation and acceptance tracker after a design is selected.

## Context and decision

The existing deployment interleaves routing, TLS, token verification, browser
sessions and upstream header transformations in one Caddyfile. OAuth2 Proxy
configuration is duplicated and Dex clients are coordinated manually. Preserve
existing functional requirements, not the incidental handler graph.

Introduce six resource kinds: IngressProvider, Ingress, IngressBackend,
AuthProvider, AuthPolicy and ForwardAuthTemplate. A typed deterministic
compiler targets Caddy, OAuth2 Proxy and managed Dex. No IngressPipeline, arbitrary middleware graph,
parameterized policy templates, provider capability matrix or new runtime
orchestrator. Use native types and configuration shapes where practical
(ADR-003). HTTP routing only; WireGuard and termination remain as in ADR-027.

The [complete synthetic example](examples/028-opinionated-ingress.yaml) covers
all five existing hosts. The [behavior matrix](examples/028-ingress-coverage.md)
documents equivalence and deliberate changes, not a second issue tracker.

## Public API

New kinds use incus-ops.io/v1alpha1, strict shared decoding and project-local
references. Reject unknown fields, duplicate keys, unresolved references,
unsupported options and conflicting claims. No implicit inheritance or
cross-project references. Named refs are objects with name; Secret output refs
also require key. Lists are ordered unless defined as sets.

| Kind | Contract |
| --- | --- |
| IngressProvider | One Caddy instance via instanceRef, HTTPS listener and ACME. |
| Ingress | One canonical DNS hostname, providerRef, ordered named rules, optional auth binding, per-host TLS client authentication, public terminal responses/redirects and response settings. |
| IngressBackend | One HTTP(S) destination; optional resolver, verified origin TLS, preserveHost and reviewed request header deletions. |
| AuthProvider | Either ExternalOIDC (issuer, optional endpoint overrides) or Dex (issuer, instanceRef, reviewed native Dex config and connector credential refs). |
| AuthPolicy | One discriminated variant: OIDCLogin or OIDCBearer. Requested scopes, authorization requirements and session behavior. No policy composition. |
| ForwardAuthTemplate | Reusable OAuth2 Proxy runtime settings: implementation, pinned image source, networkRef, storagePool, architecture and allowRestart. No parameters or policy composition. |

Omitting auth means public routing. AuthPolicy does not own credentials, client
identity or placement. Ingress.auth binds policyRef and a required forwardAuth
block for both OIDCLogin and OIDCBearer. The block contains templateRef,
clientID, clientSecretRef, cookieSecretRef and, for login, cookieName.
Initially confidential clients only for these bindings. Cookie name is
explicit and must begin with __Host- for login. Token grants, when needed,
belong to Ingress.auth.forwardAccessToken, not the policy or runtime template.
Bearer runtime receives its independent cookie secret as required by the pinned
OAuth2 Proxy, but accepts no browser session or login fallback.

ForwardAuthTemplate is an independently reusable typed runtime profile,
not a generic templating language. Both auth variants select it explicitly;
all four auth workloads may share it even across Caddy instances. Reuse native
Instance source and network field shapes. No parameters, inheritance, overlays,
arbitrary Instance transforms or overrides of adapter-owned auth settings.
The template cannot grant permissions beyond existing lifecycle authorization.
Listener TLS belongs to the provider, client verification to the host,
origin TLS to the backend.

### Route and response semantics

Each rule has a unique name, optional matches (OR of match objects, each an
AND of its fields) and exactly one backendRef.
Absent matches means catch-all; explicitly empty is invalid. First match wins.
Match fields: methods (set), path (Exact, PathPrefix, StartsWith or RE2
RegularExpression). Login redirect matches additionally support the reviewed
Accept Contains header match. PathPrefix is segment-aware; StartsWith is literal and
preserves the trailing slash. Exact is case-sensitive. Query strings are
excluded from path matching but preserved when forwarded.

Public terminal rules have the same match shape and exactly one redirect or
respond action. Redirects accept only host-local absolute paths, with optional
query, no scheme, authority, backslash or control characters. They never
forward to an application backend. A public rule may not overlap a reserved
auth endpoint. Login endpoints are fixed: /oauth2/start, /oauth2/callback and
/oauth2/sign_out (other /oauth2 paths are denied). Keep the Incus logout
redirect and /oidc/ fallback as explicit public rules. No arbitrary rewrites
or handler ordering.

responseHeaders.set is a reviewed string map; cannot set auth-owned headers
or Set-Cookie. compression accepts a path selector, encodings and reviewed
Caddy-native response matcher. Apply to application responses, not auth
subrequests. Global no-store covers public and auth responses too.

### Fixed request processing

The compiler uses named internal operations, not an authored pipeline.

1. Select the TLS/HTTP host and check SNI and Host consistency. Unknown host
   returns 404 if TLS succeeds. Client certificate verification is negotiated
   per SNI host.
2. Reject malformed or ambiguous paths before path-based policy/routing
   (see Path safety below).
3. Apply public terminal rules, then reserved login endpoints.
4. Select a rule without forwarding. For public or bearer ingress return
   404 immediately on miss. For login ingress authenticate even on a miss,
   then return 404 if authorized and unmatched. This preserves current
   Preview vs Metrics behavior without a configurable pipeline.
5. Enforce the single host policy. Login accepts a verified TLS certificate
   as an alternative only when explicitly enabled and the host has a matching
   trust policy. Such a certificate does not supply an OIDC token; prohibit
   this alternative when a policy requires a token or a rule forwards one.
6. Build origin headers from the original application request and trusted auth
   result. Forward only an authorized selected route. Strip auth-owned
   credentials/identity before injecting trusted credentials. No caller
   identity or stale auth result. Failed checks are terminal. Preserve
   streaming and WebSocket upgrades.

OIDCLogin declares requireAccessToken, allowedGroups, emailDomains, scopes,
PKCE (S256), nonce verification and loginRedirect (match methods/path/header
Accept Contains; returnTo OriginalURI or a fixed local path). Successful
OAuth2 Proxy session check is 202. Require nonempty trusted access token if
requested. On 401 redirect only matching browser requests; otherwise 401.
Unexpected statuses, timeouts and transport errors fail closed (503);
deliberate upstream denial is 403. Copy legitimate session Set-Cookie response
fields including multiple cookies and refresh. Require at least one configured
allowed group and an allowed email domain when both restrictions are present;
verify actual conjunction semantics on the pinned build. Do not expose internal check
endpoints. Remove caller Authorization from auth requests. For Incus replace
it only on the selected token-forwarding route; non-token routes never receive
the ingress-derived token. When requireAccessToken is true, strip original
Authorization from every application route. Otherwise preserve application
Authorization (HA needs it). Remove ingress session cookies (including
fragments and CSRF variants), not unrelated application cookies.
Backend requestHeaders.delete allows additional removal but cannot conflict
with generated trusted headers.

### Access-token forwarding grants

Ingress.auth.forwardAccessToken is an optional set of explicit grants, each
with ruleName and backendRef. Absence means no export. For each grant the
named rule must exist exactly once in this Ingress and reference precisely
the granted backend. Reject duplicate grants, missing rules, target
mismatches, public/bearer policies, certificate alternatives and policies
without requireAccessToken. A route-only boolean is not supported. The
compiler injects only the trusted access token after successful OIDC session
validation and only when both the selected rule and resolved backend match.

A name is not a security identity for the destination. Compare the effective
grant against the last explicitly authorized effective grant, not merely the
last accepted Git snapshot: changes to destination host/port/scheme,
TLS server identity or trust material, request Host behavior, effective DNS
resolution configuration, route matching or rule precedence, issuer/audience
or token forwarding semantics require explicit security-change approval
through the existing ownership/operation policy before activation. For
initial grants and broadening or retargeting grants, require approval bound
to the candidate revision and canonical effective grant digest; no automatic
carryover of a previous approval. An accepted but unapproved grant cannot
become the approval baseline for a subsequent candidate. Withdrawing a grant
must not wait for approval of a new grant; apply the revocation rules below.
Include the effective CA content identity
rather than just its File reference. A changed runtime DNS answer alone is
not a Git change; verified origin TLS remains mandatory for token-exporting
backends. Reject plain HTTP or disabled verification for these grants.
A ref change alone is rejected by static validation; a same-name backend
edit is caught by the effective-grant comparison. This prevents accidental
credential delegation, not malicious edits by an authorized deployment admin.
Check actual access-token issuer and audience against Incus, including the
patched Dex build; do not infer access-token audience from ID-token behavior.

### Bearer authentication

OIDCBearer declares tokenHeader, signingAlgorithms and an explicit identity
requirement (allowedEmailsSecretRef in the example). Use the same pinned
OAuth2 Proxy in a distinct generated workload. Pass the extracted token as
Authorization: Bearer, without caller cookies; no browser fallback or public
OAuth endpoints. Require 202 and nonempty verified X-Auth-Request-Email;
missing token is 401 and missing identity after success is 403. Strip caller
token, Authorization, cookies and auth-owned identity headers from the
application request. Verify signature, issuer, audience and allowlist against
the actual build. Use existing secret-to-tmpfs allowlist delivery or a reviewed
equivalent. Never expose allowlist contents in generated config, COSI or logs.

### Path safety (security boundary)

Use one matching contract for public paths, redirects, authorization and
routes. Inspect raw request target before provider cleanup. Reject malformed
escaping, encoded separators (including backslash), repeated separators,
dot segments and ambiguously double-encoded forms with 400 before matching.
Preserve trailing slash and query. Verify origin interpretation agrees.
Prefer native Caddy CEL and matcher types, with a pinned-build proof of the
contract; do not casually add custom middleware. If native matching cannot
enforce the contract, reject the unsupported pattern and stop migration until
an explicitly reviewed minimal extension is available. Tests must exercise
raw HTTP request targets, case, trailing slashes, UTF-8/escaping, encoded
separators and traversal against both the actual Caddy and origin builds.
Regex equivalence or Caddy config validation alone is insufficient.

## Identity and native configuration

ExternalOIDC never owns registrations. Optional endpoints override discovery
as a complete set (authorization, token, jwks, userInfo); default discovery.
Managed Dex also accepts these endpoint overrides in dex.endpoints.
Derive callback from the HTTPS host. Registration at the external issuer is
a prerequisite. For OIDCBearer require audience equal to clientID, not
arbitrary audiences.

For managed Dex preserve native shapes for web, storage, expiry, oauth2,
connectors and non-ingress staticClients. The compiler owns issuer and
generated confidential clients. Native config includes the public Incus
client, device callback and explicit trustedPeers. Managed login bindings
generate a client with exactly one derived callback and the same Secret ref
as OAuth2 Proxy. Duplicate clientID, collision with a native client, or
undeclared cross-client audience grant fails validation. Dex trustedPeers
must explicitly list permitted generated client IDs for the requested
audience; never add grants implicitly. No Dex admin API or dynamic
registration. A bearer binding uses an external issuer initially.

Connector credentials are declared separately, keyed by native connector ID,
with clientIDRef and clientSecretRef. Inject only reviewed native OIDC
connector credential fields; no arbitrary JSON pointer secret patch.
For native static clients initially allow public clients only; confidential
ingress clients are generated. Reject literal confidential secrets.
Use the existing secret broker and workload startup contract to materialize
credentials at the target, with a private runtime config (or verified native
env expansion) and no secret-bearing File/COSI object. Verify escaping,
permissions and expansion against the pinned Dex build.

Keep SQLite database and signing keys on the retained Dex volume; no
automatic replacement, reinitialization or concurrent mounts. Preserve grant
types, lifetimes, public-client callbacks and Incus-specific patched image
behavior. Do not globally enforce PKCE when the native Incus device flow is
incompatible. The upstream connector's missing-email-verification exception
requires the restricted access policy and local group checks; never make it
a generic default. Incus OIDC settings and authorization scriptlet remain
independently managed (ADR-018); no server-wide writes or Access app changes.

OAuth2 Proxy uses reviewed native options (cfg-tagged options to legacy TOML).
Policy/session fields include cookie expiry, refresh and SameSite. Fixed
adapter settings own callback, issuer, client, token export, auth endpoint,
secure host-only cookies, nonce, PKCE and bearer fallback. No unrestricted
option maps overriding owned behavior. Pin actual builds and reject
unsupported options. Render Caddy native JSON types; no user Caddyfile
fragments in managed mode. A native hand-written File/Instance is a mutually
exclusive escape hatch, never an appended snippet in generated routes.

## Compiler and automatically generated OAuth2 Proxy instances

A pure compiler is a function/package inside the existing ManifestController
candidate-processing path, not a separate COSI desired-state writer. It accepts
the decoded immutable candidate snapshot (including authored resources and
project-scoped reference indexes) and returns expanded desired resources,
logical configuration artifacts and Secret references, not secret values or
live Incus mutations. CLI preview and runtime use exactly the same decoder,
defaulting, expansion and validation. Sort sets and preserve ordered rules.

The ordering is mandatory:

1. Strict decode and validate authored shapes; index candidate identities.
2. Expand logical Files, generated Instances, secret grants, and dependency
   intents from the candidate. Resolve cross-resource references in the
   expanded snapshot; fail on collisions and unsupported combinations.
3. Validate the entire expanded graph (references, DAG, ownership/capability
   preflight and effective policy), including generated and authored objects.
4. Persist the accepted revision and normalized expanded desired state through
   the existing journal contract; stage all DesiredResources under that
   revision before switching ActiveRevision atomically. No partial desired
   graph, no late compiler outputs into an active snapshot.
5. The existing DependencyPlanner, Binding and ResourceReconciler consume
   only that complete accepted snapshot. Runtime activation/readiness follows
   native reconciliation and is not equivalent to snapshot publication.

Static errors reject the entire candidate. Recovery reconstructs the same
expanded state from the accepted revision and checks compiler-version /
artifact identity; an incompatible compiler change requires revalidation,
not silent reinterpretation of an accepted revision. No separate controller
for static expansion. Dynamic values such as observed runtime addresses,
broker ACKs and issuer reachability are not compiler inputs: keep stable
logical endpoint references until runtime materialization. A single authorized
activation writer resolves these against fresh observed state, validates the
complete concrete Caddy candidate against the pinned build and verifies
readback; it must not alter the accepted desired graph. Status distinguishes
fetched/accepted/converged revisions, active Caddy config revision and digest,
auth readiness and failure reason. Publication alone proves none of the
runtime readiness or revocation conditions.

Expand generated resources before final reference/DAG validation. Provider
and Dex own stable generated File identities (edge-caddy-config and
dex-provider-config in the example; names derive from metadata.name).
Explicit user Instances reference these files and declare image, network,
volume, restart permission and command. No compiler-written fields on those
user Instances. Reject collisions with authored objects. Any secret-bearing
rendering is a private workload launch artifact, not a readable File. The
logical generated Dex config artifact contains a nonsecret template and
separate secret bindings until target materialization. The authored Dex Instance
explicitly grants each required Secret output through secretEnv; the compiler
verifies the grants, never adds privileges to that Instance. Derive variable
names deterministically from the connector/client identifiers (uppercase,
hyphens become underscores): DEX_<CONNECTOR>_CLIENT_ID,
DEX_<CONNECTOR>_CLIENT_SECRET and DEX_<CLIENT>_SECRET. Reject collisions
and require matching grants.

During candidate expansion the compiler generates one OAuth2 Proxy Instance
per authenticated host (including Metrics), config artifacts, Secret output
grants and dependency intents. Names and stable ownership derive from
project/provider/Ingress identity; reject collisions with user resources,
not just name-prefix conflicts. No extra user-authored Instance for each
host. Use the explicitly selected shared ForwardAuthTemplate. Keep image
digest, network, storage, architecture and lifecycle permission visible in Git.
The ManifestController is the only publisher of the expanded desired set.
The runtime activation writer consumes logical artifacts for the accepted
revision and existing readiness outputs; it does not publish new desired
resources. The issuer bootstrap cycle is an activation-phase dependency,
not a native Instance DAG cycle: expose the validated Dex route before
admitting protected routes, with unready protected hosts returning 503.

The existing planner, journal, broker and Instance reconcilers alone manage
native lifecycle and crash recovery. The compiler never writes Incus directly.
Generated intents participate in normal coverage, dependency, adoption,
restart and retention checks. A generated resource cannot expand permissions
or bypass policy. Status links each Ingress to its generated runtime identity,
config digest, readiness and failure reason. Adopt existing instances only
with explicit approval and matching ownership. On deletion withdraw route
and credentials before approved retirement; retain under existing policy.
No automatic pruning from invalid or incomplete snapshots. Existing Dex
and Caddy state/volumes are never implicitly adopted or replaced.

## Activation, revocation and rollback (security boundary)

Single writer for each full Caddy config, Dex config and generated runtime.
Validate schema, graph, owned fields, native config and exact image modules
before activation. Expose evaluated snapshot, active revision, effective
bindings, readiness and failure reason without secrets. Infrastructure
convergence is not application readiness.

Avoid issuer dependency cycles: initial Caddy config exposes Dex and returns
503 for unready protected hosts; it never temporarily makes a protected
route public. Validate issuer reachability and actual auth readiness before
admitting routes. Stage compatible clients and auth workloads before enabling
new routes; remove old routes before retiring credentials. Never make a
previous config work by silently broadening trust.

Distinguish rejected candidates, accepted ordinary changes and accepted
revocations. Invalid Git candidates remain unaccepted; previous configuration
is active and status explicitly reports rejection. For accepted changes that
remove routes, credentials, group grants or trust, first withdraw affected
access (validated deny config or stop serving affected hosts). If targeted
withdrawal cannot be verified, stop the provider through the authorized
lifecycle; report failure, never claim revocation is complete. If even that
operation is unauthorized or fails, escalate and report access may still be
live. Require the necessary activation permission before accepting an
access-restricting revision for runtime application. Do not restore an old
config or old credential that would reintroduce revoked access. Session
cookies, cached tokens and existing WebSockets need explicit revocation
semantics; close affected connections when immediate revocation is required.
External issuer revocation and token lifetime are separate from local policy
convergence. Do not claim instant global revocation.

For ordinary changes, restore only a known-compatible config AND its auth
dependencies on failure; verify readback. A proxy-only rollback cannot repair
an issuer credential change. No automatic rollback across an irreversible
credential or trust cutover. Use overlapping credentials where supported or
an explicitly authorized maintenance cutover.

### Caddy activation without cross-host restart

Prefer a permission-restricted local Unix admin socket, no TCP admin listener.
A single existing runtime activation writer loads validated full JSON and
reads back active config identity. Use an instance-local mechanism with
explicit capability/authorization, not an additional public endpoint,
privileged host hook or direct mutation from the compiler. Prove socket
ownership, access isolation, failure handling and the pinned Caddy reload
behavior, including existing streams/WebSockets. Until that separate design
is validated retain the admin-off, explicitly authorized Instance restart
path and disclose cross-host interruption. Do not silently enable admin.
Do not promise zero interruption before tests; distinguish ordinary reload
from security revocation that intentionally closes connections.

## Alternatives and consequences

- Handwritten Caddyfile, Helm/Go templates or ytt: low initial cost and useful
  for native deployment configuration. They do not by themselves enforce
  shared callback/client/token semantics or generated runtime ownership.
  Keep platform templates for site-specific values.
- PR #220's configurable pipeline: more composable, but adds a public
  execution language and validation surface for requirements that fixed
  semantics cover. Retain its useful separation of runtime templates and
  explicit rule/backend token grants, with grants on the Ingress binding.
- General provider-neutral Gateway API clone: no second implementation or
  independent route ownership requirement. Defer until demonstrated.
- Per-host bespoke Go handlers: hardcodes app names and makes policy changes
  source changes. Compile reusable semantic patterns instead.

This design deliberately restricts extensibility while retaining native
options at narrowly owned boundaries. It still requires a substantial
compiler and coordinated activation; fewer public kinds do not eliminate
runtime complexity. Compare against the actual configuration via the behavior
matrix and pinned-build tests before selecting this ADR or authorizing
migration. No private deployment data or runtime changes belong here.
