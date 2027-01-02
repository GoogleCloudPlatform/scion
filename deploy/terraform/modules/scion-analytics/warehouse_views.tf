# BigQuery analytics views and usage_source_precedence table/seed over the
# curated layer (contract C4, C6, C7, P8.2c; design §5.6 items 3-4).
#
# All resources live in `google_bigquery_dataset.warehouse[0]` behind
# `var.enable_warehouse`. Every SQL query is loaded from a checked-in
# `.sql.tftpl` file rendered via `templatefile()`.
#
# Views vs. tables:
#   - `usage_source_precedence` is a native data table seeded idempotently by
#     a BigQuery job (MERGE ... WHEN NOT MATCHED BY TARGET) so operators can
#     update per-harness track precedence directly in BigQuery without code or
#     Terraform changes.
#   - All 10 analytical relations (`usage_source_precedence_effective`,
#     `run_aliases`, `agent_dim_history`, `agent_dim_current`, `agent_runs`,
#     `usage_rows`, `usage_best`, `usage_reconciliation`, `usage_by_run`,
#     `usage_by_task`) are plain BigQuery views (`deletion_protection = false`
#     because views store no data and are purely derived SQL definitions).

locals {
  warehouse_view_template_vars = var.enable_warehouse ? {
    project_id = var.project_id
    dataset_id = google_bigquery_dataset.warehouse[0].dataset_id
  } : null

  warehouse_precedence_seed_sql = var.enable_warehouse ? templatefile(
    "${path.module}/sql/seed_usage_source_precedence.sql.tftpl",
    local.warehouse_view_template_vars,
  ) : null

  warehouse_view_sql = var.enable_warehouse ? {
    usage_source_precedence_effective = templatefile("${path.module}/sql/usage_source_precedence_effective.sql.tftpl", local.warehouse_view_template_vars)
    run_aliases                       = templatefile("${path.module}/sql/run_aliases.sql.tftpl", local.warehouse_view_template_vars)
    agent_dim_history                 = templatefile("${path.module}/sql/agent_dim_history.sql.tftpl", local.warehouse_view_template_vars)
    agent_dim_current                 = templatefile("${path.module}/sql/agent_dim_current.sql.tftpl", local.warehouse_view_template_vars)
    agent_runs                        = templatefile("${path.module}/sql/agent_runs.sql.tftpl", local.warehouse_view_template_vars)
    usage_rows                        = templatefile("${path.module}/sql/usage_rows.sql.tftpl", local.warehouse_view_template_vars)
    usage_best                        = templatefile("${path.module}/sql/usage_best.sql.tftpl", local.warehouse_view_template_vars)
    usage_reconciliation              = templatefile("${path.module}/sql/usage_reconciliation.sql.tftpl", local.warehouse_view_template_vars)
    usage_by_run                      = templatefile("${path.module}/sql/usage_by_run.sql.tftpl", local.warehouse_view_template_vars)
    usage_by_task                     = templatefile("${path.module}/sql/usage_by_task.sql.tftpl", local.warehouse_view_template_vars)
    message_metadata                  = templatefile("${path.module}/sql/message_metadata.sql.tftpl", local.warehouse_view_template_vars)
    message_bookkeeping_events        = templatefile("${path.module}/sql/message_bookkeeping_events.sql.tftpl", local.warehouse_view_template_vars)
    delivery_attempts                 = templatefile("${path.module}/sql/delivery_attempts.sql.tftpl", local.warehouse_view_template_vars)
    delivery_outcomes                 = templatefile("${path.module}/sql/delivery_outcomes.sql.tftpl", local.warehouse_view_template_vars)
    message_delivery_links            = templatefile("${path.module}/sql/message_delivery_links.sql.tftpl", local.warehouse_view_template_vars)
  } : {}
}

# --- Precedence data table & idempotent seed job (C6) ---

resource "google_bigquery_table" "usage_source_precedence" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_source_precedence"
  description         = "Operator-editable per-harness track precedence table ('t1' or 't2') seeded with C6 defaults (including claude = 't1')."
  deletion_protection = var.deletion_protection
  labels              = var.labels
  schema              = file("${path.module}/schemas/usage_source_precedence.json")
}

resource "google_bigquery_job" "warehouse_precedence_seed" {
  count = var.enable_warehouse ? 1 : 0

  project  = var.project_id
  location = local.warehouse_location
  # Key job_id on every replacement-forcing input (seed SQL, table creation_time,
  # location, and var.labels) so table replacement, destroy + re-apply, or label
  # changes always mint a fresh job_id and re-run the idempotent MERGE cleanly.
  job_id = "scion_seed_prec_${local.hub_hash_suffix}_${substr(sha256("${local.warehouse_precedence_seed_sql}:${google_bigquery_table.usage_source_precedence[0].creation_time}:${local.warehouse_location}:${jsonencode(var.labels)}"), 0, 12)}"
  labels = var.labels

  query {
    query              = local.warehouse_precedence_seed_sql
    use_legacy_sql     = false
    priority           = "INTERACTIVE"
    create_disposition = ""
    write_disposition  = ""
  }

  lifecycle {
    # Trigger replacement ONLY when usage_source_precedence is replaced (new
    # creation_time), never on an in-place table update (such as toggling
    # deletion_protection or description), which would otherwise recreate the
    # job with an unchanged job_id and fail with HTTP 409 in BigQuery.
    replace_triggered_by = [
      google_bigquery_table.usage_source_precedence[0].creation_time,
    ]
  }

  depends_on = [
    google_bigquery_table.usage_source_precedence,
  ]
}

# --- Layer 1 views (directly over curated tables / precedence table) ---

resource "google_bigquery_table" "view_usage_source_precedence_effective" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_source_precedence_effective"
  description         = "Normalized, deduplicated (latest updated_at wins) single-choke-point track precedence view over usage_source_precedence."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["usage_source_precedence_effective"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.usage_source_precedence,
  ]
}

resource "google_bigquery_table" "view_run_aliases" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "run_aliases"
  description         = "Transitive run-adoption alias resolution (raw_run_id -> canonical_run_id) derived from curated_lifecycle_events."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["run_aliases"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.curated,
  ]
}

resource "google_bigquery_table" "view_agent_dim_history" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "agent_dim_history"
  description         = "SCD2 history of agent attributes and labels derived from curated_lifecycle_events snapshot transitions."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["agent_dim_history"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.curated,
  ]
}

resource "google_bigquery_table" "view_agent_runs" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "agent_runs"
  description         = "Per-(hub_id, agent_id, run_id) lifecycle timings including started_at, stopped_at, duration_sec, and task_completed_at (C4)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["agent_runs"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.curated,
    google_bigquery_table.view_run_aliases,
  ]
}

resource "google_bigquery_table" "view_usage_rows" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_rows"
  description         = "UNION ALL of Track 1 (curated_usage_events) and Track 2 (curated_usage_records) matching the exact C7 schema."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["usage_rows"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.curated,
  ]
}

# --- Layer 2 views (over Layer 1 views + usage_source_precedence) ---

resource "google_bigquery_table" "view_agent_dim_current" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "agent_dim_current"
  description         = "Latest agent attribute and label snapshot per (hub_id, agent_id) from agent_dim_history."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["agent_dim_current"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_agent_dim_history,
  ]
}

resource "google_bigquery_table" "view_usage_best" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_best"
  description         = "Per-(hub_id, run_id) authoritative usage picking the preferred track from usage_source_precedence with single-track fallback (never sums tracks)."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["usage_best"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_usage_rows,
    google_bigquery_table.view_usage_source_precedence_effective,
    google_bigquery_table.view_run_aliases,
    google_bigquery_table.view_agent_runs,
  ]
}

resource "google_bigquery_table" "view_usage_reconciliation" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_reconciliation"
  description         = "Per-(hub_id, run_id, model) Track 1 vs Track 2 summable token totals and signed % delta for drift detection."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["usage_reconciliation"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_usage_rows,
    google_bigquery_table.view_usage_source_precedence_effective,
    google_bigquery_table.view_run_aliases,
    google_bigquery_table.view_agent_runs,
  ]
}

# --- Layer 3 view (anti-fan-out per-run rollup) ---

resource "google_bigquery_table" "view_usage_by_run" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_by_run"
  description         = "Anti-fan-out per-(hub_id, agent_id, run_id) usage rollup joining pre-aggregated usage_best to agent_dim_current (run's own final labels) and agent_runs."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["usage_by_run"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_usage_best,
    google_bigquery_table.view_agent_dim_current,
    google_bigquery_table.view_agent_runs,
  ]
}

# --- Layer 4 view (anti-fan-out task rollup over usage_by_run) ---

resource "google_bigquery_table" "view_usage_by_task" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "usage_by_task"
  description         = "Anti-fan-out task-level usage rollup over usage_by_run with namespaced task_key and concurrent wall-clock vs summed runtime."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["usage_by_task"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.view_usage_by_run,
  ]
}

# --- Priority 1 Message & Delivery analytical views ---

resource "google_bigquery_table" "view_message_metadata" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "message_metadata"
  description         = "Non-bookkeeping persisted message metadata (is_bookkeeping = FALSE) over curated_message_events with unmasked event_ts."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["message_metadata"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.curated,
  ]
}

resource "google_bigquery_table" "view_message_bookkeeping_events" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "message_bookkeeping_events"
  description         = "Bookkeeping message rows (is_bookkeeping = TRUE) over curated_message_events with unmasked event_ts."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["message_bookkeeping_events"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.curated,
  ]
}

resource "google_bigquery_table" "view_delivery_attempts" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "delivery_attempts"
  description         = "Per-attempt conduit delivery events (1 row per hub_id, event_id) over curated_delivery_events joined with run_aliases."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["delivery_attempts"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.curated,
    google_bigquery_table.view_run_aliases,
  ]
}

resource "google_bigquery_table" "view_delivery_outcomes" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "delivery_outcomes"
  description         = "Canonical conduit delivery outcomes (strictly 1 row per hub_id, delivery_id) with deterministic precedence, replay_only, has_outcome_conflict, original_latency_ms, run_aliases, and half-open agent_dim_history."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["delivery_outcomes"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.curated,
    google_bigquery_table.view_run_aliases,
    google_bigquery_table.view_agent_dim_history,
  ]
}

resource "google_bigquery_table" "view_message_delivery_links" {
  count = var.enable_warehouse ? 1 : 0

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = "message_delivery_links"
  description         = "Canonical message-to-delivery mapping joining curated_delivery_messages to the winning (hub_id, event_id) of delivery_outcomes and curated_message_events."
  deletion_protection = false
  labels              = var.labels

  view {
    query          = local.warehouse_view_sql["message_delivery_links"]
    use_legacy_sql = false
  }

  depends_on = [
    google_bigquery_table.curated,
    google_bigquery_table.view_delivery_outcomes,
  ]
}
