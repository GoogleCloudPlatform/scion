# BigQuery pricing seed tables, operator override table, and cost views
# (contract C6, C7 P8.3b; design §5.6 item 4; pkg/pricing/README.md).
#
# All resources live in `google_bigquery_dataset.warehouse[0]` behind
# `var.enable_warehouse`.
#
# Seed mechanism:
#   Terraform discovers EVERY `*.json` snapshot under `pkg/pricing/snapshots/`
#   via `fileset()` + `jsondecode(file(...))` and renders one idempotent
#   per-snapshot BigQuery seed job (`sql/seed_pricing_snapshot.sql.tftpl`).
#   Adding a new immutable snapshot file requires zero Terraform or SQL edits,
#   never re-runs prior snapshot jobs (their rendered SQL and job_id hashes
#   stay unchanged), and keeps each BigQuery job well below the 1 MB SQL limit.
#
# Exact decimals:
#   All per-1M token rates and computed USD costs use BigQuery `BIGNUMERIC`
#   (38 fractional digits) rather than `NUMERIC` (9 fractional digits) so
#   sub-nanodollar per-token products and reported-cost proportional scaling
#   match the Go `pkg/pricing` exact `*big.Rat` oracle without float or
#   9-decimal truncation loss.
#
# Operator overrides:
#   `model_price_overrides` is a native BigQuery table with NO seed job
#   targeting it. Terraform manages only the table resource and schema (with
#   `deletion_protection = var.deletion_protection`), so subsequent applies
#   never clobber operator-managed rows.

locals {
  pricing_snapshots_dir = coalesce(
    var.pricing_snapshots_dir,
    "${path.module}/../../../../pkg/pricing/snapshots",
  )

  pricing_snapshot_files = var.enable_warehouse ? sort(tolist(fileset(local.pricing_snapshots_dir, "*.json"))) : []

  pricing_snapshots_decoded = {
    for fname in local.pricing_snapshot_files :
    trimsuffix(fname, ".json") => jsondecode(file("${local.pricing_snapshots_dir}/${fname}"))
  }

  pricing_snapshot_seed_sql = var.enable_warehouse ? {
    for snap_date, snap in local.pricing_snapshots_decoded :
    snap_date => templatefile("${path.module}/sql/seed_pricing_snapshot.sql.tftpl", {
      project_id     = var.project_id
      dataset_id     = google_bigquery_dataset.warehouse[0].dataset_id
      snapshot_date  = snap.effective_date
      schema_version = snap.schema_version
      source         = snap.source
      prices         = snap.prices
      model_aliases = [
        for alias in sort(keys(snap.model_aliases)) : {
          alias     = alias
          model_key = snap.model_aliases[alias]
        }
      ]
      normalization_rows = concat(
        [
          for idx, prefix in snap.normalization.strip_provider_prefixes : {
            rule_type       = "strip_provider_prefix"
            raw_value       = prefix
            canonical_value = null
            rule_order      = idx + 1
          }
        ],
        [
          for idx, suffix in snap.normalization.strip_suffixes : {
            rule_type       = "strip_suffix"
            raw_value       = suffix
            canonical_value = null
            rule_order      = idx + 1
          }
        ],
        [
          for idx, raw_tier in sort(keys(snap.normalization.service_tier_synonyms)) : {
            rule_type       = "service_tier_synonym"
            raw_value       = raw_tier
            canonical_value = snap.normalization.service_tier_synonyms[raw_tier]
            rule_order      = idx + 1
          }
        ],
      )
      unpriceable_models = snap.unpriceable_models
    })
  } : {}

  warehouse_pricing_view_sql = var.enable_warehouse ? {
    usage_priced         = templatefile("${path.module}/sql/usage_priced.sql.tftpl", local.warehouse_view_template_vars)
    usage_priced_by_run  = templatefile("${path.module}/sql/usage_priced_by_run.sql.tftpl", local.warehouse_view_template_vars)
    usage_priced_by_task = templatefile("${path.module}/sql/usage_priced_by_task.sql.tftpl", local.warehouse_view_template_vars)
  } : {}
}

# --- Immutable snapshot seed tables ---

resource "google_bigquery_table" "pricing_snapshots" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "pricing_snapshots"
  description         = "Immutable pricing snapshot metadata and upstream license attribution seeded from pkg/pricing/snapshots/*.json."
  deletion_protection = var.deletion_protection
  labels              = var.labels
  schema              = file("${path.module}/schemas/pricing_snapshots.json")
}

resource "google_bigquery_table" "model_prices" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "model_prices"
  description         = "Exact BIGNUMERIC USD-per-1M-token catalog rates per snapshot_date seeded from pkg/pricing/snapshots/*.json."
  deletion_protection = var.deletion_protection
  labels              = var.labels
  schema              = file("${path.module}/schemas/model_prices.json")
  clustering          = ["model_key", "service_tier"]
}

resource "google_bigquery_table" "model_aliases" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "model_aliases"
  description         = "Effective-dated model alias mappings per snapshot_date seeded from pkg/pricing/snapshots/*.json."
  deletion_protection = var.deletion_protection
  labels              = var.labels
  schema              = file("${path.module}/schemas/model_aliases.json")
}

resource "google_bigquery_table" "pricing_normalization" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "pricing_normalization"
  description         = "Data-driven provider prefix stripping, suffix stripping, and service-tier synonym rules per snapshot_date."
  deletion_protection = var.deletion_protection
  labels              = var.labels
  schema              = file("${path.module}/schemas/pricing_normalization.json")
}

resource "google_bigquery_table" "unpriceable_models" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "unpriceable_models"
  description         = "Bare family names and size aliases explicitly marked unpriceable per snapshot_date."
  deletion_protection = var.deletion_protection
  labels              = var.labels
  schema              = file("${path.module}/schemas/unpriceable_models.json")
}

# --- Per-snapshot idempotent seed jobs ---

resource "google_bigquery_job" "warehouse_pricing_seed" {
  for_each = local.pricing_snapshot_seed_sql

  project  = var.project_id
  location = local.warehouse_location
  job_id   = "scion_seed_price_${local.hub_hash_suffix}_${replace(each.key, "-", "")}_${substr(sha256(each.value), 0, 8)}"
  labels   = var.labels

  query {
    query              = each.value
    use_legacy_sql     = false
    priority           = "INTERACTIVE"
    create_disposition = ""
    write_disposition  = ""
  }

  depends_on = [
    google_bigquery_table.pricing_snapshots,
    google_bigquery_table.model_prices,
    google_bigquery_table.model_aliases,
    google_bigquery_table.pricing_normalization,
    google_bigquery_table.unpriceable_models,
  ]
}

# --- Operator-owned override table (never seeded or overwritten by Terraform) ---

resource "google_bigquery_table" "model_price_overrides" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "model_price_overrides"
  description         = "Operator-managed pricing overrides (priority >= 100, explicit [effective_from, effective_to), canonical lowercase service_tier). Terraform creates this table once and never writes or truncates its rows."
  deletion_protection = var.deletion_protection
  labels              = var.labels
  schema              = file("${path.module}/schemas/model_price_overrides.json")
  clustering          = ["model_key", "service_tier"]
}

# --- Pricing analytical views ---

resource "google_bigquery_table" "view_usage_priced" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_priced"
  description         = "Per-row priced usage over usage_rows implementing the pkg/pricing derived effective-dated history and 4-tier cost precedence contract."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_pricing_view_sql["usage_priced"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_usage_rows,
    google_bigquery_table.pricing_snapshots,
    google_bigquery_table.model_prices,
    google_bigquery_table.model_aliases,
    google_bigquery_table.pricing_normalization,
    google_bigquery_table.unpriceable_models,
    google_bigquery_table.model_price_overrides,
  ]
}

resource "google_bigquery_table" "view_usage_priced_by_run" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_priced_by_run"
  description         = "Per-run priced usage applying usage_source_precedence (never sums tracks) and all-or-nothing cost honesty (total_cost_usd is NULL if any token-bearing or malformed row is unpriced)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_pricing_view_sql["usage_priced_by_run"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_usage_priced,
    google_bigquery_table.usage_source_precedence,
  ]
}

resource "google_bigquery_table" "view_usage_priced_by_task" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_priced_by_task"
  description         = "Anti-fan-out task-level priced usage rollup joining usage_priced_by_run to agent_dim_current and agent_runs with all-or-nothing cost honesty."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_pricing_view_sql["usage_priced_by_task"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_usage_priced_by_run,
    google_bigquery_table.view_agent_dim_current,
    google_bigquery_table.view_agent_runs,
  ]
}
