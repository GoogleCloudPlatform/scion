# `curatesim` — Offline ZetaSQL Verification Harness (Dev-Time Tool)

Executes the release-selection, deduplication, completeness, timestamp-parsing,
validation, and quarantine queries extracted verbatim from
`deploy/terraform/modules/scion-analytics/sql/curate.sql.tftpl` using the
open-source GoogleSQL/ZetaSQL Python WASM build (`zetasql`).

This is a **dev-time verification tool** (not a CI dependency) because it
requires installing `zetasql` in a temporary Python virtualenv.

## Usage

```bash
python3 -m venv /tmp/zetasql-venv
/tmp/zetasql-venv/bin/pip install -q zetasql
/tmp/zetasql-venv/bin/python deploy/terraform/tools/curatesim/curatesim.py
```

## What Is Executed vs. Parsed vs. Simulated

- **Parsed (ZetaSQL `Parser.parse_script_static`, `maximum_features`):** the
  entire rendered `curate.sql.tftpl` script, plus an AST check that every
  top-level `DECLARE` precedes all non-`DECLARE` statements (C1).
- **Executed (ZetaSQL `PreparedQuery` reference evaluator):** all 12
  release-swap `CREATE TEMP TABLE ... AS <SELECT>` queries extracted verbatim
  from `curate.sql.tftpl` against in-memory tables matching the checked-in JSON
  schemas under `deploy/terraform/modules/scion-analytics/schemas/`.
- **Simulated in Python (driver):** DML `MERGE` writes (`curated_usage_records`,
  `run_release_active`, `run_release_quarantine`) and `BEGIN TRANSACTION ...
  COMMIT TRANSACTION`, because ZetaSQL's `PreparedQuery` evaluates queries
  rather than DML statements or multi-statement transactions.
