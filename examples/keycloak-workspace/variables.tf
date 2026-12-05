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

variable "google_oauth" {
  type = object({
    web = object({
      client_id     = string
      client_secret = string
    })
  })
  sensitive = true
}

variable "realm" {
  type    = string
  default = "workspace"

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]*$", var.realm)) && var.realm != "master"
    error_message = "Use a dedicated realm with a lowercase URL-safe name."
  }
}

variable "workspace_domain" {
  type = string

  validation {
    condition     = can(regex("^[a-z0-9-]+(\\.[a-z0-9-]+)+$", var.workspace_domain))
    error_message = "Set a single lowercase Workspace domain."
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
  description = "Lowercase primary email of the Google Workspace administrator group."

  validation {
    condition     = can(regex("^[a-z0-9._-]+@", var.workspace_admin_group)) && endswith(var.workspace_admin_group, "@${var.workspace_domain}") && length(split("@", var.workspace_admin_group)) == 2
    error_message = "Set the lowercase primary email of a group in the configured Workspace domain."
  }
}
