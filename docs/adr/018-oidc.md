# ADR-018 — Native OIDC with Cloudflare as identity provider

Status: accepted direction; deferred, interoperability unverified.

## Context and decision
Prefer native Incus OIDC for human access to its UI/API, using Cloudflare Access as an OIDC identity provider (generic SaaS OIDC integration), not as an orange-cloud reverse proxy in front of Incus. The origin remains DNS-only where a DNS record is used and reachable only through the intended private management network. DNS-only is not an access boundary; keep firewall, private reachability, and TLS verification. No public Incus admin API. Keep the existing TLS certificate bootstrap/break-glass and noninteractive machine identities for reconciler, metrics and MCP.

## Constraints and alternatives
Incus documents `oidc.issuer`, `oidc.client.id`, `oidc.audience`, scopes and claim. Native CLI requires Device Authorization Grant; Cloudflare generic OIDC callback support does not prove support for that grant or public client / PKCE. Validate discovery, grants, callback, JWKS, issuer/audience and UI/CLI behavior on a throwaway instance. Without an authorization backend, Incus OIDC admits authenticated users with full access; restrict the IdP application to explicitly authorized administrators, verify denied users, and evaluate OpenFGA only if needed. No password grant, TLS bypass, new public proxy, or change to machine trust as a workaround. If interoperability fails, retain certificate access and document the exact blocker; do not silently substitute another IdP.

## Consequences
Optional deployment integration, not a dependency of core GitOps or secret bootstrap. Do not enable in production until recovery and negative authorization tests pass. Actual provider settings, DNS and identities stay private.

References:
- https://linuxcontainers.org/incus/docs/main/authentication/
- https://linuxcontainers.org/incus/docs/main/server_config/
- https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/saas-apps/generic-oidc-saas/
