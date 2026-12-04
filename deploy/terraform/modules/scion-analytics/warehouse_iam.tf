# Dedicated service account and least-privilege IAM for BigQuery Data Transfer
# Service (DTS) Cloud Storage loads into the per-hub warehouse dataset.
#
# Least-privilege contract (C1, C5):
#   - Dedicated transfer SA (`google_service_account.warehouse_transfer[0]`).
#   - Project DTS service agent (`service-<project_number>@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com`)
#     receives `roles/bigquerydatatransfer.serviceAgent` on `var.project_id`
#     (because `gcloud beta services identity create` provisions the identity
#     without binding the service agent role, which DTS needs to start BigQuery
#     load jobs) and `roles/iam.serviceAccountTokenCreator` ONLY on the
#     dedicated transfer SA so DTS can impersonate it.
#   - Transfer SA receives `roles/storage.objectViewer` on `var.bucket_name`
#     CONDITIONED strictly to `<hub_id>/analytics/v1/` (both `objects.get` via
#     `resource.name.startsWith(...)` and bucket `objects.list` via
#     `objectListPrefix`). It has NO access to `trajectories/v1/` and NO
#     unconditioned bucket role.
#   - Transfer SA receives `roles/bigquery.dataEditor` ONLY on the hub's
#     BigQuery dataset (not project-wide) and `roles/bigquery.jobUser` on the
#     project to execute load jobs.
#   - NO Scion binary or Hub service account receives any BigQuery role.
#   - All grants use additive `*_iam_member` resources exclusively.

data "google_project" "warehouse" {
  count      = var.enable_warehouse && var.project_number == null ? 1 : 0
  project_id = var.project_id
}

locals {
  warehouse_project_number = var.enable_warehouse ? coalesce(
    var.project_number,
    try(data.google_project.warehouse[0].number, null),
  ) : null

  warehouse_dts_service_agent = var.enable_warehouse ? "service-${local.warehouse_project_number}@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com" : null

  warehouse_transfer_sa_account_id = coalesce(
    var.warehouse_transfer_service_account_id,
    "sc-${trim(substr(local.sanitized_hub_slug, 0, 14), "-")}-${local.hub_hash_suffix}-dts",
  )

  # Single top-level analytics prefix under the hub. Covers usage_records/,
  # run_inventories/, usage_events/, and lifecycle_events/, while excluding
  # trajectories/v1/ (raw/ and atif/) and all other hub prefixes.
  warehouse_analytics_prefix = "${var.hub_id}/analytics/v1/"

  # Reuses the same object-get + bucket-list CEL pattern as converter_iam.tf.
  warehouse_viewer_condition_expression = join("", [
    "resource.name.startsWith(\"${local.bucket_objects_base}${local.warehouse_analytics_prefix}\") || ",
    "(resource.type == \"storage.googleapis.com/Bucket\" && ",
    "api.getAttribute(\"storage.googleapis.com/objectListPrefix\", \"\").startsWith(\"${local.warehouse_analytics_prefix}\"))",
  ])
}

resource "google_service_account" "warehouse_transfer" {
  count = var.enable_warehouse ? 1 : 0

  project      = var.project_id
  account_id   = local.warehouse_transfer_sa_account_id
  display_name = "Scion BigQuery DTS transfer (${var.hub_id})"
  description  = "Dedicated identity for BigQuery Data Transfer Service loads of ${var.hub_id}/analytics/v1/ into BigQuery. No access to trajectories/v1/ or Hub credentials."
}

resource "google_project_iam_member" "warehouse_dts_service_agent" {
  count = var.enable_warehouse ? 1 : 0

  project = var.project_id
  role    = "roles/bigquerydatatransfer.serviceAgent"
  member  = "serviceAccount:${local.warehouse_dts_service_agent}"
}

resource "google_service_account_iam_member" "warehouse_dts_token_creator" {
  count = var.enable_warehouse ? 1 : 0

  service_account_id = google_service_account.warehouse_transfer[0].name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "serviceAccount:${local.warehouse_dts_service_agent}"
}

# condition{} fields (title, description, expression) are ForceNew on GCP IAM
# bindings; keep explanatory prose in HCL comments rather than the description.
resource "google_storage_bucket_iam_member" "warehouse_transfer_object_viewer" {
  count = var.enable_warehouse ? 1 : 0

  bucket = var.bucket_name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.warehouse_transfer[0].email}"

  condition {
    title       = "scion-bq-dts-read-${local.hub_hash_suffix}"
    description = "Read and prefix-scoped list on ${var.hub_id}/analytics/v1/ for BigQuery DTS."
    expression  = local.warehouse_viewer_condition_expression
  }
}

resource "google_bigquery_dataset_iam_member" "warehouse_transfer_data_editor" {
  count = var.enable_warehouse ? 1 : 0

  project    = var.project_id
  dataset_id = google_bigquery_dataset.warehouse[0].dataset_id
  role       = "roles/bigquery.dataEditor"
  member     = "serviceAccount:${google_service_account.warehouse_transfer[0].email}"
}

resource "google_project_iam_member" "warehouse_transfer_job_user" {
  count = var.enable_warehouse ? 1 : 0

  project = var.project_id
  role    = "roles/bigquery.jobUser"
  member  = "serviceAccount:${google_service_account.warehouse_transfer[0].email}"
}
