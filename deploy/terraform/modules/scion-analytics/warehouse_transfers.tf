# Hourly BigQuery Data Transfer Service (DTS) Cloud Storage transfers for each
# Tier A analytics prefix under gs://<bucket>/<hub_id>/analytics/v1/ (C5).
#
# Key DTS constraints (see README.md for operational details):
#   - DTS `*` wildcards do not expand directories, so `data_path_template`
#     uses one `*` per path level (`dt=*/project=*/*.jsonl.gz` for converter
#     streams and `dt=*/*.jsonl.gz` for Hub-exported streams). The static
#     prefix before the first `*` (`<hub_id>/analytics/v1/<stream>/dt=`) stays
#     strictly under `<hub_id>/analytics/v1/` for `objectListPrefix` IAM.
#   - Incremental `APPEND` tracks GCS last-modified timestamps; because
#     Tier A objects are written with `ifGenerationMatch=0` (immutable), each
#     object is loaded once without a minimum-file-age parameter.
#   - `ignore_unknown_values = "true"` allows additive producer schema changes
#     without failing ingestion; `max_bad_records = "0"` fails fast on malformed
#     JSON or type mismatches.

resource "google_bigquery_data_transfer_config" "raw_gcs" {
  for_each = var.enable_warehouse ? local.warehouse_raw_tables : {}

  project                = var.project_id
  location               = local.warehouse_location
  display_name           = "scion-${var.hub_id}-${each.key}"
  data_source_id         = "google_cloud_storage"
  destination_dataset_id = google_bigquery_dataset.warehouse[0].dataset_id
  schedule               = var.warehouse_transfer_schedule
  service_account_name   = google_service_account.warehouse_transfer[0].email

  params = {
    data_path_template              = "gs://${var.bucket_name}/${var.hub_id}/analytics/v1/${each.value.prefix}/${each.value.file_glob}"
    destination_table_name_template = each.key
    file_format                     = "JSON"
    write_disposition               = "APPEND"
    ignore_unknown_values           = "true"
    max_bad_records                 = "0"
  }

  depends_on = [
    google_bigquery_table.raw,
    google_project_iam_member.warehouse_dts_service_agent,
    google_service_account_iam_member.warehouse_dts_token_creator,
    google_storage_bucket_iam_member.warehouse_transfer_object_viewer,
    google_bigquery_dataset_iam_member.warehouse_transfer_data_editor,
    google_project_iam_member.warehouse_transfer_job_user,
  ]
}
