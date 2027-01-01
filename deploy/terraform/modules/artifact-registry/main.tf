# Shared Docker repo. Every hub pulls hub_image from here, each at its own
# tag; building, pushing, and pruning images (cleanup policies) are separate,
# out-of-band processes, not something this module manages.

resource "google_artifact_registry_repository" "this" {
  project       = var.project_id
  location      = var.region
  repository_id = "${var.name_prefix}-scion"
  format        = "DOCKER"

  # Allow operators or separate automation stacks to manage Artifact Registry
  # cleanup policies out-of-band (e.g. via `gcloud artifacts repositories
  # set-cleanup-policies`) without causing shared-infra plan drift or wiping
  # out policies on apply.
  lifecycle {
    ignore_changes = [
      cleanup_policies,
      cleanup_policy_dry_run,
    ]
  }
}
