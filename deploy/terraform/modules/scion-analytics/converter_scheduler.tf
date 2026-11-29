# Optional Cloud Scheduler trigger for the trajectory converter Cloud Run Job.
# Uses a dedicated invoker service account whose sole grant is `roles/run.invoker`
# on this specific Cloud Run Job (never project-wide).

locals {
  scheduler_sa_account_id = coalesce(
    var.scheduler_service_account_id,
    "sc-${trim(substr(local.sanitized_hub_slug, 0, 13), "-")}-${local.hub_hash_suffix}-sched"
  )

  scheduler_job_name = "${local.converter_job_name}-sched"
}

resource "google_service_account" "scheduler" {
  count = var.scheduler_enabled ? 1 : 0

  project      = var.project_id
  account_id   = local.scheduler_sa_account_id
  display_name = "Scion trajectory converter scheduler (${var.hub_id})"
  description  = "Dedicated Cloud Scheduler invoker identity for ${local.converter_job_name}. Holds roles/run.invoker on that job only."
}

resource "google_cloud_run_v2_job_iam_member" "scheduler_invoker" {
  count = var.scheduler_enabled ? 1 : 0

  project  = var.project_id
  location = var.region
  name     = google_cloud_run_v2_job.trajectory_converter.name
  role     = "roles/run.invoker"
  member   = "serviceAccount:${google_service_account.scheduler[0].email}"
}

resource "google_cloud_scheduler_job" "trajectory_converter" {
  count = var.scheduler_enabled ? 1 : 0

  project     = var.project_id
  region      = var.region
  name        = local.scheduler_job_name
  description = "Periodic trigger for Scion trajectory converter Cloud Run Job (${var.hub_id})"
  schedule    = var.schedule
  time_zone   = var.schedule_time_zone

  http_target {
    http_method = "POST"
    uri         = "https://run.googleapis.com/v2/projects/${var.project_id}/locations/${var.region}/jobs/${google_cloud_run_v2_job.trajectory_converter.name}:run"

    oauth_token {
      service_account_email = google_service_account.scheduler[0].email
    }
  }

  depends_on = [
    google_cloud_run_v2_job_iam_member.scheduler_invoker,
  ]
}
