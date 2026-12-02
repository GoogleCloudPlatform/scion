# BigQuery pricing catalog literal views, operator override table, validating/
# diagnostic views, and cost views (contract C6, C7 P8.3b; design §5.6 item 4;
# pkg/pricing/README.md).
#
# All resources live in `google_bigquery_dataset.warehouse[0]` behind
# `var.enable_warehouse`.
#
# Structural seed mechanism (no BigQuery jobs):
#   Immutable snapshots under `pkg/pricing/snapshots/*.json` are provisioned as
#   Terraform-managed per-snapshot literal BigQuery views
#   (`pricing_snapshot_<yyyymmdd>_{prices,aliases,normalization,unpriceable}`)
#   plus thin `UNION ALL` views (`model_prices`, `model_aliases`,
#   `pricing_normalization`, `unpriceable_models`) and the `pricing_snapshots`
#   metadata literal view.
#   - Zero `google_bigquery_job` resources: no job_id reuse/409 collisions, no
#     DML transactions, no concurrent update aborts, and pure declarative
#     Terraform idempotency.
#   - Adding snapshot N+1 creates only snapshot N+1's 4 per-snapshot views and
#     updates the thin UNION ALL views without touching prior snapshots' views.
#   - Linear plan/render cost and 0 bytes scanned in BigQuery for literal views.
#   - Preconditions enforce BigQuery's 256K-character view query length limit
#     (https://cloud.google.com/bigquery/quotas#view_limits).
#
# Exact decimals:
#   All per-1M token rates and computed USD costs use BigQuery `BIGNUMERIC`
#   (38 fractional digits) rather than `NUMERIC` (9 fractional digits) so
#   sub-nanodollar per-token products and reported-cost proportional scaling
#   match the Go `pkg/pricing` exact `*big.Rat` oracle without float or
#   9-decimal truncation loss.
#
# Operator overrides (R3):
#   `model_price_overrides` is a native BigQuery table with NO job writing to
#   it (`deletion_protection = var.deletion_protection`), so subsequent applies
#   never clobber operator-managed rows. `usage_priced` reads overrides
#   exclusively through the single validating view
#   `model_price_overrides_effective` (failing closed on invalid or ambiguous
#   overrides); all rejected/ambiguous rows are surfaced in
#   `model_price_overrides_issues`.

locals {
  pricing_snapshots_dir = coalesce(
    var.pricing_snapshots_dir,
    "${path.module}/../../../../pkg/pricing/snapshots",
  )

  pricing_snapshot_files = var.enable_warehouse ? sort(tolist(fileset(local.pricing_snapshots_dir, "*.json"))) : []

  pricing_snapshots_by_date = {
    for fname in local.pricing_snapshot_files :
    trimsuffix(fname, ".json") => jsondecode(file("${local.pricing_snapshots_dir}/${fname}"))
  }

  pricing_snapshot_dates = sort(keys(local.pricing_snapshots_by_date))

  pricing_snapshots_view_sql = var.enable_warehouse ? templatefile("${path.module}/sql/pricing_snapshots.sql.tftpl", {
    snapshots = [for d in local.pricing_snapshot_dates : local.pricing_snapshots_by_date[d]]
  }) : null

  pricing_snapshot_prices_sql = {
    for d, snap in local.pricing_snapshots_by_date :
    d => templatefile("${path.module}/sql/pricing_snapshot_prices.sql.tftpl", {
      snapshot_date = snap.effective_date
      prices        = snap.prices
    })
  }

  pricing_snapshot_aliases_sql = {
    for d, snap in local.pricing_snapshots_by_date :
    d => templatefile("${path.module}/sql/pricing_snapshot_aliases.sql.tftpl", {
      snapshot_date = snap.effective_date
      model_aliases = [
        for alias in sort(keys(snap.model_aliases)) : {
          alias     = alias
          model_key = snap.model_aliases[alias]
        }
      ]
    })
  }

  pricing_snapshot_normalization_sql = {
    for d, snap in local.pricing_snapshots_by_date :
    d => templatefile("${path.module}/sql/pricing_snapshot_normalization.sql.tftpl", {
      snapshot_date = snap.effective_date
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
    })
  }

  pricing_snapshot_unpriceable_sql = {
    for d, snap in local.pricing_snapshots_by_date :
    d => templatefile("${path.module}/sql/pricing_snapshot_unpriceable.sql.tftpl", {
      snapshot_date      = snap.effective_date
      unpriceable_models = snap.unpriceable_models
    })
  }

  pricing_union_view_sql = var.enable_warehouse ? {
    model_prices = templatefile("${path.module}/sql/pricing_union_all.sql.tftpl", {
      project_id = var.project_id
      dataset_id = google_bigquery_dataset.warehouse[0].dataset_id
      columns = [
        "snapshot_date", "model_key", "provider", "service_tier",
        "context_tier_threshold_tokens", "input_per_1m", "output_per_1m",
        "cache_read_per_1m", "cache_write_5m_per_1m", "cache_write_1h_per_1m",
        "speed_multiplier", "pricing_source", "priority",
      ]
      source_views = [for d in local.pricing_snapshot_dates : "pricing_snapshot_${replace(d, "-", "")}_prices"]
    })
    model_aliases = templatefile("${path.module}/sql/pricing_union_all.sql.tftpl", {
      project_id   = var.project_id
      dataset_id   = google_bigquery_dataset.warehouse[0].dataset_id
      columns      = ["snapshot_date", "alias", "model_key"]
      source_views = [for d in local.pricing_snapshot_dates : "pricing_snapshot_${replace(d, "-", "")}_aliases"]
    })
    pricing_normalization = templatefile("${path.module}/sql/pricing_union_all.sql.tftpl", {
      project_id   = var.project_id
      dataset_id   = google_bigquery_dataset.warehouse[0].dataset_id
      columns      = ["snapshot_date", "rule_type", "raw_value", "canonical_value", "rule_order"]
      source_views = [for d in local.pricing_snapshot_dates : "pricing_snapshot_${replace(d, "-", "")}_normalization"]
    })
    unpriceable_models = templatefile("${path.module}/sql/pricing_union_all.sql.tftpl", {
      project_id   = var.project_id
      dataset_id   = google_bigquery_dataset.warehouse[0].dataset_id
      columns      = ["snapshot_date", "model_key"]
      source_views = [for d in local.pricing_snapshot_dates : "pricing_snapshot_${replace(d, "-", "")}_unpriceable"]
    })
  } : {}

  warehouse_pricing_view_sql = var.enable_warehouse ? {
    model_price_overrides_effective = templatefile("${path.module}/sql/model_price_overrides_effective.sql.tftpl", local.warehouse_view_template_vars)
    model_price_overrides_issues    = templatefile("${path.module}/sql/model_price_overrides_issues.sql.tftpl", local.warehouse_view_template_vars)
    usage_priced                    = templatefile("${path.module}/sql/usage_priced.sql.tftpl", local.warehouse_view_template_vars)
    usage_priced_by_run             = templatefile("${path.module}/sql/usage_priced_by_run.sql.tftpl", local.warehouse_view_template_vars)
    usage_priced_by_task            = templatefile("${path.module}/sql/usage_priced_by_task.sql.tftpl", local.warehouse_view_template_vars)
  } : {}
}

# --- Immutable per-snapshot literal views (0 bytes scanned, no BigQuery jobs) ---

resource "google_bigquery_table" "view_pricing_snapshots" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "pricing_snapshots"
  description         = "Immutable pricing snapshot metadata and upstream license attribution literal view derived from pkg/pricing/snapshots/*.json (scans 0 bytes)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.pricing_snapshots_view_sql
    use_legacy_sql = false
  }

  lifecycle {
    precondition {
      condition     = length(local.pricing_snapshot_files) > 0
      error_message = "At least one pricing snapshot JSON file must exist in pricing_snapshots_dir."
    }
    precondition {
      condition     = length(local.pricing_snapshots_view_sql) < 256000
      error_message = "pricing_snapshots view SQL exceeds BigQuery's 256K-character view query limit (https://cloud.google.com/bigquery/quotas#view_limits)."
    }
  }
}

resource "google_bigquery_table" "view_pricing_snapshot_prices" {
  for_each = local.pricing_snapshot_prices_sql

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "pricing_snapshot_${replace(each.key, "-", "")}_prices"
  description         = "Immutable literal view of exact BIGNUMERIC USD-per-1M-token catalog rates for snapshot ${each.key} (scans 0 bytes)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = each.value
    use_legacy_sql = false
  }

  lifecycle {
    precondition {
      condition     = length(each.value) < 256000
      error_message = "Per-snapshot prices view SQL for ${each.key} exceeds BigQuery's 256K-character view query limit (https://cloud.google.com/bigquery/quotas#view_limits); split the snapshot in the generator."
    }
  }
}

resource "google_bigquery_table" "view_pricing_snapshot_aliases" {
  for_each = local.pricing_snapshot_aliases_sql

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "pricing_snapshot_${replace(each.key, "-", "")}_aliases"
  description         = "Immutable literal view of model aliases for snapshot ${each.key} (scans 0 bytes)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = each.value
    use_legacy_sql = false
  }

  lifecycle {
    precondition {
      condition     = length(each.value) < 256000
      error_message = "Per-snapshot aliases view SQL for ${each.key} exceeds BigQuery's 256K-character view query limit (https://cloud.google.com/bigquery/quotas#view_limits)."
    }
  }
}

resource "google_bigquery_table" "view_pricing_snapshot_normalization" {
  for_each = local.pricing_snapshot_normalization_sql

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "pricing_snapshot_${replace(each.key, "-", "")}_normalization"
  description         = "Immutable literal view of data-driven normalization rules for snapshot ${each.key} (scans 0 bytes)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = each.value
    use_legacy_sql = false
  }

  lifecycle {
    precondition {
      condition     = length(each.value) < 256000
      error_message = "Per-snapshot normalization view SQL for ${each.key} exceeds BigQuery's 256K-character view query limit (https://cloud.google.com/bigquery/quotas#view_limits)."
    }
  }
}

resource "google_bigquery_table" "view_pricing_snapshot_unpriceable" {
  for_each = local.pricing_snapshot_unpriceable_sql

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "pricing_snapshot_${replace(each.key, "-", "")}_unpriceable"
  description         = "Immutable literal view of unpriceable models for snapshot ${each.key} (scans 0 bytes)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = each.value
    use_legacy_sql = false
  }

  lifecycle {
    precondition {
      condition     = length(each.value) < 256000
      error_message = "Per-snapshot unpriceable view SQL for ${each.key} exceeds BigQuery's 256K-character view query limit (https://cloud.google.com/bigquery/quotas#view_limits)."
    }
  }
}

# --- Thin UNION ALL catalog views over per-snapshot literal views ---

resource "google_bigquery_table" "view_model_prices" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "model_prices"
  description         = "UNION ALL view of exact BIGNUMERIC USD-per-1M-token catalog rates across all checked-in pricing snapshots (scans 0 bytes)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.pricing_union_view_sql["model_prices"]
    use_legacy_sql = false
  }

  depends_on = [google_bigquery_table.view_pricing_snapshot_prices]
}

resource "google_bigquery_table" "view_model_aliases" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "model_aliases"
  description         = "UNION ALL view of effective-dated model aliases across all checked-in pricing snapshots (scans 0 bytes)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.pricing_union_view_sql["model_aliases"]
    use_legacy_sql = false
  }

  depends_on = [google_bigquery_table.view_pricing_snapshot_aliases]
}

resource "google_bigquery_table" "view_pricing_normalization" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "pricing_normalization"
  description         = "UNION ALL view of data-driven prefix, suffix, and service-tier synonym rules across all checked-in pricing snapshots (scans 0 bytes)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.pricing_union_view_sql["pricing_normalization"]
    use_legacy_sql = false
  }

  depends_on = [google_bigquery_table.view_pricing_snapshot_normalization]
}

resource "google_bigquery_table" "view_unpriceable_models" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "unpriceable_models"
  description         = "UNION ALL view of bare family names and size aliases marked unpriceable across all checked-in pricing snapshots (scans 0 bytes)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.pricing_union_view_sql["unpriceable_models"]
    use_legacy_sql = false
  }

  depends_on = [google_bigquery_table.view_pricing_snapshot_unpriceable]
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

# --- Override validating & diagnostic views (R3: fail closed) ---

resource "google_bigquery_table" "view_model_price_overrides_effective" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "model_price_overrides_effective"
  description         = "Single validating view over model_price_overrides enforcing Go pkg/pricing invariants, flagging invalid rows (is_invalid) and overlapping/duplicate windows (is_ambiguous) so usage_priced fails closed."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_pricing_view_sql["model_price_overrides_effective"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.model_price_overrides,
    google_bigquery_table.view_unpriceable_models,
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

  lifecycle {
    # Guard against BigQuery's 12 MB (12,582,912 bytes) resolved GoogleSQL query
    # length limit (https://cloud.google.com/bigquery/quotas#query_jobs). Each
    # catalog view is read once in usage_priced (unpriceable_models twice via
    # model_price_overrides_effective), so total resolved size grows linearly
    # with snapshot count (~60 KB/snapshot; budget 9.5 MB leaves >24% margin).
    precondition {
      condition = (
        length(local.warehouse_pricing_view_sql["usage_priced"]) +
        length(local.warehouse_pricing_view_sql["model_price_overrides_effective"]) +
        length(local.pricing_snapshots_view_sql) +
        sum([for v in values(local.pricing_snapshot_prices_sql) : length(v)]) +
        sum([for v in values(local.pricing_snapshot_aliases_sql) : length(v)]) +
        sum([for v in values(local.pricing_snapshot_normalization_sql) : length(v)]) +
        2 * sum([for v in values(local.pricing_snapshot_unpriceable_sql) : length(v)])
      ) < 9500000
      error_message = "Resolved usage_priced SQL length approaches BigQuery's 12 MB resolved-query limit (https://cloud.google.com/bigquery/quotas#query_jobs); prune/compact historical snapshots or migrate catalog storage."
    }
  }

  depends_on = [
    google_bigquery_table.view_usage_rows,
    google_bigquery_table.view_pricing_snapshots,
    google_bigquery_table.view_model_prices,
    google_bigquery_table.view_model_aliases,
    google_bigquery_table.view_pricing_normalization,
    google_bigquery_table.view_unpriceable_models,
    google_bigquery_table.view_model_price_overrides_effective,
  ]
}

resource "google_bigquery_table" "view_usage_priced_by_run" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_priced_by_run"
  description         = "Per-run priced usage joining usage_best (on raw_run_id, grouping by canonical run_id) to usage_priced with saturating INT64 sums and all-or-nothing cost honesty."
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
  description         = "Anti-fan-out task-level priced usage rollup joining usage_priced_by_run to usage_by_run (single canonical namespaced task_key) with all-or-nothing cost honesty."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_pricing_view_sql["usage_priced_by_task"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_usage_priced_by_run,
    google_bigquery_table.view_usage_by_run,
  ]
}
