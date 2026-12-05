# Keycloak Workspace SSO

This example creates a dedicated realm, a direct Google Workspace SAML identity provider, and one Incus OIDC client for both Web and CLI. It uses Keycloak's built-in SAML group mapper. See [ADR-021](../../docs/adr/021-keycloak-workspace.md) for the trust and revocation model.

## Configure Google Workspace

Create a custom SAML app in Google Admin for the intended Workspace users. Set the Service Provider Entity ID to the public Keycloak base URL followed by `/realms/<realm>`. Set the ACS URL to that Entity ID followed by `/broker/google/endpoint`. Choose **EMAIL** for Name ID format and **Primary email** as its value. Leave **Signed response** unchecked so Google signs the assertion. Enable access for the intended Workspace population.

In **Attribute mapping**, send **Basic Information > First name** as `firstName` and **Basic Information > Last name** as `lastName`. Keycloak imports both into the account profile.

In **Group membership**, select the specific Workspace administrator group and name the app attribute `groups`. Set the private `workspace_admin_group` variable to the exact group value emitted in the assertion. Google treats group membership as including nested groups where applicable.

Download the IdP metadata or copy its Entity ID, SSO URL and public signing certificate to the private OpenTofu input `google_saml`, using keys `entity_id`, `sso_url` and `signing_certificate`. When the Google signing certificate rotates, update the trusted certificate in OpenTofu and verify a fresh login. [Google custom SAML app setup](https://knowledge.workspace.google.com/admin/apps/set-up-your-own-custom-saml-app) · [Google group mapping](https://knowledge.workspace.google.com/admin/apps/about-group-membership-mapping)

## Run OpenTofu from private configuration

Use an access-controlled state backend. Define `keycloak_public_url`, `workspace_admin_group` and `incus_url` privately.

Run from the private copy of this stack. The environment assignment passes the JSON without printing it or placing it in command arguments.

```sh
doppler run -- sh -ec '
  export TF_VAR_keycloak_credentials="${KEYCLOAK_CREDENTIALS:?}"
  exec tofu plan
'
```

`KEYCLOAK_CREDENTIALS` contains `baseUrl`, `realm`, `username` and `password`. Set `baseUrl` to the Keycloak base URL without `/realms/<realm>` and `realm` to the management account’s login realm. The example creates the dedicated realm when absent. For a pre-existing realm, set the top-level `realm` variable to the realm used in the SAML app and import it into private state before planning.

## Connect applications

- Incus uses the settings in the `incus_config` output. Install and confirm the authorization scriptlet and OIDC routing before exposing the OIDC issuer. Test Web and CLI using an administrator, a nonmember, and a user removed from the group. For prompt revocation, remove membership in both Workspace and the synced Keycloak group, then revoke the user's Keycloak sessions. Check that the old access token stops working when it expires and verify TLS recovery. The device flow still requires the Incus device-code confirmation. The seven-second polling interval avoids a connection reuse failure observed with Incus 7.7 and connection reuse near the five-second polling boundary of a managed Keycloak gateway.
