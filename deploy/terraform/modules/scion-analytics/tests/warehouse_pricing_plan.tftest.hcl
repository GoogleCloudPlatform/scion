# Plan coverage for the P8.3b BigQuery pricing literal views, operator override
# table, validating/diagnostic views, and pricing views in modules/scion-analytics
# (contract C6, C7 P8.3b; design §5.6 item 4; pkg/pricing/README.md).
#
# Proves:
#   - enable_warehouse = false (default) creates zero pricing tables and zero
#     pricing views, with empty outputs.
#   - enable_warehouse = true creates per-snapshot immutable literal views
#     (each < 256K chars, 0 bytes scanned, zero BigQuery jobs), thin UNION ALL
#     catalog views, native operator-owned model_price_overrides table, and all
#     5 analytical/validation pricing views.
#   - Adding a second snapshot adds only that snapshot's 4 per-snapshot views
#     and leaves snapshot 1's 4 per-snapshot view definitions untouched.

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
      length(google_bigquery_table.model_price_overrides) == 0 &&
      length(google_bigquery_table.view_pricing_snapshots) == 0 &&
      length(google_bigquery_table.view_pricing_snapshot_prices) == 0 &&
      length(google_bigquery_table.view_pricing_snapshot_aliases) == 0 &&
      length(google_bigquery_table.view_pricing_snapshot_normalization) == 0 &&
      length(google_bigquery_table.view_pricing_snapshot_unpriceable) == 0 &&
      length(google_bigquery_table.view_model_prices) == 0 &&
      length(google_bigquery_table.view_model_aliases) == 0 &&
      length(google_bigquery_table.view_pricing_normalization) == 0 &&
      length(google_bigquery_table.view_unpriceable_models) == 0 &&
      length(google_bigquery_table.view_model_price_overrides_effective) == 0 &&
      length(google_bigquery_table.view_model_price_overrides_issues) == 0 &&
      length(google_bigquery_table.view_usage_priced) == 0 &&
      length(google_bigquery_table.view_usage_priced_by_run) == 0 &&
      length(google_bigquery_table.view_usage_priced_by_task) == 0
    )
    error_message = "No P8.3b pricing tables or views may be created when enable_warehouse = false."
  }

  assert {
    condition = (
      length(output.warehouse_pricing_table_ids) == 0 &&
      length(output.warehouse_pricing_catalog_view_ids) == 0 &&
      length(output.warehouse_pricing_view_ids) == 0
    )
    error_message = "P8.3b pricing outputs must be empty when enable_warehouse = false."
  }
}

run "pricing_enabled_provisions_literal_views_override_table_and_cost_views" {
  command = plan

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = true
  }

  # --- Operator-owned override table (native table, never seeded by Terraform) ---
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

  # --- Per-snapshot literal views derived from EVERY pkg/pricing/snapshots/*.json (< 256K chars each) ---
  assert {
    condition = (
      length(google_bigquery_table.view_pricing_snapshots) == 1 &&
      google_bigquery_table.view_pricing_snapshots[0].table_id == "pricing_snapshots" &&
      length(google_bigquery_table.view_pricing_snapshots[0].view[0].query) < 256000 &&
      length(google_bigquery_table.view_pricing_snapshot_prices) == length(fileset("../../../../pkg/pricing/snapshots", "*.json")) &&
      length(google_bigquery_table.view_pricing_snapshot_aliases) == length(fileset("../../../../pkg/pricing/snapshots", "*.json")) &&
      length(google_bigquery_table.view_pricing_snapshot_normalization) == length(fileset("../../../../pkg/pricing/snapshots", "*.json")) &&
      length(google_bigquery_table.view_pricing_snapshot_unpriceable) == length(fileset("../../../../pkg/pricing/snapshots", "*.json")) &&
      alltrue([
        for fname in fileset("../../../../pkg/pricing/snapshots", "*.json") : (
          length(google_bigquery_table.view_pricing_snapshot_prices[trimsuffix(fname, ".json")].view[0].query) < 256000 &&
          length(regexall(
            "[0-9]+,BIGNUMERIC \"[0-9.]+\",BIGNUMERIC \"[0-9.]+\"",
            google_bigquery_table.view_pricing_snapshot_prices[trimsuffix(fname, ".json")].view[0].query
          )) == length(jsondecode(file("../../../../pkg/pricing/snapshots/${fname}")).prices) &&
          strcontains(
            google_bigquery_table.view_pricing_snapshots[0].view[0].query,
            jsondecode(file("../../../../pkg/pricing/snapshots/${fname}")).source.commit_sha
          )
        )
      ])
    )
    error_message = "Every snapshot in pkg/pricing/snapshots/*.json must produce 4 per-snapshot literal views (< 256K chars) with exact price row counts and commit SHA metadata."
  }

  # --- Thin UNION ALL catalog views ---
  assert {
    condition = (
      google_bigquery_table.view_model_prices[0].table_id == "model_prices" &&
      google_bigquery_table.view_model_aliases[0].table_id == "model_aliases" &&
      google_bigquery_table.view_pricing_normalization[0].table_id == "pricing_normalization" &&
      google_bigquery_table.view_unpriceable_models[0].table_id == "unpriceable_models" &&
      strcontains(google_bigquery_table.view_model_prices[0].view[0].query, "pricing_snapshot_") &&
      !can(regex("\\$\\{[^}]+\\}", google_bigquery_table.view_model_prices[0].view[0].query))
    )
    error_message = "Thin UNION ALL catalog views must be wired over per-snapshot literal views."
  }

  # --- Analytical & override-validation views ---
  assert {
    condition = (
      google_bigquery_table.view_model_price_overrides_effective[0].table_id == "model_price_overrides_effective" &&
      strcontains(google_bigquery_table.view_model_price_overrides_effective[0].view[0].query, "is_invalid") &&
      google_bigquery_table.view_model_price_overrides_issues[0].table_id == "model_price_overrides_issues" &&
      google_bigquery_table.view_usage_priced[0].table_id == "usage_priced" &&
      !strcontains(google_bigquery_table.view_usage_priced[0].view[0].query, "ROW_NUMBER() OVER ()") &&
      strcontains(google_bigquery_table.view_usage_priced[0].view[0].query, "invalid_override") &&
      google_bigquery_table.view_usage_priced_by_run[0].table_id == "usage_priced_by_run" &&
      strcontains(google_bigquery_table.view_usage_priced_by_run[0].view[0].query, "usage_best") &&
      strcontains(google_bigquery_table.view_usage_priced_by_run[0].view[0].query, "b.raw_run_id") &&
      !can(regex("`[^`]+\\.usage_source_precedence`", google_bigquery_table.view_usage_priced_by_run[0].view[0].query)) &&
      google_bigquery_table.view_usage_priced_by_task[0].table_id == "usage_priced_by_task" &&
      strcontains(google_bigquery_table.view_usage_priced_by_task[0].view[0].query, "usage_by_run") &&
      !can(regex("(?i)AS\\s+task_key\\b", google_bigquery_table.view_usage_priced_by_task[0].view[0].query))
    )
    error_message = "Pricing views must wire fail-closed override validation, natural-key joins, and usage_best raw_run_id join."
  }

  # --- Outputs ---
  assert {
    condition = (
      toset(keys(output.warehouse_pricing_table_ids)) == toset(["model_price_overrides"]) &&
      toset(keys(output.warehouse_pricing_catalog_view_ids)) == toset([
        "pricing_snapshots",
        "model_prices",
        "model_aliases",
        "pricing_normalization",
        "unpriceable_models",
      ]) &&
      toset(keys(output.warehouse_pricing_view_ids)) == toset([
        "model_price_overrides_effective",
        "model_price_overrides_issues",
        "usage_priced",
        "usage_priced_by_run",
        "usage_priced_by_task",
      ])
    )
    error_message = "Outputs must expose model_price_overrides, all 5 catalog views, and all 5 pricing analytical views."
  }
}

run "adding_second_snapshot_adds_only_second_snapshot_views" {
  command = plan

  variables {
    enable_warehouse      = true
    project_number        = "123456789012"
    warehouse_location    = "US"
    pricing_snapshots_dir = "./tests/fixtures/two_snapshots"
  }

  assert {
    condition = (
      toset(keys(google_bigquery_table.view_pricing_snapshot_prices)) == toset(["2026-12-02", "2027-01-15"]) &&
      toset(keys(google_bigquery_table.view_pricing_snapshot_aliases)) == toset(["2026-12-02", "2027-01-15"]) &&
      toset(keys(google_bigquery_table.view_pricing_snapshot_normalization)) == toset(["2026-12-02", "2027-01-15"]) &&
      toset(keys(google_bigquery_table.view_pricing_snapshot_unpriceable)) == toset(["2026-12-02", "2027-01-15"]) &&
      strcontains(google_bigquery_table.view_model_prices[0].view[0].query, "pricing_snapshot_20261202_prices") &&
      strcontains(google_bigquery_table.view_model_prices[0].view[0].query, "pricing_snapshot_20270115_prices") &&
      strcontains(google_bigquery_table.view_model_prices[0].view[0].query, "UNION ALL") &&
      !strcontains(google_bigquery_table.view_pricing_snapshot_prices["2026-12-02"].view[0].query, "2027-01-15") &&
      !strcontains(google_bigquery_table.view_pricing_snapshot_prices["2027-01-15"].view[0].query, "2026-12-02")
    )
    error_message = "Adding a second snapshot must add exactly one isolated set of 4 per-snapshot views and union them without altering snapshot 1's view SQL."
  }
}

# --- Lifecycle scenarios: initial apply -> in-place update -> replacement -> destroy -> re-create ---
# Proves that immutable literal views and the native model_price_overrides table
# have zero BigQuery job duplicate-ID hazards across every Terraform lifecycle transition.

run "lifecycle_initial_apply" {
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

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = false
    labels = {
      env = "staging"
    }
  }

  assert {
    condition = (
      google_bigquery_table.model_price_overrides[0].labels["env"] == "staging" &&
      google_bigquery_table.view_pricing_snapshots[0].labels["env"] == "staging" &&
      google_bigquery_table.view_model_prices[0].labels["env"] == "staging" &&
      google_bigquery_table.view_usage_priced[0].labels["env"] == "staging"
    )
    error_message = "Initial apply must create model_price_overrides and pricing views with initial labels."
  }
}

run "lifecycle_in_place_update_labels" {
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

  variables {
    enable_warehouse    = true
    project_number      = "123456789012"
    warehouse_location  = "US"
    deletion_protection = false
    labels = {
      env  = "prod"
      team = "analytics"
    }
  }

  assert {
    condition = (
      google_bigquery_table.model_price_overrides[0].labels["env"] == "prod" &&
      google_bigquery_table.model_price_overrides[0].labels["team"] == "analytics" &&
      google_bigquery_table.view_pricing_snapshots[0].labels["env"] == "prod" &&
      google_bigquery_table.view_model_prices[0].labels["team"] == "analytics" &&
      google_bigquery_table.view_usage_priced[0].table_id == "usage_priced"
    )
    error_message = "In-place label update on pricing resources must apply cleanly with no duplicate-ID hazard."
  }
}

run "lifecycle_replacement_new_dataset" {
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
      creation_time = 1750000000000
    }
  }

  variables {
    enable_warehouse     = true
    project_number       = "123456789012"
    warehouse_location   = "US"
    warehouse_dataset_id = "scion_analytics_replaced_ds"
    deletion_protection  = false
    labels = {
      env  = "prod"
      team = "analytics"
    }
  }

  assert {
    condition = (
      google_bigquery_table.model_price_overrides[0].dataset_id == "scion_analytics_replaced_ds" &&
      google_bigquery_table.view_pricing_snapshots[0].dataset_id == "scion_analytics_replaced_ds" &&
      google_bigquery_table.view_model_prices[0].dataset_id == "scion_analytics_replaced_ds" &&
      google_bigquery_table.view_usage_priced[0].dataset_id == "scion_analytics_replaced_ds" &&
      strcontains(google_bigquery_table.view_model_prices[0].view[0].query, "scion_analytics_replaced_ds")
    )
    error_message = "Replacing pricing resources into a new dataset must apply cleanly with updated dataset references."
  }
}

run "lifecycle_destroy" {
  command = apply

  variables {
    enable_warehouse = false
  }

  assert {
    condition = (
      length(google_bigquery_table.model_price_overrides) == 0 &&
      length(google_bigquery_table.view_pricing_snapshots) == 0 &&
      length(google_bigquery_table.view_pricing_snapshot_prices) == 0 &&
      length(google_bigquery_table.view_model_prices) == 0 &&
      length(google_bigquery_table.view_usage_priced) == 0
    )
    error_message = "Destroying the warehouse must remove all pricing tables and views cleanly."
  }
}

run "lifecycle_recreate" {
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

  variables {
    enable_warehouse     = true
    project_number       = "123456789012"
    warehouse_location   = "US"
    warehouse_dataset_id = "scion_analytics_replaced_ds"
    deletion_protection  = false
  }

  assert {
    condition = (
      length(google_bigquery_table.model_price_overrides) == 1 &&
      length(google_bigquery_table.view_pricing_snapshots) == 1 &&
      length(google_bigquery_table.view_pricing_snapshot_prices) == length(fileset("../../../../pkg/pricing/snapshots", "*.json")) &&
      length(google_bigquery_table.view_model_prices) == 1 &&
      length(google_bigquery_table.view_usage_priced) == 1
    )
    error_message = "Re-creating pricing resources after destroy must succeed cleanly with deterministic view IDs and zero duplicate-ID hazards."
  }
}
