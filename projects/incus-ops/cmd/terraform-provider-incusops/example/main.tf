terraform {
  required_providers {
    incusops = {
      source  = "incusops.local/sphr2k/incusops"
      version = "0.2.1"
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
