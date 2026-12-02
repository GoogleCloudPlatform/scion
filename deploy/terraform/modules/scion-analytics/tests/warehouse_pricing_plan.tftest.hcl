# Plan coverage for the P8.3b BigQuery pricing seed tables, operator override
# table, validating/diagnostic views, and pricing views in modules/scion-analytics
# (contract C6, C7 P8.3b; design §5.6 item 4; pkg/pricing/README.md).
#
# Proves:
#   - enable_warehouse = false (default) creates zero pricing tables, zero seed
#     job, zero override table, and zero pricing views, with null/empty outputs.
#   - enable_warehouse = true creates all 5 immutable seed tables, ONE single
#     combined idempotent MERGE seed job covering EVERY file in
#     pkg/pricing/snapshots/*.json (no parallel conflicting transactions), with
#     row-count and job_id hash assertions derived directly from the snapshot
#     JSON files, the operator-owned model_price_overrides table (no seed job),
#     and all 5 pricing views (model_price_overrides_effective,
#     model_price_overrides_issues, usage_priced, usage_priced_by_run,
#     usage_priced_by_task).
#   - pricing_seed_nonce deterministically changes job_id for manual recovery.

mock_provider "google" {}

variables {
  project_id      = "example-project"
  region          = "us-central1"
  hub_id          = "hub-prod-1"
  bucket_name     = "example-project-hub-prod-1-artifacts"
  converter_image = "us-central1-docker.pkg.dev/example-project/public-docker/scion-trajectory-converter:v0.4.0"
}

run "pricing_disabled_by_default_creates_no_pricing_resources" {
  command = plan

  assert {
    condition = (
      length(google_bigquery_table.pricing_snapshots) == 0 &&
      length(google_bigquery_table.model_prices) == 0 &&
      length(google_bigquery_table.model_aliases) == 0 &&
      length(google_bigquery_table.pricing_normalization) == 0 &&
      length(google_bigquery_table.unpriceable_models) == 0 &&
      length(google_bigquery_table.model_price_overrides) == 0 &&
      length(google_bigquery_job.warehouse_pricing_seed) == 0 &&
      length(google_bigquery_table.view_model_price_overrides_effective) == 0 &&
      length(google_bigquery_table.view_model_price_overrides_issues) == 0 &&
      length(google_bigquery_table.view_usage_priced) == 0 &&
      length(google_bigquery_table.view_usage_priced_by_run) == 0 &&
      length(google_bigquery_table.view_usage_priced_by_task) == 0
    )
    error_message = "No P8.3b pricing tables, seed job, override table, or views may be created when enable_warehouse = false."
  }

  assert {
    condition = (
      length(output.warehouse_pricing_table_ids) == 0 &&
      output.warehouse_pricing_seed_job_id == null &&
      length(output.warehouse_pricing_view_ids) == 0
    )
    error_message = "P8.3b pricing outputs must be null/empty when enable_warehouse = false."
  }
}

run "pricing_enabled_provisions_seed_tables_single_job_overrides_and_views" {
  command = plan

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = true
  }

  # --- All 5 immutable seed tables exist with deletion_protection and schemas ---
  assert {
    condition = (
      length(google_bigquery_table.pricing_snapshots) == 1 &&
      google_bigquery_table.pricing_snapshots[0].table_id == "pricing_snapshots" &&
      google_bigquery_table.pricing_snapshots[0].deletion_protection == true &&
      length(google_bigquery_table.model_prices) == 1 &&
      google_bigquery_table.model_prices[0].table_id == "model_prices" &&
      google_bigquery_table.model_prices[0].deletion_protection == true &&
      length(google_bigquery_table.model_aliases) == 1 &&
      google_bigquery_table.model_aliases[0].table_id == "model_aliases" &&
      google_bigquery_table.model_aliases[0].deletion_protection == true &&
      length(google_bigquery_table.pricing_normalization) == 1 &&
      google_bigquery_table.pricing_normalization[0].table_id == "pricing_normalization" &&
      google_bigquery_table.pricing_normalization[0].deletion_protection == true &&
      length(google_bigquery_table.unpriceable_models) == 1 &&
      google_bigquery_table.unpriceable_models[0].table_id == "unpriceable_models" &&
      google_bigquery_table.unpriceable_models[0].deletion_protection == true
    )
    error_message = "All 5 immutable pricing seed tables must be provisioned with deletion_protection = true."
  }

  # --- Operator-owned override table (no seed job touches it) ---
  assert {
    condition = (
      length(google_bigquery_table.model_price_overrides) == 1 &&
      google_bigquery_table.model_price_overrides[0].table_id == "model_price_overrides" &&
      google_bigquery_table.model_price_overrides[0].deletion_protection == true &&
      length(google_bigquery_table.model_price_overrides[0].view) == 0 &&
      strcontains(google_bigquery_table.model_price_overrides[0].schema, "effective_from") &&
      strcontains(google_bigquery_table.model_price_overrides[0].schema, "BIGNUMERIC")
    )
    error_message = "model_price_overrides must be a native BigQuery table with BIGNUMERIC rates, effective_from, and deletion_protection = true."
  }

  # --- ONE single serialized seed job covering EVERY pkg/pricing/snapshots/*.json (R2) ---
  assert {
    condition = (
      length(google_bigquery_job.warehouse_pricing_seed) == 1 &&
      google_bigquery_job.warehouse_pricing_seed[0].location == "US" &&
      google_bigquery_job.warehouse_pricing_seed[0].query[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_job.warehouse_pricing_seed[0].query[0].query)) &&
      !can(regex("(?i)MERGE\\s+`[^`]+\\.model_price_overrides`", google_bigquery_job.warehouse_pricing_seed[0].query[0].query)) &&
      alltrue([
        for fname in fileset("../../../../pkg/pricing/snapshots", "*.json") : (
          strcontains(
            google_bigquery_job.warehouse_pricing_seed[0].query[0].query,
            jsondecode(file("../../../../pkg/pricing/snapshots/${fname}")).source.commit_sha
          )
        )
      ])
    )
    error_message = "A single combined seed job must cover every snapshot in pkg/pricing/snapshots/*.json with zero unresolved placeholders and never target model_price_overrides."
  }

  assert {
    condition = (
      length(regexall(
        "[0-9]+,\\s*CAST\\(\"[0-9.]+\" AS BIGNUMERIC\\),\\s*CAST\\(\"[0-9.]+\" AS BIGNUMERIC\\)",
        google_bigquery_job.warehouse_pricing_seed[0].query[0].query
        )) == length(flatten([
          for fname in fileset("../../../../pkg/pricing/snapshots", "*.json") :
          jsondecode(file("../../../../pkg/pricing/snapshots/${fname}")).prices
      ]))
    )
    error_message = "Rendered seed SQL total price row count must match the sum of prices across all snapshot JSON files."
  }

  assert {
    condition = endswith(
      google_bigquery_job.warehouse_pricing_seed[0].job_id,
      substr(sha256("${google_bigquery_job.warehouse_pricing_seed[0].query[0].query}\nUS\n{}\n"), 0, 12)
    )
    error_message = "Seed job_id must end with the 12-char sha256 prefix of the rendered seed SQL + location + labels + nonce."
  }

  # --- All 5 pricing views wired cleanly ---
  assert {
    condition = (
      length(google_bigquery_table.view_model_price_overrides_effective) == 1 &&
      google_bigquery_table.view_model_price_overrides_effective[0].table_id == "model_price_overrides_effective" &&
      google_bigquery_table.view_model_price_overrides_effective[0].deletion_protection == false &&
      google_bigquery_table.view_model_price_overrides_effective[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_model_price_overrides_effective[0].view[0].query)) &&
      length(google_bigquery_table.view_model_price_overrides_issues) == 1 &&
      google_bigquery_table.view_model_price_overrides_issues[0].table_id == "model_price_overrides_issues" &&
      google_bigquery_table.view_model_price_overrides_issues[0].deletion_protection == false &&
      google_bigquery_table.view_model_price_overrides_issues[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_model_price_overrides_issues[0].view[0].query))
    )
    error_message = "Override validating and diagnostic views must be wired with non-legacy SQL."
  }

  assert {
    condition = (
      length(google_bigquery_table.view_usage_priced) == 1 &&
      google_bigquery_table.view_usage_priced[0].table_id == "usage_priced" &&
      google_bigquery_table.view_usage_priced[0].deletion_protection == false &&
      google_bigquery_table.view_usage_priced[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_priced[0].view[0].query)) &&
      !strcontains(google_bigquery_table.view_usage_priced[0].view[0].query, "ROW_NUMBER() OVER ()") &&
      strcontains(google_bigquery_table.view_usage_priced[0].view[0].query, "usage_rows") &&
      strcontains(google_bigquery_table.view_usage_priced[0].view[0].query, "LEAD(snapshot_date)") &&
      strcontains(google_bigquery_table.view_usage_priced[0].view[0].query, "model_price_overrides_effective")
    )
    error_message = "usage_priced view must use natural-key joins (no ROW_NUMBER() OVER ()), LEAD(snapshot_date), and model_price_overrides_effective."
  }

  assert {
    condition = (
      length(google_bigquery_table.view_usage_priced_by_run) == 1 &&
      google_bigquery_table.view_usage_priced_by_run[0].table_id == "usage_priced_by_run" &&
      google_bigquery_table.view_usage_priced_by_run[0].deletion_protection == false &&
      google_bigquery_table.view_usage_priced_by_run[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_priced_by_run[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_priced_by_run[0].view[0].query, "usage_priced") &&
      strcontains(google_bigquery_table.view_usage_priced_by_run[0].view[0].query, "usage_best") &&
      !can(regex("`[^`]+\\.usage_source_precedence`", google_bigquery_table.view_usage_priced_by_run[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_priced_by_run[0].view[0].query, "IF(unpriced_rows = 0, priced_subtotal_usd, CAST(NULL AS BIGNUMERIC))")
    )
    error_message = "usage_priced_by_run view must join usage_best (not usage_source_precedence directly) and enforce all-or-nothing cost honesty."
  }

  assert {
    condition = (
      length(google_bigquery_table.view_usage_priced_by_task) == 1 &&
      google_bigquery_table.view_usage_priced_by_task[0].table_id == "usage_priced_by_task" &&
      google_bigquery_table.view_usage_priced_by_task[0].deletion_protection == false &&
      google_bigquery_table.view_usage_priced_by_task[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_priced_by_task[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_priced_by_task[0].view[0].query, "usage_priced_by_run") &&
      strcontains(google_bigquery_table.view_usage_priced_by_task[0].view[0].query, "agent_dim_current") &&
      strcontains(google_bigquery_table.view_usage_priced_by_task[0].view[0].query, "agent_runs")
    )
    error_message = "usage_priced_by_task view must roll up usage_priced_by_run with agent_dim_current and agent_runs."
  }

  # --- Outputs expose all 6 tables, the single seed job, and all 5 pricing views ---
  assert {
    condition = (
      length(output.warehouse_pricing_table_ids) == 6 &&
      toset(keys(output.warehouse_pricing_table_ids)) == toset([
        "pricing_snapshots",
        "model_prices",
        "model_aliases",
        "pricing_normalization",
        "unpriceable_models",
        "model_price_overrides",
      ]) &&
      output.warehouse_pricing_seed_job_id == google_bigquery_job.warehouse_pricing_seed[0].job_id &&
      length(output.warehouse_pricing_view_ids) == 5 &&
      toset(keys(output.warehouse_pricing_view_ids)) == toset([
        "model_price_overrides_effective",
        "model_price_overrides_issues",
        "usage_priced",
        "usage_priced_by_run",
        "usage_priced_by_task",
      ])
    )
    error_message = "Outputs must expose all 6 pricing tables, the single seed job ID, and all 5 pricing view IDs."
  }
}

run "pricing_seed_nonce_rotates_job_id" {
  command = plan

  variables {
    enable_warehouse   = true
    project_number     = "123456789012"
    warehouse_location = "US"
    pricing_seed_nonce = "reseed-2026-12-02"
  }

  assert {
    condition = endswith(
      google_bigquery_job.warehouse_pricing_seed[0].job_id,
      substr(sha256("${google_bigquery_job.warehouse_pricing_seed[0].query[0].query}\nUS\n{}\nreseed-2026-12-02"), 0, 12)
    )
    error_message = "pricing_seed_nonce must rotate the deterministic seed job_id hash."
  }
}

run "pricing_seed_labels_rotate_job_id" {
  command = plan

  variables {
    enable_warehouse   = true
    project_number     = "123456789012"
    warehouse_location = "US"
    labels = {
      env = "prod"
    }
  }

  assert {
    condition = (
      endswith(
        google_bigquery_job.warehouse_pricing_seed[0].job_id,
        substr(sha256("${google_bigquery_job.warehouse_pricing_seed[0].query[0].query}\nUS\n${jsonencode({ env = "prod" })}\n"), 0, 12)
      ) &&
      google_bigquery_job.warehouse_pricing_seed[0].job_id != run.pricing_enabled_provisions_seed_tables_single_job_overrides_and_views.warehouse_pricing_seed_job_id
    )
    error_message = "Changing var.labels must rotate warehouse_pricing_seed job_id so BigQuery does not reject replacement with a duplicate job_id."
  }
}
