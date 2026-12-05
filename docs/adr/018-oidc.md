# ADR-018 — Native OIDC with Cloudflare as identity provider

Status: evaluated. Cloudflare Access for SaaS is incompatible with native Incus 7.7 CLI login in the tested configuration. A browser-only deployment remains deferred.

## Context and decision
Keep TLS client certificates for human CLI and Web UI access, automation and break-glass recovery. The OIDC evaluation treats Cloudflare Access for SaaS as the identity provider. Reach the Incus origin through the private management network, with DNS-only records where needed and independently verified TLS.

## Constraints and alternatives
- **Native CLI.** Incus 7.7 starts OIDC login with the Device Authorization Grant. Seven existing Cloudflare Access SaaS applications returned matching issuers and public signing keys. All seven omitted `device_authorization_endpoint`, including five applications configured for PKCE without a client secret. The pinned Incus CLI received a loopback Incus challenge and queried real Cloudflare discovery. It stopped before opening a login session with `OIDC provider doesn't advertise a device authorization endpoint`. [Incus 7.7 client implementation](https://github.com/lxc/incus/blob/v7.7.0/client/incus_oidc.go#L346)
- **Web UI.** The Incus server uses an authorization-code callback at `https://<private-incus-host>/oidc/callback` with PKCE and an empty client secret. Cloudflare documents authorization-code and PKCE support. A client dedicated to Incus still needs a browser login test, including the callback, audience and token handling, and denial of a user outside the Access policy. [Incus 7.7 browser flow](https://github.com/lxc/incus/blob/v7.7.0/internal/server/auth/oidc/oidc.go#L470) · [Cloudflare SaaS OIDC](https://developers.cloudflare.com/cloudflare-one/access-controls/applications/http-apps/saas-apps/generic-oidc-saas/)
- **Authorization.** The default Incus route grants full access to an accepted OIDC identity. A browser pilot requires an Access policy restricted to intended administrators and an explicit negative test. Scoped Incus permissions need a separate authorization check. Existing restricted TLS certificates remain project-scoped through the TLS authorization route. [Incus 7.7 authorization defaults](https://github.com/lxc/incus/blob/v7.7.0/doc/authorization.md#client-routing)

## Consequences
The evaluation used read-only discovery and public signing keys. GitOps and secret bootstrap continue to use machine credentials. Any subsequent browser pilot requires a disposable Incus instance, a dedicated Cloudflare client, and verified TLS recovery. Site settings, identities and credentials belong in the private configuration.

[Incus 7.7 authentication reference](https://github.com/lxc/incus/blob/v7.7.0/doc/authentication.md#openid-connect-authentication)
