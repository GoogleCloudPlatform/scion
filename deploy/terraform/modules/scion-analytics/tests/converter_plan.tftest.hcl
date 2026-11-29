# Plan-time coverage for modules/scion-analytics under a mock google provider.
# Proves IAM prefix conditions (no raw write, output-prefix get + list present),
# Cloud Run Job image/args/resource bounds, Cloud Scheduler wiring, and input
# validations without touching GCP APIs.

mock_provider "google" {}

variables {
  project_id      = "example-project"
  region          = "us-central1"
  hub_id          = "hub-prod-1"
  bucket_name     = "example-project-hub-prod-1-artifacts"
  converter_image = "us-central1-docker.pkg.dev/example-project/public-docker/scion-trajectory-converter:v0.4.0"
}

run "default_plan_wires_iam_job_and_scheduler" {
  command = plan

  # --- IAM: objectViewer covers raw + all 3 output prefixes (get + list) ---
  assert {
    condition     = google_storage_bucket_iam_member.converter_object_viewer.role == "roles/storage.objectViewer"
    error_message = "converter viewer grant must use roles/storage.objectViewer."
  }

  assert {
    condition     = google_storage_bucket_iam_member.converter_object_viewer.bucket == var.bucket_name
    error_message = "converter viewer grant must target var.bucket_name."
  }

  assert {
    condition = (
      strcontains(output.converter_iam_conditions.object_viewer_expression, "projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/trajectories/v1/raw/") &&
      strcontains(output.converter_iam_conditions.object_viewer_expression, "projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/trajectories/v1/atif/") &&
      strcontains(output.converter_iam_conditions.object_viewer_expression, "projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/analytics/v1/usage_records/") &&
      strcontains(output.converter_iam_conditions.object_viewer_expression, "projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/analytics/v1/run_inventories/")
    )
    error_message = "objectViewer condition must grant objects.get on raw and all three output prefixes (atif, usage_records, run_inventories)."
  }

  assert {
    condition = (
      strcontains(output.converter_iam_conditions.object_viewer_expression, "storage.googleapis.com/objectListPrefix") &&
      strcontains(output.converter_iam_conditions.object_viewer_expression, "startsWith(\"${var.hub_id}/trajectories/v1/raw/\")") &&
      strcontains(output.converter_iam_conditions.object_viewer_expression, "startsWith(\"${var.hub_id}/trajectories/v1/atif/\")") &&
      strcontains(output.converter_iam_conditions.object_viewer_expression, "startsWith(\"${var.hub_id}/analytics/v1/usage_records/\")") &&
      strcontains(output.converter_iam_conditions.object_viewer_expression, "startsWith(\"${var.hub_id}/analytics/v1/run_inventories/\")")
    )
    error_message = "objectViewer condition must grant prefix-scoped objects.list on raw and output prefixes."
  }

  # --- IAM: objectCreator covers ONLY the 3 output prefixes (NEVER raw) ---
  assert {
    condition     = google_storage_bucket_iam_member.converter_object_creator.role == "roles/storage.objectCreator"
    error_message = "converter creator grant must use roles/storage.objectCreator."
  }

  assert {
    condition = (
      strcontains(output.converter_iam_conditions.object_creator_expression, "projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/analytics/v1/usage_records/") &&
      strcontains(output.converter_iam_conditions.object_creator_expression, "projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/analytics/v1/run_inventories/") &&
      strcontains(output.converter_iam_conditions.object_creator_expression, "projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/trajectories/v1/atif/")
    )
    error_message = "objectCreator condition must grant create on usage_records, run_inventories, and atif."
  }

  assert {
    condition     = !strcontains(output.converter_iam_conditions.object_creator_expression, "trajectories/v1/raw/")
    error_message = "objectCreator condition MUST NOT allow writing to trajectories/v1/raw/."
  }

  # --- Cloud Run Job: image, args, gen2, single-instance bounds, memory volume ---
  assert {
    condition     = google_cloud_run_v2_job.trajectory_converter.template[0].task_count == 1
    error_message = "Cloud Run Job must set task_count = 1."
  }

  assert {
    condition     = google_cloud_run_v2_job.trajectory_converter.template[0].parallelism == 1
    error_message = "Cloud Run Job must set parallelism = 1."
  }

  assert {
    condition     = google_cloud_run_v2_job.trajectory_converter.template[0].template[0].execution_environment == "EXECUTION_ENVIRONMENT_GEN2"
    error_message = "Cloud Run Job must use EXECUTION_ENVIRONMENT_GEN2."
  }

  assert {
    condition     = google_cloud_run_v2_job.trajectory_converter.template[0].template[0].max_retries == 0
    error_message = "Cloud Run Job default max_retries must be 0."
  }

  assert {
    condition     = google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].image == var.converter_image
    error_message = "Cloud Run Job container must use var.converter_image."
  }

  assert {
    condition = (
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "--storage") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "gs://${var.bucket_name}/${var.hub_id}/") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "--settle") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "2h") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "--work-dir") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "/tmp/scion-conv")
    )
    error_message = "Cloud Run Job args must include --storage, --settle 2h, and --work-dir."
  }

  assert {
    condition     = google_cloud_run_v2_job.trajectory_converter.template[0].template[0].volumes[0].empty_dir[0].medium == "MEMORY"
    error_message = "work-dir volume must be an in-memory empty_dir."
  }

  # --- Cloud Scheduler wiring ---
  assert {
    condition     = length(google_cloud_scheduler_job.trajectory_converter) == 1
    error_message = "Cloud Scheduler job must be created by default."
  }

  assert {
    condition     = google_cloud_scheduler_job.trajectory_converter[0].schedule == "0 * * * *"
    error_message = "Cloud Scheduler default schedule must be hourly ('0 * * * *')."
  }

  assert {
    condition     = google_cloud_scheduler_job.trajectory_converter[0].http_target[0].http_method == "POST"
    error_message = "Cloud Scheduler must POST to the Cloud Run v2 Job :run endpoint."
  }

  assert {
    condition     = endswith(google_cloud_scheduler_job.trajectory_converter[0].http_target[0].uri, ":run")
    error_message = "Cloud Scheduler target URI must end with :run."
  }

  assert {
    condition     = length(google_cloud_run_v2_job_iam_member.scheduler_invoker) == 1 && google_cloud_run_v2_job_iam_member.scheduler_invoker[0].role == "roles/run.invoker"
    error_message = "Scheduler invoker SA must receive roles/run.invoker on the Cloud Run Job."
  }
}

run "scheduler_disabled_omits_scheduler_resources" {
  command = plan

  variables {
    scheduler_enabled = false
  }

  assert {
    condition     = length(google_cloud_scheduler_job.trajectory_converter) == 0
    error_message = "Cloud Scheduler job must not be created when scheduler_enabled = false."
  }

  assert {
    condition     = length(google_service_account.scheduler) == 0
    error_message = "Scheduler invoker SA must not be created when scheduler_enabled = false."
  }

  assert {
    condition     = length(google_cloud_run_v2_job_iam_member.scheduler_invoker) == 0
    error_message = "Scheduler run.invoker grant must not be created when scheduler_enabled = false."
  }
}

run "optional_scope_flags_passed_to_container" {
  command = plan

  variables {
    scope_project_id = "proj-alpha"
    scope_harness    = "claude"
    max_runs         = 25
    max_retries      = 1
  }

  assert {
    condition = (
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "--project") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "proj-alpha") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "--harness") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "claude") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "--max-runs") &&
      contains(google_cloud_run_v2_job.trajectory_converter.template[0].template[0].containers[0].args, "25")
    )
    error_message = "Optional scope flags (--project, --harness, --max-runs) must be passed when configured."
  }
}

run "rejects_max_retries_above_one" {
  command = plan

  variables {
    max_retries = 2
  }

  expect_failures = [
    var.max_retries,
  ]
}

run "rejects_converter_as_above_single_run_as" {
  command = plan

  variables {
    max_address_space_mib            = 8192
    single_run_max_address_space_mib = 6144
  }

  expect_failures = [
    google_cloud_run_v2_job.trajectory_converter,
  ]
}

run "rejects_unsafe_hub_id" {
  command = plan

  variables {
    hub_id = "bad/../hub"
  }

  expect_failures = [
    var.hub_id,
  ]
}
