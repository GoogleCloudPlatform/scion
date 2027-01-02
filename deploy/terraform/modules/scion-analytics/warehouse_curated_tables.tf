# Curated BigQuery tables and release-swap / watermark state tables for the
# per-hub analytics warehouse (contract C7, P8.2b).
#
# All tables live in `google_bigquery_dataset.warehouse[0]` behind
# `var.enable_warehouse` and are populated exclusively by the curation
# scheduled query (`warehouse_curated_schedule.tf`).

locals {
  warehouse_curated_tables = {
    curated_usage_records = {
      schema_file     = "${path.module}/schemas/curated_usage_records.json"
      description     = "Curated Track 2 usage_records with parsed microsecond TIMESTAMPs, atomically swapped per run release."
      partition_field = "event_ts"
      clustering      = ["project_id", "harness_config", "model", "billing_user_id"]
    }
    run_release_active = {
      schema_file     = "${path.module}/schemas/run_release_active.json"
      description     = "Currently active Track 2 (parser_version, inventory_seq) release per (hub_id, run_id)."
      partition_field = null
      clustering      = ["hub_id", "run_id"]
    }
    run_release_quarantine = {
      schema_file     = "${path.module}/schemas/run_release_quarantine.json"
      description     = "Quarantined Track 2 candidate releases that failed dedupe_key uniqueness or timestamp parsing."
      partition_field = "detected_at"
      clustering      = ["hub_id", "run_id", "reason"]
    }
    curated_usage_events = {
      schema_file     = "${path.module}/schemas/curated_usage_events.json"
      description     = "Curated Track 1 usage_events deduplicated on (hub_id, event_id) with parsed TIMESTAMPs."
      partition_field = "event_ts"
      clustering      = ["project_id", "harness", "model", "billing_user_id"]
    }
    curated_lifecycle_events = {
      schema_file     = "${path.module}/schemas/curated_lifecycle_events.json"
      description     = "Curated agent.lifecycle events deduplicated on (hub_id, event_id) with parsed TIMESTAMPs."
      partition_field = "event_ts"
      clustering      = ["project_id", "agent_id", "transition"]
    }
    curation_watermarks = {
      schema_file     = "${path.module}/schemas/curation_watermarks.json"
      description     = "Incremental _PARTITIONTIME watermarks per raw stream for the curation scheduled query."
      partition_field = null
      clustering      = ["hub_id", "stream_name"]
    }
    curation_event_quarantine = {
      schema_file     = "${path.module}/schemas/curation_event_quarantine.json"
      description     = "Quarantined usage_events, lifecycle_events, message_events, and delivery_events rows whose timestamps could not be parsed."
      partition_field = "detected_at"
      clustering      = ["hub_id", "stream_name", "reason"]
    }
    curated_message_events = {
      schema_file     = "${path.module}/schemas/curated_message_events.json"
      description     = "Curated persisted message metadata deduplicated on (hub_id, message_id) with parsed TIMESTAMPs."
      partition_field = "event_ts"
      clustering      = ["project_id", "conversation_id", "msg_type", "sender_kind"]
    }
    curated_delivery_events = {
      schema_file     = "${path.module}/schemas/curated_delivery_events.json"
      description     = "Curated conduit delivery attempt events deduplicated on (hub_id, event_id) with parsed TIMESTAMPs."
      partition_field = "event_ts"
      clustering      = ["project_id", "agent_id", "delivery_id", "outcome"]
    }
    curated_delivery_messages = {
      schema_file     = "${path.module}/schemas/curated_delivery_messages.json"
      description     = "Curated message-to-delivery mapping exploded from message_links, keyed by (hub_id, event_id, message_id)."
      partition_field = "event_ts"
      clustering      = ["project_id", "message_id", "delivery_id", "agent_id"]
    }
  }
}

resource "google_bigquery_table" "curated" {
  for_each = var.enable_warehouse ? local.warehouse_curated_tables : {}

  project             = var.project_id
  dataset_id          = google_bigquery_dataset.warehouse[0].dataset_id
  table_id            = each.key
  description         = each.value.description
  deletion_protection = var.deletion_protection
  labels              = var.labels
  schema              = file(each.value.schema_file)
  clustering          = each.value.clustering

  dynamic "time_partitioning" {
    for_each = each.value.partition_field != null ? [each.value.partition_field] : []
    content {
      type          = "DAY"
      field         = time_partitioning.value
      expiration_ms = var.warehouse_curated_partition_expiration_ms
    }
  }
}
