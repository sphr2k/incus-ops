mock_provider "keycloak" {}

variables {
  keycloak_credentials = {
    baseUrl  = "https://keycloak.example.net"
    realm    = "fixture-admin"
    username = "fixture"
    password = "fixture"
  }
  google_oauth = {
    web = {
      client_id     = "fixture"
      client_secret = "fixture"
    }
  }
  keycloak_public_url   = "https://keycloak.example.net"
  incus_url             = "https://incus.example.net"
  grafana_url           = "https://grafana.example.net"
  workspace_domain      = "example.net"
  workspace_admin_group = "fixture-admins@example.net"
}

run "workspace_contract" {
  command = plan

  assert {
    condition = (
      keycloak_oidc_google_identity_provider.workspace.hosted_domain == "example.net" &&
      keycloak_oidc_google_identity_provider.workspace.first_broker_login_flow_alias == "workspace-first-login"
    )
    error_message = "The Google broker must enforce the Workspace domain and use the dedicated first-login flow."
  }

  assert {
    condition = (
      keycloak_openid_client.incus.access_type == "PUBLIC" &&
      keycloak_openid_client.incus.standard_flow_enabled &&
      keycloak_openid_client.incus.pkce_code_challenge_method == "S256" &&
      keycloak_openid_client.incus.oauth2_device_authorization_grant_enabled &&
      !keycloak_openid_client.incus.direct_access_grants_enabled
    )
    error_message = "Incus must use one public client with both code plus PKCE and device grants."
  }

  assert {
    condition = (
      output.incus_config["authorization.client.oidc"] == "scriptlet" &&
      keycloak_custom_identity_provider_mapper.workspace_admin.extra_config["groupNameSource"] == "email" &&
      keycloak_custom_identity_provider_mapper.workspace_admin.extra_config["groupEmailFilter"] == "fixture-admins@example\\.net" &&
      keycloak_custom_identity_provider_mapper.workspace_admin.extra_config["syncMode"] == "FORCE" &&
      keycloak_openid_group_membership_protocol_mapper.incus.full_path &&
      strcontains(output.incus_config["authorization.scriptlet"], "/google-workspace/fixture-admins@example.net")
    )
    error_message = "Incus authorization must use the exact Workspace group email, full group path and scriptlet."
  }

  assert {
    condition = (
      keycloak_openid_client.grafana.access_type == "CONFIDENTIAL" &&
      keycloak_openid_client.grafana.pkce_code_challenge_method == "S256" &&
      !keycloak_openid_client.grafana.direct_access_grants_enabled
    )
    error_message = "Grafana must use its own confidential client with code plus PKCE."
  }
}
