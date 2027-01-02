# Per-hub BigQuery dataset and raw ingestion-time partitioned tables (C1, C5).
#
# Curated tables, release swap queries, views, precedence, and pricing belong
# to later phases; this file provisions only the raw landing layer populated by
# BigQuery Data Transfer Service from gs://<bucket>/<hub_id>/analytics/v1/.

locals {
  sanitized_hub_dataset_slug = trim(replace(lower(var.hub_id), "/[^a-z0-9_]/", "_"), "_")

  warehouse_dataset_id = coalesce(
    var.warehouse_dataset_id,
    "scion_analytics_${trim(substr(local.sanitized_hub_dataset_slug, 0, 40), "_")}_${local.hub_hash_suffix}",
  )

  warehouse_location = coalesce(var.warehouse_location, var.region)

  # Map of raw landing tables to their GCS prefix, per-level wildcard object
  # glob (DTS `*` does not expand across `/`), and checked-in BigQuery JSON
  # schema file.
  warehouse_raw_tables = {
    raw_usage_records = {
      prefix      = "usage_records"
      file_glob   = "dt=*/project=*/*.jsonl.gz"
      schema_file = "${path.module}/schemas/raw_usage_records.json"
      description = "Raw Tier A converter usage_records (UsageRecord + Hub manifest stamped fields)."
      clustering  = tolist(["run_id", "chunk_id"])
    }
    raw_run_inventories = {
      prefix      = "run_inventories"
      file_glob   = "dt=*/project=*/*.inventory.json"
      schema_file = "${path.module}/schemas/raw_run_inventories.json"
      description = "Raw Tier A converter run_inventories (cumulative per-release chunk manifests)."
      clustering  = tolist(["run_id"])
    }
    raw_usage_events = {
      prefix      = "usage_events"
      file_glob   = "dt=*/*.jsonl.gz"
      schema_file = "${path.module}/schemas/raw_usage_events.json"
      description = "Raw Hub-exported usage_events (Track 1 UsageExportRecordV1)."
      clustering  = tolist([])
    }
    raw_lifecycle_events = {
      prefix      = "lifecycle_events"
      file_glob   = "dt=*/*.jsonl.gz"
      schema_file = "${path.module}/schemas/raw_lifecycle_events.json"
      description = "Raw Hub-exported agent.lifecycle events (telemetrycontract.LifecycleEvent)."
      clustering  = tolist([])
    }
    raw_message_events = {
      prefix      = "message_events"
      file_glob   = "dt=*/*.jsonl.gz"
      schema_file = "${path.module}/schemas/raw_message_events.json"
      description = "Raw Hub-exported persisted message metadata (telemetrycontract.MessageExportRecordV1)."
      clustering  = tolist(["project_id", "conversation_id"])
    }
    raw_delivery_events = {
      prefix      = "delivery_events"
      file_glob   = "dt=*/*.jsonl.gz"
      schema_file = "${path.module}/schemas/raw_delivery_events.json"
      description = "Raw Hub-exported conduit delivery attempt events (telemetrycontract.DeliveryExportRecordV1)."
      clustering  = tolist(["project_id", "agent_id", "delivery_id"])
    }
  }
}

resource "google_bigquery_dataset" "warehouse" {
  count = var.enable_warehouse ? 1 : 0

  project                     = var.project_id
  dataset_id                  = local.warehouse_dataset_id
  friendly_name               = "Scion Analytics (${var.hub_id})"
  description                 = "Per-hub BigQuery analytics warehouse for Scion hub ${var.hub_id}."
  location                    = local.warehouse_location
  delete_contents_on_destroy  = !var.deletion_protection
  default_table_expiration_ms = var.warehouse_default_table_expiration_ms
  labels                      = var.labels
}

resource "google_bigquery_table" "raw" {
  for_each = var.enable_warehouse ? local.warehouse_raw_tables : {}

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = each.key
  description         = each.value.description
  deletion_protection = var.deletion_protection
  labels              = var.labels
  schema              = file(each.value.schema_file)
  clustering          = length(each.value.clustering) > 0 ? each.value.clustering : null

  # Ingestion-time DAY partitioning (no field attribute -> exposes _PARTITIONTIME).
  time_partitioning {
    type          = "DAY"
    expiration_ms = var.warehouse_raw_partition_expiration_ms
  }
}
