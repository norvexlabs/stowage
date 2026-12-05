terraform {
  required_version = ">= 1.11.0"

  # The backend is given at init (`tofu init -backend-config=…`).
  backend "s3" {}

  required_providers {
    # Pinned exactly, with its checksums for every operator platform in .terraform.lock.hcl.
    stowage = {
      source  = "norvexlabs/stowage"
      version = "0.13.0"
    }
  }
}

# The release registry's pull account; every installer must be signed with one of the keys.
provider "stowage" {
  username    = var.registry_pull_user
  password    = var.registry_pull_password
  public_keys = [for f in var.release_public_key_files : file(pathexpand(f))]
}
