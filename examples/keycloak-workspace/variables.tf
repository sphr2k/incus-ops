variable "keycloak_credentials" {
  type = object({
    baseUrl  = string
    realm    = string
    username = string
    password = string
  })
  sensitive = true
  ephemeral = true

  validation {
    condition = (
      can(regex("^https?://[^/?#[:space:]]+(/[^/?#[:space:]]+)*$", var.keycloak_credentials.baseUrl)) &&
      !strcontains(var.keycloak_credentials.baseUrl, "/realms/") &&
      can(regex("^[A-Za-z0-9._-]+$", var.keycloak_credentials.realm))
    )
    error_message = "Set baseUrl to the Keycloak base URL without a realm or trailing slash, and realm to the admin account's login realm."
  }
}

variable "google_saml" {
  type = object({
    entity_id           = string
    sso_url             = string
    signing_certificate = string
  })

  validation {
    condition = (
      can(regex("^https://[^[:space:]#]+$", var.google_saml.entity_id)) &&
      can(regex("^https://[^[:space:]#]+$", var.google_saml.sso_url)) &&
      length(trimspace(var.google_saml.signing_certificate)) > 0
    )
    error_message = "Supply the Google Workspace SAML entity ID, HTTPS sign-in URL and public signing certificate."
  }
}

variable "realm" {
  type    = string
  default = "workspace"

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]*$", var.realm)) && var.realm != "master"
    error_message = "Use a dedicated realm with a lowercase URL-safe name."
  }
}

variable "keycloak_public_url" {
  type = string

  validation {
    condition     = can(regex("^https://[^/?#*@[:space:]]+(/[^/?#*[:space:]]+)*$", var.keycloak_public_url))
    error_message = "Use an HTTPS Keycloak base URL without a trailing slash."
  }
}

variable "incus_url" {
  type = string

  validation {
    condition     = can(regex("^https://[^/?#*@[:space:]]+$", var.incus_url))
    error_message = "Use an HTTPS Incus origin without a trailing slash."
  }
}

variable "grafana_url" {
  type = string

  validation {
    condition     = can(regex("^https://[^/?#*@[:space:]]+(/[^/?#*[:space:]]+)*$", var.grafana_url))
    error_message = "Use an HTTPS Grafana base URL without a trailing slash."
  }
}

variable "workspace_admin_group" {
  type        = string
  description = "Exact group value emitted in the Google Workspace SAML groups attribute."

  validation {
    condition     = length(trimspace(var.workspace_admin_group)) > 0
    error_message = "Set the exact Google Workspace administrator group value."
  }
}
