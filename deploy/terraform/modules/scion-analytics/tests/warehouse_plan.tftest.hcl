# Plan-time coverage for the opt-in BigQuery warehouse layer of
# modules/scion-analytics under a mock google provider.
#
# Proves:
#   - enable_warehouse = false (default) adds zero warehouse resources.
#   - enable_warehouse = true provisions 1 dataset, 4 ingestion-time DAY
#     partitioned raw tables with explicit JSON schemas, 4 hourly per-level
#     wildcard DTS Cloud Storage transfers, dedicated transfer SA, DTS service
#     agent token-creator grant, dataset-only dataEditor, project jobUser, and
#     exact prefix-conditioned GCS objectViewer on <hub_id>/analytics/v1/
#     (with no trajectories/v1/ access and no unconditioned bucket grant).
#   - deletion_protection flows to dataset delete_contents_on_destroy and
#     every raw table's deletion_protection.
#   - hub_id, warehouse_dataset_id, and project_number validations hold.

mock_provider "google" {}

variables {
  project_id      = "example-project"
  region          = "us-central1"
  hub_id          = "hub-prod-1"
  bucket_name     = "example-project-hub-prod-1-artifacts"
  converter_image = "us-central1-docker.pkg.dev/example-project/public-docker/scion-trajectory-converter:v0.4.0"
}

run "warehouse_disabled_by_default_creates_no_warehouse_resources" {
  command = plan

  assert {
    condition     = length(google_bigquery_dataset.warehouse) == 0
    error_message = "BigQuery dataset must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_bigquery_table.raw) == 0
    error_message = "Raw BigQuery tables must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_bigquery_data_transfer_config.raw_gcs) == 0
    error_message = "BigQuery DTS configs must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_service_account.warehouse_transfer) == 0
    error_message = "Warehouse transfer SA must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_project_iam_member.warehouse_dts_service_agent) == 0
    error_message = "DTS service agent project role must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_service_account_iam_member.warehouse_dts_token_creator) == 0
    error_message = "DTS token creator grant must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_storage_bucket_iam_member.warehouse_transfer_object_viewer) == 0
    error_message = "Warehouse GCS viewer grant must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_bigquery_dataset_iam_member.warehouse_transfer_data_editor) == 0
    error_message = "Warehouse dataset dataEditor grant must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_project_iam_member.warehouse_transfer_job_user) == 0
    error_message = "Warehouse project jobUser grant must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(data.google_project.warehouse) == 0
    error_message = "data.google_project.warehouse must not be read when enable_warehouse = false."
  }

  assert {
    condition     = output.warehouse_dataset_id == null && length(output.warehouse_raw_table_ids) == 0 && length(output.warehouse_transfer_config_names) == 0
    error_message = "Warehouse outputs must be null/empty when enable_warehouse = false."
  }
}

run "warehouse_enabled_provisions_dataset_tables_transfers_and_exact_iam" {
  command = plan

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = true
  }

  # --- Dataset ---
  assert {
    condition     = length(google_bigquery_dataset.warehouse) == 1
    error_message = "Exactly 1 BigQuery dataset must be created when enable_warehouse = true."
  }

  assert {
    condition     = google_bigquery_dataset.warehouse[0].location == "US"
    error_message = "BigQuery dataset location must match var.warehouse_location."
  }

  assert {
    condition     = google_bigquery_dataset.warehouse[0].delete_contents_on_destroy == false
    error_message = "Dataset delete_contents_on_destroy must be false when deletion_protection = true."
  }

  assert {
    condition     = length(google_bigquery_dataset.warehouse[0].dataset_id) <= 1024 && can(regex("^[A-Za-z][A-Za-z0-9_]*$", google_bigquery_dataset.warehouse[0].dataset_id))
    error_message = "Derived dataset_id '${google_bigquery_dataset.warehouse[0].dataset_id}' must be a valid BigQuery dataset ID."
  }

  # --- 4 raw tables with explicit schemas and ingestion-time DAY partitioning ---
  assert {
    condition     = length(google_bigquery_table.raw) == 4
    error_message = "Exactly 4 raw BigQuery tables must be created."
  }

  assert {
    condition = toset(keys(google_bigquery_table.raw)) == toset([
      "raw_usage_records",
      "raw_run_inventories",
      "raw_usage_events",
      "raw_lifecycle_events",
    ])
    error_message = "Raw tables must be raw_usage_records, raw_run_inventories, raw_usage_events, and raw_lifecycle_events."
  }

  assert {
    condition = alltrue([
      for k, t in google_bigquery_table.raw :
      t.table_id == k &&
      t.deletion_protection == true &&
      t.time_partitioning[0].type == "DAY" &&
      t.time_partitioning[0].field == null &&
      length(t.schema) > 10
    ])
    error_message = "Every raw table must have deletion_protection = true, ingestion-time DAY partitioning (no field), and an explicit JSON schema."
  }

  # --- 4 hourly per-level wildcard DTS transfers ---
  assert {
    condition     = length(google_bigquery_data_transfer_config.raw_gcs) == 4
    error_message = "Exactly 4 BigQuery DTS transfer configs must be created."
  }

  assert {
    condition = alltrue([
      for k, c in google_bigquery_data_transfer_config.raw_gcs :
      c.data_source_id == "google_cloud_storage" &&
      c.location == "US" &&
      c.schedule == "every 1 hours" &&
      c.params["destination_table_name_template"] == k &&
      c.params["file_format"] == "JSON" &&
      c.params["write_disposition"] == "APPEND" &&
      c.params["ignore_unknown_values"] == "true" &&
      c.params["max_bad_records"] == "0"
    ])
    error_message = "Every DTS transfer must be hourly GCS JSON APPEND with ignore_unknown_values=true and max_bad_records=0."
  }

  assert {
    condition     = google_bigquery_data_transfer_config.raw_gcs["raw_usage_records"].params["data_path_template"] == "gs://${var.bucket_name}/${var.hub_id}/analytics/v1/usage_records/dt=*/project=*/*.jsonl.gz"
    error_message = "raw_usage_records DTS data_path_template mismatch."
  }

  assert {
    condition     = google_bigquery_data_transfer_config.raw_gcs["raw_run_inventories"].params["data_path_template"] == "gs://${var.bucket_name}/${var.hub_id}/analytics/v1/run_inventories/dt=*/project=*/*.inventory.json"
    error_message = "raw_run_inventories DTS data_path_template mismatch."
  }

  assert {
    condition     = google_bigquery_data_transfer_config.raw_gcs["raw_usage_events"].params["data_path_template"] == "gs://${var.bucket_name}/${var.hub_id}/analytics/v1/usage_events/dt=*/*.jsonl.gz"
    error_message = "raw_usage_events DTS data_path_template mismatch."
  }

  assert {
    condition     = google_bigquery_data_transfer_config.raw_gcs["raw_lifecycle_events"].params["data_path_template"] == "gs://${var.bucket_name}/${var.hub_id}/analytics/v1/lifecycle_events/dt=*/*.jsonl.gz"
    error_message = "raw_lifecycle_events DTS data_path_template mismatch."
  }

  # --- Dedicated transfer SA and DTS service agent token-creator ---
  assert {
    condition     = length(google_service_account.warehouse_transfer) == 1 && can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.warehouse_transfer[0].account_id))
    error_message = "Warehouse transfer SA must be created with a valid GCP account_id."
  }

  assert {
    condition = (
      length(google_project_iam_member.warehouse_dts_service_agent) == 1 &&
      google_project_iam_member.warehouse_dts_service_agent[0].project == var.project_id &&
      google_project_iam_member.warehouse_dts_service_agent[0].role == "roles/bigquerydatatransfer.serviceAgent" &&
      google_project_iam_member.warehouse_dts_service_agent[0].member == "serviceAccount:service-123456789012@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com"
    )
    error_message = "DTS service agent must receive roles/bigquerydatatransfer.serviceAgent on var.project_id."
  }

  assert {
    condition = (
      length(google_service_account_iam_member.warehouse_dts_token_creator) == 1 &&
      google_service_account_iam_member.warehouse_dts_token_creator[0].role == "roles/iam.serviceAccountTokenCreator" &&
      google_service_account_iam_member.warehouse_dts_token_creator[0].member == "serviceAccount:service-123456789012@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com"
    )
    error_message = "DTS service agent must receive roles/iam.serviceAccountTokenCreator on the transfer SA."
  }

  # --- Prefix-conditioned GCS objectViewer (no trajectories/v1/, no unconditioned role) ---
  assert {
    condition = (
      length(google_storage_bucket_iam_member.warehouse_transfer_object_viewer) == 1 &&
      google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].bucket == var.bucket_name &&
      google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].role == "roles/storage.objectViewer" &&
      length(google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].condition) == 1
    )
    error_message = "Warehouse transfer SA must receive a conditioned roles/storage.objectViewer grant on var.bucket_name."
  }

  assert {
    condition = google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].condition[0].expression == join("", [
      "resource.name.startsWith(\"projects/_/buckets/${var.bucket_name}/objects/${var.hub_id}/analytics/v1/\") || ",
      "(resource.type == \"storage.googleapis.com/Bucket\" && ",
      "api.getAttribute(\"storage.googleapis.com/objectListPrefix\", \"\").startsWith(\"${var.hub_id}/analytics/v1/\"))",
    ])
    error_message = "Warehouse transfer GCS condition expression must match exact <hub_id>/analytics/v1/ object-get + objectListPrefix CEL."
  }

  assert {
    condition     = !strcontains(google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].condition[0].expression, "trajectories/v1/")
    error_message = "Warehouse transfer SA must have zero access to trajectories/v1/."
  }

  # --- BigQuery IAM: dataset-scoped dataEditor + project jobUser ---
  assert {
    condition = (
      length(google_bigquery_dataset_iam_member.warehouse_transfer_data_editor) == 1 &&
      google_bigquery_dataset_iam_member.warehouse_transfer_data_editor[0].role == "roles/bigquery.dataEditor" &&
      google_bigquery_dataset_iam_member.warehouse_transfer_data_editor[0].dataset_id == google_bigquery_dataset.warehouse[0].dataset_id
    )
    error_message = "Warehouse transfer SA must receive roles/bigquery.dataEditor scoped to the hub dataset only."
  }

  assert {
    condition = (
      length(google_project_iam_member.warehouse_transfer_job_user) == 1 &&
      google_project_iam_member.warehouse_transfer_job_user[0].role == "roles/bigquery.jobUser" &&
      google_project_iam_member.warehouse_transfer_job_user[0].project == var.project_id
    )
    error_message = "Warehouse transfer SA must receive roles/bigquery.jobUser on var.project_id."
  }

  # --- No project lookup needed when var.project_number is provided ---
  assert {
    condition     = length(data.google_project.warehouse) == 0
    error_message = "data.google_project.warehouse should not be queried when var.project_number is supplied."
  }
}

run "warehouse_enabled_iam_grantees_and_least_privilege" {
  # Mock-provider apply resolves computed resource attributes (SA email/name)
  # so every IAM binding's grantee (member) and target (service_account_id)
  # can be asserted directly against the dedicated transfer SA without GCP APIs.
  command = apply

  override_resource {
    target = google_service_account.warehouse_transfer
    values = {
      email = "sc-hub-prod-1-1f9f78-dts@example-project.iam.gserviceaccount.com"
      name  = "projects/example-project/serviceAccounts/sc-hub-prod-1-1f9f78-dts@example-project.iam.gserviceaccount.com"
    }
  }

  override_resource {
    target = google_service_account.warehouse_curation
    values = {
      email = "sc-hub-prod-1-1f9f78-cur@example-project.iam.gserviceaccount.com"
      name  = "projects/example-project/serviceAccounts/sc-hub-prod-1-1f9f78-cur@example-project.iam.gserviceaccount.com"
    }
  }

  override_resource {
    target = google_service_account.converter
    values = {
      email = "sc-hub-prod-1-1f9f78-conv@example-project.iam.gserviceaccount.com"
      name  = "projects/example-project/serviceAccounts/sc-hub-prod-1-1f9f78-conv@example-project.iam.gserviceaccount.com"
    }
  }

  override_resource {
    target = google_service_account.scheduler
    values = {
      email = "sc-hub-prod-1-1f9f78-sch@example-project.iam.gserviceaccount.com"
      name  = "projects/example-project/serviceAccounts/sc-hub-prod-1-1f9f78-sch@example-project.iam.gserviceaccount.com"
    }
  }

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = true
  }

  # --- DTS service agent token-creator bound ONLY to transfer SA ---
  assert {
    condition = (
      google_service_account_iam_member.warehouse_dts_token_creator[0].service_account_id == google_service_account.warehouse_transfer[0].name &&
      google_service_account_iam_member.warehouse_dts_token_creator[0].role == "roles/iam.serviceAccountTokenCreator" &&
      google_service_account_iam_member.warehouse_dts_token_creator[0].member == "serviceAccount:service-123456789012@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com"
    )
    error_message = "DTS token-creator must target warehouse_transfer[0].name with roles/iam.serviceAccountTokenCreator for the project DTS service agent."
  }

  # --- Bucket objectViewer granted ONLY to transfer SA with condition ---
  assert {
    condition = (
      google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].member == "serviceAccount:${google_service_account.warehouse_transfer[0].email}" &&
      google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].role == "roles/storage.objectViewer" &&
      length(google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].condition) == 1 &&
      google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].member != "allAuthenticatedUsers" &&
      google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].member != "allUsers"
    )
    error_message = "Warehouse bucket objectViewer must be granted solely to the dedicated transfer SA with an IAM condition."
  }

  # --- Dataset dataEditor granted ONLY to transfer SA ---
  assert {
    condition = (
      google_bigquery_dataset_iam_member.warehouse_transfer_data_editor[0].member == "serviceAccount:${google_service_account.warehouse_transfer[0].email}" &&
      google_bigquery_dataset_iam_member.warehouse_transfer_data_editor[0].role == "roles/bigquery.dataEditor" &&
      google_bigquery_dataset_iam_member.warehouse_transfer_data_editor[0].dataset_id == google_bigquery_dataset.warehouse[0].dataset_id
    )
    error_message = "Dataset roles/bigquery.dataEditor must be granted solely to the dedicated transfer SA."
  }

  # --- Project jobUser granted ONLY to transfer SA ---
  assert {
    condition = (
      google_project_iam_member.warehouse_transfer_job_user[0].member == "serviceAccount:${google_service_account.warehouse_transfer[0].email}" &&
      google_project_iam_member.warehouse_transfer_job_user[0].role == "roles/bigquery.jobUser" &&
      google_project_iam_member.warehouse_transfer_job_user[0].project == var.project_id
    )
    error_message = "Project roles/bigquery.jobUser must be granted solely to the dedicated transfer SA."
  }

  # --- No Scion converter or scheduler SA receives any BigQuery role ---
  assert {
    condition = (
      google_bigquery_dataset_iam_member.warehouse_transfer_data_editor[0].member != "serviceAccount:${google_service_account.converter.email}" &&
      google_bigquery_dataset_iam_member.warehouse_transfer_data_editor[0].member != "serviceAccount:${google_service_account.scheduler[0].email}" &&
      google_project_iam_member.warehouse_transfer_job_user[0].member != "serviceAccount:${google_service_account.converter.email}" &&
      google_project_iam_member.warehouse_transfer_job_user[0].member != "serviceAccount:${google_service_account.scheduler[0].email}"
    )
    error_message = "Neither the converter SA nor the scheduler SA may receive any BigQuery IAM role."
  }

  # --- All 4 DTS transfers run as the dedicated transfer SA ---
  assert {
    condition = alltrue([
      for _, c in google_bigquery_data_transfer_config.raw_gcs :
      c.service_account_name == google_service_account.warehouse_transfer[0].email
    ])
    error_message = "Every DTS transfer config must run as google_service_account.warehouse_transfer[0].email."
  }
}

run "warehouse_defaults_location_to_region_and_respects_deletion_protection_false" {
  command = plan

  variables {
    enable_warehouse    = true
    deletion_protection = false
  }

  assert {
    condition     = google_bigquery_dataset.warehouse[0].location == var.region
    error_message = "warehouse_location must default to var.region."
  }

  assert {
    condition     = google_bigquery_dataset.warehouse[0].delete_contents_on_destroy == true
    error_message = "Dataset delete_contents_on_destroy must be true when deletion_protection = false."
  }

  assert {
    condition     = alltrue([for _, t in google_bigquery_table.raw : t.deletion_protection == false])
    error_message = "Raw tables must respect deletion_protection = false."
  }

  assert {
    condition     = length(data.google_project.warehouse) == 1
    error_message = "data.google_project.warehouse must be queried when enable_warehouse = true and project_number is omitted."
  }
}

run "warehouse_digit_leading_hex_hub_id_produces_valid_names" {
  command = plan

  variables {
    enable_warehouse = true
    project_number   = "123456789012"
    hub_id           = "3f2a9c1b0d4e"
  }

  assert {
    condition     = can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.warehouse_transfer[0].account_id))
    error_message = "Transfer SA account_id '${google_service_account.warehouse_transfer[0].account_id}' must match GCP SA regex."
  }

  assert {
    condition     = length(google_bigquery_dataset.warehouse[0].dataset_id) <= 1024 && can(regex("^[A-Za-z][A-Za-z0-9_]*$", google_bigquery_dataset.warehouse[0].dataset_id))
    error_message = "Dataset ID '${google_bigquery_dataset.warehouse[0].dataset_id}' must match BigQuery dataset ID regex."
  }
}

run "warehouse_max_length_63_char_hub_id_produces_valid_names" {
  command = plan

  variables {
    enable_warehouse = true
    project_number   = "123456789012"
    hub_id           = "9a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0ab"
  }

  assert {
    condition     = can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.warehouse_transfer[0].account_id))
    error_message = "Transfer SA account_id '${google_service_account.warehouse_transfer[0].account_id}' must match GCP SA regex (<= 30 chars) for 63-char hub_id."
  }

  assert {
    condition     = length(google_bigquery_dataset.warehouse[0].dataset_id) <= 1024 && can(regex("^[A-Za-z][A-Za-z0-9_]*$", google_bigquery_dataset.warehouse[0].dataset_id))
    error_message = "Dataset ID '${google_bigquery_dataset.warehouse[0].dataset_id}' must match BigQuery dataset ID regex for 63-char hub_id."
  }
}

run "accepts_custom_warehouse_dataset_id" {
  command = plan

  variables {
    enable_warehouse     = true
    project_number       = "123456789012"
    warehouse_dataset_id = "custom_scion_analytics_v1"
  }

  assert {
    condition     = google_bigquery_dataset.warehouse[0].dataset_id == "custom_scion_analytics_v1"
    error_message = "Custom warehouse_dataset_id override must be accepted and applied."
  }
}

run "rejects_unsafe_hub_id_with_warehouse_enabled" {
  command = plan

  variables {
    enable_warehouse = true
    project_number   = "123456789012"
    hub_id           = "bad/../hub"
  }

  expect_failures = [
    var.hub_id,
  ]
}

run "rejects_invalid_warehouse_dataset_id" {
  command = plan

  variables {
    enable_warehouse     = true
    project_number       = "123456789012"
    warehouse_dataset_id = "bad-dataset-name"
  }

  expect_failures = [
    var.warehouse_dataset_id,
  ]
}

run "rejects_non_numeric_project_number" {
  command = plan

  variables {
    enable_warehouse = true
    project_number   = "not-numeric"
  }

  expect_failures = [
    var.project_number,
  ]
}
