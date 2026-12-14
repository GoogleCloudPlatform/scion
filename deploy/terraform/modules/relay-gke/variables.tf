variable "project_id" {
  description = "GCP project ID (used for observability.gcpProjectId)."
  type        = string
  nullable    = false
}

variable "hub_name" {
  description = "Hub name; the Helm release is named \"<hub_name>-scion-relay\"."
  type        = string
  nullable    = false
}

variable "namespace" {
  description = "Kubernetes namespace (<hub_name>-system) where helm_release.relay is installed."
  type        = string
  nullable    = false
}

variable "image_repository" {
  description = "Container image repository for the relay pods."
  type        = string
  nullable    = false
}

variable "image_digest" {
  description = "Pinned image digest (sha256:...) for the relay pods."
  type        = string
  nullable    = false
}

variable "hub_image_digest" {
  description = "Pinned image digest (sha256:...) of the companion Hub deployment, checked for parity by check.relay_image_matches_hub."
  type        = string
  nullable    = false
}

variable "allow_version_skew" {
  description = "Acknowledge an intentional image digest difference between Hub and Relay pods."
  type        = bool
  default     = false
  nullable    = false
}

variable "replicas" {
  description = "Number of relay replicas (>= 1; >= 2 recommended for HA)."
  type        = number
  default     = 2
  nullable    = false

  validation {
    condition     = var.replicas >= 1 && floor(var.replicas) == var.replicas
    error_message = "replicas must be an integer >= 1."
  }
}

variable "enable_pdb" {
  description = "Enable the relay PodDisruptionBudget (requires replicas >= 2)."
  type        = bool
  default     = false
  nullable    = false

  validation {
    condition     = !var.enable_pdb || var.replicas >= 2
    error_message = "enable_pdb = true requires replicas >= 2."
  }
}

variable "hub_internal_url" {
  description = "HTTPS URL of the Hub's internal Conduit relay Service (https://<server_name>:<tls_port>)."
  type        = string
  nullable    = false

  validation {
    condition     = startswith(var.hub_internal_url, "https://")
    error_message = "hub_internal_url must start with https://."
  }
}

variable "public_url" {
  description = "HTTPS public URL recorded as relay_instances.public_endpoint."
  type        = string
  nullable    = false

  validation {
    condition     = startswith(var.public_url, "https://")
    error_message = "public_url must start with https://."
  }
}

variable "server_name" {
  description = "DNS SAN verified on internal hop TLS certificates (<fullname>-relay.<namespace>.svc)."
  type        = string
  nullable    = false
}

variable "tls_port" {
  description = "Internal hop TLS listener port."
  type        = number
  default     = 9443
  nullable    = false
}

variable "tls_secret_name" {
  description = "Kubernetes TLS Secret holding the Relay leaf certificate and key (<hub>-conduit-tls-relay)."
  type        = string
  nullable    = false
}

variable "tls_ca_secret_name" {
  description = "Kubernetes Secret holding ca.crt (defaults to tls_secret_name when null)."
  type        = string
  default     = null
}

variable "peer_secret_name" {
  description = "Kubernetes Secret holding the shared HMAC relay-peer secret (<hub>-conduit-peer)."
  type        = string
  nullable    = false
}

variable "peer_secret_key" {
  description = "Key inside peer_secret_name holding the HMAC peer secret."
  type        = string
  default     = "SCION_SERVER_HUB_CONDUIT_PEERSECRET"
  nullable    = false
}

variable "peer_secret_checksum" {
  description = "Plan-time-known rotation token hash placed on pod annotation scion.dev/conduit-peer-checksum."
  type        = string
  default     = ""
  nullable    = false
}

variable "relay_sa_email" {
  description = "Google Service Account email bound to the relay KSA via Workload Identity."
  type        = string
  default     = null
}

variable "relay_ksa_name" {
  description = "Kubernetes ServiceAccount name for relay pods."
  type        = string
  default     = "scion-relay"
  nullable    = false
}

variable "sql_connection_name" {
  description = "Cloud SQL instance connection name (<project>:<region>:<instance>)."
  type        = string
  nullable    = false
}

variable "db_name" {
  description = "PostgreSQL database name."
  type        = string
  nullable    = false
}

variable "db_auth" {
  description = "Database authentication mode: \"iam\" (default, Cloud SQL IAM auth via --auto-iam-authn) or \"password\" (legacy BUILT_IN password fallback)."
  type        = string
  default     = "iam"
  nullable    = false

  validation {
    condition     = contains(["iam", "password"], var.db_auth)
    error_message = "db_auth must be \"iam\" or \"password\"."
  }
}

variable "db_user" {
  description = "PostgreSQL role name for relay pods."
  type        = string
  nullable    = false
}

variable "db_password" {
  description = "PostgreSQL password for relay pods (sensitive; required when db_auth == \"password\", must be null when db_auth == \"iam\")."
  type        = string
  default     = null
  sensitive   = true

  validation {
    condition     = var.db_auth == "iam" ? var.db_password == null : (var.db_password != null ? length(var.db_password) > 0 : false)
    error_message = "db_password must be null when db_auth == \"iam\" and non-empty when db_auth == \"password\"."
  }
}

variable "db_password_rotation" {
  description = "Optional rotation token placed on pod annotation scion.dev/db-password-rotation."
  type        = string
  default     = ""
  nullable    = false
}

variable "db_max_open_conns" {
  description = "Per-relay-replica PostgreSQL pool ceiling (server.database.max_open_conns)."
  type        = number
  default     = 10
  nullable    = false
}

variable "hub_replica_count" {
  description = "Number of Hub replicas (used by check.connection_budget)."
  type        = number
  default     = 1
  nullable    = false
}

variable "hub_db_max_open_conns" {
  description = "Per-Hub-replica PostgreSQL pool ceiling (used by check.connection_budget)."
  type        = number
  default     = 10
  nullable    = false
}

variable "max_connections_budget" {
  description = "Total PostgreSQL connection budget for this hub's Hub + Relay pods (checked by check.connection_budget, including +1 LISTEN connection per relay replica)."
  type        = number
  default     = 100
  nullable    = false
}

variable "lifetime_cap_seconds" {
  description = "Conduit session lifetime cap in seconds (server.hub.conduit.lifetime_cap)."
  type        = number
  default     = 3500
  nullable    = false
}

variable "lb_backend_timeout_sec" {
  description = "Load balancer backend service timeout in seconds (checked against lifetime_cap_seconds)."
  type        = number
  default     = 86400
  nullable    = false
}

variable "shutdown_grace_seconds" {
  description = "Conduit relay graceful shutdown budget in seconds (server.hub.conduit.shutdown_grace)."
  type        = number
  default     = 25
  nullable    = false

  validation {
    condition     = var.shutdown_grace_seconds >= 1
    error_message = "shutdown_grace_seconds must be >= 1."
  }
}

variable "pre_stop_sleep_seconds" {
  description = "Seconds the relay container lifecycle.preStop hook sleeps before SIGTERM (0 disables the hook)."
  type        = number
  default     = 5
  nullable    = false

  validation {
    condition     = var.pre_stop_sleep_seconds >= 0 && floor(var.pre_stop_sleep_seconds) == var.pre_stop_sleep_seconds
    error_message = "pre_stop_sleep_seconds must be an integer >= 0."
  }
}

variable "termination_grace_period_seconds" {
  description = "Kubernetes pod terminationGracePeriodSeconds (must be >= shutdown_grace_seconds + pre_stop_sleep_seconds + 15)."
  type        = number
  default     = 45
  nullable    = false

  validation {
    condition     = var.termination_grace_period_seconds >= var.shutdown_grace_seconds + var.pre_stop_sleep_seconds + 15
    error_message = "termination_grace_period_seconds must be >= shutdown_grace_seconds + pre_stop_sleep_seconds + 15 (>= 5s margin above preStop sleep plus relayShutdownTimeout = grace + 10s)."
  }
}

variable "metrics_enabled" {
  description = "Enable OTel metrics export (server.hub.observability.metrics_enabled)."
  type        = bool
  default     = true
  nullable    = false
}

variable "otel_endpoint" {
  description = "Optional OTLP gRPC endpoint passed as SCION_OTEL_ENDPOINT."
  type        = string
  default     = ""
  nullable    = false
}

variable "boot_prerequisites" {
  description = "Map of real resource attributes (such as hub_release_revision, relay_workload_identity, relay_iam_grants) that helm_release.relay must wait for before starting."
  type        = map(string)
  default     = {}
  nullable    = false
}

variable "helm_timeout" {
  description = "Timeout in seconds for helm_release.relay."
  type        = number
  default     = 600
  nullable    = false
}

variable "chart_path" {
  description = "Optional override path to the scion-relay Helm chart."
  type        = string
  default     = null
}
