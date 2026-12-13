variable "mode" {
  description = "PKI provisioning mode: \"terraform\" (per-hub ECDSA P-256 CA, separate Hub and Relay leaf Secrets, and HMAC peer Secret), \"existing_secret\" (operator-managed Kubernetes Secrets; Terraform creates zero key/secret resources), or \"secret_manager\" (Secret Manager secret shells + per-secret secretAccessor IAM for GKE Secret Manager CSI; zero key bytes in Terraform state)."
  type        = string
  default     = "terraform"
  nullable    = false

  validation {
    condition     = contains(["terraform", "existing_secret", "secret_manager"], var.mode)
    error_message = "mode must be \"terraform\", \"existing_secret\", or \"secret_manager\"."
  }
}

variable "existing_secrets" {
  description = "Operator-managed Kubernetes Secret names when mode = \"existing_secret\". hub_tls_secret is required when enable_hop_tls is true; relay_tls_secret and peer_secret are required when enable_peer_secret is true; ca_secret is optional (null means ca.crt is bundled in the leaf TLS Secret); peer_secret_key defaults to SCION_SERVER_HUB_CONDUIT_PEERSECRET."
  type = object({
    hub_tls_secret   = optional(string)
    relay_tls_secret = optional(string)
    ca_secret        = optional(string)
    peer_secret      = optional(string)
    peer_secret_key  = optional(string, "SCION_SERVER_HUB_CONDUIT_PEERSECRET")
  })
  default = null

  validation {
    condition     = var.mode == "existing_secret" || var.existing_secrets == null
    error_message = "existing_secrets must be null unless mode is \"existing_secret\"."
  }

  validation {
    condition = (
      var.mode != "existing_secret" ||
      !var.enable_hop_tls ||
      (var.existing_secrets != null && try(length(trimspace(var.existing_secrets.hub_tls_secret)), 0) > 0)
    )
    error_message = "existing_secrets.hub_tls_secret is required when mode is \"existing_secret\" and enable_hop_tls is true."
  }

  validation {
    condition = (
      var.mode != "existing_secret" ||
      !var.enable_peer_secret ||
      (
        var.existing_secrets != null &&
        try(length(trimspace(var.existing_secrets.relay_tls_secret)), 0) > 0 &&
        try(length(trimspace(var.existing_secrets.peer_secret)), 0) > 0
      )
    )
    error_message = "existing_secrets.relay_tls_secret and existing_secrets.peer_secret are required when mode is \"existing_secret\" and enable_peer_secret is true."
  }

  validation {
    condition = (
      var.existing_secrets == null
      ? true
      : (var.existing_secrets.ca_secret == null ? true : length(trimspace(var.existing_secrets.ca_secret)) > 0)
    )
    error_message = "existing_secrets.ca_secret must be null or a non-empty Secret name."
  }

  validation {
    condition = (
      var.existing_secrets == null
      ? true
      : (var.existing_secrets.peer_secret_key == null ? true : length(trimspace(var.existing_secrets.peer_secret_key)) > 0)
    )
    error_message = "existing_secrets.peer_secret_key must be non-empty when set."
  }
}

variable "hub_name" {
  description = "Hub name, used as the prefix for Conduit TLS and peer Secrets."
  type        = string
  nullable    = false

  validation {
    condition     = length(trimspace(var.hub_name)) > 0
    error_message = "hub_name must be non-empty."
  }
}

variable "namespace" {
  description = "Kubernetes namespace where Conduit Secrets are created (pass the namespace resource attribute so Terraform orders Secrets after Namespace creation)."
  type        = string
  nullable    = false

  validation {
    condition     = length(trimspace(var.namespace)) > 0
    error_message = "namespace must be non-empty."
  }
}

variable "enable_hop_tls" {
  description = "Provision internal hop TLS CA and Hub leaf Secret (true when hub_replica_count > 1 or conduit_relay_mode == \"external\")."
  type        = bool
  default     = false
  nullable    = false
}

variable "enable_peer_secret" {
  description = "Provision Relay leaf Secret and shared HMAC peer Secret (true when conduit_relay_mode == \"external\")."
  type        = bool
  default     = false
  nullable    = false

  validation {
    condition     = !var.enable_peer_secret || var.enable_hop_tls
    error_message = "enable_peer_secret = true requires enable_hop_tls = true."
  }
}

variable "server_name" {
  description = "DNS SAN verified in Hub and Relay peer certificates (<fullname>-relay.<namespace>.svc). Required when enable_hop_tls is true."
  type        = string
  default     = ""
  nullable    = false

  validation {
    condition     = !var.enable_hop_tls || length(trimspace(var.server_name)) > 0
    error_message = "server_name is required when enable_hop_tls is true."
  }
}

variable "peer_secret_rotation" {
  description = "Opaque rotation token for the HMAC peer secret. Changing this value rotates random_password.peer (in terraform mode) and updates peer_secret_checksum (triggering rolling restarts of Hub and Relay pods)."
  type        = string
  default     = ""
  nullable    = false
}

variable "secret_manager" {
  description = "Google Cloud Secret Manager CSI configuration when mode = \"secret_manager\". Creates (create_secrets = true, default) or references (create_secrets = false) Secret Manager secret shells (<hub>-conduit-ca, <hub>-conduit-tls-hub, <hub>-conduit-tls-relay, <hub>-conduit-peer) and binds per-secret roles/secretmanager.secretAccessor to Hub and Relay GSAs without storing key bytes in Terraform state."
  type = object({
    project_id            = string
    hub_sa_email          = string
    relay_sa_email        = optional(string)
    create_secrets        = optional(bool, true)
    ca_secret_id          = optional(string)
    hub_tls_secret_id     = optional(string)
    relay_tls_secret_id   = optional(string)
    peer_secret_id        = optional(string)
    peer_secret_key       = optional(string, "SCION_SERVER_HUB_CONDUIT_PEERSECRET")
    replication_locations = optional(list(string), [])
    ca_version            = optional(string, "latest")
    hub_tls_version       = optional(string, "latest")
    relay_tls_version     = optional(string, "latest")
    peer_version          = optional(string, "latest")
  })
  default = null

  validation {
    condition     = var.mode == "secret_manager" || var.secret_manager == null
    error_message = "secret_manager must be null unless mode is \"secret_manager\"."
  }

  validation {
    condition = (
      var.mode != "secret_manager" ||
      !var.enable_hop_tls ||
      (
        var.secret_manager != null &&
        try(length(trimspace(var.secret_manager.project_id)), 0) > 0 &&
        try(length(trimspace(var.secret_manager.hub_sa_email)), 0) > 0
      )
    )
    error_message = "secret_manager.project_id and secret_manager.hub_sa_email are required when mode is \"secret_manager\" and enable_hop_tls is true."
  }

  validation {
    condition = (
      var.mode != "secret_manager" ||
      !var.enable_peer_secret ||
      (
        var.secret_manager != null &&
        try(length(trimspace(var.secret_manager.relay_sa_email)), 0) > 0
      )
    )
    error_message = "secret_manager.relay_sa_email is required when mode is \"secret_manager\" and enable_peer_secret is true."
  }

  validation {
    condition = (
      var.secret_manager == null
      ? true
      : alltrue([
        for v in [
          var.secret_manager.ca_secret_id,
          var.secret_manager.hub_tls_secret_id,
          var.secret_manager.relay_tls_secret_id,
          var.secret_manager.peer_secret_id,
          var.secret_manager.peer_secret_key,
          var.secret_manager.ca_version,
          var.secret_manager.hub_tls_version,
          var.secret_manager.relay_tls_version,
          var.secret_manager.peer_version,
        ] : (v == null ? true : length(trimspace(v)) > 0)
      ])
    )
    error_message = "Optional secret_manager secret IDs, key, and versions must be non-empty when set."
  }
}
