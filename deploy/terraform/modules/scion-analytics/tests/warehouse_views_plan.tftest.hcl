# Plan and mock-apply coverage for the P8.2c BigQuery analytical views and
# usage_source_precedence data table/seed in modules/scion-analytics
# (contract C4, C6, C7; design §5.6 items 3-4).
#
# Proves:
#   - enable_warehouse = false (default) creates zero views, zero precedence
#     table, and zero precedence seed job, with empty/null outputs.
#   - enable_warehouse = true creates usage_source_precedence (native data
#     table inheriting deletion_protection), an idempotent MERGE seed job
#     containing all 9 C6 harnesses (including claude = t1), and all 10
#     analytical views with non-legacy SQL rendered from checked-in .sql.tftpl
#     files with zero unresolved placeholders.
#   - Replacing usage_source_precedence (changing its creation_time) or
#     changing var.labels produces a new seed job_id so BigQuery never rejects
#     a duplicate job ID.

mock_provider "google" {}

variables {
  project_id      = "example-project"
  region          = "us-central1"
  hub_id          = "hub-prod-1"
  bucket_name     = "example-project-hub-prod-1-artifacts"
  converter_image = "us-central1-docker.pkg.dev/example-project/public-docker/scion-trajectory-converter:v0.4.0"
}

run "views_disabled_by_default_creates_no_view_or_precedence_resources" {
  command = plan

  assert {
    condition = (
      length(google_bigquery_table.usage_source_precedence) == 0 &&
      length(google_bigquery_job.warehouse_precedence_seed) == 0 &&
      length(google_bigquery_table.view_usage_source_precedence_effective) == 0 &&
      length(google_bigquery_table.view_run_aliases) == 0 &&
      length(google_bigquery_table.view_agent_dim_history) == 0 &&
      length(google_bigquery_table.view_agent_dim_current) == 0 &&
      length(google_bigquery_table.view_agent_runs) == 0 &&
      length(google_bigquery_table.view_usage_rows) == 0 &&
      length(google_bigquery_table.view_usage_best) == 0 &&
      length(google_bigquery_table.view_usage_reconciliation) == 0 &&
      length(google_bigquery_table.view_usage_by_run) == 0 &&
      length(google_bigquery_table.view_usage_by_task) == 0 &&
      length(google_bigquery_table.view_message_metadata) == 0 &&
      length(google_bigquery_table.view_message_bookkeeping_events) == 0 &&
      length(google_bigquery_table.view_delivery_attempts) == 0 &&
      length(google_bigquery_table.view_delivery_outcomes) == 0 &&
      length(google_bigquery_table.view_message_delivery_links) == 0
    )
    error_message = "No P8.2c views, precedence table, or seed job may be created when enable_warehouse = false."
  }

  assert {
    condition = (
      output.warehouse_precedence_table_id == null &&
      output.warehouse_precedence_seed_job_id == null &&
      length(output.warehouse_view_ids) == 0
    )
    error_message = "P8.2c outputs must be null/empty when enable_warehouse = false."
  }
}

run "views_enabled_provisions_precedence_table_seed_and_all_ten_views" {
  command = plan

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = true
  }

  # --- Precedence data table (not a view) ---
  assert {
    condition = (
      length(google_bigquery_table.usage_source_precedence) == 1 &&
      google_bigquery_table.usage_source_precedence[0].table_id == "usage_source_precedence" &&
      google_bigquery_table.usage_source_precedence[0].deletion_protection == true &&
      length(google_bigquery_table.usage_source_precedence[0].view) == 0 &&
      length(google_bigquery_table.usage_source_precedence[0].schema) > 10
    )
    error_message = "usage_source_precedence must be a native BigQuery data table with schema and deletion_protection = true."
  }

  # --- Precedence seed job asserts all 9 C6 harnesses (incl. claude = t1) ---
  assert {
    condition = (
      length(google_bigquery_job.warehouse_precedence_seed) == 1 &&
      google_bigquery_job.warehouse_precedence_seed[0].location == "US" &&
      google_bigquery_job.warehouse_precedence_seed[0].query[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_job.warehouse_precedence_seed[0].query[0].query)) &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "WHEN NOT MATCHED BY TARGET") &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "STRUCT('claude' AS harness, 't1' AS preferred_track") &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "STRUCT('copilot' AS harness, 't1' AS preferred_track") &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "STRUCT('gemini-cli' AS harness, 't1' AS preferred_track") &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "STRUCT('codex' AS harness, 't2' AS preferred_track") &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "STRUCT('pi' AS harness, 't2' AS preferred_track") &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "STRUCT('muse-code' AS harness, 't2' AS preferred_track") &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "STRUCT('grok-build' AS harness, 't2' AS preferred_track") &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "STRUCT('antigravity' AS harness, 't2' AS preferred_track") &&
      strcontains(google_bigquery_job.warehouse_precedence_seed[0].query[0].query, "STRUCT('opencode' AS harness, 't2' AS preferred_track")
    )
    error_message = "Precedence seed job must render idempotent MERGE SQL with all 9 C6 harnesses (including claude = t1)."
  }

  # --- All 10 views exist with standard SQL and rendered templatefile queries ---
  assert {
    condition = (
      google_bigquery_table.view_usage_source_precedence_effective[0].table_id == "usage_source_precedence_effective" &&
      google_bigquery_table.view_usage_source_precedence_effective[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_source_precedence_effective[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_source_precedence_effective[0].view[0].query, "usage_source_precedence") &&
      strcontains(google_bigquery_table.view_usage_source_precedence_effective[0].view[0].query, "QUALIFY ROW_NUMBER()")
    )
    error_message = "usage_source_precedence_effective view must deduplicate and normalize usage_source_precedence."
  }

  assert {
    condition = (
      google_bigquery_table.view_run_aliases[0].table_id == "run_aliases" &&
      google_bigquery_table.view_run_aliases[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_run_aliases[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_run_aliases[0].view[0].query, "WITH RECURSIVE") &&
      strcontains(google_bigquery_table.view_run_aliases[0].view[0].query, "adopted_from_launch_id")
    )
    error_message = "run_aliases view must compute transitive adoption closure with WITH RECURSIVE."
  }

  assert {
    condition = (
      google_bigquery_table.view_agent_dim_history[0].table_id == "agent_dim_history" &&
      google_bigquery_table.view_agent_dim_history[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_agent_dim_history[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_agent_dim_history[0].view[0].query, "curated_lifecycle_events") &&
      strcontains(google_bigquery_table.view_agent_dim_history[0].view[0].query, "AS valid_from") &&
      strcontains(google_bigquery_table.view_agent_dim_history[0].view[0].query, "AS valid_to")
    )
    error_message = "agent_dim_history view must be wired to rendered SCD2 SQL over curated_lifecycle_events."
  }

  assert {
    condition = (
      google_bigquery_table.view_agent_dim_current[0].table_id == "agent_dim_current" &&
      google_bigquery_table.view_agent_dim_current[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_agent_dim_current[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_agent_dim_current[0].view[0].query, "agent_dim_history") &&
      strcontains(google_bigquery_table.view_agent_dim_current[0].view[0].query, "WHERE is_current")
    )
    error_message = "agent_dim_current view must select current rows from agent_dim_history."
  }

  assert {
    condition = (
      google_bigquery_table.view_agent_runs[0].table_id == "agent_runs" &&
      google_bigquery_table.view_agent_runs[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_agent_runs[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_agent_runs[0].view[0].query, "curated_lifecycle_events") &&
      strcontains(google_bigquery_table.view_agent_runs[0].view[0].query, "activity_changed") &&
      strcontains(google_bigquery_table.view_agent_runs[0].view[0].query, "task_completed_at") &&
      strcontains(google_bigquery_table.view_agent_runs[0].view[0].query, "launch_failed") &&
      strcontains(google_bigquery_table.view_agent_runs[0].view[0].query, "run_aliases") &&
      strcontains(google_bigquery_table.view_agent_runs[0].view[0].query, "has_open_segment")
    )
    error_message = "agent_runs view must compute segment-paired timings, closures (incl. launch_failed), run_aliases mapping, and task_completed_at."
  }

  assert {
    condition = (
      google_bigquery_table.view_usage_rows[0].table_id == "usage_rows" &&
      google_bigquery_table.view_usage_rows[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_rows[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_rows[0].view[0].query, "UNION ALL") &&
      strcontains(google_bigquery_table.view_usage_rows[0].view[0].query, "curated_usage_events") &&
      strcontains(google_bigquery_table.view_usage_rows[0].view[0].query, "curated_usage_records")
    )
    error_message = "usage_rows view must UNION ALL curated_usage_events and curated_usage_records."
  }

  assert {
    condition = (
      google_bigquery_table.view_usage_best[0].table_id == "usage_best" &&
      google_bigquery_table.view_usage_best[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_best[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_best[0].view[0].query, "usage_source_precedence_effective") &&
      strcontains(google_bigquery_table.view_usage_best[0].view[0].query, "agent_runs") &&
      strcontains(google_bigquery_table.view_usage_best[0].view[0].query, "INTERVAL 60 SECOND") &&
      strcontains(google_bigquery_table.view_usage_best[0].view[0].query, "source_fallback")
    )
    error_message = "usage_best view must apply cross-run Track 2 dedupe via agent_runs and usage_source_precedence_effective with source_fallback."
  }

  assert {
    condition = (
      google_bigquery_table.view_usage_reconciliation[0].table_id == "usage_reconciliation" &&
      google_bigquery_table.view_usage_reconciliation[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_reconciliation[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_reconciliation[0].view[0].query, "usage_rows") &&
      strcontains(google_bigquery_table.view_usage_reconciliation[0].view[0].query, "agent_runs") &&
      strcontains(google_bigquery_table.view_usage_reconciliation[0].view[0].query, "INTERVAL 60 SECOND") &&
      strcontains(google_bigquery_table.view_usage_reconciliation[0].view[0].query, "usage_source_precedence_effective") &&
      strcontains(google_bigquery_table.view_usage_reconciliation[0].view[0].query, "delta_total_tokens_pct")
    )
    error_message = "usage_reconciliation view must apply cross-run Track 2 dedupe via agent_runs and compare Track 1 vs Track 2 totals and signed % delta via usage_source_precedence_effective."
  }

  assert {
    condition = (
      google_bigquery_table.view_usage_by_run[0].table_id == "usage_by_run" &&
      google_bigquery_table.view_usage_by_run[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_by_run[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_by_run[0].view[0].query, "usage_best") &&
      strcontains(google_bigquery_table.view_usage_by_run[0].view[0].query, "agent_dim_current") &&
      strcontains(google_bigquery_table.view_usage_by_run[0].view[0].query, "agent_runs") &&
      strcontains(google_bigquery_table.view_usage_by_run[0].view[0].query, "CONCAT('task:', task_label)")
    )
    error_message = "usage_by_run view must join pre-aggregated usage_best with agent_dim_current and agent_runs and namespace task_key."
  }

  assert {
    condition = (
      google_bigquery_table.view_usage_by_task[0].table_id == "usage_by_task" &&
      google_bigquery_table.view_usage_by_task[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_by_task[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_by_task[0].view[0].query, "usage_by_run") &&
      strcontains(google_bigquery_table.view_usage_by_task[0].view[0].query, "open_run_count") &&
      strcontains(google_bigquery_table.view_usage_by_task[0].view[0].query, "task_wall_clock_sec") &&
      strcontains(google_bigquery_table.view_usage_by_task[0].view[0].query, "summed_agent_runtime_sec")
    )
    error_message = "usage_by_task view must aggregate usage_by_run with open_run_count, task_wall_clock_sec, and summed_agent_runtime_sec."
  }

  assert {
    condition = (
      google_bigquery_table.view_message_metadata[0].table_id == "message_metadata" &&
      google_bigquery_table.view_message_metadata[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_message_metadata[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_message_metadata[0].view[0].query, "curated_message_events") &&
      strcontains(google_bigquery_table.view_message_metadata[0].view[0].query, "WHERE is_bookkeeping = FALSE")
    )
    error_message = "message_metadata view must filter non-bookkeeping rows from curated_message_events."
  }

  assert {
    condition = (
      google_bigquery_table.view_message_bookkeeping_events[0].table_id == "message_bookkeeping_events" &&
      google_bigquery_table.view_message_bookkeeping_events[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_message_bookkeeping_events[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_message_bookkeeping_events[0].view[0].query, "curated_message_events") &&
      strcontains(google_bigquery_table.view_message_bookkeeping_events[0].view[0].query, "WHERE is_bookkeeping = TRUE")
    )
    error_message = "message_bookkeeping_events view must filter bookkeeping rows from curated_message_events."
  }

  assert {
    condition = (
      google_bigquery_table.view_delivery_attempts[0].table_id == "delivery_attempts" &&
      google_bigquery_table.view_delivery_attempts[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_delivery_attempts[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_delivery_attempts[0].view[0].query, "curated_delivery_events") &&
      strcontains(google_bigquery_table.view_delivery_attempts[0].view[0].query, "run_aliases")
    )
    error_message = "delivery_attempts view must expose per-event delivery attempts with canonical_run_id."
  }

  assert {
    condition = (
      google_bigquery_table.view_delivery_outcomes[0].table_id == "delivery_outcomes" &&
      google_bigquery_table.view_delivery_outcomes[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_delivery_outcomes[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_delivery_outcomes[0].view[0].query, "curated_delivery_events") &&
      strcontains(google_bigquery_table.view_delivery_outcomes[0].view[0].query, "agent_dim_history") &&
      strcontains(google_bigquery_table.view_delivery_outcomes[0].view[0].query, "replay_only") &&
      strcontains(google_bigquery_table.view_delivery_outcomes[0].view[0].query, "has_outcome_conflict") &&
      strcontains(google_bigquery_table.view_delivery_outcomes[0].view[0].query, "original_latency_ms")
    )
    error_message = "delivery_outcomes view must select 1 canonical row per (hub_id, delivery_id) with replay_only, has_outcome_conflict, original_latency_ms, run_aliases, and agent_dim_history."
  }

  assert {
    condition = (
      google_bigquery_table.view_message_delivery_links[0].table_id == "message_delivery_links" &&
      google_bigquery_table.view_message_delivery_links[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_message_delivery_links[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_message_delivery_links[0].view[0].query, "curated_delivery_messages") &&
      strcontains(google_bigquery_table.view_message_delivery_links[0].view[0].query, "delivery_outcomes") &&
      strcontains(google_bigquery_table.view_message_delivery_links[0].view[0].query, "curated_message_events")
    )
    error_message = "message_delivery_links view must join curated_delivery_messages to the winning delivery_outcomes event and curated_message_events."
  }

  assert {
    condition = (
      output.warehouse_precedence_table_id == "usage_source_precedence" &&
      length(output.warehouse_view_ids) == 15 &&
      toset(keys(output.warehouse_view_ids)) == toset([
        "usage_source_precedence_effective",
        "run_aliases",
        "agent_dim_history",
        "agent_dim_current",
        "agent_runs",
        "usage_rows",
        "usage_best",
        "usage_reconciliation",
        "usage_by_run",
        "usage_by_task",
        "message_metadata",
        "message_bookkeeping_events",
        "delivery_attempts",
        "delivery_outcomes",
        "message_delivery_links",
      ])
    )
    error_message = "Outputs must expose usage_source_precedence and all 15 view IDs."
  }
}

run "seed_job_id_changes_when_precedence_table_is_replaced_t1" {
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
    target = google_bigquery_table.usage_source_precedence
    values = {
      creation_time = 1700000000000
    }
  }

  override_resource {
    target = google_bigquery_job.warehouse_precedence_seed
    values = {
      user_email = "initial-apply@example.com"
    }
  }

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = false
  }

  assert {
    condition     = startswith(google_bigquery_job.warehouse_precedence_seed[0].job_id, "scion_seed_prec_")
    error_message = "Seed job_id must carry the scion_seed_prec_ prefix."
  }
}

run "seed_job_not_replaced_on_in_place_table_update" {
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
    target = google_bigquery_table.usage_source_precedence
    values = {
      creation_time = 1700000000000
    }
  }

  override_resource {
    target = google_bigquery_job.warehouse_precedence_seed
    values = {
      user_email = "recreated-on-in-place-update@example.com"
    }
  }

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = true
  }

  assert {
    condition = (
      google_bigquery_job.warehouse_precedence_seed[0].job_id == run.seed_job_id_changes_when_precedence_table_is_replaced_t1.warehouse_precedence_seed_job_id &&
      google_bigquery_job.warehouse_precedence_seed[0].user_email == "initial-apply@example.com"
    )
    error_message = "An in-place update on usage_source_precedence (toggling deletion_protection with unchanged creation_time) must NOT replace warehouse_precedence_seed (which would collide with HTTP 409 on the unchanged job_id)."
  }
}

run "seed_job_id_destroy_between_t1_and_t2" {
  command = apply

  variables {
    enable_warehouse = false
  }

  assert {
    condition     = length(google_bigquery_table.usage_source_precedence) == 0
    error_message = "Precedence table must be destroyed before re-creating with a new creation_time."
  }
}

run "seed_job_id_changes_when_precedence_table_is_replaced_t2" {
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
    target = google_bigquery_table.usage_source_precedence
    values = {
      creation_time = 1800000000000
    }
  }

  override_resource {
    target = google_bigquery_job.warehouse_precedence_seed
    values = {
      user_email = "recreated-after-replace@example.com"
    }
  }

  variables {
    enable_warehouse   = true
    project_number     = "123456789012"
    warehouse_location = "US"
  }

  assert {
    condition = (
      google_bigquery_job.warehouse_precedence_seed[0].job_id != run.seed_job_id_changes_when_precedence_table_is_replaced_t1.warehouse_precedence_seed_job_id &&
      google_bigquery_job.warehouse_precedence_seed[0].user_email == "recreated-after-replace@example.com"
    )
    error_message = "Seed job_id must change and recreate the job when usage_source_precedence is replaced (new creation_time) so the table is re-seeded."
  }
}

run "seed_job_id_changes_when_labels_change" {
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
    target = google_bigquery_table.usage_source_precedence
    values = {
      creation_time = 1800000000000
    }
  }

  override_resource {
    target = google_bigquery_job.warehouse_precedence_seed
    values = {
      user_email = "recreated-after-labels@example.com"
    }
  }

  variables {
    enable_warehouse   = true
    project_number     = "123456789012"
    warehouse_location = "US"
    labels = {
      env = "prod"
    }
  }

  assert {
    condition     = google_bigquery_job.warehouse_precedence_seed[0].job_id != run.seed_job_id_changes_when_precedence_table_is_replaced_t2.warehouse_precedence_seed_job_id
    error_message = "Seed job_id must change when var.labels changes (since labels force replacement on google_bigquery_job)."
  }
}
