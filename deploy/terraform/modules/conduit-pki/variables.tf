variable "mode" {
  description = "PKI provisioning mode. Phase 1 implements \"terraform\" (per-hub ECDSA P-256 CA, separate Hub and Relay leaf Secrets, and HMAC peer Secret)."
  type        = string
  default     = "terraform"
  nullable    = false

  validation {
    condition     = contains(["terraform"], var.mode)
    error_message = "mode must be \"terraform\"."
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
  description = "Opaque rotation token for the HMAC peer secret. Changing this value rotates random_password.peer and updates peer_secret_checksum (triggering rolling restarts of Hub and Relay pods)."
  type        = string
  default     = ""
  nullable    = false
}
