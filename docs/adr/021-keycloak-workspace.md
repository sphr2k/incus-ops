# ADR-021 — Keycloak broker for Workspace SSO

Status: proposed. This follows the Cloudflare compatibility finding in ADR-018. Operational acceptance is tracked in [#103](https://github.com/sphr2k/incus-ops/issues/103).

## Decision

Manage a dedicated Keycloak realm through OpenTofu. Its browser flow reuses a Keycloak session or redirects directly to Google. The Google OAuth application belongs to the Workspace organization and uses Internal audience. Require an exact hosted domain on the validated Google token. Provision users on first broker login with no profile review and fail on an existing account collision. The realm has no local login form, self-registration or password grant. Keycloak administration authenticates separately.

Incus 7.7 uses one public client ID for its web callback and CLI challenge. Enable authorization code with S256 PKCE and device authorization on that client. Use an exact browser callback and an Incus-specific access-token audience. Grafana uses a separate confidential client with code and S256 PKCE.

## Authorization and revocation

Workspace membership permits authentication. Incus administration additionally requires membership in the Workspace admin group. Google OIDC does not deliver group membership in the login token. The Wiremind mapper uses a separate domain-wide delegated service account restricted to read-only group access and queries the Google account by its upstream subject. Sync on each Google broker login by exact primary group email, under a dedicated parent group. Use the full Keycloak group path as the authorization value. Group display names can collide.

Route Incus OIDC requests to its native scriptlet authorizer and require the exact group path in the signed access token. A missing group claim denies access. This gate covers web and device flows. The mapper refreshes membership on Google broker login. Token refresh and Keycloak cookie SSO can reuse locally synchronized membership. For prompt revocation, remove membership in Workspace and in Keycloak, and revoke the user's Keycloak sessions. Access tokens already issued remain valid until expiration. Configure a one-minute access-token lifetime and verify the revocation sequence on the pinned server. Verify routing and denial before enabling live OIDC. Preserve TLS routes for machine and recovery identities.

## Ownership

The public repository owns the reusable example. Deployment domains, callback URLs, emails, Doppler values, state and authorization settings belong to private configuration. Protect the OpenTofu backend and plans because provider-managed secrets are stored in state. Verify the pinned Incus and deployed Keycloak versions on a disposable target before a production cutover.

Sources: [Incus 7.7 OIDC](https://github.com/lxc/incus/blob/v7.7.0/internal/server/auth/oidc/oidc.go), [Incus 7.7 authorization](https://github.com/lxc/incus/blob/v7.7.0/doc/authorization.md), [Keycloak Google broker](https://github.com/keycloak/keycloak/blob/main/services/src/main/java/org/keycloak/social/google/GoogleIdentityProvider.java), [Google Workspace group API](https://developers.google.com/workspace/admin/directory/reference/rest/v1/members/list).
