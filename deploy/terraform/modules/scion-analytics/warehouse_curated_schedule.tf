# Scheduled multi-statement GoogleSQL curation query for the per-hub BigQuery
# warehouse (contract C7, P8.2b).
#
# Runs as a single `google_bigquery_data_transfer_config` with
# `data_source_id = "scheduled_query"` under the dedicated curation SA. The SQL
# script lives in `sql/curate.sql.tftpl` and is rendered via `templatefile()`.
# `destination_dataset_id` and `destination_table_name_template` are omitted as
# required for multi-statement scripts.

resource "google_bigquery_data_transfer_config" "curate" {
  count = var.enable_warehouse ? 1 : 0

  project              = var.project_id
  location             = local.warehouse_location
  display_name         = "scion-${var.hub_id}-curate"
  data_source_id       = "scheduled_query"
  schedule             = var.warehouse_curation_schedule
  service_account_name = google_service_account.warehouse_curation[0].email

  params = {
    query = templatefile("${path.module}/sql/curate.sql.tftpl", {
      project_id          = var.project_id
      dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
      hub_id              = var.hub_id
      overlap_hours       = var.warehouse_curation_overlap_hours
      chunk_lookback_days = var.warehouse_curation_chunk_lookback_days
    })
  }

  depends_on = [
    google_bigquery_table.raw,
    google_bigquery_table.curated,
    google_project_iam_member.warehouse_dts_service_agent,
    google_service_account_iam_member.warehouse_curation_dts_token_creator,
    google_bigquery_table_iam_member.warehouse_curation_raw_viewer,
    google_bigquery_table_iam_member.warehouse_curation_curated_editor,
    google_project_iam_member.warehouse_curation_job_user,
  ]
}
