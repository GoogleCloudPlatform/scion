# `scion-analytics` Terraform Module

Provisions GCP data-engineering resources for Scion analytics. Resources are
separated by responsibility so future phases (BigQuery datasets, Data Transfer
Service) can be added alongside without restructuring existing state:

- `converter_iam.tf` — Dedicated service account and prefix-conditioned GCS IAM
  for the trajectory converter job.
- `converter_job.tf` — Cloud Run v2 Job running `sciontool trajectory convert`.
- `converter_scheduler.tf` — Optional Cloud Scheduler trigger and dedicated
  `roles/run.invoker` service account.

Because trajectory conversion is decoupled from the Hub (the job reads L0 raw
objects and Hub-authored manifests directly from GCS and never contacts the
Hub), this module is intentionally standalone rather than coupled into
`configurations/hub` or `configurations/hub-gke`.

## IAM Design (Least Privilege)

All grants use additive `*_iam_member` resources (never authoritative
`*_iam_binding` or `*_iam_policy`):

| Role | Scope | Condition |
|---|---|---|
| `roles/storage.objectViewer` | `var.bucket_name` | `objects.get` and prefix-scoped `objects.list` on `<hub_id>/trajectories/v1/raw/`, `<hub_id>/trajectories/v1/atif/`, `<hub_id>/analytics/v1/usage_records/`, and `<hub_id>/analytics/v1/run_inventories/`. |
| `roles/storage.objectCreator` | `var.bucket_name` | `objects.create` ONLY on `<hub_id>/analytics/v1/usage_records/`, `<hub_id>/analytics/v1/run_inventories/`, and `<hub_id>/trajectories/v1/atif/`. Never `trajectories/v1/raw/`. |
| `roles/run.invoker` | `google_cloud_run_v2_job.trajectory_converter` | Granted only to the dedicated Cloud Scheduler invoker SA when `scheduler_enabled = true`. |

Cloud Run captures container stdout/stderr to Cloud Logging automatically, so no project-wide `roles/logging.logWriter` grant is assigned to the converter service account.

Why `objectViewer` includes the three output prefixes: the converter uses
create-if-absent (`ifGenerationMatch=0`) writes and reads existing objects to
verify SHA-256 hashes on collision, and lists completion/failed/attempt markers
under `trajectories/v1/atif/`. `objectCreator` alone causes every invocation to
abort on marker discovery or idempotent hash verification.

The converter service account has **no** write access to `trajectories/v1/raw/`,
**no** read access to Tier B prefixes outside `raw/` and `atif/`, **no** Hub
credentials, and **no** Secret Manager access.

## Memory Sizing and `/tmp` Spool

In Cloud Run gen2, in-memory `empty_dir` volumes count against the container's
memory limit. This module mounts a `medium = "MEMORY"` volume at `var.work_dir`
(default `/tmp/scion-conv`, `size_limit = "2Gi"`) inside a `4Gi` container:

- Parent process: soft heap ceiling `768MiB` (`GOMEMLIMIT`)
- `--single-run` worker child: soft heap ceiling `var.gomemlimit` (`768MiB`),
  `RLIMIT_AS = 6144 MiB` virtual
- Grandchild converter subprocess: soft heap ceiling `var.gomemlimit`
  (`768MiB`), `RLIMIT_AS = 4096 MiB` virtual
- Per-run spool under `var.work_dir`: capped at `var.work_dir_size_limit`
  (`2Gi`) and removed immediately after each run finishes.

## Process and PID Bounds on Cloud Run

- **Enforced by this module / Cloud Run:** `task_count = 1` and
  `parallelism = 1` restrict each execution to one container instance, and
  `task_timeout` defaults to `3300s` (55 minutes, below the default hourly
  schedule) to avoid overlapping scheduled executions. Cloud Run enforces
  container CPU and memory limits.
- **Enforced by `sciontool internal normalize-exec`:** `RLIMIT_AS`,
  `RLIMIT_CPU`, `RLIMIT_FSIZE`, `RLIMIT_NOFILE=256`, `PR_SET_DUMPABLE=0`,
  `PR_SET_NO_NEW_PRIVS`, scrubbed environment, and process-group `SIGKILL`
  cleanup on exit/timeout.
- **Documented gap (PID bound):** the Cloud Run v2 Job API does not expose a
  configurable `pids.max` or `RLIMIT_NPROC` limit, so per-subprocess PID count
  is not bounded by Cloud Run. Built-in Go converters do not spawn child
  processes; future untrusted third-party exporters require additional
  seccomp/cgroup containment.

## Prerequisites

1. **Uniform bucket-level access:** the GCS bucket (`var.bucket_name`) must
   have `uniform_bucket_level_access = true` enabled, which GCP requires for
   bucket-level IAM Conditions.
2. **APIs:** enable the following APIs in the target GCP project (for example
   via `modules/project-services`):
   - `run.googleapis.com`
   - `cloudscheduler.googleapis.com` (when `scheduler_enabled = true`)
   - `iam.googleapis.com`

## Usage

```hcl
module "scion_analytics" {
  source = "../../modules/scion-analytics"

  project_id      = var.project_id
  region          = var.region
  hub_id          = "my-hub"
  bucket_name     = "my-project-my-hub-artifacts"
  converter_image = "us-central1-docker.pkg.dev/my-project/public-docker/scion-trajectory-converter:v0.4.0"

  # Optional overrides:
  # settle            = "2h"
  # schedule          = "0 * * * *"
  # scheduler_enabled = true
}
```
