# Dedicated service account and table-level least-privilege IAM for the
# BigQuery curation scheduled query (contract C7, P8.2b).
#
# Least-privilege contract:
#   - Dedicated curation SA (`google_service_account.warehouse_curation[0]`),
#     separate from the DTS Cloud Storage transfer SA.
#   - Project DTS service agent (`service-<project_number>@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com`)
#     receives `roles/iam.serviceAccountTokenCreator` ONLY on the dedicated
#     curation SA so BigQuery Scheduled Queries can impersonate it.
#   - Curation SA receives table-level `roles/bigquery.dataViewer` on the four
#     `raw_*` landing tables (read-only; cannot modify or truncate raw replay
#     data) and table-level `roles/bigquery.dataEditor` ONLY on the seven
#     curated/state tables (temp tables live in the script's anonymous dataset).
#   - Curation SA receives `roles/bigquery.jobUser` on the project to execute
#     query jobs.
#   - Curation SA receives ZERO GCS bucket roles and NO dataset-wide editor role.
#   - NO Scion binary, converter SA, or scheduler SA receives any BigQuery role.
#   - All grants use additive `*_iam_member` resources exclusively.

locals {
  warehouse_curation_sa_account_id = coalesce(
    var.warehouse_curation_service_account_id,
    "sc-${trim(substr(local.sanitized_hub_slug, 0, 14), "-")}-${local.hub_hash_suffix}-cur",
  )
}

resource "google_service_account" "warehouse_curation" {
  count = var.enable_warehouse ? 1 : 0

  project      = var.project_id
  account_id   = local.warehouse_curation_sa_account_id
  display_name = "Scion BigQuery curation (${var.hub_id})"
  description  = "Dedicated identity for BigQuery scheduled curation query on hub ${var.hub_id}. Table-scoped BigQuery access only (read raw_*, write curated/state); no GCS or Hub credentials."
}

resource "google_service_account_iam_member" "warehouse_curation_dts_token_creator" {
  count = var.enable_warehouse ? 1 : 0

  service_account_id = google_service_account.warehouse_curation[0].name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = "serviceAccount:${local.warehouse_dts_service_agent}"
}

resource "google_bigquery_table_iam_member" "warehouse_curation_raw_viewer" {
  for_each = var.enable_warehouse ? local.warehouse_raw_tables : {}

  project    = var.project_id
  dataset_id = google_bigquery_dataset.warehouse[0].dataset_id
  table_id   = google_bigquery_table.raw[each.key].table_id
  role       = "roles/bigquery.dataViewer"
  member     = "serviceAccount:${google_service_account.warehouse_curation[0].email}"
}

resource "google_bigquery_table_iam_member" "warehouse_curation_curated_editor" {
  for_each = var.enable_warehouse ? local.warehouse_curated_tables : {}

  project    = var.project_id
  dataset_id = google_bigquery_dataset.warehouse[0].dataset_id
  table_id   = google_bigquery_table.curated[each.key].table_id
  role       = "roles/bigquery.dataEditor"
  member     = "serviceAccount:${google_service_account.warehouse_curation[0].email}"
}

resource "google_project_iam_member" "warehouse_curation_job_user" {
  count = var.enable_warehouse ? 1 : 0

  project = var.project_id
  role    = "roles/bigquery.jobUser"
  member  = "serviceAccount:${google_service_account.warehouse_curation[0].email}"
}
