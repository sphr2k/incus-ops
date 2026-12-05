mock_provider "keycloak" {}

variables {
  keycloak_credentials = {
    baseUrl  = "https://keycloak.example.net"
    realm    = "fixture-admin"
    username = "fixture"
    password = "fixture"
  }
  google_saml = {
    entity_id           = "https://accounts.example.net/saml/metadata"
    sso_url             = "https://accounts.example.net/saml/sso"
    signing_certificate = "fixture"
  }
  keycloak_public_url   = "https://keycloak.example.net"
  incus_url             = "https://incus.example.net"
  workspace_admin_group = "fixture-admins"
}

run "workspace_contract" {
  command = plan

  assert {
    condition = alltrue([
      for attribute in ["firstName", "lastName"] :
      keycloak_custom_identity_provider_mapper.workspace_profile[attribute].extra_config["attribute.name"] == attribute &&
      keycloak_custom_identity_provider_mapper.workspace_profile[attribute].extra_config["user.attribute"] == attribute
    ])
    error_message = "The Google first and last names must populate the Keycloak profile."
  }

  assert {
    condition = (
      keycloak_saml_identity_provider.workspace.validate_signature &&
      keycloak_saml_identity_provider.workspace.want_assertions_signed &&
      keycloak_saml_identity_provider.workspace.extra_config["idpEntityId"] == "https://accounts.example.net/saml/metadata" &&
      keycloak_saml_identity_provider.workspace.first_broker_login_flow_alias == "workspace-first-login"
    )
    error_message = "The Google broker must verify the Google issuer and assertion signature and use the dedicated first-login flow."
  }

  assert {
    condition = (
      keycloak_openid_client.incus.access_type == "PUBLIC" &&
      keycloak_openid_client.incus.standard_flow_enabled &&
      keycloak_openid_client.incus.pkce_code_challenge_method == "S256" &&
      keycloak_openid_client.incus.oauth2_device_authorization_grant_enabled &&
      keycloak_openid_client.incus.oauth2_device_polling_interval == "7" &&
      !keycloak_openid_client.incus.direct_access_grants_enabled
    )
    error_message = "Incus must use one public client with both code plus PKCE and device grants."
  }

  assert {
    condition = (
      output.incus_config["authorization.client.oidc"] == "scriptlet" &&
      keycloak_custom_identity_provider_mapper.workspace_admin.identity_provider_mapper == "saml-advanced-group-idp-mapper" &&
      keycloak_custom_identity_provider_mapper.workspace_admin.extra_config["are.attribute.values.regex"] == "false" &&
      jsondecode(keycloak_custom_identity_provider_mapper.workspace_admin.extra_config["attributes"])[0].key == "groups" &&
      jsondecode(keycloak_custom_identity_provider_mapper.workspace_admin.extra_config["attributes"])[0].value == "fixture-admins" &&
      keycloak_custom_identity_provider_mapper.workspace_admin.extra_config["syncMode"] == "FORCE" &&
      keycloak_openid_group_membership_protocol_mapper.incus.full_path
    )
    error_message = "Incus authorization must use the exact Workspace SAML group value, full group path and scriptlet."
  }
}
