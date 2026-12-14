variable "project_id" {
  description = "GCP project ID."
  type        = string
}

variable "instance_name" {
  description = "Name of the shared Cloud SQL instance (shared.sql.instance_name from shared-lookup)."
  type        = string
}

variable "hub_name" {
  description = "Hub name. The database is \"<hub_name with - replaced by _>\" and the user is \"<hub_name>\"."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{2,15}$", var.hub_name))
    error_message = "hub_name must match ^[a-z][a-z0-9-]{2,15}$."
  }
}

variable "deletion_policy" {
  description = "Optional google_sql_database deletion_policy override (e.g. \"ABANDON\"). Left unset (provider default) unless the hub's Postgres user owns objects in the database, in which case a plain DROP fails and ABANDON is needed instead."
  type        = string
  default     = null
}

variable "hub_sa_email" {
  description = "Hub service account email, granted secretAccessor on this hub's db-password secret only (one of the per-secret grants that stand in for a removed project-wide secretmanager.admin — no project-wide grant may reach secrets outside this hub's own names)."
  type        = string
}

variable "sql_connection_name" {
  description = "Cloud SQL connection name (shared.sql.connection_name from shared-lookup), used to build the DSN's ?host=/cloudsql/<connection name> suffix."
  type        = string
}

variable "password_rotation" {
  description = "Set in the hub's tfvars file (not -var) to a new value (e.g. a date, \"2026-09-28\") to rotate the password; changing it replaces the password, updates the SQL user, writes new secret versions and rolls a new hub revision. Keep the marker in the tfvars file permanently once set — never remove it or reset it to \"\", either of which takes keepers back to null and triggers another, unplanned rotation. Default \"\" is a no-op for existing state (random_password.db's keepers stay null, so no diff)."
  type        = string
  default     = ""
}

variable "enable_relay_user" {
  description = "Optional dedicated Cloud SQL user for separate Conduit Relay pods (--role relay). Default false creates nothing so existing single-binary / in-process hubs see zero plan diff. By default (relay_user_type = \"CLOUD_IAM_SERVICE_ACCOUNT\"), provisions a least-privilege IAM database user (<relay_sa_email> without .gserviceaccount.com) with no password, no Secret Manager secrets, and no cloudsqlsuperuser membership. Configure server.database.relay_role on the Hub (wired automatically via database.relayRole) so Hub schema migration applies the least-privilege PostgreSQL table grants automatically. Sets deletion_policy = \"ABANDON\" on google_sql_user.relay because PostgreSQL refuses DROP ROLE while those grants exist; revoke the grants and drop the role manually if retiring it permanently (see configurations/hub-gke/README.md)."
  type        = bool
  default     = false
  nullable    = false
}

variable "relay_user_type" {
  description = "Cloud SQL user type for google_sql_user.relay when enable_relay_user is true: \"CLOUD_IAM_SERVICE_ACCOUNT\" (default, least-privilege IAM user with no password or Secret Manager secrets) or \"BUILT_IN\" (legacy password user)."
  type        = string
  default     = "CLOUD_IAM_SERVICE_ACCOUNT"
  nullable    = false

  validation {
    condition     = contains(["CLOUD_IAM_SERVICE_ACCOUNT", "BUILT_IN"], var.relay_user_type)
    error_message = "relay_user_type must be \"CLOUD_IAM_SERVICE_ACCOUNT\" or \"BUILT_IN\"."
  }
}

variable "relay_sa_email" {
  description = "Google Service Account email for the Conduit Relay Cloud SQL IAM user (required when enable_relay_user is true and relay_user_type is \"CLOUD_IAM_SERVICE_ACCOUNT\"). The PostgreSQL role name is trimsuffix(relay_sa_email, \".gserviceaccount.com\")."
  type        = string
  default     = null

  validation {
    condition = (
      !var.enable_relay_user ||
      var.relay_user_type != "CLOUD_IAM_SERVICE_ACCOUNT" ||
      (var.relay_sa_email != null && can(regex("^[^@]+@[^@]+\\.iam\\.gserviceaccount\\.com$", var.relay_sa_email)))
    )
    error_message = "relay_sa_email must be a valid *.iam.gserviceaccount.com email when enable_relay_user is true and relay_user_type is \"CLOUD_IAM_SERVICE_ACCOUNT\"."
  }
}
