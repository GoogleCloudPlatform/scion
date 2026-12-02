# Plan coverage for the P8.3b BigQuery pricing seed tables, operator override
# table, and pricing views in modules/scion-analytics (contract C6, C7 P8.3b;
# design §5.6 item 4; pkg/pricing/README.md).
#
# Proves:
#   - enable_warehouse = false (default) creates zero pricing tables, zero seed
#     jobs, zero override table, and zero pricing views, with empty outputs.
#   - enable_warehouse = true creates all 5 immutable seed tables, 1 per-snapshot
#     idempotent MERGE seed job per file in pkg/pricing/snapshots/*.json with
#     row-count and job_id hash assertions derived directly from the snapshot
#     JSON files, the operator-owned model_price_overrides table (no seed job),
#     and all 3 pricing views (usage_priced, usage_priced_by_run,
#     usage_priced_by_task) with non-legacy SQL and zero unresolved placeholders.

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
      length(google_bigquery_table.view_usage_priced) == 0 &&
      length(google_bigquery_table.view_usage_priced_by_run) == 0 &&
      length(google_bigquery_table.view_usage_priced_by_task) == 0
    )
    error_message = "No P8.3b pricing tables, seed jobs, override table, or views may be created when enable_warehouse = false."
  }

  assert {
    condition = (
      length(output.warehouse_pricing_table_ids) == 0 &&
      length(output.warehouse_pricing_seed_job_ids) == 0 &&
      length(output.warehouse_pricing_view_ids) == 0
    )
    error_message = "P8.3b pricing outputs must be empty when enable_warehouse = false."
  }
}

run "pricing_enabled_provisions_seed_tables_jobs_overrides_and_views" {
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

  # --- Per-snapshot seed jobs derived from EVERY pkg/pricing/snapshots/*.json ---
  assert {
    condition = (
      length(google_bigquery_job.warehouse_pricing_seed) == length(fileset("../../../../pkg/pricing/snapshots", "*.json")) &&
      length(google_bigquery_job.warehouse_pricing_seed) >= 1 &&
      alltrue([
        for fname in fileset("../../../../pkg/pricing/snapshots", "*.json") : (
          contains(keys(google_bigquery_job.warehouse_pricing_seed), trimsuffix(fname, ".json")) &&
          google_bigquery_job.warehouse_pricing_seed[trimsuffix(fname, ".json")].location == "US" &&
          google_bigquery_job.warehouse_pricing_seed[trimsuffix(fname, ".json")].query[0].use_legacy_sql == false &&
          !can(regex("\\$\\{[^}]+\\}", google_bigquery_job.warehouse_pricing_seed[trimsuffix(fname, ".json")].query[0].query)) &&
          !can(regex("(?i)MERGE\\s+`[^`]+\\.model_price_overrides`", google_bigquery_job.warehouse_pricing_seed[trimsuffix(fname, ".json")].query[0].query)) &&
          strcontains(
            google_bigquery_job.warehouse_pricing_seed[trimsuffix(fname, ".json")].query[0].query,
            jsondecode(file("../../../../pkg/pricing/snapshots/${fname}")).source.commit_sha
          )
        )
      ])
    )
    error_message = "Each snapshot in pkg/pricing/snapshots/*.json must produce one valid MERGE seed job with source commit SHA and never touching model_price_overrides."
  }

  assert {
    condition = alltrue([
      for fname in fileset("../../../../pkg/pricing/snapshots", "*.json") : (
        length(regexall(
          "[0-9]+,\\s+CAST\\('[0-9.]+' AS BIGNUMERIC\\),\\s+CAST\\('[0-9.]+' AS BIGNUMERIC\\)",
          google_bigquery_job.warehouse_pricing_seed[trimsuffix(fname, ".json")].query[0].query
        )) == length(jsondecode(file("../../../../pkg/pricing/snapshots/${fname}")).prices)
      )
    ])
    error_message = "Rendered seed SQL price row count must match the snapshot JSON prices array length exactly."
  }

  assert {
    condition = alltrue([
      for fname in fileset("../../../../pkg/pricing/snapshots", "*.json") : (
        endswith(
          google_bigquery_job.warehouse_pricing_seed[trimsuffix(fname, ".json")].job_id,
          substr(sha256(google_bigquery_job.warehouse_pricing_seed[trimsuffix(fname, ".json")].query[0].query), 0, 8)
        )
      )
    ])
    error_message = "Seed job_id must end with the 8-char sha256 prefix of the rendered seed SQL."
  }

  # --- All 3 pricing views wired with non-legacy SQL and zero unresolved placeholders ---
  assert {
    condition = (
      length(google_bigquery_table.view_usage_priced) == 1 &&
      google_bigquery_table.view_usage_priced[0].table_id == "usage_priced" &&
      google_bigquery_table.view_usage_priced[0].deletion_protection == false &&
      google_bigquery_table.view_usage_priced[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_priced[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_priced[0].view[0].query, "usage_rows") &&
      strcontains(google_bigquery_table.view_usage_priced[0].view[0].query, "LEAD(snapshot_date)") &&
      strcontains(google_bigquery_table.view_usage_priced[0].view[0].query, "model_price_overrides")
    )
    error_message = "usage_priced view must be wired over usage_rows, pricing_snapshots (LEAD), and model_price_overrides."
  }

  assert {
    condition = (
      length(google_bigquery_table.view_usage_priced_by_run) == 1 &&
      google_bigquery_table.view_usage_priced_by_run[0].table_id == "usage_priced_by_run" &&
      google_bigquery_table.view_usage_priced_by_run[0].deletion_protection == false &&
      google_bigquery_table.view_usage_priced_by_run[0].view[0].use_legacy_sql == false &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_usage_priced_by_run[0].view[0].query)) &&
      strcontains(google_bigquery_table.view_usage_priced_by_run[0].view[0].query, "usage_priced") &&
      strcontains(google_bigquery_table.view_usage_priced_by_run[0].view[0].query, "usage_source_precedence") &&
      strcontains(google_bigquery_table.view_usage_priced_by_run[0].view[0].query, "IF(unpriced_rows = 0, priced_subtotal_usd, CAST(NULL AS BIGNUMERIC))")
    )
    error_message = "usage_priced_by_run view must enforce usage_source_precedence and all-or-nothing cost honesty."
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

  # --- Outputs expose all 6 tables, all seed jobs, and all 3 views ---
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
      length(output.warehouse_pricing_seed_job_ids) == length(fileset("../../../../pkg/pricing/snapshots", "*.json")) &&
      length(output.warehouse_pricing_view_ids) == 3 &&
      toset(keys(output.warehouse_pricing_view_ids)) == toset([
        "usage_priced",
        "usage_priced_by_run",
        "usage_priced_by_task",
      ])
    )
    error_message = "Outputs must expose all 6 pricing tables, per-snapshot seed job IDs, and all 3 pricing view IDs."
  }
}
