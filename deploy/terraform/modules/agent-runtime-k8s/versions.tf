terraform {
  # >= 1.9, not >= 1.6: allow_service_account_create cross-variable validation
  # against var.create_hub_rbac needs 1.9's relaxed validation-block
  # restrictions (same reason as modules/hub-cloudrun and modules/hub-gke).
  required_version = ">= 1.9"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 8.4"
    }
    kubernetes = {
      source  = "hashicorp/kubernetes"
      version = "~> 2.35"
    }
  }
}
