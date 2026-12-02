# Shared inputs for the scion-analytics module. Future phases (BigQuery/DTS)
# add their own variables alongside these without restructuring the converter
# resources.

variable "project_id" {
  description = "GCP project ID where the converter Cloud Run Job, Cloud Scheduler job, and service accounts are created."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.project_id))
    error_message = "project_id must be a valid GCP project ID (6-30 lowercase letters, digits, or hyphens)."
  }
}

variable "region" {
  description = "GCP region for the Cloud Run Job and Cloud Scheduler job."
  type        = string
  default     = "us-central1"

  validation {
    condition     = length(trimspace(var.region)) > 0
    error_message = "region must be non-empty."
  }
}

variable "hub_id" {
  description = "Scion hub identifier used as the top-level prefix inside the GCS bucket (gs://<bucket>/<hub_id>/)."
  type        = string

  validation {
    condition     = can(regex("^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$", var.hub_id)) && !strcontains(var.hub_id, "..")
    error_message = "hub_id must be 1-63 safe path characters ([A-Za-z0-9._-]) starting with an alphanumeric character and containing no '..'."
  }
}

variable "bucket_name" {
  description = "GCS bucket holding raw L0 trajectories and receiving converted L1 analytics and ATIF objects."
  type        = string

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9._-]{1,61}[a-z0-9]$", var.bucket_name))
    error_message = "bucket_name must be a valid GCS bucket name."
  }
}

# --- Trajectory converter job inputs ---

variable "converter_image" {
  description = "Container image URI for the slim scion-trajectory-converter image (entrypoint: sciontool trajectory convert)."
  type        = string

  validation {
    condition     = length(trimspace(var.converter_image)) > 0
    error_message = "converter_image must be a non-empty container image reference."
  }
}

variable "converter_job_name" {
  description = "Optional override for the Cloud Run Job name. Defaults to 'sc-<slug>-<hash6>-traj-conv' (<= 52 chars, starting with a letter)."
  type        = string
  default     = null

  validation {
    condition     = var.converter_job_name == null || can(regex("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$", var.converter_job_name))
    error_message = "converter_job_name must be a valid Cloud Run resource name (lowercase letters, digits, hyphens; <= 63 chars)."
  }
}

variable "converter_service_account_id" {
  description = "Optional override for the converter service account ID (6-30 chars). Defaults to a hub-scoped name."
  type        = string
  default     = null

  validation {
    condition     = var.converter_service_account_id == null || can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.converter_service_account_id))
    error_message = "converter_service_account_id must be 6-30 lowercase letters, digits, or hyphens starting with a letter."
  }
}

variable "scheduler_service_account_id" {
  description = "Optional override for the Cloud Scheduler invoker service account ID (6-30 chars). Defaults to a hub-scoped name."
  type        = string
  default     = null

  validation {
    condition     = var.scheduler_service_account_id == null || can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.scheduler_service_account_id))
    error_message = "scheduler_service_account_id must be 6-30 lowercase letters, digits, or hyphens starting with a letter."
  }
}

variable "settle" {
  description = "Minimum age of a run's newest manifest committed_at before it is eligible for conversion (default 2h)."
  type        = string
  default     = "2h"

  validation {
    condition     = can(regex("^[0-9]+(s|m|h)$", var.settle))
    error_message = "settle must be a Go duration such as '30m' or '2h'."
  }
}

variable "scope_project_id" {
  description = "Optional --project filter to restrict the job to a single Scion project ID."
  type        = string
  default     = null
}

variable "scope_harness" {
  description = "Optional --harness filter to restrict the job to a single harness name."
  type        = string
  default     = null
}

variable "max_runs" {
  description = "Maximum eligible runs converted per job execution (0 = unlimited)."
  type        = number
  default     = 0

  validation {
    condition     = var.max_runs >= 0 && floor(var.max_runs) == var.max_runs
    error_message = "max_runs must be a non-negative integer."
  }
}

variable "work_dir" {
  description = "Writable scratch directory mounted inside the container for per-run spooling. On Cloud Run gen2, in-memory empty_dir volumes count against the container memory limit."
  type        = string
  default     = "/tmp/scion-conv"

  validation {
    condition     = startswith(var.work_dir, "/") && length(var.work_dir) > 1
    error_message = "work_dir must be an absolute non-root path (for example /tmp/scion-conv)."
  }
}

variable "work_dir_size_limit" {
  description = "Size cap for the in-memory empty_dir volume mounted at work_dir (counts against container memory)."
  type        = string
  default     = "2Gi"

  validation {
    condition     = can(regex("^[0-9]+(Mi|Gi)$", var.work_dir_size_limit))
    error_message = "work_dir_size_limit must be a Kubernetes quantity in Mi or Gi (for example 2Gi)."
  }
}

variable "cpu" {
  description = "Cloud Run Job container vCPU limit."
  type        = string
  default     = "2"

  validation {
    condition     = contains(["1", "2", "4", "6", "8"], var.cpu)
    error_message = "cpu must be one of 1, 2, 4, 6, 8."
  }
}

variable "memory" {
  description = "Cloud Run Job container memory limit. Must accommodate parent + single-run child + converter RSS (each soft-capped by gomemlimit) plus one run's in-memory work_dir spool (default 4Gi)."
  type        = string
  default     = "4Gi"

  validation {
    condition     = can(regex("^[0-9]+(Mi|Gi)$", var.memory))
    error_message = "memory must be a Kubernetes quantity in Mi or Gi (for example 4Gi)."
  }
}

variable "task_timeout" {
  description = "Maximum wall-clock duration for a single Cloud Run Job task execution (seconds suffix, default '3300s' — 55 minutes, below the default hourly schedule to avoid overlapping executions)."
  type        = string
  default     = "3300s"

  validation {
    condition     = can(regex("^[0-9]+s$", var.task_timeout))
    error_message = "task_timeout must be a duration in seconds with an 's' suffix (for example '3600s')."
  }
}

variable "max_retries" {
  description = "Cloud Run Job task max_retries. Restricted to 0 or 1 because the converter is idempotent and tracks its own per-run attempt markers."
  type        = number
  default     = 0

  validation {
    condition     = contains([0, 1], var.max_retries)
    error_message = "max_retries must be 0 or 1."
  }
}

variable "run_timeout" {
  description = "Per-run converter subprocess wall-clock timeout passed via --timeout."
  type        = string
  default     = "30m"

  validation {
    condition     = can(regex("^[0-9]+(s|m|h)$", var.run_timeout))
    error_message = "run_timeout must be a Go duration such as '30m'."
  }
}

variable "cpu_seconds" {
  description = "Per-run converter subprocess RLIMIT_CPU ceiling in seconds passed via --cpu-seconds."
  type        = number
  default     = 1200

  validation {
    condition     = var.cpu_seconds > 0 && floor(var.cpu_seconds) == var.cpu_seconds
    error_message = "cpu_seconds must be a positive integer."
  }
}

variable "max_address_space_mib" {
  description = "Per-run converter subprocess RLIMIT_AS ceiling in MiB passed via --max-address-space-mib. Must not exceed single_run_max_address_space_mib."
  type        = number
  default     = 4096

  validation {
    condition     = var.max_address_space_mib > 0 && floor(var.max_address_space_mib) == var.max_address_space_mib
    error_message = "max_address_space_mib must be a positive integer."
  }
}

variable "single_run_max_address_space_mib" {
  description = "Per-run worker child RLIMIT_AS ceiling in MiB passed via --single-run-max-address-space-mib."
  type        = number
  default     = 6144

  validation {
    condition     = var.single_run_max_address_space_mib > 0 && floor(var.single_run_max_address_space_mib) == var.single_run_max_address_space_mib
    error_message = "single_run_max_address_space_mib must be a positive integer."
  }
}

variable "gomemlimit" {
  description = "Soft Go heap limit passed via --gomemlimit to the single-run child and converter subprocesses."
  type        = string
  default     = "768MiB"

  validation {
    condition     = can(regex("^[0-9]+(MiB|GiB)$", var.gomemlimit))
    error_message = "gomemlimit must be a Go memory limit such as '768MiB' or '1GiB'."
  }
}

variable "deletion_protection" {
  description = "Whether to enable deletion protection on the Cloud Run Job and (when enable_warehouse = true) the BigQuery dataset (delete_contents_on_destroy = !var.deletion_protection) and raw tables. Recommend true for production warehouses."
  type        = bool
  default     = false
}

# --- Cloud Scheduler trigger inputs ---

variable "scheduler_enabled" {
  description = "Whether to provision a Cloud Scheduler job to trigger the trajectory converter periodically."
  type        = bool
  default     = true
}

variable "schedule" {
  description = "Unix-cron schedule for Cloud Scheduler (default hourly)."
  type        = string
  default     = "0 * * * *"

  validation {
    condition     = length(trimspace(var.schedule)) > 0
    error_message = "schedule must be a non-empty cron expression."
  }
}

variable "schedule_time_zone" {
  description = "IANA time zone for the Cloud Scheduler schedule."
  type        = string
  default     = "UTC"

  validation {
    condition     = length(trimspace(var.schedule_time_zone)) > 0
    error_message = "schedule_time_zone must be non-empty."
  }
}

variable "labels" {
  description = "Optional labels applied to the Cloud Run Job and (when enable_warehouse = true) BigQuery dataset and raw tables."
  type        = map(string)
  default     = {}
}

# --- BigQuery warehouse & Data Transfer Service inputs ---

variable "enable_warehouse" {
  description = "Whether to provision the per-hub BigQuery dataset, raw ingestion tables, dedicated DTS service account, prefix-scoped GCS IAM, and hourly Cloud Storage transfers."
  type        = bool
  default     = false
}

variable "project_number" {
  description = "Optional GCP project number used to construct the BigQuery Data Transfer Service agent identity (service-<project_number>@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com). When null and enable_warehouse = true, looked up via data.google_project."
  type        = string
  default     = null

  validation {
    condition     = var.project_number == null || can(regex("^[0-9]+$", var.project_number))
    error_message = "project_number must be numeric when set."
  }
}

variable "warehouse_dataset_id" {
  description = "Optional override for the BigQuery dataset ID. Defaults to 'scion_analytics_<slug>_<hash6>'."
  type        = string
  default     = null

  validation {
    condition     = var.warehouse_dataset_id == null ? true : (length(var.warehouse_dataset_id) >= 1 && length(var.warehouse_dataset_id) <= 1024 && can(regex("^[A-Za-z0-9_]+$", var.warehouse_dataset_id)))
    error_message = "warehouse_dataset_id must be 1-1024 alphanumeric or underscore characters."
  }
}

variable "warehouse_location" {
  description = "BigQuery dataset and Data Transfer Service location (e.g. 'US', 'EU', or a GCP region compatible with var.bucket_name). Defaults to var.region."
  type        = string
  default     = null

  validation {
    condition     = var.warehouse_location == null ? true : length(trimspace(var.warehouse_location)) > 0
    error_message = "warehouse_location must be non-empty when set."
  }
}

variable "warehouse_transfer_service_account_id" {
  description = "Optional override for the dedicated BigQuery DTS transfer service account ID (6-30 chars). Defaults to a hub-scoped name."
  type        = string
  default     = null

  validation {
    condition     = var.warehouse_transfer_service_account_id == null || can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.warehouse_transfer_service_account_id))
    error_message = "warehouse_transfer_service_account_id must be 6-30 lowercase letters, digits, or hyphens starting with a letter."
  }
}

variable "warehouse_transfer_schedule" {
  description = "BigQuery Data Transfer Service schedule expression for recurring GCS loads (defaults to 'every 1 hours'; GCP Cloud Storage transfer minimum interval is 15 minutes per https://docs.cloud.google.com/bigquery/docs/cloud-storage-transfer-overview)."
  type        = string
  default     = "every 1 hours"

  validation {
    condition     = length(trimspace(var.warehouse_transfer_schedule)) > 0
    error_message = "warehouse_transfer_schedule must be non-empty."
  }
}

variable "warehouse_default_table_expiration_ms" {
  description = "Optional default table expiration in milliseconds for the BigQuery dataset (null = never expire)."
  type        = number
  default     = null

  validation {
    condition     = var.warehouse_default_table_expiration_ms == null ? true : (var.warehouse_default_table_expiration_ms >= 3600000 && floor(var.warehouse_default_table_expiration_ms) == var.warehouse_default_table_expiration_ms)
    error_message = "warehouse_default_table_expiration_ms must be null or an integer >= 3600000 (1 hour)."
  }
}

variable "warehouse_raw_partition_expiration_ms" {
  description = "Optional partition expiration in milliseconds for raw ingestion-time partitioned tables (null = never expire)."
  type        = number
  default     = null

  validation {
    condition     = var.warehouse_raw_partition_expiration_ms == null ? true : (var.warehouse_raw_partition_expiration_ms >= 86400000 && floor(var.warehouse_raw_partition_expiration_ms) == var.warehouse_raw_partition_expiration_ms)
    error_message = "warehouse_raw_partition_expiration_ms must be null or an integer >= 86400000 (1 day)."
  }
}

# --- BigQuery curated layer & scheduled query inputs (P8.2b) ---

variable "warehouse_curation_service_account_id" {
  description = "Optional override for the dedicated BigQuery curation scheduled query service account ID (6-30 chars). Defaults to a hub-scoped name."
  type        = string
  default     = null

  validation {
    condition     = var.warehouse_curation_service_account_id == null || can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.warehouse_curation_service_account_id))
    error_message = "warehouse_curation_service_account_id must be 6-30 lowercase letters, digits, or hyphens starting with a letter."
  }
}

variable "warehouse_curation_schedule" {
  description = "BigQuery Data Transfer Service schedule expression for the curation scheduled query (defaults to 'every 1 hours from 00:30 to 23:30', a fixed :30 UTC hourly start-time interval offset from synchronized top-of-hour DTS loads; release activation also remains count-verified)."
  type        = string
  default     = "every 1 hours from 00:30 to 23:30"

  validation {
    condition     = length(trimspace(var.warehouse_curation_schedule)) > 0
    error_message = "warehouse_curation_schedule must be non-empty."
  }
}

variable "warehouse_curation_overlap_hours" {
  description = "Lookback overlap window in hours subtracted from each stream's stored _PARTITIONTIME watermark when scanning raw DAY-partitioned tables incrementally (defaults to 24 so at least the prior UTC day partition is always re-checked)."
  type        = number
  default     = 24

  validation {
    condition     = var.warehouse_curation_overlap_hours >= 1 && floor(var.warehouse_curation_overlap_hours) == var.warehouse_curation_overlap_hours
    error_message = "warehouse_curation_overlap_hours must be a positive integer (>= 1)."
  }
}

variable "warehouse_curation_chunk_lookback_days" {
  description = "Maximum partition lookback in days prior to an eligible release's inventory partition when reading clustered raw_usage_records and raw_run_inventories (bounds hourly scan cost; chunks older than this lookback relative to their inventory will not satisfy completeness until the lookback is raised or chunks are re-emitted)."
  type        = number
  default     = 30

  validation {
    condition     = var.warehouse_curation_chunk_lookback_days >= 1 && floor(var.warehouse_curation_chunk_lookback_days) == var.warehouse_curation_chunk_lookback_days
    error_message = "warehouse_curation_chunk_lookback_days must be a positive integer (>= 1)."
  }
}

variable "warehouse_curated_partition_expiration_ms" {
  description = "Optional partition expiration in milliseconds for partitioned curated and quarantine tables (null = never expire)."
  type        = number
  default     = null

  validation {
    condition     = var.warehouse_curated_partition_expiration_ms == null ? true : (var.warehouse_curated_partition_expiration_ms >= 86400000 && floor(var.warehouse_curated_partition_expiration_ms) == var.warehouse_curated_partition_expiration_ms)
    error_message = "warehouse_curated_partition_expiration_ms must be null or an integer >= 86400000 (1 day)."
  }
}

# --- BigQuery pricing layer inputs (P8.3b) ---

variable "pricing_snapshots_dir" {
  description = "Optional path to the directory containing immutable pricing snapshot JSON files (<YYYY-MM-DD>.json). Defaults to pkg/pricing/snapshots in this repository."
  type        = string
  default     = null
}

variable "pricing_seed_nonce" {
  description = "Optional nonce mixed into the pricing seed BigQuery job_id hash. Bump only if a seed table was manually recreated with identical snapshot SQL and BigQuery rejects reuse of the previous job_id."
  type        = string
  default     = ""
}
