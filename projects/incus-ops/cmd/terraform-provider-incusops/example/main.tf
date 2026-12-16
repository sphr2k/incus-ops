terraform {
  required_providers {
    incusops = {
      source  = "incusops.local/sphr2k/incusops"
      version = "0.3.0-rc.2"
    }
  }

  backend "s3" {
    region                      = "auto"
    use_lockfile                = true
    use_path_style              = true
    skip_credentials_validation = true
    skip_requesting_account_id  = true
    skip_metadata_api_check     = true
    skip_region_validation      = true
    skip_s3_checksum            = true
  }
}

variable "target" {
  type = object({
    git_url        = string
    git_ref        = string
    manifest_path  = string
    revision       = string
    endpoint       = string
    project        = string
    r2_endpoint    = string
    bucket         = string
    checkpoint_key = string
  })
}

variable "files" {
  description = "Absolute paths on the runner. Their contents never enter HCL or state."
  type = object({
    client_cert   = string
    client_key    = string
    git_token     = optional(string)
    doppler       = string
    doppler_infra = string
  })
}

resource "incusops_bootstrap" "target" {
  git_url        = var.target.git_url
  git_ref        = var.target.git_ref
  manifest_path  = var.target.manifest_path
  revision       = var.target.revision
  endpoint       = var.target.endpoint
  project        = var.target.project
  r2_endpoint    = var.target.r2_endpoint
  bucket         = var.target.bucket
  checkpoint_key = var.target.checkpoint_key
}

resource "incusops_credentials" "target" {
  endpoint = var.target.endpoint
  project  = var.target.project

  incus_client_certificate_file = var.files.client_cert
  incus_client_key_file         = var.files.client_key
  git_token_file                = var.files.git_token

  provider_token_files = {
    doppler       = var.files.doppler
    doppler-infra = var.files.doppler_infra
  }

  depends_on = [incusops_bootstrap.target]
}
