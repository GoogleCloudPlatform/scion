# `scion-analytics` Terraform Module

Provisions GCP data-engineering resources for Scion analytics. Resources are
separated by responsibility so future phases (BigQuery datasets, Data Transfer
Service) can be added alongside without restructuring existing state:

- `converter_iam.tf` — Dedicated service account and prefix-conditioned GCS IAM
  for the trajectory converter job.
- `converter_job.tf` — Cloud Run v2 Job running `sciontool trajectory convert`.
- `converter_scheduler.tf` — Optional Cloud Scheduler trigger and dedicated
  `roles/run.invoker` service account.
- `warehouse_dataset.tf` — Opt-in (`enable_warehouse = true`) per-hub BigQuery
  dataset and ingestion-time DAY partitioned raw tables backed by checked-in
  JSON schemas under `schemas/`.
- `warehouse_iam.tf` — Dedicated BigQuery Data Transfer Service (DTS) service
  account, DTS service agent token-creator binding, prefix-conditioned GCS
  `roles/storage.objectViewer` (`<hub_id>/analytics/v1/` only), dataset-scoped
  `roles/bigquery.dataEditor`, and project `roles/bigquery.jobUser`.
- `warehouse_transfers.tf` — Hourly `google_bigquery_data_transfer_config`
  Cloud Storage transfers for each Tier A prefix.
- `warehouse_curated_tables.tf` — Curated tables (`curated_usage_records`,
  `curated_usage_events`, `curated_lifecycle_events`, `curated_message_events`,
  `curated_delivery_events`, `curated_delivery_messages`) and curation state
  tables (`run_release_active`, `run_release_quarantine`, `curation_watermarks`,
  `curation_event_quarantine`) backed by checked-in JSON schemas under `schemas/`.
- `warehouse_curated_iam.tf` — Dedicated curation service account with
  table-level `roles/bigquery.dataViewer` on `raw_*`, table-level
  `roles/bigquery.dataEditor` on curated/state tables, project
  `roles/bigquery.jobUser`, and DTS service agent
  `roles/iam.serviceAccountTokenCreator` (zero GCS access, no dataset-wide
  editor role).
- `warehouse_curated_schedule.tf` — Scheduled multi-statement GoogleSQL curation
  query rendering `sql/curate.sql.tftpl` via `templatefile()`.
- `warehouse_views.tf` — Operator-editable `usage_source_precedence` data table
  + idempotent seed job (`sql/seed_usage_source_precedence.sql.tftpl`) and the 15
  analytical views over the curated layer (`usage_source_precedence_effective`,
  `run_aliases`, `agent_dim_history`, `agent_dim_current`, `agent_runs`,
  `usage_rows`, `usage_best`, `usage_reconciliation`, `usage_by_run`,
  `usage_by_task`, `message_metadata`, `message_bookkeeping_events`,
  `delivery_attempts`, `delivery_outcomes`, `message_delivery_links`) rendered
  via `templatefile()`.
- `warehouse_pricing.tf` — Immutable pricing catalog literal views
  (`pricing_snapshots`, per-snapshot `pricing_snapshot_<yyyymmdd>_{prices,aliases,normalization,unpriceable}`,
  and thin `UNION ALL` views `model_prices`, `model_aliases`,
  `pricing_normalization`, `unpriceable_models` — zero BigQuery jobs, 0 bytes
  scanned), operator-owned `model_price_overrides` table (never overwritten by
  Terraform), fail-closed override validating/diagnostic views
  (`model_price_overrides_effective`, `model_price_overrides_issues`), and the
  3 pricing views (`usage_priced`, `usage_priced_by_run`,
  `usage_priced_by_task`).

Because trajectory conversion is decoupled from the Hub (the job reads L0 raw
objects and Hub-authored manifests directly from GCS and never contacts the
Hub), this module is intentionally standalone rather than coupled into
`configurations/hub` or `configurations/hub-gke`.

## IAM Design (Least Privilege)

All grants use additive `*_iam_member` resources (never authoritative
`*_iam_binding` or `*_iam_policy`):

| Role | Scope | Condition |
|---|---|---|
| `roles/storage.objectViewer` | `var.bucket_name` | `objects.get` and prefix-scoped `objects.list` on `<hub_id>/trajectories/v1/raw/`, `<hub_id>/trajectories/v1/atif/`, `<hub_id>/analytics/v1/usage_records/`, and `<hub_id>/analytics/v1/run_inventories/`. |
| `roles/storage.objectCreator` | `var.bucket_name` | `objects.create` ONLY on `<hub_id>/analytics/v1/usage_records/`, `<hub_id>/analytics/v1/run_inventories/`, and `<hub_id>/trajectories/v1/atif/`. Never `trajectories/v1/raw/`. |
| `roles/storage.objectCreator` | `var.bucket_name` | **HNS folders only** (`projects/_/buckets/<bucket>/folders/...`): `storage.folders.create` (no rename/delete) on `<hub_id>/analytics/v1/usage_records/`, `<hub_id>/analytics/v1/run_inventories/`, and `<hub_id>/trajectories/v1/atif/` plus exact-match `<hub_id>/analytics/` and `<hub_id>/analytics/v1/`. Never matches `/objects/`, `/managedFolders/`, or `trajectories/v1/raw/`. Inert no-op on flat-namespace buckets. |
| `roles/run.invoker` | `google_cloud_run_v2_job.trajectory_converter` | Granted only to the dedicated Cloud Scheduler invoker SA when `scheduler_enabled = true`. |

Cloud Run captures container stdout/stderr to Cloud Logging automatically, so no project-wide `roles/logging.logWriter` grant is assigned to the converter service account.

Why `objectViewer` includes the three output prefixes: the converter uses
create-if-absent (`ifGenerationMatch=0`) writes and reads existing objects to
verify SHA-256 hashes on collision, and lists completion/failed/attempt markers
under `trajectories/v1/atif/`. `objectCreator` alone causes every invocation to
abort on marker discovery or idempotent hash verification.

Why a second `objectCreator` binding targets `/folders/` resources: on buckets
with Hierarchical Namespace (HNS) enabled, uploading an object under a
non-existent path triggers implicit folder creation and requires
`storage.folders.create` on `projects/_/buckets/<bucket>/folders/<prefix>/`.
`roles/storage.objectCreator` already includes `storage.folders.create` while
excluding `storage.folders.rename` and `storage.folders.delete` (intentionally
avoiding `roles/storage.objectUser` and `roles/storage.folderAdmin`, which
would permit renaming or deleting folders). Keeping this as a separate additive
binding avoids ForceNew replacement of `converter_object_creator` on live hubs,
preserves create-only immutability, and keeps `trajectories/v1/raw/` read-only.

> **Note on `pricing_snapshots_dir`:** When referencing this module by an
> absolute path or remote Git URL, Terraform copies the module into
> `.terraform/modules/`, breaking the relative default
> `${path.module}/../../../../pkg/pricing/snapshots`. Pass
> `pricing_snapshots_dir` explicitly in those root configurations.

The converter service account has **no** write access to `trajectories/v1/raw/`,
**no** read access to Tier B prefixes outside `raw/` and `atif/`, **no** Hub
credentials, and **no** Secret Manager access.

## Memory Sizing and `/tmp` Spool

In Cloud Run gen2, in-memory `empty_dir` volumes count against the container's
memory limit. This module mounts a `medium = "MEMORY"` volume at `var.work_dir`
(default `/tmp/scion-conv`, `size_limit = "2Gi"`) inside a `4Gi` container:

- Parent process: soft heap ceiling `768MiB` (`GOMEMLIMIT`)
- `--single-run` worker child: soft heap ceiling `var.gomemlimit` (`768MiB`),
  `RLIMIT_AS = 6144 MiB` virtual
- Grandchild converter subprocess: soft heap ceiling `var.gomemlimit`
  (`768MiB`), `RLIMIT_AS = 4096 MiB` virtual
- Per-run spool under `var.work_dir`: capped at `var.work_dir_size_limit`
  (`2Gi`) and removed immediately after each run finishes.

## Process and PID Bounds on Cloud Run

- **Enforced by this module / Cloud Run:** `task_count = 1` and
  `parallelism = 1` restrict each execution to one container instance, and
  `task_timeout` defaults to `3300s` (55 minutes, below the default hourly
  schedule) to avoid overlapping scheduled executions. Cloud Run enforces
  container CPU and memory limits.
- **Enforced by `sciontool internal normalize-exec`:** `RLIMIT_AS`,
  `RLIMIT_CPU`, `RLIMIT_FSIZE`, `RLIMIT_NOFILE=256`, `PR_SET_DUMPABLE=0`,
  `PR_SET_NO_NEW_PRIVS`, scrubbed environment, and process-group `SIGKILL`
  cleanup on exit/timeout.
- **Documented gap (PID bound):** the Cloud Run v2 Job API does not expose a
  configurable `pids.max` or `RLIMIT_NPROC` limit, so per-subprocess PID count
  is not bounded by Cloud Run. Built-in Go converters do not spawn child
  processes; future untrusted third-party exporters require additional
  seccomp/cgroup containment.

## Prerequisites

1. **Uniform bucket-level access:** the GCS bucket (`var.bucket_name`) must
   have `uniform_bucket_level_access = true` enabled, which GCP requires for
   bucket-level IAM Conditions.
2. **APIs:** enable the following APIs in the target GCP project (for example
   via `modules/project-services`):
   - `run.googleapis.com`
   - `cloudscheduler.googleapis.com` (when `scheduler_enabled = true`)
   - `iam.googleapis.com`
   - `bigquery.googleapis.com` and `bigquerydatatransfer.googleapis.com` (when
     `enable_warehouse = true`)

## BigQuery Raw Warehouse (`enable_warehouse = true`)

The BigQuery warehouse layer is opt-in (`enable_warehouse = false` by default)
so existing converter-only deployments see no diff. When enabled, this module
provisions **only the raw landing layer** for one hub (`var.hub_id`):

- **Dataset:** `google_bigquery_dataset.warehouse[0]` (default ID
  `scion_analytics_<slug>_<hash6>`, location `coalesce(var.warehouse_location, var.region)`).
  Respects `var.deletion_protection` via `delete_contents_on_destroy = !var.deletion_protection`.
  > **Warning (`deletion_protection = false` default):** with the default
  > `deletion_protection = false`, flipping `enable_warehouse` from `true` to
  > `false` or running `terraform destroy` drops the dataset, all raw tables,
  > all loaded raw data, and the DTS transfer configs. Re-enabling
  > `enable_warehouse = true` creates brand-new transfer configs that rescan
  > every existing object under each prefix — which duplicates against any
  > retained raw rows if the tables were not dropped and is subject to the
  > 10,000-files-per-run first-enable limit (see **First-enable backlog** in
  > the live prerequisites below). Set `deletion_protection = true` for
  > production warehouses.
- **Raw tables** (`google_bigquery_table.raw`), each ingestion-time `DAY`
  partitioned (`_PARTITIONTIME`) with `deletion_protection = var.deletion_protection`
  and an explicit checked-in JSON schema under `schemas/` (verified against the
  Go wire structs by `go test ./deploy/terraform/tools/bqschemacheck/...`):
  - `raw_usage_records` (`schemas/raw_usage_records.json`)
  - `raw_run_inventories` (`schemas/raw_run_inventories.json`)
  - `raw_usage_events` (`schemas/raw_usage_events.json`)
  - `raw_lifecycle_events` (`schemas/raw_lifecycle_events.json`)
  - `raw_message_events` (`schemas/raw_message_events.json`)
  - `raw_delivery_events` (`schemas/raw_delivery_events.json`)
- **Hourly DTS transfers** (`google_bigquery_data_transfer_config.raw_gcs`), one
  per prefix under `gs://<bucket>/<hub_id>/analytics/v1/` (with one `*` wildcard
  per path level because DTS wildcards do not expand directories):
  - `usage_records/dt=*/project=*/*.jsonl.gz` -> `raw_usage_records`
  - `run_inventories/dt=*/project=*/*.inventory.json` -> `raw_run_inventories`
  - `usage_events/dt=*/*.jsonl.gz` -> `raw_usage_events`
  - `lifecycle_events/dt=*/*.jsonl.gz` -> `raw_lifecycle_events`
  - `message_events/dt=*/*.jsonl.gz` -> `raw_message_events`
  - `delivery_events/dt=*/*.jsonl.gz` -> `raw_delivery_events`
  All configured with `file_format = "JSON"`, `write_disposition = "APPEND"`,
  `ignore_unknown_values = "true"`, `max_bad_records = "0"`, and default schedule
  `"every 1 hours"` (minimum recurring interval for Cloud Storage transfers is
  15 minutes per https://docs.cloud.google.com/bigquery/docs/cloud-storage-transfer).
- **Transfer IAM:** a dedicated service account receives
  `roles/storage.objectViewer` conditioned strictly to `<hub_id>/analytics/v1/`
  (object get + bucket `objectListPrefix`), `roles/bigquery.dataEditor` on the
  hub dataset only, and `roles/bigquery.jobUser` on the project. The project's
  DTS service agent (`service-<project_number>@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com`)
  receives `roles/iam.serviceAccountTokenCreator` on the transfer SA. The
  transfer SA has **no** access to `trajectories/v1/` and **no** unconditioned
  bucket role. No Scion binary or Hub service account receives any BigQuery role.

Curated views, track precedence, and pricing tables are delivered in later
phases and read exclusively from the curated tables below.

### Rollout order for new `usage_events` columns

When a Hub release adds columns to the exported `usage_events` record (for
example `input_derivation`, `identity_ambiguous`, `source_occurrence`,
`source_event_id` and `source_schema_version`), **apply this module's Terraform schema first, then roll out
the Hubs**. The DTS transfer config sets `ignore_unknown_values = "true"`, so a
Hub that exports a field the raw table does not yet have is not rejected: the
unknown field is silently dropped from the load. Rows exported during that
window therefore land without the new fields (and are not backfilled when the
schema is applied later); apply the schema before Hubs export them to avoid
losing the values in BigQuery.

## BigQuery Curated Layer & Atomic Per-Run Release Swap (`enable_warehouse = true`)

When `enable_warehouse = true`, the module also provisions the curated layer and
a single scheduled multi-statement GoogleSQL query (`sql/curate.sql.tftpl`)
running under a dedicated curation service account:

- **Curated & state tables** (`google_bigquery_table.curated`), all inheriting
  `var.deletion_protection` and `var.labels`:
  - `curated_usage_records` — Track 2 usage records with parsed microsecond
    `TIMESTAMP`s (`event_ts`, `capture_ts`), `DAY`-partitioned on `event_ts`,
    clustered by `project_id, harness_config, model, billing_user_id`.
  - `run_release_active` — Currently active `(parser_version, inventory_seq)`
    per `(hub_id, run_id)`, clustered by `hub_id, run_id`.
  - `run_release_quarantine` — Quarantined Track 2 candidate releases with
    `reason` and `detected_at` (`DAY`-partitioned on `detected_at`).
  - `curated_usage_events` — Track 1 usage events deduplicated on
    `(hub_id, event_id)` with parsed `TIMESTAMP`s (`event_ts`, `received_at`),
    `DAY`-partitioned on `event_ts`, clustered by
    `project_id, harness, model, billing_user_id`.
  - `curated_lifecycle_events` — `agent.lifecycle` events deduplicated on
    `(hub_id, event_id)` with parsed `TIMESTAMP`s (`event_ts`, `observed_ts`,
    `run_changed_at`, `adopted_at`), including `activity` and
    `previous_activity` (`NULLABLE STRING` pass-through for
    `activity_changed` transitions), `DAY`-partitioned on `event_ts`, clustered
    by `project_id, agent_id, transition`.
  - `curation_watermarks` — Per-stream `_PARTITIONTIME` high-water marks used
    for incremental scans.
  - `curation_event_quarantine` — `usage_events`, `lifecycle_events`,
    `message_events`, and `delivery_events` rows whose timestamps failed
    parsing (`DAY`-partitioned on `detected_at`).
  - `curated_message_events` — Persisted message metadata deduplicated on
    `(hub_id, message_id)` with parsed `TIMESTAMP` `event_ts`,
    `DAY`-partitioned on `event_ts`, clustered by
    `project_id, conversation_id, msg_type, sender_kind`.
  - `curated_delivery_events` — Conduit delivery attempt events deduplicated on
    `(hub_id, event_id)` with parsed `TIMESTAMP` `event_ts`, `DAY`-partitioned
    on `event_ts`, clustered by `project_id, agent_id, delivery_id, outcome`.
  - `curated_delivery_messages` — Message-to-delivery mapping exploded
    transactionally via `UNNEST(message_links)` from valid staged
    `raw_delivery_events`, keyed by `(hub_id, event_id, message_id)`,
    `DAY`-partitioned on `event_ts`, clustered by
    `project_id, message_id, delivery_id, agent_id`.
- **What curation does:**
  1. **Track 2 atomic per-run release activation:** for each `run_id` with
     recent rows in `raw_run_inventories` or `raw_usage_records`, reads
     clustered `raw_run_inventories` and `raw_usage_records` via
     `IN UNNEST(...)` bounded by `warehouse_curation_chunk_lookback_days`,
     deduplicates `raw_usage_records` on
     `(run_id, parser_version, release_seq, chunk_id, row_ordinal)`, checks
     count-verified completeness (`COUNT(*) == expected_row_count` for every
     listed `chunk_id`, valid for empty `chunks = []` zero-row releases),
     validates `(run_id, dedupe_key)` uniqueness and microsecond-truncated
     timestamp parsing for **every** complete eligible candidate strictly newer
     than `run_release_active` (with numeric-aware parser version ordering so
     `claude-10 > claude-2`), quarantines all invalid candidates in
     `run_release_quarantine`, and inside `BEGIN TRANSACTION ... COMMIT TRANSACTION`
     (with `EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; RAISE;`) atomically
     activates the highest **valid** complete release per run by replacing its
     rows in `curated_usage_records` via
     `MERGE ... WHEN NOT MATCHED BY SOURCE AND T.hub_id = target_hub_id AND T.run_id IN UNNEST(changed_run_ids) THEN DELETE`
     and upserting `run_release_active`.
  2. **Incremental event streams (`usage_events`, `lifecycle_events`,
     `message_events`, `delivery_events`):** incrementally scans each raw event
     table from `watermark - warehouse_curation_overlap_hours`, deduplicates on
     `(hub_id, event_id)` (or `(hub_id, message_id)` for `message_events`),
     parses RFC3339/RFC3339Nano timestamps truncated to microseconds via
     `SAFE.TIMESTAMP`, routes unparseable rows to `curation_event_quarantine`,
     merges valid rows into their respective curated tables with
     `T.event_ts >= min_*_event_ts` partition pruning, and transactionally
     explodes valid `message_links` into `curated_delivery_messages`.
- **Schedule, overlap window, and end-to-end latency:**
  - `warehouse_curation_schedule` defaults to
    `"every 1 hours from 00:30 to 23:30"` (hourly at `:30` past each UTC hour,
    offset from synchronized top-of-hour DTS loads). BigQuery Scheduled Queries
    use the App Engine custom-schedule syntax referenced by
    `TransferConfig.schedule`
    (https://cloud.google.com/bigquery/docs/scheduling-queries — *"For details
    about valid schedules including custom intervals, see the schedule field
    under Resource: TransferConfig"* — and
    https://cloud.google.com/appengine/docs/legacy/standard/python/config/cronref
    — *"For the `every 5 minutes from 10:00 to 14:00` schedule, the first job
    starts running at `10:00`, and then every 5 minutes thereafter"*). Note that
    `warehouse_transfer_schedule` defaults to `"every 1 hours"` (anchored to
    transfer creation time; operators who want an exact 30-minute offset can set
    `warehouse_transfer_schedule = "every 1 hours synchronized"`). Correctness
    never depends on schedule alignment because Track 2 activation is
    count-verified.
  - `warehouse_curation_overlap_hours` defaults to `24`. Because `raw_*` tables
    use `DAY` ingestion-time partitions (`_PARTITIONTIME` is truncated to UTC
    midnight), an overlap of at least 24 hours ensures the prior UTC day's
    partition is always re-scanned for late writes or backfills.
  - Typical end-to-end latency from GCS landing to curated visibility is ~30–90
    minutes when DTS loads are synchronized at `:00` and curation runs at `:30`
    (up to ~1–2 hours with creation-anchored DTS loads, or longer if a run's
    chunks span multiple DTS runs, in which case the release waits until all
    chunks match `expected_row_count`).
- **Cost model & bounded scan guarantees:**
  - **Raw reads:** candidate discovery scans only `run_id` and `_PARTITIONTIME`
    within `watermark - warehouse_curation_overlap_hours` (default 24h). Full
    row reads of `raw_run_inventories` (clustered on `run_id`) and
    `raw_usage_records` (clustered on `run_id, chunk_id`) filter by script
    `ARRAY<STRING>` variables (`run_id IN UNNEST(candidate_run_ids)` /
    `run_id IN UNNEST(eligible_run_ids)`) — enabling BigQuery clustered-block
    pruning — AND by `_PARTITIONTIME >= min_eligible_inv_pt - INTERVAL chunk_lookback_days DAY`
    (`warehouse_curation_chunk_lookback_days`, default `30` days). Hourly raw
    scan cost therefore stays bounded rather than growing with warehouse age.
  - **Chunks older than `warehouse_curation_chunk_lookback_days`:** if a
    release's chunk object was loaded into a raw partition more than
    `warehouse_curation_chunk_lookback_days` earlier than its inventory, those
    chunk rows fall outside the partition lookback bound so the release will not
    satisfy count-verified completeness. To activate such a historical release,
    temporarily increase `warehouse_curation_chunk_lookback_days` for a backfill
    run or re-emit the chunk objects.
  - **Curated `MERGE` target scans:**
    - `curated_usage_events`, `curated_lifecycle_events`,
      `curated_message_events`, `curated_delivery_events`, and
      `curated_delivery_messages` `MERGE`s are skipped via
      `IF min_*_event_ts IS NOT NULL` when no valid events were staged in the
      scan window, and when active they prune target partitions via
      `T.event_ts >= min_*_event_ts` (bounded by the oldest staged event's
      `event_ts`; an older backfilled event widens that run's target scan).
    - `curated_usage_records` is partitioned on `DATE(event_ts)` and clustered
      on `project_id, harness_config, model, billing_user_id` (contract C7),
      not on `run_id`. When `ARRAY_LENGTH(changed_run_ids) > 0`,
      `MERGE ... WHEN NOT MATCHED BY SOURCE AND T.run_id IN UNNEST(changed_run_ids) THEN DELETE`
      scans the full `curated_usage_records` target table (adding a partition
      bound to `ON` would wrongly delete older rows via `NOT MATCHED BY SOURCE`).
      Passes with no changed runs skip the `MERGE` completely via
      `IF ARRAY_LENGTH(changed_run_ids) > 0`.
- **Curation IAM (table-level least privilege):**
  - The dedicated curation SA (`warehouse_curation_service_account_email`) holds
    table-level `roles/bigquery.dataViewer` on the 6 `raw_*` tables (read-only;
    cannot modify or truncate raw replay data), table-level
    `roles/bigquery.dataEditor` on the 10 curated/state tables, project
    `roles/bigquery.jobUser`, and DTS `roles/iam.serviceAccountTokenCreator`.
    It has zero GCS roles and no dataset-wide editor role.
- **Quarantine meaning and how to inspect:**
  - A row in `run_release_quarantine` means a complete Track 2 candidate release
    had a NULL/empty `dedupe_key` (`reason = 'missing_dedupe_key'`), violated
    `(run_id, dedupe_key)` uniqueness (`reason = 'duplicate_dedupe_key'`),
    contained an unparseable timestamp (`reason = 'invalid_timestamp'`), or a
    comma-separated combination. The prior active release in
    `curated_usage_records` and `run_release_active` is left untouched; a
    subsequent fixed release (higher `parser_version` or `inventory_seq`) will
    activate automatically.
  - A row in `curation_event_quarantine` means a `usage_events` or
    `lifecycle_events` row had an unparseable timestamp and was excluded from
    its curated table rather than failing the scheduled query.
  - Inspect recent quarantines with:
    ```sql
    SELECT hub_id, run_id, parser_version, inventory_seq, reason, detected_at
    FROM `<project>.<dataset>.run_release_quarantine`
    ORDER BY detected_at DESC
    LIMIT 50;

    SELECT hub_id, stream_name, event_id, reason, raw_event_ts, detected_at
    FROM `<project>.<dataset>.curation_event_quarantine`
    ORDER BY detected_at DESC
    LIMIT 50;
    ```
- **Re-run safety and idempotency:**
  - Re-running the curation script manually or over overlapping partitions is
    safe: already-active releases are skipped (`strictly newer` guard),
    `raw_usage_records` duplicates from at-least-once DTS loads are collapsed by
    `(run_id, parser_version, release_seq, chunk_id, row_ordinal)`,
    `curated_usage_events` / `curated_lifecycle_events` merge on
    `(hub_id, event_id)`, quarantine merges are `WHEN NOT MATCHED BY TARGET`,
    and `curation_watermarks` advance monotonically via `GREATEST`.
- **Release-swap behavioral scenario matrix:**

  | Scenario | Raw Inputs | Expected Curated State |
  |---|---|---|
  | Complete release | `v1, seq=1` with 2 chunks (3 + 2 rows), all 5 rows present in `raw_usage_records` | `curated_usage_records` has 5 rows for `run_id`; `run_release_active` = `(v1, 1)`; `run_release_quarantine` unchanged. |
  | Incomplete release | `v2, seq=1` expects 5 rows in chunk A, only 3 rows loaded so far | `v2` is not selected (`COUNT(*) != expected_row_count`); prior active `v1` stays intact until chunk A reaches 5 rows. |
  | Zero-row v3 dropping all facts | `v2` active with 4 rows; `v3, seq=1` arrives with `chunks = []` | `ARRAY_LENGTH(chunks) = 0` passes completeness; `MERGE ... WHEN NOT MATCHED BY SOURCE AND T.run_id IN UNNEST(changed_run_ids) THEN DELETE` deletes all 4 rows; `run_release_active` = `(v3, 1)`. |
  | Duplicate `dedupe_key` quarantine | `v2, seq=1` complete, but 2 rows share `(run_id, dedupe_key)` | `v2` recorded in `run_release_quarantine` (`reason = 'duplicate_dedupe_key'`); `curated_usage_records` and `run_release_active` keep `v1` untouched. |
  | Single-pass v1 active / v2 valid / v3 dup-dedupe | `v1` active; both `v2` (valid) and `v3` (duplicate `dedupe_key`) complete in the same pass | `v3` quarantined (`duplicate_dedupe_key`); `v2` activates in the same pass, replacing `v1` in `curated_usage_records` and `run_release_active`. |
  | Older release arrives late | `v2, seq=1` already active; `v1, seq=1` arrives later | Filtered out by `eligible_inventories` (`strictly newer` guard); `v2` remains active, no changes to curated rows. |
  | Duplicate raw objects (DTS at-least-once) | Same chunk object loaded twice into `raw_usage_records` (10 raw rows for 5 ordinals) | Collapsed by `(run_id, parser_version, release_seq, chunk_id, row_ordinal)` to 5 rows; count check sees 5 == 5; curated has 5 rows, no false duplicate quarantine. |
  | Unparseable timestamp (A1) | Row in `v2` has `event_ts = 'not-a-ts'` | `SAFE.TIMESTAMP` returns `NULL`; `v2` quarantined with `reason = 'invalid_timestamp'`; script succeeds and preserves `v1`. |
  | Idempotent re-run | Script runs again with no new raw rows | `eligible_inventories` is empty; `changed_run_ids` is empty; zero mutations to curated/active/quarantine tables (note: event streams re-scan their 24h raw overlap window and `T.event_ts >= min_*_event_ts` target partitions, inserting 0 duplicate rows). |

## BigQuery Analytical Views & Precedence (`enable_warehouse = true`)

When `enable_warehouse = true`, the module also provisions the operator-editable
`usage_source_precedence` data table (seeded idempotently via
`google_bigquery_job.warehouse_precedence_seed`) and 15 plain BigQuery views over
the curated tables. All 15 analytical relations are plain views by default (no
scheduled materialization cost; pricing views are added in P8.3b).

### View Catalog

| Relation | Kind | Grain | What It Answers |
|---|---|---|---|
| `usage_source_precedence` | Data table | `harness` | Per-harness preferred track (`'t1'` or `'t2'`), editable directly in BigQuery without code or Terraform changes. |
| `usage_source_precedence_effective` | View | `harness` (normalized) | Single choke point over `usage_source_precedence`: normalizes `LOWER(TRIM(...))`, excludes invalid tracks outside `('t1', 't2')`, and deduplicates by latest `updated_at DESC` so duplicate rows can never cause `usage_best` to sum tracks. |
| `run_aliases` | View | `(hub_id, agent_id, raw_run_id)` | Transitive run-adoption alias resolution (`WITH RECURSIVE`, bounded to 16 hops with visited-set cycle termination) mapping every adopted `adopted_from_launch_id` to its terminal `canonical_run_id`. Consumed by `agent_runs`, `usage_best`, and `usage_reconciliation` so acyclic chained adoptions and pre-adoption JWT usage rows unify onto one run. Known limit: cyclic adoption chains (`A -> B -> A` with both hops emitted) terminate safely without collapsing onto one canonical run (no spend is lost or doubled). |
| `agent_dim_history` | View | `(hub_id, agent_id, metadata_revision)` | SCD2 history of agent attributes and labels (`[valid_from, valid_to)`, `is_current`) derived from `curated_lifecycle_events` snapshot transitions (`metadata IS NOT NULL`). Ordered by `transition_revision` (backward `event_ts` clock skew can yield `valid_to < valid_from`). |
| `agent_dim_current` | View | `(hub_id, agent_id)` | Latest agent attribute and label snapshot (`WHERE is_current` over `agent_dim_history`). |
| `agent_runs` | View | `(hub_id, agent_id, run_id)` | Per-run lifecycle timings over transitively canonicalized `run_id` (`run_aliases`). Pairs each `started` with the first subsequent closure candidate (`stopped`, `halted`, `launch_failed`, or `deleted` with `segment_metadata_revision IS NOT NULL`, per `pkg/lifecycleevents.RunClosureRules`) in `transition_revision` order; closures with no open segment (e.g. a pre-start timeout before a late start) are ignored. Reports `started_at` (first segment start), `stopped_at` (final segment closure, or `NULL` if `has_open_segment = TRUE`), `duration_sec` (sum of closed segment durations clamped to `>= 0`, or `NULL` if open / never started), `has_open_segment`, and `task_completed_at` (first `activity_changed` with `activity = 'completed'`). Events without a verified `launch_id` are excluded. Known limits: cyclic adoption (`A -> B -> A`) does not collapse into one row (no spend lost or doubled), and an attribution-untrusted closure that omits `launch_id` followed by same-run-id reuse can pair across the unseen gap. |
| `usage_rows` | View | `(hub_id, track, row_key)` | `UNION ALL` of Track 1 (`curated_usage_events`, `row_key = event_id`) and Track 2 (`curated_usage_records`, `row_key = dedupe_key`) with the exact 22-column contract C7 schema (`harness_config`, `service_tier`, and `context_input_total` are typed `NULL` on Track 1). |
| `usage_best` | View | `(hub_id, run_id, row_key)` | Authoritative per-run usage mapping `raw_run_id -> run_id` via `run_aliases`, deduplicating snapshot-replayed Track 2 rows across resumed runs per `(hub_id, agent_id, track, row_key)` via `agent_runs` lifecycle windows (strict in-window -> ±60s skew-tolerant -> earliest `started_at`), and picking strictly ONE track per `(hub_id, canonical run_id)` via `usage_source_precedence_effective` with single-track fallback (`source_fallback = TRUE`). **Never sums Track 1 and Track 2.** |
| `usage_reconciliation` | View | `(row_grain, hub_id, run_id, model)` | Track 1 vs. Track 2 summable token totals and signed `%` delta at both per-model (`row_grain = 'run_model'`) and per-run roll-up (`row_grain = 'run_total'`, `model IS NULL`) grains, sharing `usage_best`'s `run_aliases` canonicalization, cross-run Track 2 deduplication via `agent_runs`, and harness/precedence selection rule via `usage_source_precedence_effective`. |
| `usage_by_run` | View | `(hub_id, agent_id, run_id)` | Anti-fan-out per-run rollup pre-aggregating `usage_best` before joining `agent_dim_current` (the run's own final labels) and `agent_runs`, with namespaced `task_key` (`task:` / `issue:` / `pr:` / `run:`). Primary surface for per-label spend filtering via `EXISTS`. |
| `usage_by_task` | View | `(hub_id, project_id, task_key)` | Anti-fan-out task rollup over `usage_by_run` distinguishing `task_wall_clock_sec` from `summed_agent_runtime_sec` across concurrent agents sharing a namespaced `task_key`, plus `open_run_count` (`COUNTIF(duration_sec IS NULL)`) to flag partial/in-progress tasks. Because `usage_by_run` and `usage_by_task` are built from `usage_best`, runs with zero usage rows are omitted; query `agent_runs` directly for zero-usage runs. |
| `message_metadata` | View | `(hub_id, message_id)` | Non-bookkeeping persisted message metadata (`is_bookkeeping = FALSE`) over `curated_message_events` with `event_ts` exposed unmasked for `DAY` partition pruning. Use `fanout_copy = FALSE` for visible conversation counts and retain `fanout_copy = TRUE` for full delivery coverage. |
| `message_bookkeeping_events` | View | `(hub_id, message_id)` | Bookkeeping message rows (`is_bookkeeping = TRUE`, e.g., `recipient_kind = 'participant'` or `msg_type = 'event'`) over `curated_message_events` with `event_ts` exposed unmasked. |
| `delivery_attempts` | View | `(hub_id, event_id)` | Per-attempt conduit delivery events over `curated_delivery_events` joined with `run_aliases` (`canonical_run_id`), preserving retries, replays, conflicts (`bound`/`in_flight`), pre-bind failures (`bind_verified = FALSE`), and stale sweeps. |
| `delivery_outcomes` | View | `(hub_id, delivery_id)` | Canonical conduit delivery outcome view (strictly 1 row per `(hub_id, delivery_id)`) using deterministic precedence (`hub_conduit` non-replayed terminal -> `replayed = TRUE` -> `hub_stale_sweep` -> transient non-pasting; tie-break `event_ts DESC, event_id DESC`). Exposes `replay_only`, `has_outcome_conflict`, `original_latency_ms` (`NULL` on replay), `canonical_run_id` (`run_aliases`), and `effective_harness_config` / `effective_template` / `effective_broker_id` via exact half-open `agent_dim_history` (`[valid_from, valid_to)`). |
| `message_delivery_links` | View | `(hub_id, delivery_id, message_id)` | Canonical message-to-delivery link view joining `curated_delivery_messages` to the winning `(hub_id, event_id)` of `delivery_outcomes` before projecting distinct links, preserving `message_created_at`, delivery `event_ts`, `canonical_run_id`, and `curated_message_events` metadata (`conversation_id`, `msg_type`, `sender_kind`, `recipient_kind`, `created_ts`). |

### Summable Token Contract & `NULL` `run_id` Coverage

- **Summable token total (`pkg/telemetrycontract` `SummableTokens`):** across
  `usage_reconciliation`, `usage_by_run`, and `usage_by_task`,
  `total_tokens = COALESCE(input, 0) + COALESCE(output, 0) + COALESCE(cache_read, 0) + COALESCE(cache_write, 0)`.
  `reasoning` (a subset of `output`) and `cache_write_1h` (a subset of
  `cache_write`) are **never** added to `total_tokens`; they are reported in
  their own columns.
- **Rows with `run_id IS NULL`:** `usage_best`, `usage_reconciliation`,
  `usage_by_run`, and `usage_by_task` require a non-NULL `run_id` to perform
  per-run track precedence selection. Any anomalous row with `run_id IS NULL`
  remains visible in `usage_rows` and can be audited with:
  ```sql
  SELECT *
  FROM `<project>.<dataset>.usage_rows`
  WHERE run_id IS NULL;
  ```

### Track Precedence, Fallback, and Editing `usage_source_precedence`

- **Initial seed (contract C6):** `warehouse_precedence_seed` runs an idempotent
  `MERGE ... WHEN NOT MATCHED BY TARGET` inserting:
  - `t1`: `claude`, `copilot`, `gemini-cli`
  - `t2`: `codex`, `pi`, `muse-code`, `grok-build`, `antigravity`, `opencode`
- **Unknown harness default:** any harness with no row in
  `usage_source_precedence` defaults to `preferred_track = 't1'`
  (`COALESCE(p.preferred_track, 't1')`). If an unknown harness has only Track 2
  rows for a run, `usage_best` automatically falls back to `'t2'` with
  `source_fallback = TRUE`.
- **`source_fallback` flag:** `FALSE` when the run's preferred track has at
  least one row in `usage_rows`; `TRUE` when the preferred track has zero rows
  for `(hub_id, run_id)` and `usage_best` served the other track instead.
- **Editing without code changes (`UPDATE` is the edit; `INSERT` only for a new harness):** because
  `usage_source_precedence` is a native data table seeded with
  `WHEN NOT MATCHED BY TARGET`, operators should `UPDATE` existing rows (and
  `INSERT` only when registering a brand-new harness). Do not `DELETE` a seeded
  harness row to revert to `'t1'` — if the seed SQL or table identity changes,
  a deleted seed row will be re-inserted; use `UPDATE ... SET preferred_track = 't1'` instead.
  - **Latest-wins & invalid rows:** `usage_source_precedence_effective`
    normalizes `LOWER(TRIM(harness))` and `LOWER(TRIM(preferred_track))`,
    excludes invalid tracks outside `('t1', 't2')`, and picks the latest
    `updated_at DESC` row per harness. Audit invalid or duplicate rows with:
    ```sql
    SELECT harness, preferred_track, notes, updated_at
    FROM `<project>.<dataset>.usage_source_precedence`
    WHERE harness IS NULL OR TRIM(harness) = '' OR LOWER(TRIM(preferred_track)) NOT IN ('t1', 't2');
    ```
  - **Table replacement, label changes & destroy/apply:** `warehouse_precedence_seed`'s
    `job_id` hashes the seed SQL, `usage_source_precedence.creation_time`,
    `local.warehouse_location`, and `jsonencode(var.labels)`, and
    `replace_triggered_by` references only
    `google_bigquery_table.usage_source_precedence[0].creation_time` (never the
    whole table resource). In-place table updates (such as toggling
    `deletion_protection`) leave the seed job untouched, while replacing the
    table, changing `var.labels`, or running destroy + re-apply generates a
    fresh `job_id` and re-seeds idempotently without colliding with BigQuery's
    job-ID retention window. The seed `MERGE` matches on
    `LOWER(TRIM(T.harness)) = S.harness`, so case/whitespace-variant operator
    edits are preserved on re-seed. (Note: changing provider-level
    `default_labels` outside `var.labels` still forces job replacement; adjust
    `var.labels` or avoid mutating provider `default_labels` on the seed job.)
  ```sql
  UPDATE `<project>.<dataset>.usage_source_precedence`
  SET preferred_track = 't2', notes = 'Promoted after parser verification', updated_at = CURRENT_TIMESTAMP()
  WHERE harness = 'gemini-cli';
  ```

### Reconciliation Reading Guide & Claude Helper-Call Exclusion

- `usage_reconciliation` computes signed deltas as **Track 2 minus Track 1**:
  - `delta_total_tokens = t2_total_tokens - t1_total_tokens`
  - `delta_total_tokens_pct = SAFE_DIVIDE((t2_total_tokens - t1_total_tokens) * 100.0, t1_total_tokens)` (`NULL` when `t1_total_tokens = 0`)
- **`run_model` vs. `run_total` rows:** Track 1 (OTel) and Track 2 (transcript)
  occasionally report different model strings for the same call (for example,
  with vs. without a dated suffix), which produces paired one-track rows at
  `row_grain = 'run_model'`. Filter `WHERE row_grain = 'run_total'` (`model IS
  NULL`) for model-agnostic run-level reconciliation, or
  `WHERE row_grain = 'run_model'` for per-model breakdown.
- **Expected Claude drift (contract C6):** Claude's Track 2 trajectory
  normalizer excludes helper side-calls (for example title/summary/haiku helper
  invocations that do not appear in the primary conversation transcript). As a
  result, Claude runs routinely show **negative** `delta_total_tokens` and
  `delta_total_tokens_pct` (frequently `-100.0%` with `both_tracks_present = FALSE`
  on helper-only `run_model` rows where Track 1 recorded tokens and Track 2
  recorded zero). This expected Track 2 under-count is why
  `usage_source_precedence` seeds `claude = 't1'`.
- For non-Claude harnesses where `both_tracks_present = TRUE`, sustained large
  `|delta_total_tokens_pct|` indicates a collector or normalizer discrepancy to
  investigate.

### Label Semantics & Anti-Fan-Out Rules

- **Final labels by default (`synth-bq-label-default = final-labels`):**
  `usage_by_run` (and `usage_by_task` over it) joins `agent_dim_current` so
  labels added after work starts or finishes (such as `pr=` labels) attribute
  the whole run cleanly. For call-time point-in-time attribution, join
  `usage_best` to `agent_dim_history` on
  `u.event_ts >= h.valid_from AND (h.valid_to IS NULL OR u.event_ts < h.valid_to)`.
- **Namespaced `task_key`:** `usage_by_run` and `usage_by_task` namespace
  `task_key` as `task:<val>`, `issue:<val>`, `pr:<val>`, or `run:<run_id>` so
  colliding values across label keys (such as `task=42` vs. `pr=42`) never merge
  into one task row.
- **`NULL` vs. `[]` label semantics:**
  - In `agent_dim_history` and `agent_dim_current`, every row comes from a
    lifecycle snapshot (`metadata IS NOT NULL`) and `labels` is normalized to a
    non-NULL `ARRAY<STRUCT<key STRING, value STRING>>` where `[]` means "known
    empty labels".
  - In `usage_by_run` (which `LEFT JOIN`s `agent_dim_current`), `labels` is
    `NULL` when the agent has no lifecycle snapshot yet and `[]` when the agent
    has a snapshot with zero labels. In `usage_by_task`, `labels` is `NULL` only
    when no member agent has a lifecycle snapshot.
- **Anti-fan-out per-label spend filtering (`usage_by_run` vs. `usage_by_task`):**
  - For **per-label spend attribution** (for example "tokens for `pr=1`" when a
    multi-agent task has agent A with `pr=1` and agent B with `pr=2`), filter
    **`usage_by_run`** with `EXISTS` so each run's spend is attributed strictly
    to its own agent's labels without multiplying spend:
    ```sql
    SELECT run_id, agent_id, task_key, total_tokens, duration_sec
    FROM `<project>.<dataset>.usage_by_run`
    WHERE EXISTS (
      SELECT 1 FROM UNNEST(labels) AS l
      WHERE l.key = 'pr' AND l.value = '1'
    );
    ```
  - `usage_by_task.labels` is the deduplicated **union** of all member agents'
    labels in the task. Use it for **task discovery** ("which tasks touched
    `area=tokenomics`"), not for attributing spend to a single member's label.
- **Concurrent multi-agent timing:** `task_wall_clock_sec` is
  `TIMESTAMP_DIFF(MAX(stopped_at), MIN(started_at), SECOND)` across all runs in
  the task, whereas `summed_agent_runtime_sec` is `SUM(duration_sec)`.

### View Cost & Bytes-Scanned Profile

All 15 views are plain (unmaterialized) views over `DAY`-partitioned curated
tables. BigQuery can only push a caller's `WHERE` predicate down to prune
partitions or clustered blocks when the predicate column is not blocked by an
upstream `GROUP BY`, window `PARTITION BY`, or `COALESCE` expression:

| View | Underlying Tables & Columns Scanned | Caller Filters That Actually Prune | Full-History Scan Behavior & Order-of-Magnitude Size (per 1M rows) |
|---|---|---|---|
| `usage_rows` | `curated_usage_events`, `curated_usage_records` | `WHERE event_ts >= ...` (prunes `DAY` partitions on both `UNION ALL` branches); `project_id`, `model`, `billing_user_id` (clustering) | Pruned cleanly by `event_ts` (~100–250 MB per 1M rows scanned across selected columns). |
| `run_aliases` | `curated_lifecycle_events` | None (recursive CTE `WITH RECURSIVE` blocks predicate pushdown). | **Scans full history** of `(hub_id, agent_id, launch_id, adopted_from_launch_id, transition_revision, event_ts, event_id)` in `curated_lifecycle_events` on every query (~40–100 MB per 1M lifecycle rows). |
| `usage_best` | `curated_usage_events`, `curated_usage_records`, `curated_lifecycle_events` (via `run_aliases` and `agent_runs`), `usage_source_precedence` | None on `event_ts` (cross-run Track 2 `QUALIFY`, `run_tracks` `GROUP BY`, `run_aliases` `WITH RECURSIVE`, and `agent_runs` block `event_ts` pushdown). | **Scans full history** of referenced columns across both curated usage tables plus `run_aliases` and `agent_runs` passes over `curated_lifecycle_events` on every query (~150–400 MB per 1M rows). Materializing a small per-run track-selection / alias table is deferred until live pilot sizing. |
| `usage_reconciliation` | `curated_usage_events`, `curated_usage_records`, `curated_lifecycle_events` (via `run_aliases` and `agent_runs`), `usage_source_precedence` | `WHERE hub_id = ...` (grouping key); `run_id` (`COALESCE(ra.canonical_run_id, u.run_id)`) and `first_event_ts` (`MIN()`) do **not** push into `run_aliases`, `agent_runs`, or base tables. | **Scans full history** of the referenced usage columns across both curated usage tables plus `run_aliases` and `agent_runs` passes over `curated_lifecycle_events` on every query (~200–450 MB per 1M rows). |
| `agent_dim_history` / `agent_dim_current` | `curated_lifecycle_events` | `WHERE agent_id = ...` or `hub_id = ...` (window `PARTITION BY` keys). Filtering on `project_id` alone does **not** push past the window function; do not prune `event_ts` narrowly if agents outlive the window. | Unfiltered or `project_id`-only queries **scan full history** of `curated_lifecycle_events` (~50–150 MB per 1M lifecycle rows). |
| `agent_runs` | `curated_lifecycle_events` (direct + via `run_aliases`) | `WHERE agent_id = ...` / `hub_id = ...` can prune only the direct `curated_lifecycle_events` branch; `run_id` (`COALESCE(ra.canonical_run_id, e.launch_id)`) does **not** prune, and `agent_id` / `run_id` predicates do **not** push inside the recursive `run_aliases` CTE. Filtering on `project_id` alone does **not** push down. | **Scans full history** of referenced lifecycle columns (direct + `run_aliases` pass) on every query (~90–220 MB per 1M lifecycle rows). |
| `usage_by_run` / `usage_by_task` | `usage_best`, `agent_dim_current`, `agent_runs` | `WHERE agent_id = ...` on `usage_by_run` can prune `agent_dim_current` and the direct `agent_runs` branch, but `run_id` (`COALESCE`), `project_id` (`COALESCE`), `first_event_ts` (`MIN`), and `run_aliases` (`WITH RECURSIVE`) do **not** prune. | **Scans full history** of referenced columns in both curated usage tables plus three full-history passes of `curated_lifecycle_events` (`agent_dim_history`, `agent_runs`, and `run_aliases` via `usage_best`/`agent_runs`) on every query (~350–700 MB per 1M rows). Remains a plain view by default because label updates mutate attribution; materialize only if dashboard query volume justifies scheduled refresh cost. |
| `pricing_snapshots`, `model_prices`, `model_aliases`, `pricing_normalization`, `unpriceable_models` | Literal views (no underlying tables) | N/A | **0 bytes scanned** (pure literal `UNNEST(ARRAY<STRUCT<...>>)` views; zero BigQuery jobs). |
| `usage_priced` | `usage_rows` (`curated_usage_events`, `curated_usage_records`) + literal catalog views + `model_price_overrides` | `WHERE event_ts >= ...` (prunes `DAY` partitions on `usage_rows`); `project_id`, `model`, `billing_user_id` (clustering) | Raw-track per-row priced usage (includes both tracks and any cross-run replayed Track 2 rows; does not join `run_aliases`/`agent_runs` so 1-day `event_ts` partition pruning stays intact — use `usage_best` / `usage_priced_by_run` / `usage_priced_by_task` for cross-run deduped, single-track spend). Joins on the natural row key `(hub_id, track, run_id, row_key, event_ts)` (no unordered `ROW_NUMBER`), allowing outer `event_ts` predicates to prune underlying `DAY` partitions (~150–300 MB per 1M rows scanned; literal catalog views scan 0 bytes). Assumes `(hub_id, track, run_id, row_key)` is unique in `usage_rows` (enforced by C7 curation dedupe/quarantine; duplicate keys would cross-match). Each catalog view is read once via CTEs; per-query slot compute still grows linearly with snapshot count `N` because `row_snap_pairs` evaluates `rows × N` eligible snapshots `<= active_snapshot_date` (~65 KB resolved SQL/snapshot; Terraform HCL render ~1.5–1.9 s/snapshot linear across N=1..12; ZetaSQL parity suite evaluates 63 rows across 2 snapshots in ~1.5 s). |
| `usage_priced_by_run` | `usage_best`, `usage_priced` | `WHERE run_id = ...` / `agent_id = ...` (grouping keys); `first_event_ts` (`MIN`) and `project_id` (`ARRAY_AGG`) do **not** prune. | **Scans full history** of the referenced usage columns across both curated usage tables plus `run_aliases` on every query (~200–400 MB per 1M rows, inheriting `usage_best`'s full-history `run_tracks` aggregation). Joins `usage_best` on `raw_run_id` and groups by canonical `run_id` (never reads `usage_source_precedence` directly); saturates INT64 token sums in `BIGNUMERIC` to match Go `AggregateGroup`. |
| `usage_priced_by_task` | `usage_priced_by_run`, `usage_by_run` | `WHERE agent_id = ...` / `run_id = ...` do not push past `GROUP BY task_key`; `project_id` and `first_event_ts` (`MIN`) do **not** prune. | **Scans full history** of referenced curated usage columns plus `curated_lifecycle_events` (via `usage_by_run`, reusing the single canonical namespaced `task_key`) on every query (~350–700 MB per 1M rows). Remains a plain view by default because label updates mutate attribution; materialize only if dashboard query volume warrants scheduled refresh cost. |
| `message_metadata` / `message_bookkeeping_events` | `curated_message_events` | `WHERE event_ts >= ...` (prunes `DAY` partitions); `project_id`, `conversation_id`, `msg_type`, `sender_kind` (clustering) | Pruned cleanly by `event_ts`. |
| `delivery_attempts` | `curated_delivery_events`, `run_aliases` | `WHERE event_ts >= ...` (prunes `curated_delivery_events` `DAY` partitions); `project_id`, `agent_id`, `delivery_id`, `outcome` (clustering) | Prunes `curated_delivery_events` cleanly by `event_ts`; `run_aliases` scans `curated_lifecycle_events` adoption columns. |
| `delivery_outcomes` | `curated_delivery_events`, `run_aliases`, `agent_dim_history` | `WHERE hub_id = ...`, `delivery_id = ...`; `event_ts` exposed unmasked | Windowed per `(hub_id, delivery_id)` over `curated_delivery_events` plus `run_aliases` and `agent_dim_history`. |
| `message_delivery_links` | `delivery_outcomes`, `curated_delivery_messages`, `curated_message_events` | `WHERE event_ts >= ...` on `curated_delivery_messages`; `project_id`, `message_id`, `delivery_id`, `agent_id` (clustering) | Joins `curated_delivery_messages` to winning `(hub_id, event_id)` of `delivery_outcomes` and `LEFT JOIN`s `curated_message_events`. |

### Pricing Layer (`warehouse_pricing.tf`, P8.3b)

When `enable_warehouse = true`, the module provisions:

- **Immutable catalog literal views (zero BigQuery jobs, 0 bytes scanned):**
  for every `pkg/pricing/snapshots/<YYYY-MM-DD>.json` file discovered via
  `fileset()` + `jsondecode(file(...))`, Terraform creates 4 immutable
  per-snapshot literal views (`pricing_snapshot_<yyyymmdd>_prices`,
  `_aliases`, `_normalization`, `_unpriceable`), plus thin `UNION ALL` views
  (`model_prices`, `model_aliases`, `pricing_normalization`,
  `unpriceable_models`) and the `pricing_snapshots` metadata literal view.
  There are **no `google_bigquery_job` resources** in the pricing layer (no
  `job_id` reuse/409 collisions, no DML transactions, linear render cost).
  `pricing_snapshots` and each per-snapshot literal view enforce BigQuery's
  256K-character view query length limit
  (`https://cloud.google.com/bigquery/quotas#view_limits`) via Terraform
  precondition and Go test, and `usage_priced` enforces a 9.5 MB resolved-query
  precondition against BigQuery's 12 MB resolved-query limit
  (`https://cloud.google.com/bigquery/quotas#query_jobs`).
- **Operator override table & fail-closed validating/diagnostic views:**
  `model_price_overrides` is a native BigQuery table with
  `deletion_protection = var.deletion_protection` and **no** Terraform job
  targeting it, so normal `terraform apply` runs never clobber operator rows.
  **Production durability note:** override rows exist only in BigQuery; with
  `deletion_protection = false` (the module default, which sets
  `delete_contents_on_destroy = true`), replacing or destroying the dataset
  recreates `model_price_overrides` empty. Enable `deletion_protection = true`
  or back up operator override rows before any dataset replacement in production.
  `usage_priced` reads overrides exclusively through the single validating view
  `model_price_overrides_effective` (failing **closed** with
  `unpriced_reason = 'invalid_override'` or `'ambiguous_override'`); all
  rejected or overlapping rows are surfaced in `model_price_overrides_issues`.
- **Pricing views** (`usage_priced`, `usage_priced_by_run`,
  `usage_priced_by_task`) implementing the exact Go `pkg/pricing.Resolver` and
  `pkg/pricing.AggregateGroup` contract (`pkg/pricing/README.md`).

#### How Pricing Is Derived

1. **Snapshot validity windows:** `pricing_snapshots` dates ($D_0 < D_1 < \dots$)
   define half-open UTC midnight windows $[D_k, D_{k+1})$ via
   `TIMESTAMP(LEAD(snapshot_date) OVER (ORDER BY snapshot_date), 'UTC')`. Events
   before $D_0$ use snapshot $0$.
2. **Whole-model-absent fallback:** if a model (after data-driven normalization
   from `pricing_normalization`) is present in the active snapshot's
   `model_prices`, `unpriceable_models`, or `model_aliases` (when the alias
   target has prices in that snapshot), it is priced **only** from that snapshot
   (dropped service tiers stay unpriced). Only when the model is absent entirely
   from the active snapshot does lookup fall back to the most recent earlier
   snapshot containing it.
3. **Exact decimal arithmetic (`BIGNUMERIC`):** rates (USD per 1M tokens) and
   computed costs use BigQuery `BIGNUMERIC` (38 fractional digits) rather than
   `NUMERIC` (9 fractional digits) so small per-token products and reported-cost
   proportional scaling match Go's exact `*big.Rat` oracle without float or
   9-digit truncation loss.
4. **4-tier precedence:** Operator Override (`priority >= 100`, explicit
   `[effective_from, effective_to)`) > Provider-Reported USD
   (`reported_cost_micros >= 0`, including `0`, with proportional category
   scaling when a catalog breakdown exists) > Catalog Snapshot > Unpriced
   (`NULL`). If a matching override cannot price (e.g. missing cache rate), it
   falls through to Provider-Reported USD when available.
5. **Track 1 NULL columns, natural-key uniqueness, & Claude helper-call exclusion (C6):**
   Track 1 rows have `harness_config = NULL`, `service_tier = NULL` (normalized
   via `"" -> "default"`), and `context_input_total = NULL` (inferred as
   `input + cache_read + cache_write` for single-call rows `calls <= 1`; for
   aggregated multi-call rows `calls > 1` on context-tiered models, catalog
   pricing returns `unpriced` with `aggregated_calls_on_tiered_model` rather than
   guessing per-call context size). `usage_priced` joins CTEs on the natural key
   `(hub_id, track, run_id, row_key, event_ts)` (unique per C7 curation dedupe
   and quarantine; violating uniqueness in `usage_rows` would cross-match rows).
   Per contract C6, `usage_source_precedence` seeds `claude = 't1'` because
   Track 2 trajectory conversion excludes Claude helper calls;
   `usage_priced_by_run` joins `usage_best` directly (never reading
   `usage_source_precedence`) so Track 1 and Track 2 are never summed.

#### Adding an Operator Override & Invariants

Insert directly into `model_price_overrides` (never edit `model_prices`).
Because BigQuery does not enforce table constraints, `model_price_overrides_effective`
enforces the exact Go `pkg/pricing` invariants and `model_price_overrides_issues`
surfaces every violation:

- **Canonical key:** `model_key` must be non-empty lowercase trimmed and must
  not appear in `unpriceable_models`.
- **Canonical service tier:** `service_tier` must be lowercase trimmed
  (`'default'`, `'priority'`, or `'flex'`, never `'standard'` or `'Default'`).
- **Priority & thresholds:** `priority >= 100`; `context_tier_threshold_tokens >= 0`.
- **Valid half-open window:** `effective_from` required; `effective_to IS NULL`
  (open-ended) or `effective_to > effective_from`.
- **Rates:** `input_per_1m >= 0`, `output_per_1m >= 0`, nullable cache rates
  `>= 0`, nullable `speed_multiplier > 0`.
- **Fail-closed invalid & overlapping overrides (Go parity):** Go's
  `pricing.NewResolver` refuses to construct a resolver when any override row
  violates an invariant or overlaps another row. In BigQuery SQL,
  `model_price_overrides_effective` mirrors this fail-closed guarantee without
  breaking unrelated models:
  - Any row violating an invariant (`is_invalid = TRUE`) poisons matching usage
    rows (matched tier-agnostically on `LOWER(TRIM(model_key))` within the
    override's window, or across all timestamps if the window is NULL/reversed),
    producing `cost_source = 'unpriced'`, `unpriced_reason = 'invalid_override'`,
    and `total_cost_usd = NULL` (never silently failing open to catalog).
    **Blast radius:** an invalid override on one tier (e.g., `flex` with a
    negative rate) also blocks valid overrides on other tiers **and**
    provider-reported cost for that model within its window, while leaving
    unrelated models priced normally.
  - Valid rows whose `[effective_from, effective_to)` windows overlap within
    `(model_key, service_tier, context_tier_threshold_tokens, priority)`
    (including exact duplicates or conflicting same-`effective_from` rows) are
    flagged `is_ambiguous = TRUE` and produce `cost_source = 'unpriced'`,
    `unpriced_reason = 'ambiguous_override'`, and zero row fan-out.
    **Blast radius:** an overlapping pair blocks the **entire** windows of both
    rows (not just the overlap interval).

After any edit to `model_price_overrides`, confirm zero issues:

```sql
SELECT * FROM `<project>.<dataset>.model_price_overrides_issues`;
```

Example valid insert:

```sql
INSERT INTO `<project>.<dataset>.model_price_overrides` (
  model_key, provider, service_tier, context_tier_threshold_tokens,
  effective_from, effective_to,
  input_per_1m, output_per_1m, cache_read_per_1m, cache_write_5m_per_1m, cache_write_1h_per_1m,
  speed_multiplier, pricing_source, priority, notes, updated_at
)
VALUES (
  'claude-sonnet-4-6', 'anthropic', 'default', 0,
  TIMESTAMP '2026-12-01 00:00:00 UTC', NULL,
  CAST('2.7' AS BIGNUMERIC), CAST('13.5' AS BIGNUMERIC),
  CAST('0.27' AS BIGNUMERIC), CAST('3.375' AS BIGNUMERIC), CAST('5.4' AS BIGNUMERIC),
  NULL, 'operator_override', 100, 'Enterprise 10% discount', CURRENT_TIMESTAMP()
);
```

#### Refreshing Catalog Prices (Adding a New Snapshot)

1. Generate a new immutable snapshot file `pkg/pricing/snapshots/<YYYY-MM-DD>.json`
   using `pricinggen` (see `pkg/pricing/README.md`). Never edit prior snapshot files.
2. Run `terraform apply`. Terraform discovers the new `*.json` file via
   `fileset()`, creates 4 new per-snapshot literal views for that date, and
   updates the thin `UNION ALL` catalog views (`model_prices`, `model_aliases`,
   `pricing_normalization`, `unpriceable_models`) + `pricing_snapshots` without
   modifying prior snapshot views or `model_price_overrides` (no BigQuery jobs).
3. **Resolved-query scaling ceiling (BigQuery 12 MB limit):** BigQuery caps
   resolved GoogleSQL query length (including all referenced views recursively)
   at **12 MB** (`12,582,912` bytes;
   `https://cloud.google.com/bigquery/quotas#query_jobs`). Because `usage_priced`
   reads each catalog view once via CTEs and per-snapshot views use compact
   tuple/`BIGNUMERIC` literals (~60 KB per 471-row snapshot, ~65 KB total
   resolved SQL per snapshot), 100 snapshots resolve to ~6.3 MB (~50% of the
   12 MB limit; hard ceiling ~185+ snapshots, or >15 years of monthly
   refreshes). Both a Terraform precondition on `view_usage_priced` and
   `TestResolvedQueryLengthCapacity100Snapshots` fail early at a **9.5 MB**
   budget (>24% safety margin). When approaching that ceiling, either prune or
   consolidate superseded historical snapshots before retention cutoffs, or
   migrate the catalog layer to a materialized/GCS-backed external table.

#### What Unpriced Means & Finding Unpriced Models

A row has `cost_source = 'unpriced'` and `total_cost_usd IS NULL` whenever it
cannot be honestly priced (for example `model_not_found`, `unpriceable_model`
for bare family names like `opus`/`sonnet`, `no_matching_tier`,
`missing_cache_read_rate` / `missing_cache_write_5m_rate` /
`missing_cache_write_1h_rate`, `aggregated_calls_on_tiered_model`, or malformed
input). In `usage_priced_by_run` and `usage_priced_by_task`, **all-or-nothing
cost honesty** sets `total_cost_usd = NULL` whenever any token-bearing
(`summable_tokens > 0`) or malformed row in the group is unpriced (valid
zero-token unpriced rows do not poison the group), while always exposing
`priced_subtotal_usd`, `priced_rows`, `unpriced_rows`, and `unpriced_tokens`.

Find unpriced models and reasons across recent usage:

```sql
SELECT
  model,
  canonical_model,
  service_tier,
  unpriced_reason,
  COUNT(*) AS rows,
  SUM(unpriced_tokens) AS unpriced_tokens
FROM `<project>.<dataset>.usage_priced`
WHERE event_ts >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 7 DAY)
  AND cost_source = 'unpriced'
GROUP BY model, canonical_model, service_tier, unpriced_reason
ORDER BY unpriced_tokens DESC;
```

### BigQuery DTS Constraints

- **10,000 files per transfer run:** Cloud Storage DTS is optimized for up to
  10,000 files per run by default (exceeding this requires high-volume transfer
  enrollment or batching). Hub-exported `usage_events` and `lifecycle_events`
  are batched to stay well below this limit; high-volume hubs running the
  trajectory converter should monitor hourly file counts under `usage_records/`
  and `run_inventories/`.
- **Per-level `*` wildcards:** Cloud Storage DTS `*` wildcards do **not**
  expand directories (`gs://bucket/dir/*` matches files directly in `dir/`
  only), whereas multiple wildcards are supported across levels. Each
  `data_path_template` therefore specifies one `*` per directory level matching
  its producer layout (`dt=*/project=*/*` for converter streams, `dt=*/*` for
  Hub-exported streams). The static prefix before the first `*`
  (`<hub_id>/analytics/v1/<stream>/dt=`) remains strictly under
  `<hub_id>/analytics/v1/`, matching the `objectListPrefix` IAM Condition.
- **No minimum file age (immutable Tier A objects):** Cloud Storage DTS does
  not expose a minimum-file-age parameter. In `APPEND` mode, DTS tracks
  GCS last-modified timestamps and loads each newly created object once. All
  Tier A objects are written atomically with `ifGenerationMatch=0` (immutable),
  so partial writes are never observed and unmodified objects are not re-loaded.
- **Bad-file stall runbook (`max_bad_records = "0"`):** Because incremental
  `APPEND` retries from the last successful transfer run, a single
  malformed object will fail and stall that stream until resolved. Inspect the
  DTS transfer run log in Cloud Console / `bq show --transfer_run` to identify
  the failing GCS object, then quarantine or replace/fix it before triggering
  a retry.
- **`labels: null` vs `[]` in `raw_usage_records`:** Per BigQuery's JSON
  loading specification (https://docs.cloud.google.com/bigquery/docs/loading-data-cloud-storage-json),
  an array (`REPEATED`) field accepts either a JSON array or `null` (which
  loads as SQL `NULL` / empty array), so v1 manifests carrying `"labels": null`
  load cleanly under `max_bad_records = "0"`. However, BigQuery `REPEATED RECORD`
  columns cannot distinguish JSON `null` from `[]` once stored, so "labels
  unknown" (`null`) and "known empty" (`[]`) collapse to an empty array in raw
  unless a future producer/curated field stamps `labels_present`.

### Live Prerequisites to Verify on First Apply

Because `terraform test` uses a mock provider, verify the following on the
first real GCP apply:

1. **DTS API and service agent:** confirm `bigquerydatatransfer.googleapis.com`
   is enabled, the project's DTS service agent
   (`service-<project_number>@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com`)
   has been provisioned (`gcloud beta services identity create --service=bigquerydatatransfer.googleapis.com`),
   and it holds `roles/bigquerydatatransfer.serviceAgent` on the project
   (`gcloud projects add-iam-policy-binding <project_id> --member="serviceAccount:service-<project_number>@gcp-sa-bigquerydatatransfer.iam.gserviceaccount.com" --role="roles/bigquerydatatransfer.serviceAgent"`)
   before applying `google_service_account_iam_member.warehouse_dts_token_creator`.
   CLI identity creation does not bind `roles/bigquerydatatransfer.serviceAgent`
   automatically, and this per-hub module intentionally leaves that project-wide
   singleton binding to one-time project bootstrap so destroying one hub in a
   shared GCP project cannot revoke it for other hubs or workloads.
2. **Caller `actAs` permission on the transfer SA:** the identity running
   `terraform apply` needs `iam.serviceAccounts.actAs` on the dedicated transfer
   SA (for example via `roles/iam.serviceAccountUser`) to create
   `google_bigquery_data_transfer_config` resources configured with
   `service_account_name`.
3. **Dataset / bucket location compatibility:** confirm `warehouse_location`
   (defaulting to `var.region`) is compatible with `var.bucket_name`'s location
   for BigQuery Cloud Storage transfers.
4. **First-enable backlog (>10,000 files/run):** the first incremental
   `APPEND` transfer run scans all existing objects under each prefix. On
   a hub that has been converting trajectories for some time, `usage_records/`
   or `run_inventories/` can exceed DTS's default 10,000-files-per-run ceiling
   on that initial run. Before enabling steady-state hourly transfers on a
   populated bucket, either run manual initial loads scoped per `dt=YYYY-MM-DD/`
   prefix (or `bq load`) or enroll the project in high-volume Cloud Storage
   transfers.
5. **IAM Condition listing and non-zero nested row load:** trigger a manual
   transfer run against populated nested paths (`dt=YYYY-MM-DD/project=.../`)
   and confirm both that (a) DTS's listing request passes a GCS `prefix`
   starting with `<hub_id>/analytics/v1/` so the `objectListPrefix` CEL
   condition permits listing without broadening bucket access, and (b) a
   non-zero row count actually loads into each `raw_*` table (not merely an
   empty successful run).
6. **Dataset IAM (`google_bigquery_dataset_iam_member` vs `access {}`):** this
   module grants dataset access exclusively via additive
   `google_bigquery_dataset_iam_member` resources and intentionally omits
   `access {}` blocks on `google_bigquery_dataset.warehouse`. Do not mix
   authoritative `access {}` blocks (or `google_bigquery_dataset_access`
   conflicts) with `google_bigquery_dataset_iam_member` on the same dataset;
   manage additional dataset grants with `google_bigquery_dataset_iam_member`.
7. **Curation scheduled query dry-run & first execution:** confirm the caller
   running `terraform apply` also has `iam.serviceAccounts.actAs` on the
   dedicated curation SA (`warehouse_curation_service_account_email`), verify
   BigQuery DTS accepts `warehouse_curation_schedule` (default
   `"every 1 hours from 00:30 to 23:30"`), run a BigQuery dry-run byte estimate on the rendered
   curation script to confirm partition + cluster pruning bounds scanned bytes
   on `raw_usage_records`, then trigger one manual scheduled-query run against
   populated `raw_*` tables, record actual bytes billed on a real run (and as
   the curated/raw tables grow), and confirm: (a) `BEGIN TRANSACTION ... COMMIT
   TRANSACTION` completes without error, (b) `curation_watermarks` populates for
   all four raw streams, (c) a complete release activates in `run_release_active`
   and `curated_usage_records`, and (d) an immediate second manual run is a no-op.
8. **Analytical views & precedence seed verification:** after `terraform apply`
   with `enable_warehouse = true`, verify:
   - `usage_source_precedence` contains all 9 C6 seed rows (specifically
     `claude = 't1'`).
   - Run a BigQuery dry-run (`bq query --dry_run --use_legacy_sql=false`) on
     each of the 10 views (`usage_source_precedence_effective`, `run_aliases`,
     `agent_dim_history`, `agent_dim_current`, `agent_runs`, `usage_rows`,
     `usage_best`, `usage_reconciliation`, `usage_by_run`, `usage_by_task`),
     explicitly comparing **filtered vs. unfiltered** estimated bytes scanned on
     `usage_best` and `run_aliases` (confirming BigQuery accepts `WITH RECURSIVE`
     in a logical view and sizing whether a materialized per-run track-selection
     / alias table is warranted in a follow-up).
   - Verify `SELECT COUNT(*) FROM usage_best` matches single-track totals (never
     summing Track 1 + Track 2), inspect `usage_reconciliation` (`row_grain =
     'run_total'` and `'run_model'`) on a Claude run to confirm expected
     helper-call drift behavior, and verify `google_bigquery_job.warehouse_precedence_seed`
     re-apply idempotency (noting BigQuery retains job metadata for ~6 months,
     so confirm re-creation with the same `job_id` succeeds cleanly if job
     history ages out).
9. **Pricing catalog literal views, overrides, & cost views verification (P8.3b):**
   after `terraform apply` with `enable_warehouse = true`, verify:
   - `pricing_snapshots`, `model_prices`, `model_aliases`,
     `pricing_normalization`, and `unpriceable_models` match the row counts of
     every checked-in `pkg/pricing/snapshots/*.json` file with **0 bytes billed**,
     and a second `terraform apply` is a no-op.
   - Inserting a test row into `model_price_overrides` survives a subsequent
     `terraform apply` untouched, and `SELECT * FROM model_price_overrides_issues`
     returns 0 rows.
   - Dry-run & partition pruning check (C1 + non-equality `LEFT JOIN` check):
     run `bq query --dry_run --use_legacy_sql=false` on `usage_priced` with and
     without a narrow `WHERE event_ts >= ...` filter; confirm BigQuery accepts
     the `usage_with_active_snap` window join and the filtered query reports
     strictly fewer bytes scanned.
   - Run `bq query --dry_run --use_legacy_sql=false` on `usage_priced_by_run`
     and `usage_priced_by_task`, and confirm `usage_priced` produces zero
     unexpected `unpriced` rows on known models while `usage_priced_by_run`
     returns `total_cost_usd IS NULL` on any run containing a token-bearing
     unpriced row.

## Usage

```hcl
module "scion_analytics" {
  source = "../../modules/scion-analytics"

  project_id      = var.project_id
  region          = var.region
  hub_id          = "my-hub"
  bucket_name     = "my-project-my-hub-artifacts"
  converter_image = "us-central1-docker.pkg.dev/my-project/public-docker/scion-trajectory-converter:v0.4.0"

  # Optional overrides:
  # settle              = "2h"
  # schedule            = "0 * * * *"
  # scheduler_enabled   = true
  # enable_warehouse    = true
  # warehouse_location  = "US"
  # deletion_protection = true
}
```
