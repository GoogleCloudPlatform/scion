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
