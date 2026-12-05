# Keycloak Workspace SSO

This example creates a dedicated realm, a Google Workspace identity provider, one Incus client for both Web and CLI, and one Grafana client. It targets Keycloak 26.8.1 and Incus 7.7. See [ADR-021](../../docs/adr/021-keycloak-workspace.md) for the trust and revocation model.

## Configure Google and Keycloak

- In a project owned by the Workspace organization, create an Internal OAuth web application. Register the redirect URI formed by appending `/realms/<realm>/broker/google/endpoint` to the public Keycloak base URL.
- Enable the Admin SDK Directory API. Configure a separate Google service account for domain-wide delegation with only `https://www.googleapis.com/auth/admin.directory.group.readonly`. Use a delegated Workspace account with read access to the target group.
- Mount the service-account JSON as a protected file in Keycloak and set `GOOGLE_APPLICATION_CREDENTIALS` to its path. Set `spi-identity-provider-mapper-google-groups-idp-mapper-service-account-user` in `keycloak.conf` to the delegated Workspace account.
- Download the pinned [Wiremind mapper](https://github.com/wiremind/keycloak-google-groups-mapper/releases/tag/0.9.0) and verify its checksum before putting it in the Keycloak providers directory. Run `kc.sh build` when assembling an optimized Keycloak image.

```sh
jar=keycloak-google-groups-mapper-0.9.0-jar-with-dependencies.jar
curl -fLSs "https://github.com/wiremind/keycloak-google-groups-mapper/releases/download/0.9.0/$jar" -o "$jar" &&
  printf '%s  %s\n' 5d1779d671b717b6e6d4e28d13039508b0524baf90626c19ba2867d4fd5c2da2 "$jar" |
  shasum -a 256 -c -
```

## Run OpenTofu from private configuration

Use an access-controlled state backend. The Google OAuth client secret and Grafana client secret are stored in state. Define `keycloak_public_url`, `workspace_domain`, `workspace_admin_group`, `incus_url` and `grafana_url` privately. Keep the two JSON secrets in the private Doppler configuration.

Run from the private copy of this stack. The environment assignments pass the JSON without printing it or placing it in command arguments.

```sh
doppler run -- sh -ec '
  export TF_VAR_keycloak_credentials="${KEYCLOAK_CREDENTIALS:?}"
  export TF_VAR_google_oauth="${KEYCLOAK_GOOGLE_IDP:?}"
  exec tofu plan
'
```

`KEYCLOAK_CREDENTIALS` contains `baseUrl`, `realm`, `username` and `password`. Set `baseUrl` to the Keycloak base URL without `/realms/<realm>` and `realm` to the management account’s login realm. The example creates the dedicated realm when absent. For a pre-existing realm, set `realm` to the realm in the registered Google callback and import it into the private state before planning. `KEYCLOAK_GOOGLE_IDP` is the Google web OAuth client JSON. The service-account JSON is a separate secret mounted into Keycloak.

## Connect applications

- Incus uses the settings in the `incus_config` output. Install and confirm the authorization scriptlet and OIDC routing before exposing the OIDC issuer. Test Web and CLI using an administrator, a nonmember, and a user removed from the group. For prompt revocation, remove membership in both Workspace and the synced Keycloak group, then revoke the user's Keycloak sessions. Check that the old access token stops working when it expires and verify TLS recovery. The device flow still requires the Incus device-code confirmation.
- Grafana uses Generic OAuth with the `grafana` client, the realm's discovery endpoints, and the sensitive `grafana_client_secret` output. Enable `use_pkce` and use the `openid profile email` scopes. This stack does not assign Grafana admin privileges to the Workspace group.
