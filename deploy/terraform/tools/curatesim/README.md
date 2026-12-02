# `curatesim` — Offline ZetaSQL Analysis & Execution Harness (Dev-Time Tool)

Parses, **analyzes** (every temp-table query, `SET` expression, `IF` guard, and
DML `MERGE` statement), and **executes** the release-selection, deduplication,
completeness, timestamp-parsing, validation, quarantine, watermark-source, and
event-staging queries extracted verbatim from
`deploy/terraform/modules/scion-analytics/sql/curate.sql.tftpl` using the
open-source GoogleSQL/ZetaSQL Python WASM build (`zetasql==0.1.5`).

This is a **dev-time verification tool** (not a CI dependency) because it
requires installing `zetasql==0.1.5` in a temporary Python virtualenv.

> **Version pin (`zetasql==0.1.5`):** `curatesim.py` calls the private
> `pq._service.wasm_client.call_grpc_func` API to work around a `zetasql==0.1.5`
> `ProtoModel` bug that drops `google.protobuf.Timestamp` seconds/nanos on
> `EvaluateQueryResponse`. Pin `zetasql==0.1.5` when creating the virtualenv.

## Usage

```bash
python3 -m venv /tmp/zetasql-venv
/tmp/zetasql-venv/bin/pip install -q "zetasql==0.1.5"
/tmp/zetasql-venv/bin/python deploy/terraform/tools/curatesim/curatesim.py
/tmp/zetasql-venv/bin/python deploy/terraform/tools/curatesim/viewsim.py
/tmp/zetasql-venv/bin/python deploy/terraform/tools/curatesim/pricingsim.py
```

`viewsim.py` uses the same pinned `zetasql==0.1.5` virtualenv to parse, analyze,
execute, differentially test (500 seeded randomized `pkg/lifecycleevents.Observer`
sequences against the Go reference oracle), and mutation-probe the P8.2c
analytical views (`usage_source_precedence_effective`, `run_aliases`,
`agent_dim_history`, `agent_dim_current`, `agent_runs`, `usage_rows`,
`usage_best`, `usage_reconciliation`, `usage_by_run`, `usage_by_task`) and
`seed_usage_source_precedence.sql.tftpl`.

`pricingsim.py` uses the same virtualenv plus the Go oracle helper
(`deploy/terraform/tools/pricingoracle`) to parse, analyze, execute, and
mutation-probe the P8.3b per-snapshot literal & `UNION ALL` catalog views
(`pricing_snapshots`, `model_prices`, `model_aliases`, `pricing_normalization`,
`unpriceable_models`), override validation views
(`model_price_overrides_effective`, `model_price_overrides_issues`), and pricing
views (`usage_priced`, `usage_priced_by_run`, `usage_priced_by_task`) for exact
decimal parity against Go `pkg/pricing.Resolver` and `AggregateGroup`.

## What Is Analyzed vs. Executed vs. Simulated

- **Parsed (ZetaSQL `Parser.parse_script_static`, `maximum_features`):** the
  entire rendered `curate.sql.tftpl` script, plus an AST check that every
  top-level `DECLARE` precedes all non-`DECLARE` statements (C1).
- **Analyzed (ZetaSQL `Analyzer.analyze_statement`, `maximum_features`):**
  every `CREATE TEMP TABLE`, `SET`, `IF` condition, and all 7 DML `MERGE`
  statements (both top-level and inside `BEGIN ... END;`) against a catalog
  built from the checked-in JSON schemas under
  `deploy/terraform/modules/scion-analytics/schemas/` plus each analyzed temp
  table's output columns.
- **Executed (ZetaSQL `PreparedQuery` reference evaluator):**
  - All 12 release-swap `CREATE TEMP TABLE ... AS <SELECT>` queries extracted
    verbatim from `curate.sql.tftpl`.
  - The in-transaction `SET changed_run_ids = ARRAY(...)` strictly-newer
    recheck query (O2) extracted verbatim from `curate.sql.tftpl`.
  - The `curation_watermarks` `MERGE` `USING (...)` query extracted verbatim
    for both empty (all-NULL) and populated (all-4) streams (C1).
  - Both `staged_usage_events` and `staged_lifecycle_events` queries extracted
    verbatim (O3).
- **Simulated in Python (driver):** DML `MERGE` writes (`curated_usage_records`,
  `run_release_active`, `run_release_quarantine`) and `BEGIN TRANSACTION ...
  COMMIT TRANSACTION`, because ZetaSQL's `PreparedQuery` evaluates queries
  rather than DML statements or multi-statement transactions.
