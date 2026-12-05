# ADR-021 — Keycloak broker for Workspace SSO

Status: proposed. This follows the Cloudflare compatibility finding in ADR-018. Operational acceptance is tracked in [#103](https://github.com/sphr2k/incus-ops/issues/103).

## Decision

Manage a dedicated Keycloak realm through OpenTofu. The browser flow reuses a Keycloak session or redirects directly to Google Workspace. Use a Workspace custom SAML application to send the selected administrator group in a signed assertion. Cloud-IAM Freemium supports the built-in SAML broker and does not permit the custom Java extension that would be needed for group synchronization with the Google OAuth broker.

Trust the exact Workspace SAML issuer and its pinned public signing certificate. Require signed assertions for the dedicated Keycloak service provider. Workspace controls which organizational users can access the SAML app. Keycloak provisions a user on first broker login with no profile review and fails on an existing account collision. The realm has no local login form or self-registration. Keycloak administration authenticates separately.

Incus 7.7 uses one public client ID for its web callback and CLI challenge. Enable authorization code with S256 PKCE and device authorization on that client. Use an exact browser callback and an Incus-specific access-token audience. Grafana uses a separate confidential client with code and S256 PKCE.

## Authorization and revocation

Workspace membership permits authentication. Incus administration additionally requires the exact configured value in the signed Workspace group attribute. Keycloak's built-in SAML mapper adds or removes a dedicated Keycloak group on broker login. Route Incus OIDC requests to its native scriptlet authorizer and require that full group path in the signed access token. A missing group claim denies access. This gate covers web and device flows.

Token refresh and Keycloak cookie SSO can reuse locally synchronized membership. For prompt revocation, remove membership in Workspace and in Keycloak, and revoke the user's Keycloak sessions. Access tokens already issued remain valid until expiration. Configure a one-minute access-token lifetime and verify the revocation sequence on the pinned server. Verify routing and denial before enabling live OIDC. Preserve TLS routes for machine and recovery identities.

## Ownership

The public repository owns the reusable example. Deployment domains, callback URLs, credentials, state and authorization settings belong to private configuration. Protect the OpenTofu backend and plans because provider-managed client secrets are stored in state. Verify issuer, certificate, group attribute, both downstream grants and TLS recovery on a disposable target before a production cutover.

Sources [Google Workspace group mapping](https://knowledge.workspace.google.com/admin/apps/about-group-membership-mapping), [Cloud-IAM extension restrictions](https://documentation.cloud-iam.com/faq/customization.html), [Incus 7.7 OIDC](https://github.com/lxc/incus/blob/v7.7.0/internal/server/auth/oidc/oidc.go), [Incus 7.7 authorization](https://github.com/lxc/incus/blob/v7.7.0/doc/authorization.md).
