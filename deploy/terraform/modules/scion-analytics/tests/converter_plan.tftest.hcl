# Plan-time coverage for modules/scion-analytics under a mock google provider.
# Proves exact IAM condition expressions on the real bucket IAM resources
# (no raw write, output-prefix get + list present), Cloud Run Job image/args/
# resource bounds, Cloud Scheduler wiring, GCP-valid derived names for
# digit-leading / 1-char / 63-char hub IDs, and input validations without
# touching GCP APIs.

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

  # --- IAM: exact equality on real google_storage_bucket_iam_member resources ---
  assert {
    condition     = google_storage_bucket_iam_member.converter_object_viewer.role == "roles/storage.objectViewer"
    error_message = "converter viewer grant must use roles/storage.objectViewer."
  }

  assert {
    condition     = google_storage_bucket_iam_member.converter_object_viewer.bucket == var.bucket_name
    error_message = "converter viewer grant must target var.bucket_name."
  }

  assert {
    condition = google_storage_bucket_iam_member.converter_object_viewer.condition[0].expression == join("", [
      "(resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/trajectories/v1/raw/\") || ",
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/trajectories/v1/atif/\") || ",
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/analytics/v1/usage_records/\") || ",
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/analytics/v1/run_inventories/\")) || ",
      "(resource.type == \"storage.googleapis.com/Bucket\" && (",
      "api.getAttribute(\"storage.googleapis.com/objectListPrefix\", \"\").startsWith(\"${var.hub_id}/trajectories/v1/raw/\") || ",
      "api.getAttribute(\"storage.googleapis.com/objectListPrefix\", \"\").startsWith(\"${var.hub_id}/trajectories/v1/atif/\") || ",
      "api.getAttribute(\"storage.googleapis.com/objectListPrefix\", \"\").startsWith(\"${var.hub_id}/analytics/v1/usage_records/\") || ",
      "api.getAttribute(\"storage.googleapis.com/objectListPrefix\", \"\").startsWith(\"${var.hub_id}/analytics/v1/run_inventories/\")))",
    ])
    error_message = "converter_object_viewer.condition[0].expression must exactly match the prefix-scoped raw + output get/list CEL expression."
  }

  assert {
    condition     = google_storage_bucket_iam_member.converter_object_creator.role == "roles/storage.objectCreator"
    error_message = "converter creator grant must use roles/storage.objectCreator."
  }

  assert {
    condition = google_storage_bucket_iam_member.converter_object_creator.condition[0].expression == join(" || ", [
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/analytics/v1/usage_records/\")",
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/analytics/v1/run_inventories/\")",
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/trajectories/v1/atif/\")",
    ])
    error_message = "converter_object_creator.condition[0].expression must exactly match the 3 output-prefix-only CEL expression (no raw write, no broadening clause)."
  }

  assert {
    condition     = google_storage_bucket_iam_member.converter_folder_creator.role == "roles/storage.objectCreator"
    error_message = "converter HNS folder creator grant must use roles/storage.objectCreator (create-only, no folder rename/delete)."
  }

  assert {
    condition     = google_storage_bucket_iam_member.converter_folder_creator.bucket == var.bucket_name
    error_message = "converter HNS folder creator grant must target var.bucket_name."
  }

  assert {
    condition = google_storage_bucket_iam_member.converter_folder_creator.condition[0].expression == join(" || ", [
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/folders/${var.hub_id}/analytics/v1/usage_records/\")",
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/folders/${var.hub_id}/analytics/v1/run_inventories/\")",
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/folders/${var.hub_id}/trajectories/v1/atif/\")",
      "resource.name == \"projects/_/buckets/${var.bucket_name}/folders/${var.hub_id}/analytics/\"",
      "resource.name == \"projects/_/buckets/${var.bucket_name}/folders/${var.hub_id}/analytics/v1/\"",
    ])
    error_message = "converter_folder_creator.condition[0].expression must exactly match the HNS output-prefix + intermediate analytics folder CEL expression (no /objects/, no /managedFolders/, no raw/)."
  }

  assert {
    condition = (
      !strcontains(google_storage_bucket_iam_member.converter_folder_creator.condition[0].expression, "/objects/") &&
      !strcontains(google_storage_bucket_iam_member.converter_folder_creator.condition[0].expression, "/managedFolders/") &&
      !strcontains(google_storage_bucket_iam_member.converter_folder_creator.condition[0].expression, "trajectories/v1/raw/") &&
      !strcontains(google_storage_bucket_iam_member.converter_folder_creator.condition[0].expression, "usage_events") &&
      !strcontains(google_storage_bucket_iam_member.converter_folder_creator.condition[0].expression, "lifecycle_events")
    )
    error_message = "converter_folder_creator condition must never match /objects/, /managedFolders/, trajectories/v1/raw/, usage_events, or lifecycle_events."
  }

  assert {
    condition     = output.converter_iam_conditions.folder_creator_expression == google_storage_bucket_iam_member.converter_folder_creator.condition[0].expression
    error_message = "output.converter_iam_conditions.folder_creator_expression must match converter_folder_creator.condition[0].expression."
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
    condition     = google_cloud_run_v2_job.trajectory_converter.template[0].template[0].timeout == "3300s"
    error_message = "Cloud Run Job default timeout must be 3300s (below hourly schedule)."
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

run "digit_leading_hex_hub_id_produces_valid_gcp_names" {
  command = plan

  variables {
    hub_id = "3f2a9c1b0d4e"
  }

  assert {
    condition     = can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.converter.account_id))
    error_message = "converter SA account_id '${google_service_account.converter.account_id}' must match GCP SA regex (6-30 chars, starting with a letter)."
  }

  assert {
    condition     = can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.scheduler[0].account_id))
    error_message = "scheduler SA account_id '${google_service_account.scheduler[0].account_id}' must match GCP SA regex (6-30 chars, starting with a letter)."
  }

  assert {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$", google_cloud_run_v2_job.trajectory_converter.name))
    error_message = "Cloud Run Job name '${google_cloud_run_v2_job.trajectory_converter.name}' must match GCP Cloud Run regex (<= 63 chars, starting with a letter)."
  }

  assert {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$", google_cloud_scheduler_job.trajectory_converter[0].name))
    error_message = "Cloud Scheduler job name '${google_cloud_scheduler_job.trajectory_converter[0].name}' must match GCP name regex (<= 63 chars, starting with a letter)."
  }
}

run "single_digit_hub_id_produces_valid_gcp_names" {
  command = plan

  variables {
    hub_id = "9"
  }

  assert {
    condition     = can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.converter.account_id))
    error_message = "converter SA account_id '${google_service_account.converter.account_id}' must match GCP SA regex for 1-char hub_id."
  }

  assert {
    condition     = can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.scheduler[0].account_id))
    error_message = "scheduler SA account_id '${google_service_account.scheduler[0].account_id}' must match GCP SA regex for 1-char hub_id."
  }

  assert {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$", google_cloud_run_v2_job.trajectory_converter.name))
    error_message = "Cloud Run Job name '${google_cloud_run_v2_job.trajectory_converter.name}' must match GCP Cloud Run regex for 1-char hub_id."
  }

  assert {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$", google_cloud_scheduler_job.trajectory_converter[0].name))
    error_message = "Cloud Scheduler job name '${google_cloud_scheduler_job.trajectory_converter[0].name}' must match GCP name regex for 1-char hub_id."
  }
}

run "max_length_63_char_hub_id_produces_valid_gcp_names" {
  command = plan

  variables {
    hub_id = "9a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0ab"
  }

  assert {
    condition     = can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.converter.account_id))
    error_message = "converter SA account_id '${google_service_account.converter.account_id}' must match GCP SA regex (<= 30 chars) for 63-char hub_id."
  }

  assert {
    condition     = can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.scheduler[0].account_id))
    error_message = "scheduler SA account_id '${google_service_account.scheduler[0].account_id}' must match GCP SA regex (<= 30 chars) for 63-char hub_id."
  }

  assert {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$", google_cloud_run_v2_job.trajectory_converter.name))
    error_message = "Cloud Run Job name '${google_cloud_run_v2_job.trajectory_converter.name}' must match GCP Cloud Run regex (<= 63 chars) for 63-char hub_id."
  }

  assert {
    condition     = can(regex("^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$", google_cloud_scheduler_job.trajectory_converter[0].name))
    error_message = "Cloud Scheduler job name '${google_cloud_scheduler_job.trajectory_converter[0].name}' must match GCP name regex (<= 63 chars) for 63-char hub_id."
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
