# Cloud Run v2 Job running the standalone trajectory converter
# (`sciontool trajectory convert`).
#
# Execution environment & process bounds:
#   - `EXECUTION_ENVIRONMENT_GEN2` provides full Linux syscall support needed
#     by `sciontool internal normalize-exec` (`prctl(PR_SET_DUMPABLE, 0)`,
#     `setrlimit`, and process-group `SIGKILL` cleanup).
#   - `task_count = 1` and `parallelism = 1` bound each job execution to a
#     single container instance.
#   - Cloud Run gen2 enforces per-instance memory/CPU cgroup limits and a
#     platform-fixed process/thread ceiling per instance, while `sciontool`
#     enforces `RLIMIT_AS`, `RLIMIT_CPU`, `RLIMIT_FSIZE`, `RLIMIT_NOFILE=256`,
#     and process-group termination on every `--single-run` worker and converter
#     subprocess. Cloud Run v2 does not expose a configurable `pids.max` /
#     `RLIMIT_NPROC` knob in the Job API; see README.md for details.
#   - An explicit in-memory `empty_dir` volume is mounted at `var.work_dir`
#     with `size_limit = var.work_dir_size_limit` so per-run spooling is capped
#     and cannot exhaust the Go processes' RAM inside the container memory limit.

locals {
  storage_url = "gs://${var.bucket_name}/${var.hub_id}/"

  converter_job_name = coalesce(
    var.converter_job_name,
    "${trim(substr(local.sanitized_hub_slug, 0, 35), "-")}-${local.hub_hash_suffix}-traj-conv"
  )

  converter_args = concat(
    [
      "--storage", local.storage_url,
      "--work-dir", var.work_dir,
      "--settle", var.settle,
      "--format", "json",
      "--timeout", var.run_timeout,
      "--cpu-seconds", tostring(var.cpu_seconds),
      "--max-address-space-mib", tostring(var.max_address_space_mib),
      "--single-run-max-address-space-mib", tostring(var.single_run_max_address_space_mib),
      "--gomemlimit", var.gomemlimit,
    ],
    var.scope_project_id != null && var.scope_project_id != "" ? ["--project", var.scope_project_id] : [],
    var.scope_harness != null && var.scope_harness != "" ? ["--harness", var.scope_harness] : [],
    var.max_runs > 0 ? ["--max-runs", tostring(var.max_runs)] : [],
  )
}

resource "google_cloud_run_v2_job" "trajectory_converter" {
  project             = var.project_id
  location            = var.region
  name                = local.converter_job_name
  deletion_protection = var.deletion_protection
  labels              = var.labels

  lifecycle {
    precondition {
      condition     = var.max_address_space_mib <= var.single_run_max_address_space_mib
      error_message = "max_address_space_mib (${var.max_address_space_mib}) must not exceed single_run_max_address_space_mib (${var.single_run_max_address_space_mib})."
    }
  }

  template {
    task_count  = 1
    parallelism = 1

    template {
      service_account       = google_service_account.converter.email
      execution_environment = "EXECUTION_ENVIRONMENT_GEN2"
      timeout               = var.task_timeout
      max_retries           = var.max_retries

      containers {
        image = var.converter_image
        args  = local.converter_args

        resources {
          limits = {
            cpu    = var.cpu
            memory = var.memory
          }
        }

        volume_mounts {
          name       = "work-dir"
          mount_path = var.work_dir
        }
      }

      volumes {
        name = "work-dir"
        empty_dir {
          medium     = "MEMORY"
          size_limit = var.work_dir_size_limit
        }
      }
    }
  }

  depends_on = [
    google_storage_bucket_iam_member.converter_object_viewer,
    google_storage_bucket_iam_member.converter_object_creator,
    google_project_iam_member.converter_log_writer,
  ]
}
