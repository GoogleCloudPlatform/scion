# BigQuery pricing seed tables, operator override table, validating/diagnostic
# views, and cost views (contract C6, C7 P8.3b; design §5.6 item 4;
# pkg/pricing/README.md).
#
# All resources live in `google_bigquery_dataset.warehouse[0]` behind
# `var.enable_warehouse`.
#
# Seed mechanism (R2, O6):
#   Terraform discovers EVERY `*.json` snapshot under `pkg/pricing/snapshots/`
#   via `fileset()` + `jsondecode(file(...))` and renders ONE single
#   transactional BigQuery seed job (`sql/seed_pricing_snapshot.sql.tftpl`)
#   covering all 5 seed tables across all snapshots. Using a single job avoids
#   BigQuery multi-statement transaction conflicts ("Transaction is aborted due
#   to concurrent update") that occur when parallel `for_each` transactions
#   mutate the same tables. String literals are encoded with `jsonencode()`.
#   `replace_triggered_by` re-seeds automatically if any seed table is replaced;
#   bump `var.pricing_seed_nonce` if a manual re-seed requires a fresh `job_id`.
#
# Exact decimals:
#   All per-1M token rates and computed USD costs use BigQuery `BIGNUMERIC`
#   (38 fractional digits) rather than `NUMERIC` (9 fractional digits) so
#   sub-nanodollar per-token products and reported-cost proportional scaling
#   match the Go `pkg/pricing` exact `*big.Rat` oracle without float or
#   9-decimal truncation loss.
#
# Operator overrides (R3):
#   `model_price_overrides` is a native BigQuery table with NO seed job
#   targeting it. Terraform manages only the table resource and schema (with
#   `deletion_protection = var.deletion_protection`), so subsequent applies
#   never clobber operator-managed rows. `usage_priced` reads overrides
#   exclusively through the single validating view
#   `model_price_overrides_effective`; invalid or overlapping rows are surfaced
#   in `model_price_overrides_issues`.

locals {
  pricing_snapshots_dir = coalesce(
    var.pricing_snapshots_dir,
    "${path.module}/../../../../pkg/pricing/snapshots",
  )

  pricing_snapshot_files = var.enable_warehouse ? sort(tolist(fileset(local.pricing_snapshots_dir, "*.json"))) : []

  pricing_snapshots_list = [
    for fname in local.pricing_snapshot_files :
    jsondecode(file("${local.pricing_snapshots_dir}/${fname}"))
  ]

  pricing_all_prices = flatten([
    for snap in local.pricing_snapshots_list : [
      for p in snap.prices : {
        snapshot_date                 = snap.effective_date
        model_key                     = p.model_key
        provider                      = p.provider
        service_tier                  = p.service_tier
        context_tier_threshold_tokens = p.context_tier_threshold_tokens
        input                         = p.input
        output                        = p.output
        cache_read                    = p.cache_read
        cache_write_5m                = p.cache_write_5m
        cache_write_1h                = p.cache_write_1h
        speed_multiplier              = try(p.speed_multiplier, null)
        pricing_source                = p.pricing_source
        priority                      = p.priority
      }
    ]
  ])

  pricing_all_aliases = flatten([
    for snap in local.pricing_snapshots_list : [
      for alias in sort(keys(snap.model_aliases)) : {
        snapshot_date = snap.effective_date
        alias         = alias
        model_key     = snap.model_aliases[alias]
      }
    ]
  ])

  pricing_all_normalization = flatten([
    for snap in local.pricing_snapshots_list : concat(
      [
        for idx, prefix in snap.normalization.strip_provider_prefixes : {
          snapshot_date   = snap.effective_date
          rule_type       = "strip_provider_prefix"
          raw_value       = prefix
          canonical_value = null
          rule_order      = idx + 1
        }
      ],
      [
        for idx, suffix in snap.normalization.strip_suffixes : {
          snapshot_date   = snap.effective_date
          rule_type       = "strip_suffix"
          raw_value       = suffix
          canonical_value = null
          rule_order      = idx + 1
        }
      ],
      [
        for idx, raw_tier in sort(keys(snap.normalization.service_tier_synonyms)) : {
          snapshot_date   = snap.effective_date
          rule_type       = "service_tier_synonym"
          raw_value       = raw_tier
          canonical_value = snap.normalization.service_tier_synonyms[raw_tier]
          rule_order      = idx + 1
        }
      ],
    )
  ])

  pricing_all_unpriceable = flatten([
    for snap in local.pricing_snapshots_list : [
      for m in snap.unpriceable_models : {
        snapshot_date = snap.effective_date
        model_key     = m
      }
    ]
  ])

  pricing_seed_sql = var.enable_warehouse ? templatefile("${path.module}/sql/seed_pricing_snapshot.sql.tftpl", {
    project_id        = var.project_id
    dataset_id        = google_bigquery_dataset.warehouse[0].dataset_id
    snapshots         = local.pricing_snapshots_list
    all_prices        = local.pricing_all_prices
    all_aliases       = local.pricing_all_aliases
    all_normalization = local.pricing_all_normalization
    all_unpriceable   = local.pricing_all_unpriceable
  }) : null

  warehouse_pricing_view_sql = var.enable_warehouse ? {
    model_price_overrides_effective = templatefile("${path.module}/sql/model_price_overrides_effective.sql.tftpl", local.warehouse_view_template_vars)
    model_price_overrides_issues    = templatefile("${path.module}/sql/model_price_overrides_issues.sql.tftpl", local.warehouse_view_template_vars)
    usage_priced                    = templatefile("${path.module}/sql/usage_priced.sql.tftpl", local.warehouse_view_template_vars)
    usage_priced_by_run             = templatefile("${path.module}/sql/usage_priced_by_run.sql.tftpl", local.warehouse_view_template_vars)
    usage_priced_by_task            = templatefile("${path.module}/sql/usage_priced_by_task.sql.tftpl", local.warehouse_view_template_vars)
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

# --- Single combined idempotent seed job across all snapshots (R2) ---

resource "google_bigquery_job" "warehouse_pricing_seed" {
  count = var.enable_warehouse ? 1 : 0

  project  = var.project_id
  location = local.warehouse_location
  job_id   = "scion_seed_price_${local.hub_hash_suffix}_${substr(sha256("${local.pricing_seed_sql}\n${local.warehouse_location}\n${jsonencode(var.labels)}\n${var.pricing_seed_nonce}"), 0, 12)}"
  labels   = var.labels

  query {
    query              = local.pricing_seed_sql
    use_legacy_sql     = false
    priority           = "INTERACTIVE"
    create_disposition = ""
    write_disposition  = ""
  }

  lifecycle {
    precondition {
      condition     = length(local.pricing_snapshot_files) > 0
      error_message = "At least one pricing snapshot JSON file must exist in pricing_snapshots_dir."
    }
    precondition {
      condition     = length(local.pricing_seed_sql) < 1000000
      error_message = "Rendered pricing seed SQL approaches BigQuery's 1 MB query limit; split or load via GCS external staging."
    }
    replace_triggered_by = [
      google_bigquery_table.pricing_snapshots[0],
      google_bigquery_table.model_prices[0],
      google_bigquery_table.model_aliases[0],
      google_bigquery_table.pricing_normalization[0],
      google_bigquery_table.unpriceable_models[0],
    ]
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

# --- Override validating & diagnostic views (R3) ---

resource "google_bigquery_table" "view_model_price_overrides_effective" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "model_price_overrides_effective"
  description         = "Single validating view over model_price_overrides enforcing Go pkg/pricing invariants and flagging overlapping/duplicate windows as is_ambiguous."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_pricing_view_sql["model_price_overrides_effective"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.model_price_overrides,
    google_bigquery_table.unpriceable_models,
  ]
}

resource "google_bigquery_table" "view_model_price_overrides_issues" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "model_price_overrides_issues"
  description         = "Diagnostic view listing every invalid or overlapping/ambiguous row in model_price_overrides with its rejection reason."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_pricing_view_sql["model_price_overrides_issues"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.model_price_overrides,
    google_bigquery_table.unpriceable_models,
    google_bigquery_table.view_model_price_overrides_effective,
  ]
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
    google_bigquery_table.view_model_price_overrides_effective,
  ]
}

resource "google_bigquery_table" "view_usage_priced_by_run" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_priced_by_run"
  description         = "Per-run priced usage joining usage_best to usage_priced (never sums tracks) with saturating INT64 sums and all-or-nothing cost honesty."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_pricing_view_sql["usage_priced_by_run"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_usage_priced,
    google_bigquery_table.view_usage_best,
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
