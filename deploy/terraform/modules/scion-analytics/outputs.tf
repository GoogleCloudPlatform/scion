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
    folder_creator_expression = local.converter_folder_creator_condition_expression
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

output "warehouse_precedence_table_id" {
  description = "BigQuery table ID for the operator-editable usage_source_precedence table, or null when enable_warehouse = false."
  value       = var.enable_warehouse ? google_bigquery_table.usage_source_precedence[0].table_id : null
}

output "warehouse_precedence_seed_job_id" {
  description = "BigQuery job ID for the idempotent usage_source_precedence seed MERGE job, or null when enable_warehouse = false."
  value       = var.enable_warehouse ? google_bigquery_job.warehouse_precedence_seed[0].job_id : null
}

output "warehouse_view_ids" {
  description = "Map of analytical view names to BigQuery view table IDs (empty map when enable_warehouse = false)."
  value = var.enable_warehouse ? {
    usage_source_precedence_effective = google_bigquery_table.view_usage_source_precedence_effective[0].table_id
    run_aliases                       = google_bigquery_table.view_run_aliases[0].table_id
    agent_dim_history                 = google_bigquery_table.view_agent_dim_history[0].table_id
    agent_dim_current                 = google_bigquery_table.view_agent_dim_current[0].table_id
    agent_runs                        = google_bigquery_table.view_agent_runs[0].table_id
    usage_rows                        = google_bigquery_table.view_usage_rows[0].table_id
    usage_best                        = google_bigquery_table.view_usage_best[0].table_id
    usage_reconciliation              = google_bigquery_table.view_usage_reconciliation[0].table_id
    usage_by_run                      = google_bigquery_table.view_usage_by_run[0].table_id
    usage_by_task                     = google_bigquery_table.view_usage_by_task[0].table_id
    message_metadata                  = google_bigquery_table.view_message_metadata[0].table_id
    message_bookkeeping_events        = google_bigquery_table.view_message_bookkeeping_events[0].table_id
    delivery_attempts                 = google_bigquery_table.view_delivery_attempts[0].table_id
    delivery_outcomes                 = google_bigquery_table.view_delivery_outcomes[0].table_id
    message_delivery_links            = google_bigquery_table.view_message_delivery_links[0].table_id
  } : {}
}

output "warehouse_pricing_table_ids" {
  description = "Map of native pricing table keys to BigQuery table IDs (empty map when enable_warehouse = false)."
  value = var.enable_warehouse ? {
    model_price_overrides = google_bigquery_table.model_price_overrides[0].table_id
  } : {}
}

output "warehouse_pricing_catalog_view_ids" {
  description = "Map of immutable pricing catalog literal/UNION ALL view names to BigQuery view table IDs (empty map when enable_warehouse = false)."
  value = var.enable_warehouse ? {
    pricing_snapshots     = google_bigquery_table.view_pricing_snapshots[0].table_id
    model_prices          = google_bigquery_table.view_model_prices[0].table_id
    model_aliases         = google_bigquery_table.view_model_aliases[0].table_id
    pricing_normalization = google_bigquery_table.view_pricing_normalization[0].table_id
    unpriceable_models    = google_bigquery_table.view_unpriceable_models[0].table_id
  } : {}
}

output "warehouse_pricing_view_ids" {
  description = "Map of pricing analytical and override-validation view names to BigQuery view table IDs (empty map when enable_warehouse = false)."
  value = var.enable_warehouse ? {
    model_price_overrides_effective = google_bigquery_table.view_model_price_overrides_effective[0].table_id
    model_price_overrides_issues    = google_bigquery_table.view_model_price_overrides_issues[0].table_id
    usage_priced                    = google_bigquery_table.view_usage_priced[0].table_id
    usage_priced_by_run             = google_bigquery_table.view_usage_priced_by_run[0].table_id
    usage_priced_by_task            = google_bigquery_table.view_usage_priced_by_task[0].table_id
  } : {}
}
