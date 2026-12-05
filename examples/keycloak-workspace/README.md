# Keycloak Workspace SSO

This example creates a dedicated realm, a Google Workspace identity provider, one Incus client for both Web and CLI, and one Grafana client. It targets Keycloak 26.4 and Incus 7.7. See [ADR-021](../../docs/adr/021-keycloak-workspace.md) for the trust and revocation model.

## Configure Google and Keycloak

- In a project owned by the Workspace organization, create an Internal OAuth web application. Register the redirect URI formed by appending `/realms/<realm>/broker/google/endpoint` to the public Keycloak base URL.
- Enable the Admin SDK Directory API. Configure a separate Google service account for domain-wide delegation with only `https://www.googleapis.com/auth/admin.directory.group.member.readonly`. Use a delegated Workspace account with read access to the target group. Use the immutable group ID where possible.
- Build the mapper with `mvn -f mapper/pom.xml package` on JDK 21. Install the JAR in the Keycloak providers directory and rebuild the Keycloak image with `kc.sh build` for optimized startup. Build against the deployed Keycloak version.
- Mount the service-account JSON as a protected file in Keycloak. Set `WORKSPACE_DIRECTORY_CREDENTIALS_FILE` to its path and `WORKSPACE_DIRECTORY_DELEGATE` to the delegated Workspace account. Keep both in private deployment configuration.

## Run OpenTofu from private configuration

Use an access-controlled state backend. The Google OAuth client secret and Grafana client secret are stored in state. Define `keycloak_public_url`, `workspace_domain`, `workspace_admin_group`, `incus_url` and `grafana_url` privately. Keep the two JSON secrets in the private Doppler configuration.

Run from the private copy of this stack. The environment assignments pass the JSON without printing it or placing it in command arguments.

```sh
doppler run -- sh -ec '
  export TF_VAR_keycloak_credentials="${KEYCLOAK_CREDENTIALS:?}"
  export TF_VAR_google_oauth="${KEYCLOAK_GOOGLE_OAUTH:?}"
  exec tofu plan
'
```

`KEYCLOAK_CREDENTIALS` contains `url`, `username` and `password`. Use an existing Keycloak management account with access to create the realm. `KEYCLOAK_GOOGLE_OAUTH` is the Google web OAuth client JSON. The service-account JSON is a separate secret mounted into Keycloak.

## Connect applications

- Incus uses the settings in the `incus_config` output. Install and confirm the authorization scriptlet and OIDC routing before exposing the OIDC issuer. Test Web and CLI using an administrator, a nonmember, and a user just removed from the group. Verify TLS recovery. The device flow still requires the Incus device-code confirmation.
- Grafana uses Generic OAuth with the `grafana` client, the realm's discovery endpoints, and the sensitive `grafana_client_secret` output. Enable `use_pkce` and use the `openid profile email` scopes. This stack does not assign Grafana admin privileges to the Workspace group.
