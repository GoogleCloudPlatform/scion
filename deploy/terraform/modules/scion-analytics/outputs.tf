output "converter_service_account_email" {
  description = "Email of the dedicated service account running the trajectory converter Cloud Run Job."
  value       = google_service_account.converter.email
}

output "converter_service_account_name" {
  description = "Full resource name of the trajectory converter service account."
  value       = google_service_account.converter.name
}

output "converter_job_name" {
  description = "Name of the Cloud Run v2 Job running the trajectory converter."
  value       = google_cloud_run_v2_job.trajectory_converter.name
}

output "converter_job_id" {
  description = "Full resource ID of the Cloud Run v2 Job running the trajectory converter."
  value       = google_cloud_run_v2_job.trajectory_converter.id
}

output "storage_url" {
  description = "Storage root URL passed to sciontool trajectory convert (--storage)."
  value       = local.storage_url
}

output "scheduler_job_name" {
  description = "Name of the Cloud Scheduler job triggering the converter, or null when scheduler_enabled = false."
  value       = var.scheduler_enabled ? google_cloud_scheduler_job.trajectory_converter[0].name : null
}

output "scheduler_service_account_email" {
  description = "Email of the Cloud Scheduler invoker service account, or null when scheduler_enabled = false."
  value       = var.scheduler_enabled ? google_service_account.scheduler[0].email : null
}

output "converter_iam_conditions" {
  description = "Prefix-scoped GCS IAM condition expressions applied to the converter service account."
  value = {
    object_viewer_expression  = local.converter_viewer_condition_expression
    object_creator_expression = local.converter_creator_condition_expression
  }
}

output "warehouse_dataset_id" {
  description = "BigQuery dataset ID for the per-hub analytics warehouse, or null when enable_warehouse = false."
  value       = var.enable_warehouse ? google_bigquery_dataset.warehouse[0].dataset_id : null
}

output "warehouse_location" {
  description = "BigQuery dataset and DTS transfer location, or null when enable_warehouse = false."
  value       = var.enable_warehouse ? local.warehouse_location : null
}

output "warehouse_raw_table_ids" {
  description = "Map of raw table keys to BigQuery table IDs (empty map when enable_warehouse = false)."
  value       = { for k, t in google_bigquery_table.raw : k => t.table_id }
}

output "warehouse_transfer_config_names" {
  description = "Map of raw table keys to BigQuery DTS transfer config resource names (empty map when enable_warehouse = false)."
  value       = { for k, c in google_bigquery_data_transfer_config.raw_gcs : k => c.name }
}

output "warehouse_transfer_service_account_email" {
  description = "Email of the dedicated BigQuery DTS transfer service account, or null when enable_warehouse = false."
  value       = var.enable_warehouse ? google_service_account.warehouse_transfer[0].email : null
}

output "warehouse_transfer_iam_condition_expression" {
  description = "Prefix-scoped GCS IAM condition expression applied to the BigQuery DTS transfer service account, or null when enable_warehouse = false."
  value       = var.enable_warehouse ? local.warehouse_viewer_condition_expression : null
}

output "warehouse_curated_table_ids" {
  description = "Map of curated and curation-state table keys to BigQuery table IDs (empty map when enable_warehouse = false)."
  value       = { for k, t in google_bigquery_table.curated : k => t.table_id }
}

output "warehouse_curation_transfer_config_name" {
  description = "Resource name of the BigQuery curation scheduled query DTS config, or null when enable_warehouse = false."
  value       = var.enable_warehouse ? google_bigquery_data_transfer_config.curate[0].name : null
}

output "warehouse_curation_service_account_email" {
  description = "Email of the dedicated BigQuery curation scheduled query service account, or null when enable_warehouse = false."
  value       = var.enable_warehouse ? google_service_account.warehouse_curation[0].email : null
}
