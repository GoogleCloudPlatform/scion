# Dedicated service account and prefix-conditioned GCS IAM for the standalone
# trajectory converter job.
#
# Least-privilege contract:
#   - Read + list (`roles/storage.objectViewer`) on:
#       1. <hub_id>/trajectories/v1/raw/
#       2. <hub_id>/trajectories/v1/atif/
#       3. <hub_id>/analytics/v1/usage_records/
#       4. <hub_id>/analytics/v1/run_inventories/
#     Read + list on the three output prefixes is required because the job
#     performs create-if-absent (`ifGenerationMatch=0`) + read-existing SHA-256
#     hash verification on collision and lists completion/failed/attempt markers
#     under `trajectories/v1/atif/` (`objectCreator` alone aborts every run).
#   - Create (`roles/storage.objectCreator`, no overwrite/delete) ONLY on:
#       1. <hub_id>/analytics/v1/usage_records/
#       2. <hub_id>/analytics/v1/run_inventories/
#       3. <hub_id>/trajectories/v1/atif/
#     A second additive `roles/storage.objectCreator` binding (`converter_folder_creator`)
#     scopes `storage.folders.create` (no rename/delete) strictly to `/folders/`
#     resources on those 3 output prefixes (plus exact-match `<hub_id>/analytics/`
#     and `<hub_id>/analytics/v1/`) for buckets with Hierarchical Namespace (HNS)
#     enabled; it is an inert no-op on flat-namespace buckets.
#   - NO write to `trajectories/v1/raw/`.
#   - NO read of Tier B objects outside `trajectories/v1/raw/` and
#     `trajectories/v1/atif/`.
#   - NO Hub credentials, NO Secret Manager access, NO authoritative IAM
#     bindings (`*_iam_member` exclusively).

locals {
  sanitized_hub_slug = trim(replace(lower(var.hub_id), "/[^a-z0-9-]/", "-"), "-")
  hub_hash_suffix    = substr(sha256(var.hub_id), 0, 6)

  # Always start derived names with a fixed letter ("sc-") so digit-leading
  # hub IDs (including default 12-char hex hub IDs) satisfy GCP's ^[a-z]...
  # naming requirement while staying <= 30 chars (SA) / <= 63 chars (job).
  converter_sa_account_id = coalesce(
    var.converter_service_account_id,
    "sc-${trim(substr(local.sanitized_hub_slug, 0, 14), "-")}-${local.hub_hash_suffix}-conv"
  )

  raw_prefix             = "${var.hub_id}/trajectories/v1/raw/"
  atif_prefix            = "${var.hub_id}/trajectories/v1/atif/"
  usage_records_prefix   = "${var.hub_id}/analytics/v1/usage_records/"
  run_inventories_prefix = "${var.hub_id}/analytics/v1/run_inventories/"

  output_prefixes = [
    local.usage_records_prefix,
    local.run_inventories_prefix,
    local.atif_prefix,
  ]

  viewer_prefixes = [
    local.raw_prefix,
    local.atif_prefix,
    local.usage_records_prefix,
    local.run_inventories_prefix,
  ]

  # Bucket object and HNS folder resource prefixes in GCP IAM Conditions.
  bucket_objects_base = "projects/_/buckets/${var.bucket_name}/objects/"
  bucket_folders_base = "projects/_/buckets/${var.bucket_name}/folders/"

  # Viewer condition: objects.get on any of the 4 owned prefixes OR
  # objects.list on the bucket scoped to one of those 4 prefixes (8 logical
  # operators total, well within GCP's 12-operator CEL limit).
  viewer_object_clauses = [
    for p in local.viewer_prefixes :
    "resource.name.startsWith(\"${local.bucket_objects_base}${p}\")"
  ]
  viewer_list_clauses = [
    for p in local.viewer_prefixes :
    "api.getAttribute(\"storage.googleapis.com/objectListPrefix\", \"\").startsWith(\"${p}\")"
  ]
  converter_viewer_condition_expression = "(${join(" || ", local.viewer_object_clauses)}) || (resource.type == \"storage.googleapis.com/Bucket\" && (${join(" || ", local.viewer_list_clauses)}))"

  # Creator condition: objects.create ONLY on the 3 output prefixes (never raw).
  creator_object_clauses = [
    for p in local.output_prefixes :
    "resource.name.startsWith(\"${local.bucket_objects_base}${p}\")"
  ]
  converter_creator_condition_expression = join(" || ", local.creator_object_clauses)

  # HNS folder creator condition: on buckets with Hierarchical Namespace (HNS)
  # enabled, uploading an object under a non-existent folder implicitly creates
  # missing parent folders and requires `storage.folders.create` on
  # `projects/_/buckets/<bucket>/folders/<path>/`. `roles/storage.objectCreator`
  # includes `storage.folders.create` while excluding `storage.folders.rename`
  # and `storage.folders.delete` (avoiding `roles/storage.objectUser` and
  # `roles/storage.folderAdmin`, which would allow renaming or deleting folders).
  # Scoping this separate additive binding strictly to `/folders/` resources
  # (never `/objects/` or `/managedFolders/`) under the 3 output prefixes (plus
  # exact-match intermediate `<hub_id>/analytics/` and `<hub_id>/analytics/v1/`
  # folders when analytics export has not yet created them) avoids ForceNew
  # replacement of `converter_object_creator`, preserves create-only immutability,
  # and keeps zero write access to `trajectories/v1/raw/`. On flat-namespace
  # buckets, `/folders/` resources do not exist and this binding is an inert
  # no-op.
  folder_creator_prefix_clauses = [
    for p in local.output_prefixes :
    "resource.name.startsWith(\"${local.bucket_folders_base}${p}\")"
  ]
  folder_creator_parent_clauses = [
    "resource.name == \"${local.bucket_folders_base}${var.hub_id}/analytics/\"",
    "resource.name == \"${local.bucket_folders_base}${var.hub_id}/analytics/v1/\"",
  ]
  converter_folder_creator_condition_expression = join(" || ", concat(
    local.folder_creator_prefix_clauses,
    local.folder_creator_parent_clauses,
  ))
}

resource "google_service_account" "converter" {
  project      = var.project_id
  account_id   = local.converter_sa_account_id
  display_name = "Scion trajectory converter (${var.hub_id})"
  description  = "Dedicated identity for the standalone trajectory converter Cloud Run Job. Scoped strictly to raw read and L1/ATIF output prefixes in ${var.bucket_name}; no Hub credentials or Secret Manager access."
}

# condition{} fields (title, description, expression) are ForceNew on GCP IAM
# bindings; keep explanatory prose in HCL comments rather than the description.
resource "google_storage_bucket_iam_member" "converter_object_viewer" {
  bucket = var.bucket_name
  role   = "roles/storage.objectViewer"
  member = "serviceAccount:${google_service_account.converter.email}"

  condition {
    title       = "scion-traj-conv-read-${local.hub_hash_suffix}"
    description = "Read and prefix-scoped list on raw input and L1/ATIF output prefixes for hub ${var.hub_id}."
    expression  = local.converter_viewer_condition_expression
  }
}

resource "google_storage_bucket_iam_member" "converter_object_creator" {
  bucket = var.bucket_name
  role   = "roles/storage.objectCreator"
  member = "serviceAccount:${google_service_account.converter.email}"

  condition {
    title       = "scion-traj-conv-write-${local.hub_hash_suffix}"
    description = "Create-only access on usage_records, run_inventories, and atif output prefixes for hub ${var.hub_id} (no raw write)."
    expression  = local.converter_creator_condition_expression
  }
}

resource "google_storage_bucket_iam_member" "converter_folder_creator" {
  bucket = var.bucket_name
  role   = "roles/storage.objectCreator"
  member = "serviceAccount:${google_service_account.converter.email}"

  condition {
    title       = "scion-traj-conv-hns-folders-${local.hub_hash_suffix}"
    description = "HNS folder creation on usage_records, run_inventories, and atif output prefixes for hub ${var.hub_id} (create-only folders, no raw/rename/delete)."
    expression  = local.converter_folder_creator_condition_expression
  }
}
