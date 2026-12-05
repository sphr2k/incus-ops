terraform {
  required_version = ">= 1.11.0"
  required_providers {
    keycloak = {
      source  = "keycloak/keycloak"
      version = "5.7.0"
    }
  }
}

provider "keycloak" {
  url       = var.keycloak_credentials.baseUrl
  realm     = var.keycloak_credentials.realm
  client_id = "admin-cli"
  username  = var.keycloak_credentials.username
  password  = var.keycloak_credentials.password
}

resource "keycloak_realm" "workspace" {
  realm                    = var.realm
  enabled                  = true
  access_token_lifespan    = "1m"
  registration_allowed     = false
  reset_password_allowed   = false
  login_with_email_allowed = false

  lifecycle {
    # Hosted deployments can assign their own login theme.
    ignore_changes = [login_theme]
  }
}

resource "keycloak_authentication_flow" "browser" {
  realm_id = keycloak_realm.workspace.id
  alias    = "workspace-browser"
}

resource "keycloak_authentication_execution" "cookie" {
  realm_id          = keycloak_realm.workspace.id
  parent_flow_alias = keycloak_authentication_flow.browser.alias
  authenticator     = "auth-cookie"
  requirement       = "ALTERNATIVE"
  priority          = 10
}

resource "keycloak_authentication_execution" "redirect" {
  realm_id          = keycloak_realm.workspace.id
  parent_flow_alias = keycloak_authentication_flow.browser.alias
  authenticator     = "identity-provider-redirector"
  requirement       = "ALTERNATIVE"
  priority          = 20
}

resource "keycloak_authentication_flow" "first_login" {
  realm_id = keycloak_realm.workspace.id
  alias    = "workspace-first-login"
}

resource "keycloak_authentication_execution" "create_user" {
  realm_id          = keycloak_realm.workspace.id
  parent_flow_alias = keycloak_authentication_flow.first_login.alias
  authenticator     = "idp-create-user-if-unique"
  requirement       = "REQUIRED"
}

locals {
  workspace_issuer = "${var.keycloak_public_url}/realms/${var.realm}"
}

resource "keycloak_saml_identity_provider" "workspace" {
  realm                         = keycloak_realm.workspace.id
  alias                         = "google"
  entity_id                     = local.workspace_issuer
  single_sign_on_service_url    = var.google_saml.sso_url
  signing_certificate           = replace(var.google_saml.signing_certificate, "/-----BEGIN CERTIFICATE-----|-----END CERTIFICATE-----|[[:space:]]/", "")
  validate_signature            = true
  want_assertions_signed        = true
  want_authn_requests_signed    = false
  post_binding_response         = true
  post_binding_authn_request    = false
  name_id_policy_format         = "Email"
  principal_type                = "SUBJECT"
  first_broker_login_flow_alias = keycloak_authentication_flow.first_login.alias
  trust_email                   = true
  store_token                   = false

  extra_config = {
    idpEntityId = var.google_saml.entity_id
  }

  depends_on = [keycloak_authentication_execution.create_user]
}

resource "keycloak_custom_identity_provider_mapper" "workspace_profile" {
  for_each = toset(["firstName", "lastName"])

  realm                    = keycloak_realm.workspace.id
  name                     = "Google Workspace ${each.key}"
  identity_provider_alias  = keycloak_saml_identity_provider.workspace.alias
  identity_provider_mapper = "saml-user-attribute-idp-mapper"

  extra_config = {
    syncMode         = "FORCE"
    "attribute.name" = each.key
    "user.attribute" = each.key
  }
}

resource "keycloak_authentication_execution_config" "redirect" {
  realm_id     = keycloak_realm.workspace.id
  execution_id = keycloak_authentication_execution.redirect.id
  alias        = "workspace-default-idp"
  config = {
    defaultProvider = keycloak_saml_identity_provider.workspace.alias
  }
}

resource "keycloak_authentication_bindings" "workspace" {
  realm_id     = keycloak_realm.workspace.id
  browser_flow = keycloak_authentication_flow.browser.alias

  depends_on = [
    keycloak_authentication_execution.cookie,
    keycloak_custom_identity_provider_mapper.workspace_admin,
    keycloak_custom_identity_provider_mapper.workspace_profile,
    keycloak_authentication_execution_config.redirect,
  ]
}

resource "keycloak_openid_client" "incus" {
  realm_id                                  = keycloak_realm.workspace.id
  client_id                                 = "incus"
  access_type                               = "PUBLIC"
  standard_flow_enabled                     = true
  direct_access_grants_enabled              = false
  implicit_flow_enabled                     = false
  pkce_code_challenge_method                = "S256"
  oauth2_device_authorization_grant_enabled = true
  oauth2_device_polling_interval            = 7
  valid_redirect_uris                       = ["${var.incus_url}/oidc/callback"]

  depends_on = [keycloak_authentication_bindings.workspace]
}

resource "keycloak_openid_audience_protocol_mapper" "incus" {
  realm_id                 = keycloak_realm.workspace.id
  client_id                = keycloak_openid_client.incus.id
  name                     = "incus-api-audience"
  included_custom_audience = "incus-api"
  add_to_id_token          = false
  add_to_access_token      = true
}

resource "keycloak_group" "workspace" {
  realm_id = keycloak_realm.workspace.id
  name     = "workspace-incus-admins"
}

resource "keycloak_custom_identity_provider_mapper" "workspace_admin" {
  realm                    = keycloak_realm.workspace.id
  name                     = "Google Workspace Incus administrators"
  identity_provider_alias  = keycloak_saml_identity_provider.workspace.alias
  identity_provider_mapper = "saml-advanced-group-idp-mapper"

  extra_config = {
    syncMode                     = "FORCE"
    group                        = keycloak_group.workspace.path
    "are.attribute.values.regex" = "false"
    attributes                   = jsonencode([{ key = "groups", value = var.workspace_admin_group }])
  }
}

resource "keycloak_openid_group_membership_protocol_mapper" "incus" {
  realm_id            = keycloak_realm.workspace.id
  client_id           = keycloak_openid_client.incus.id
  name                = "Incus Workspace groups"
  claim_name          = "incus_workspace_groups"
  full_path           = true
  add_to_access_token = true
  add_to_id_token     = false
  add_to_userinfo     = false
}

output "google_saml_service_provider" {
  value = {
    entity_id = local.workspace_issuer
    acs_url   = "${local.workspace_issuer}/broker/${keycloak_saml_identity_provider.workspace.alias}/endpoint"
  }
}

output "incus_config" {
  value = {
    "oidc.issuer"               = local.workspace_issuer
    "oidc.client.id"            = keycloak_openid_client.incus.client_id
    "oidc.audience"             = keycloak_openid_audience_protocol_mapper.incus.included_custom_audience
    "oidc.scopes"               = "openid,email,profile"
    "authorization.client.oidc" = "scriptlet"
    "authorization.scriptlet"   = <<-SCRIPT
      def authorize(details, object, entitlement):
          groups = details.Claims.get("incus_workspace_groups")
          return type(groups) == "list" and ${jsonencode(keycloak_group.workspace.path)} in groups
    SCRIPT
  }
}
