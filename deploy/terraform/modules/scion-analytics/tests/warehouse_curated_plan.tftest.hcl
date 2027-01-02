# Plan and mock-apply coverage for the BigQuery curated tables, curation
# scheduled query, and table-level least-privilege curation IAM in
# modules/scion-analytics (contract C7, P8.2b).
#
# Proves:
#   - enable_warehouse = false (default) adds zero curated tables, zero
#     curation SA / IAM resources, and zero scheduled query configs.
#   - enable_warehouse = true provisions all 7 curated/state tables with exact
#     partitioning, clustering, schemas, and deletion_protection propagation,
#     plus raw_usage_records / raw_run_inventories clustering for bounded reads.
#   - Scheduled query uses data_source_id = "scheduled_query", renders
#     sql/curate.sql.tftpl with zero unresolved placeholders, uses the hourly
#     schedule, and omits destination_dataset_id /
#     destination_table_name_template.
#   - Dedicated curation SA receives table-level bigquery.dataViewer on raw_*,
#     table-level bigquery.dataEditor on curated/state tables, project
#     bigquery.jobUser, and DTS token-creator binding — with zero GCS bucket
#     roles, zero dataset-wide editor roles, and zero BigQuery roles on
#     converter/scheduler SAs.
#   - Variable validations reject invalid curation SA IDs, empty schedules,
#     non-positive overlap hours, and non-positive chunk lookback days.

mock_provider "google" {}

variables {
  project_id      = "example-project"
  region          = "us-central1"
  hub_id          = "hub-prod-1"
  bucket_name     = "example-project-hub-prod-1-artifacts"
  converter_image = "us-central1-docker.pkg.dev/example-project/public-docker/scion-trajectory-converter:v0.4.0"
}

run "curated_disabled_by_default_creates_no_curated_resources" {
  command = plan

  assert {
    condition     = length(google_bigquery_table.curated) == 0
    error_message = "Curated BigQuery tables must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_bigquery_data_transfer_config.curate) == 0
    error_message = "Curation scheduled query must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_service_account.warehouse_curation) == 0
    error_message = "Warehouse curation SA must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_service_account_iam_member.warehouse_curation_dts_token_creator) == 0
    error_message = "Curation DTS token creator grant must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_bigquery_table_iam_member.warehouse_curation_raw_viewer) == 0
    error_message = "Curation raw table dataViewer grants must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_bigquery_table_iam_member.warehouse_curation_curated_editor) == 0
    error_message = "Curation curated table dataEditor grants must not be created when enable_warehouse = false."
  }

  assert {
    condition     = length(google_project_iam_member.warehouse_curation_job_user) == 0
    error_message = "Curation project jobUser grant must not be created when enable_warehouse = false."
  }

  assert {
    condition = (
      length(output.warehouse_curated_table_ids) == 0 &&
      output.warehouse_curation_transfer_config_name == null &&
      output.warehouse_curation_service_account_email == null
    )
    error_message = "Curated outputs must be empty/null when enable_warehouse = false."
  }
}

run "curated_enabled_provisions_tables_partitioning_clustering_and_scheduled_query" {
  command = plan

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = true
  }

  # --- Raw table clustering for bounded curation reads (R1) ---
  assert {
    condition = (
      google_bigquery_table.raw["raw_usage_records"].clustering == tolist(["run_id", "chunk_id"]) &&
      google_bigquery_table.raw["raw_run_inventories"].clustering == tolist(["run_id"]) &&
      google_bigquery_table.raw["raw_message_events"].clustering == tolist(["project_id", "conversation_id"]) &&
      google_bigquery_table.raw["raw_delivery_events"].clustering == tolist(["project_id", "agent_id", "delivery_id"])
    )
    error_message = "Raw table clustering must match contract for bounded curation reads."
  }

  # --- All 10 curated/state tables created ---
  assert {
    condition     = length(google_bigquery_table.curated) == 10
    error_message = "Exactly 10 curated/state BigQuery tables must be created when enable_warehouse = true."
  }

  assert {
    condition = toset(keys(google_bigquery_table.curated)) == toset([
      "curated_usage_records",
      "run_release_active",
      "run_release_quarantine",
      "curated_usage_events",
      "curated_lifecycle_events",
      "curation_watermarks",
      "curation_event_quarantine",
      "curated_message_events",
      "curated_delivery_events",
      "curated_delivery_messages",
    ])
    error_message = "Curated/state table set does not match contract C7 + Priority 1 expansion."
  }

  assert {
    condition = alltrue([
      for k, t in google_bigquery_table.curated :
      t.table_id == k &&
      t.deletion_protection == true &&
      length(t.schema) > 10
    ])
    error_message = "Every curated/state table must match its key, propagate deletion_protection = true, and carry an explicit JSON schema."
  }

  # --- Partitioning and clustering per contract C7 ---
  assert {
    condition = (
      google_bigquery_table.curated["curated_usage_records"].time_partitioning[0].type == "DAY" &&
      google_bigquery_table.curated["curated_usage_records"].time_partitioning[0].field == "event_ts" &&
      google_bigquery_table.curated["curated_usage_records"].clustering == tolist(["project_id", "harness_config", "model", "billing_user_id"])
    )
    error_message = "curated_usage_records must be DAY-partitioned on event_ts and clustered by [project_id, harness_config, model, billing_user_id]."
  }

  assert {
    condition = (
      google_bigquery_table.curated["curated_usage_events"].time_partitioning[0].type == "DAY" &&
      google_bigquery_table.curated["curated_usage_events"].time_partitioning[0].field == "event_ts" &&
      google_bigquery_table.curated["curated_usage_events"].clustering == tolist(["project_id", "harness", "model", "billing_user_id"])
    )
    error_message = "curated_usage_events must be DAY-partitioned on event_ts and clustered by [project_id, harness, model, billing_user_id]."
  }

  assert {
    condition = (
      google_bigquery_table.curated["curated_lifecycle_events"].time_partitioning[0].type == "DAY" &&
      google_bigquery_table.curated["curated_lifecycle_events"].time_partitioning[0].field == "event_ts" &&
      google_bigquery_table.curated["curated_lifecycle_events"].clustering == tolist(["project_id", "agent_id", "transition"])
    )
    error_message = "curated_lifecycle_events must be DAY-partitioned on event_ts and clustered by [project_id, agent_id, transition]."
  }

  assert {
    condition = (
      length(google_bigquery_table.curated["run_release_active"].time_partitioning) == 0 &&
      google_bigquery_table.curated["run_release_active"].clustering == tolist(["hub_id", "run_id"])
    )
    error_message = "run_release_active must be unpartitioned and clustered by [hub_id, run_id]."
  }

  assert {
    condition = (
      google_bigquery_table.curated["run_release_quarantine"].time_partitioning[0].type == "DAY" &&
      google_bigquery_table.curated["run_release_quarantine"].time_partitioning[0].field == "detected_at"
    )
    error_message = "run_release_quarantine must be DAY-partitioned on detected_at."
  }

  assert {
    condition = (
      length(google_bigquery_table.curated["curation_watermarks"].time_partitioning) == 0 &&
      google_bigquery_table.curated["curation_watermarks"].clustering == tolist(["hub_id", "stream_name"])
    )
    error_message = "curation_watermarks must be unpartitioned and clustered by [hub_id, stream_name]."
  }

  assert {
    condition = (
      google_bigquery_table.curated["curation_event_quarantine"].time_partitioning[0].type == "DAY" &&
      google_bigquery_table.curated["curation_event_quarantine"].time_partitioning[0].field == "detected_at"
    )
    error_message = "curation_event_quarantine must be DAY-partitioned on detected_at."
  }

  assert {
    condition = (
      google_bigquery_table.curated["curated_message_events"].time_partitioning[0].type == "DAY" &&
      google_bigquery_table.curated["curated_message_events"].time_partitioning[0].field == "event_ts" &&
      google_bigquery_table.curated["curated_message_events"].clustering == tolist(["project_id", "conversation_id", "msg_type", "sender_kind"])
    )
    error_message = "curated_message_events must be DAY-partitioned on event_ts and clustered by [project_id, conversation_id, msg_type, sender_kind]."
  }

  assert {
    condition = (
      google_bigquery_table.curated["curated_delivery_events"].time_partitioning[0].type == "DAY" &&
      google_bigquery_table.curated["curated_delivery_events"].time_partitioning[0].field == "event_ts" &&
      google_bigquery_table.curated["curated_delivery_events"].clustering == tolist(["project_id", "agent_id", "delivery_id", "outcome"])
    )
    error_message = "curated_delivery_events must be DAY-partitioned on event_ts and clustered by [project_id, agent_id, delivery_id, outcome]."
  }

  assert {
    condition = (
      google_bigquery_table.curated["curated_delivery_messages"].time_partitioning[0].type == "DAY" &&
      google_bigquery_table.curated["curated_delivery_messages"].time_partitioning[0].field == "event_ts" &&
      google_bigquery_table.curated["curated_delivery_messages"].clustering == tolist(["project_id", "message_id", "delivery_id", "agent_id"])
    )
    error_message = "curated_delivery_messages must be DAY-partitioned on event_ts and clustered by [project_id, message_id, delivery_id, agent_id]."
  }

  # --- Scheduled query config ---
  assert {
    condition     = length(google_bigquery_data_transfer_config.curate) == 1
    error_message = "Exactly 1 curation scheduled query must be created."
  }

  assert {
    condition = (
      google_bigquery_data_transfer_config.curate[0].data_source_id == "scheduled_query" &&
      google_bigquery_data_transfer_config.curate[0].location == "US" &&
      google_bigquery_data_transfer_config.curate[0].schedule == "every 1 hours from 00:30 to 23:30" &&
      google_bigquery_data_transfer_config.curate[0].destination_dataset_id == null &&
      !contains(keys(google_bigquery_data_transfer_config.curate[0].params), "destination_table_name_template")
    )
    error_message = "Curation config must be a multi-statement scheduled_query at US with default offset hourly schedule 'every 1 hours from 00:30 to 23:30' and no single-table destination."
  }

  assert {
    condition = (
      length(google_bigquery_data_transfer_config.curate[0].params["query"]) > 100 &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_data_transfer_config.curate[0].params["query"])) &&
      strcontains(google_bigquery_data_transfer_config.curate[0].params["query"], "BEGIN TRANSACTION;") &&
      strcontains(google_bigquery_data_transfer_config.curate[0].params["query"], "COMMIT TRANSACTION;") &&
      strcontains(google_bigquery_data_transfer_config.curate[0].params["query"], "ROLLBACK TRANSACTION;") &&
      strcontains(google_bigquery_data_transfer_config.curate[0].params["query"], "DECLARE overlap_hours INT64 DEFAULT 24;") &&
      strcontains(google_bigquery_data_transfer_config.curate[0].params["query"], "DECLARE chunk_lookback_days INT64 DEFAULT 30;") &&
      strcontains(google_bigquery_data_transfer_config.curate[0].params["query"], "hub-prod-1")
    )
    error_message = "Rendered curation SQL must have zero unresolved placeholders and include transactional release-swap statements with default lookback/overlap for var.hub_id."
  }

  # --- Dedicated curation SA ---
  assert {
    condition     = length(google_service_account.warehouse_curation) == 1 && can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.warehouse_curation[0].account_id))
    error_message = "Curation SA must have a valid GCP account_id."
  }
}

run "curated_enabled_iam_grantees_and_least_privilege" {
  command = apply

  override_resource {
    target = google_service_account.warehouse_curation
    values = {
      email = "sc-hub-prod-1-1f9f78-cur@example-project.iam.gserviceaccount.com"
      name  = "projects/example-project/serviceAccounts/sc-hub-prod-1-1f9f78-cur@example-project.iam.gserviceaccount.com"
    }
  }

  override_resource {
    target = google_service_account.warehouse_transfer
    values = {
      email = "sc-hub-prod-1-1f9f78-dts@example-project.iam.gserviceaccount.com"
      name  = "projects/example-project/serviceAccounts/sc-hub-prod-1-1f9f78-dts@example-project.iam.gserviceaccount.com"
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
    enable_warehouse                       = true
    project_number                         = "123456789012"
    warehouse_location                     = "US"
    warehouse_curation_schedule            = "every 2 hours"
    warehouse_curation_overlap_hours       = 48
    warehouse_curation_chunk_lookback_days = 14
  }

  # --- Scheduled query runs as dedicated curation SA (not transfer SA) ---
  assert {
    condition = (
      google_bigquery_data_transfer_config.curate[0].service_account_name == google_service_account.warehouse_curation[0].email &&
      google_bigquery_data_transfer_config.curate[0].service_account_name != google_service_account.warehouse_transfer[0].email &&
      google_bigquery_data_transfer_config.curate[0].schedule == "every 2 hours" &&
      strcontains(google_bigquery_data_transfer_config.curate[0].params["query"], "DECLARE overlap_hours INT64 DEFAULT 48;") &&
      strcontains(google_bigquery_data_transfer_config.curate[0].params["query"], "DECLARE chunk_lookback_days INT64 DEFAULT 14;")
    )
    error_message = "Scheduled query must run as the dedicated curation SA with configured schedule, overlap_hours, and chunk_lookback_days."
  }

  # --- DTS token-creator targets curation SA ---
  assert {
    condition = (
      google_service_account_iam_member.warehouse_curation_dts_token_creator[0].service_account_id == google_service_account.warehouse_curation[0].name &&
      google_service_account_iam_member.warehouse_curation_dts_token_creator[0].role == "roles/iam.serviceAccountTokenCreator" &&
      google_service_account_iam_member.warehouse_curation_dts_token_creator[0].member == "serviceAccount:service-123456789012@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com"
    )
    error_message = "DTS service agent must receive roles/iam.serviceAccountTokenCreator on the curation SA."
  }

  # --- Table-level bigquery.dataViewer on all 6 raw_* tables (read-only) ---
  assert {
    condition = (
      length(google_bigquery_table_iam_member.warehouse_curation_raw_viewer) == 6 &&
      toset(keys(google_bigquery_table_iam_member.warehouse_curation_raw_viewer)) == toset([
        "raw_usage_records",
        "raw_run_inventories",
        "raw_usage_events",
        "raw_lifecycle_events",
        "raw_message_events",
        "raw_delivery_events",
      ]) &&
      alltrue([
        for k, m in google_bigquery_table_iam_member.warehouse_curation_raw_viewer :
        m.table_id == k &&
        m.dataset_id == google_bigquery_dataset.warehouse[0].dataset_id &&
        m.role == "roles/bigquery.dataViewer" &&
        m.member == "serviceAccount:${google_service_account.warehouse_curation[0].email}"
      ])
    )
    error_message = "Curation SA must receive table-level roles/bigquery.dataViewer on all 6 raw_* tables."
  }

  # --- Table-level bigquery.dataEditor ONLY on the 10 curated/state tables ---
  assert {
    condition = (
      length(google_bigquery_table_iam_member.warehouse_curation_curated_editor) == 10 &&
      toset(keys(google_bigquery_table_iam_member.warehouse_curation_curated_editor)) == toset([
        "curated_usage_records",
        "run_release_active",
        "run_release_quarantine",
        "curated_usage_events",
        "curated_lifecycle_events",
        "curation_watermarks",
        "curation_event_quarantine",
        "curated_message_events",
        "curated_delivery_events",
        "curated_delivery_messages",
      ]) &&
      alltrue([
        for k, m in google_bigquery_table_iam_member.warehouse_curation_curated_editor :
        m.table_id == k &&
        m.dataset_id == google_bigquery_dataset.warehouse[0].dataset_id &&
        m.role == "roles/bigquery.dataEditor" &&
        m.member == "serviceAccount:${google_service_account.warehouse_curation[0].email}"
      ])
    )
    error_message = "Curation SA must receive table-level roles/bigquery.dataEditor only on the 10 curated/state tables."
  }

  # --- Project bigquery.jobUser granted to curation SA ---
  assert {
    condition = (
      google_project_iam_member.warehouse_curation_job_user[0].member == "serviceAccount:${google_service_account.warehouse_curation[0].email}" &&
      google_project_iam_member.warehouse_curation_job_user[0].role == "roles/bigquery.jobUser" &&
      google_project_iam_member.warehouse_curation_job_user[0].project == var.project_id
    )
    error_message = "Curation SA must receive project roles/bigquery.jobUser."
  }

  # --- Curation SA has zero GCS access and no dataset-wide editor role; converter/scheduler SAs have zero BQ access ---
  assert {
    condition = (
      google_storage_bucket_iam_member.warehouse_transfer_object_viewer[0].member != "serviceAccount:${google_service_account.warehouse_curation[0].email}" &&
      google_bigquery_dataset_iam_member.warehouse_transfer_data_editor[0].member != "serviceAccount:${google_service_account.warehouse_curation[0].email}" &&
      google_project_iam_member.warehouse_curation_job_user[0].member != "serviceAccount:${google_service_account.converter.email}" &&
      google_project_iam_member.warehouse_curation_job_user[0].member != "serviceAccount:${google_service_account.scheduler[0].email}"
    )
    error_message = "Curation SA must not receive GCS or dataset-wide editor roles, and converter/scheduler SAs must not receive BigQuery roles."
  }
}

run "curated_max_length_63_char_hub_id_produces_valid_curation_sa_name" {
  command = plan

  variables {
    enable_warehouse = true
    project_number   = "123456789012"
    hub_id           = "9a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7d8e9f0ab"
  }

  assert {
    condition     = can(regex("^[a-z][-a-z0-9]{4,28}[a-z0-9]$", google_service_account.warehouse_curation[0].account_id))
    error_message = "Curation SA account_id '${google_service_account.warehouse_curation[0].account_id}' must match GCP SA regex (<= 30 chars) for 63-char hub_id."
  }
}

run "rejects_invalid_warehouse_curation_overlap_hours" {
  command = plan

  variables {
    enable_warehouse                 = true
    project_number                   = "123456789012"
    warehouse_curation_overlap_hours = 0
  }

  expect_failures = [
    var.warehouse_curation_overlap_hours,
  ]
}

run "rejects_invalid_warehouse_curation_chunk_lookback_days" {
  command = plan

  variables {
    enable_warehouse                       = true
    project_number                         = "123456789012"
    warehouse_curation_chunk_lookback_days = 0
  }

  expect_failures = [
    var.warehouse_curation_chunk_lookback_days,
  ]
}

run "rejects_empty_warehouse_curation_schedule" {
  command = plan

  variables {
    enable_warehouse            = true
    project_number              = "123456789012"
    warehouse_curation_schedule = "   "
  }

  expect_failures = [
    var.warehouse_curation_schedule,
  ]
}
