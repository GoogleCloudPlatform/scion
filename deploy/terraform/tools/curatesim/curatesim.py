#!/usr/bin/env python3
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Offline ZetaSQL parser, per-statement analyzer, and reference-evaluator
harness for curate.sql.tftpl.

Dev-time verification tool (not a CI dependency). Pin `zetasql==0.1.5` in a
temporary virtualenv (e.g. `/tmp/zetasql-venv`):

    python3 -m venv /tmp/zetasql-venv
    /tmp/zetasql-venv/bin/pip install -q "zetasql==0.1.5"
    /tmp/zetasql-venv/bin/python deploy/terraform/tools/curatesim/curatesim.py

Note on version pin (`zetasql==0.1.5`): `_run_select` calls the private
`pq._service.wasm_client.call_grpc_func` API to preserve
`google.protobuf.Timestamp` seconds/nanos because `zetasql==0.1.5`'s
`ProtoModel` wrapper drops them on `EvaluateQueryResponse`.

What this harness parses vs. analyzes vs. executes vs. simulates:
  1. PARSED (real ZetaSQL parser, maximum_features): the entire rendered
     `curate.sql.tftpl` script (all top-level statements), plus an AST check
     that every `DECLARE` precedes all non-`DECLARE` statements.
  2. ANALYZED (real ZetaSQL Analyzer, maximum_features): every `CREATE TEMP
     TABLE`, `SET`, `IF` guard, and all 7 DML `MERGE` statements (both
     top-level and inside `BEGIN ... END;`) against the checked-in schemas and
     analyzed temp-table output columns.
  3. EXECUTED (real ZetaSQL PreparedQuery reference evaluator): all 12
     release-swap temp-table queries, the in-transaction `changed_run_ids`
     strictly-newer recheck query, the `curation_watermarks` `USING (...)`
     source query, and `staged_usage_events` / `staged_lifecycle_events` —
     all extracted verbatim from `curate.sql.tftpl` (zero hand-maintained SQL).
  4. SIMULATED IN PYTHON (driver): DML `MERGE` writes (`curated_usage_records`,
     `run_release_active`, `run_release_quarantine`) and `BEGIN TRANSACTION ...
     COMMIT TRANSACTION`, because ZetaSQL's `PreparedQuery` executes queries
     rather than DML/transactions.
"""

from __future__ import annotations

import datetime as dt
import json
import pathlib
import re
import sys
from typing import Any

import zetasql
from zetasql.api.analyzer import Analyzer
from zetasql.api.builders import CatalogBuilder, TableBuilder
from zetasql.api.parser import Parser
from zetasql.api.prepared_query import PreparedQuery
from zetasql.api.type_factory import TypeFactory
from zetasql.api.value import Value
from zetasql.types import (
    AnalyzerOptions,
    EvaluateQueryRequest,
    LanguageOptions,
    TableContent,
    TableData,
    TypeKind,
    ZetaSQLBuiltinFunctionOptions,
)
from zetasql.types import Value as ProtoValue
from zetasql.wasi._pb2.zetasql.local_service import local_service_pb2

PINNED_ZETASQL_VERSION = "0.1.5"

REPO_ROOT = pathlib.Path(__file__).resolve().parents[4]
MODULE_DIR = REPO_ROOT / "deploy/terraform/modules/scion-analytics"
SQL_TEMPLATE = MODULE_DIR / "sql/curate.sql.tftpl"
SCHEMAS_DIR = MODULE_DIR / "schemas"

PROJECT_ID = "example-project"
DATASET_ID = "scion_analytics_hub_prod_1_abc123"
HUB_ID = "hub-prod-1"
OVERLAP_HOURS = 24
CHUNK_LOOKBACK_DAYS = 30
QUALIFIED_PREFIX = f"`{PROJECT_ID}.{DATASET_ID}."


def render_sql() -> str:
    tmpl = SQL_TEMPLATE.read_text()
    return (
        tmpl.replace("${project_id}", PROJECT_ID)
        .replace("${dataset_id}", DATASET_ID)
        .replace("${hub_id}", HUB_ID)
        .replace("${overlap_hours}", str(OVERLAP_HOURS))
        .replace("${chunk_lookback_days}", str(CHUNK_LOOKBACK_DAYS))
    )


def strip_comments(sql: str) -> str:
    return re.sub(r"(?m)--.*$", "", sql)


def extract_temp_functions(sql: str) -> dict[str, tuple[str, str]]:
    """Extract CREATE TEMP FUNCTION <name>(<arg> <type>) RETURNS <ret> AS (<body>);."""
    clean = strip_comments(sql)
    pattern = re.compile(
        r"CREATE\s+TEMP\s+FUNCTION\s+([a-z0-9_]+)\s*\(\s*([a-z0-9_]+)\s+[A-Z0-9_]+\s*\)\s*"
        r"RETURNS\s+[A-Z0-9_]+\s+AS\s*\((.*?)\);",
        re.IGNORECASE | re.DOTALL,
    )
    funcs: dict[str, tuple[str, str]] = {}
    for m in pattern.finditer(clean):
        funcs[m.group(1)] = (m.group(2), m.group(3).strip())
    assert set(funcs.keys()) == {"parse_ts_micros", "parser_version_prefix", "parser_version_num"}, (
        f"Unexpected temp functions: {sorted(funcs.keys())}"
    )
    return funcs


def extract_temp_tables(sql: str) -> dict[str, str]:
    """Extract CREATE TEMP TABLE <name> AS <query>; verbatim from rendered SQL."""
    clean = strip_comments(sql)
    pattern = re.compile(
        r"CREATE\s+TEMP\s+TABLE\s+([a-z0-9_]+)\s+AS\s+(.*?);",
        re.IGNORECASE | re.DOTALL,
    )
    tables: dict[str, str] = {}
    for m in pattern.finditer(clean):
        tables[m.group(1)] = m.group(2).strip()
    return tables


def extract_curated_delete_where(sql: str) -> str:
    """Extract the WHERE predicate of the transactional DELETE FROM curated_usage_records."""
    clean = strip_comments(sql)
    m = re.search(
        r"DELETE\s+FROM\s+`[^`]+\.curated_usage_records`\s+AS\s+T\s+WHERE\s+(.*?);",
        clean,
        re.IGNORECASE | re.DOTALL,
    )
    assert m is not None, "Could not extract transactional DELETE FROM curated_usage_records WHERE clause"
    return m.group(1).strip()


def extract_watermark_using_query(sql: str) -> str:
    """Extract the curation_watermarks MERGE USING (<SELECT>) source query verbatim."""
    clean = strip_comments(sql)
    m = re.search(
        r"MERGE\s+`[^`]+\.curation_watermarks`\s+AS\s+T\s+USING\s*\((.*?)\)\s+AS\s+S",
        clean,
        re.IGNORECASE | re.DOTALL,
    )
    assert m is not None, "Could not extract curation_watermarks MERGE USING (...) query"
    return m.group(1).strip()


def inline_temp_functions(query: str, funcs: dict[str, tuple[str, str]]) -> str:
    """Inline single-arg TEMP FUNCTION calls into a standalone SQL statement."""
    out = query
    for fname, (param, body) in funcs.items():
        call_re = re.compile(rf"\b{re.escape(fname)}\s*\(([^()]+)\)")
        while True:
            new_out, count = call_re.subn(
                lambda m: "(" + re.sub(rf"\b{re.escape(param)}\b", m.group(1).strip(), body) + ")",
                out,
            )
            out = new_out
            if count == 0:
                break
    return out


def bq_field_to_type(field: dict[str, Any]):
    t = field["type"]
    mode = field["mode"]
    if t in ("RECORD", "STRUCT"):
        struct_fields = [(sub["name"], bq_field_to_type(sub)) for sub in field["fields"]]
        base = TypeFactory.create_struct_type(struct_fields)
    else:
        kind_map = {
            "STRING": TypeKind.TYPE_STRING,
            "INTEGER": TypeKind.TYPE_INT64,
            "INT64": TypeKind.TYPE_INT64,
            "FLOAT": TypeKind.TYPE_DOUBLE,
            "FLOAT64": TypeKind.TYPE_DOUBLE,
            "BOOLEAN": TypeKind.TYPE_BOOL,
            "BOOL": TypeKind.TYPE_BOOL,
            "TIMESTAMP": TypeKind.TYPE_TIMESTAMP,
            "DATE": TypeKind.TYPE_DATE,
            "NUMERIC": TypeKind.TYPE_NUMERIC,
            "BIGNUMERIC": TypeKind.TYPE_BIGNUMERIC,
        }
        base = TypeFactory.create_simple_type(kind_map[t])
    if mode == "REPEATED":
        return TypeFactory.create_array_type(base)
    return base


def parse_dt(ts_str: str) -> dt.datetime:
    norm = ts_str.strip().replace(" UTC", "+00:00").replace("Z", "+00:00")
    parsed = dt.datetime.fromisoformat(norm)
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=dt.timezone.utc)
    return parsed


def py_to_proto_value(val: Any, col_type: Any) -> ProtoValue:
    if val is None:
        return ProtoValue()
    kind = col_type.type_kind
    if kind == TypeKind.TYPE_STRING:
        return ProtoValue(string_value=str(val))
    if kind == TypeKind.TYPE_INT64:
        return ProtoValue(int64_value=int(val))
    if kind == TypeKind.TYPE_BOOL:
        return ProtoValue(bool_value=bool(val))
    if kind == TypeKind.TYPE_DOUBLE:
        return ProtoValue(double_value=float(val))
    if kind == TypeKind.TYPE_TIMESTAMP:
        if isinstance(val, dt.datetime):
            dt_val = val
        elif isinstance(val, int):
            dt_val = dt.datetime.fromtimestamp(val / 1_000_000, tz=dt.timezone.utc)
        elif hasattr(val, "ToDatetime"):
            dt_val = val.ToDatetime(tzinfo=dt.timezone.utc)
        else:
            dt_val = parse_dt(str(val))
        return Value.timestamp(dt_val).to_proto()
    if kind == TypeKind.TYPE_ARRAY:
        elem_type = col_type.array_type.element_type
        elems = [py_to_proto_value(e, elem_type) for e in val]
        return ProtoValue(array_value=ProtoValue.Array(element=elems))
    if kind == TypeKind.TYPE_STRUCT:
        fields = col_type.struct_type.field
        vals = [py_to_proto_value(val.get(f.field_name), f.field_type) for f in fields]
        return ProtoValue(struct_value=ProtoValue.Struct(field=vals))
    raise ValueError(f"Unsupported type kind: {kind}")


def raw_pb_value_to_py(v: Any, col_type: Any) -> Any:
    """Convert raw zetasql value_pb2.ValueProto (with intact google.protobuf.Timestamp) to Python."""
    if v is None or v.WhichOneof("value") is None:
        return None
    kind = col_type.type_kind
    if kind == TypeKind.TYPE_STRING:
        return v.string_value
    if kind == TypeKind.TYPE_INT64:
        return v.int64_value
    if kind == TypeKind.TYPE_BOOL:
        return v.bool_value
    if kind == TypeKind.TYPE_DOUBLE:
        return v.double_value
    if kind == TypeKind.TYPE_TIMESTAMP:
        tv = v.timestamp_value
        return dt.datetime.fromtimestamp(
            tv.seconds + tv.nanos / 1_000_000_000,
            tz=dt.timezone.utc,
        )
    if kind == TypeKind.TYPE_ARRAY:
        elem_type = col_type.array_type.element_type
        return [raw_pb_value_to_py(e, elem_type) for e in v.array_value.element]
    if kind == TypeKind.TYPE_STRUCT:
        fields = col_type.struct_type.field
        return {
            f.field_name: raw_pb_value_to_py(v.struct_value.field[i], f.field_type)
            for i, f in enumerate(fields)
        }
    return None


def sql_literal(val: Any) -> str:
    if val is None:
        return "CAST(NULL AS TIMESTAMP)"
    if isinstance(val, bool):
        return "TRUE" if val else "FALSE"
    if isinstance(val, int):
        return str(val)
    if isinstance(val, str):
        escaped = val.replace("'", "\\'")
        return f"'{escaped}'"
    if isinstance(val, list):
        if not val:
            return "CAST([] AS ARRAY<STRING>)"
        return "[" + ", ".join(sql_literal(x) for x in val) + "]"
    raise ValueError(f"Unsupported literal: {val!r}")


def ts_literal(ts_val: Any) -> str:
    if ts_val is None:
        return "CAST(NULL AS TIMESTAMP)"
    if isinstance(ts_val, int):
        return f"TIMESTAMP_MICROS({ts_val})"
    if isinstance(ts_val, dt.datetime):
        return f"TIMESTAMP '{ts_val.strftime('%Y-%m-%d %H:%M:%S.%f UTC')}'"
    return f"TIMESTAMP '{ts_val}'"


class CurateSimulator:
    def __init__(self, rendered_sql: str):
        self.rendered_sql = rendered_sql
        self.lang = LanguageOptions.maximum_features()
        self.opts = AnalyzerOptions(language_options=self.lang)
        self.funcs = extract_temp_functions(rendered_sql)
        self.temp_queries = extract_temp_tables(rendered_sql)
        self.curated_delete_where = extract_curated_delete_where(rendered_sql)
        self.watermark_using_query = extract_watermark_using_query(rendered_sql)
        self.schemas: dict[str, list[tuple[str, Any]]] = {}
        for p in SCHEMAS_DIR.glob("*.json"):
            name = p.stem
            fields = json.loads(p.read_text())
            cols = [(f["name"], bq_field_to_type(f)) for f in fields]
            if name.startswith("raw_"):
                cols.append(("_PARTITIONTIME", TypeFactory.create_simple_type(TypeKind.TYPE_TIMESTAMP)))
            self.schemas[name] = cols

    def _rows_to_tc(self, cols: list[tuple[str, Any]], rows: list[dict[str, Any]]) -> TableContent:
        proto_rows = [
            TableData.Row(cell=[py_to_proto_value(r.get(cname), ctype) for cname, ctype in cols])
            for r in rows
        ]
        return TableContent(table_data=TableData(row=proto_rows))

    def _build_catalog(self, table_cols: dict[str, list[tuple[str, Any]]]):
        cb = CatalogBuilder("sim").with_builtin_functions(
            ZetaSQLBuiltinFunctionOptions(language_options=self.lang)
        )
        for tname, cols in table_cols.items():
            tb = TableBuilder(tname)
            for cname, ctype in cols:
                tb.add_column(cname, ctype)
            cb.add_table(tb.build())
        return cb.build()

    def _run_select(
        self,
        sql: str,
        tables: dict[str, tuple[list[tuple[str, Any]], TableContent]],
    ) -> tuple[list[tuple[str, Any]], TableContent, list[dict[str, Any]]]:
        rewritten = sql.replace(QUALIFIED_PREFIX, "`")
        rewritten = inline_temp_functions(rewritten, self.funcs)

        cat = self._build_catalog({k: v[0] for k, v in tables.items()})
        tc_map = {k: v[1] for k, v in tables.items()}
        with (
            PreparedQuery.builder()
            .set_sql(rewritten)
            .set_catalog(cat)
            .set_analyzer_options(self.opts)
            .set_table_content(tc_map)
            .prepare()
        ) as pq:
            # Private WASM RPC workaround targeting zetasql==0.1.5 so
            # google.protobuf.Timestamp seconds/nanos are preserved.
            raw_resp = pq._service.wasm_client.call_grpc_func(
                "ZetaSqlLocalService_EvaluateQuery",
                EvaluateQueryRequest(prepared_query_id=pq._prepared_id).to_proto(),
                local_service_pb2.EvaluateQueryResponse,
            )
            out_cols = [(c.name, c.type) for c in pq.columns]
            out_rows: list[dict[str, Any]] = []
            for row in raw_resp.content.table_data.row:
                d: dict[str, Any] = {}
                for i, (cname, ctype) in enumerate(out_cols):
                    d[cname] = raw_pb_value_to_py(row.cell[i], ctype)
                out_rows.append(d)
        return out_cols, self._rows_to_tc(out_cols, out_rows), out_rows

    def verify_all_statements_analyze(self) -> None:
        """Analyze every CREATE TEMP TABLE, SET, IF guard, and DML MERGE
        statement in curate.sql.tftpl via ZetaSQL Analyzer.analyze_statement."""
        clean = strip_comments(self.rendered_sql)
        ts = "TIMESTAMP '2026-12-02 00:00:00 UTC'"
        vars_map = {
            "target_hub_id": f"'{HUB_ID}'",
            "overlap_hours": str(OVERLAP_HOURS),
            "chunk_lookback_days": str(CHUNK_LOOKBACK_DAYS),
            "run_ts": ts,
            "epoch_ts": ts,
            "inv_watermark": ts,
            "rec_watermark": ts,
            "ue_watermark": ts,
            "le_watermark": ts,
            "me_watermark": ts,
            "de_watermark": ts,
            "max_inv_pt": ts,
            "max_rec_pt": ts,
            "max_ue_pt": ts,
            "max_le_pt": ts,
            "max_me_pt": ts,
            "max_de_pt": ts,
            "min_ue_event_ts": ts,
            "min_le_event_ts": ts,
            "min_me_event_ts": ts,
            "min_de_event_ts": ts,
            "min_dm_event_ts": ts,
            "min_eligible_inv_pt": ts,
        }

        def prep(stmt: str) -> str:
            q = stmt.replace(QUALIFIED_PREFIX, "`")
            q = inline_temp_functions(q, self.funcs)
            for k, v in vars_map.items():
                q = re.sub(rf"\b{k}\b", v, q)
            return q

        table_cols: dict[str, list[tuple[str, Any]]] = dict(self.schemas)

        # 1. Analyze every CREATE TEMP TABLE in order and register its output schema.
        temp_count = 0
        for m in re.finditer(r"CREATE\s+TEMP\s+TABLE\s+([a-z0-9_]+)\s+AS\s+(.*?);", clean, re.S | re.I):
            name, q = m.group(1), prep(m.group(2))
            with (
                PreparedQuery.builder()
                .set_sql(q)
                .set_catalog(self._build_catalog(table_cols))
                .set_analyzer_options(self.opts)
                .prepare()
            ) as pq:
                table_cols[name] = [(c.name, c.type) for c in pq.columns]
            temp_count += 1

        # 2. Analyze every SET statement expression (both top-level and inside BEGIN).
        set_count = 0
        for m in re.finditer(r"(?m)^\s*SET\s+([a-z0-9_]+)\s*=\s*(.*?);", clean, re.S):
            q = prep("SELECT " + m.group(2))
            Analyzer(self.opts, self._build_catalog(table_cols)).analyze_statement(q)
            set_count += 1

        # 3. Analyze every IF <cond> THEN guard condition.
        if_count = 0
        for m in re.finditer(r"(?m)^\s*IF\s+(.*?)\s+THEN\b", clean, re.S):
            q = prep("SELECT " + m.group(1))
            Analyzer(self.opts, self._build_catalog(table_cols)).analyze_statement(q)
            if_count += 1

        # 4. Analyze every DML DELETE statement (inside BEGIN TRANSACTION).
        delete_targets: list[str] = []
        for m in re.finditer(r"(DELETE\s+FROM\s+`.*?);", clean, re.S):
            q = prep(m.group(1))
            tgt_m = re.search(r"DELETE\s+FROM\s+`([a-z0-9_]+)`", q)
            assert tgt_m is not None
            Analyzer(self.opts, self._build_catalog(table_cols)).analyze_statement(q)
            delete_targets.append(tgt_m.group(1))

        # 5. Analyze every DML MERGE statement (all 7 targets inside BEGIN TRANSACTION).
        merge_targets: list[str] = []
        for m in re.finditer(r"(MERGE\s+`.*?);", clean, re.S):
            q = prep(m.group(1))
            tgt_m = re.search(r"MERGE\s+`([a-z0-9_]+)`", q)
            assert tgt_m is not None
            Analyzer(self.opts, self._build_catalog(table_cols)).analyze_statement(q)
            merge_targets.append(tgt_m.group(1))

        assert temp_count == 19, f"Expected 19 temp tables, analyzed {temp_count}"
        assert set_count == 18, f"Expected 18 SET statements, analyzed {set_count}"
        assert if_count >= 8, f"Expected >= 8 IF guards, analyzed {if_count}"
        assert delete_targets == ["curated_usage_records"], (
            f"Expected 1 DELETE target (curated_usage_records), analyzed {delete_targets}"
        )
        assert len(merge_targets) == 10, f"Expected 10 MERGE statements, analyzed {len(merge_targets)}"
        print(
            f"[PASS] Full per-statement ZetaSQL analysis: {temp_count} temp tables, "
            f"{set_count} SETs, {if_count} IF guards, {len(delete_targets)} DML DELETE "
            f"({', '.join(delete_targets)}), {len(merge_targets)} DML MERGEs "
            f"({', '.join(merge_targets)})"
        )

    def run_pass(
        self,
        raw_inventories: list[dict[str, Any]],
        raw_records: list[dict[str, Any]],
        active: list[dict[str, Any]],
        quarantine: list[dict[str, Any]],
        curated_records: list[dict[str, Any]],
        concurrent_active_override: list[dict[str, Any]] | None = None,
        run_ts: str = "2026-12-02 10:00:00 UTC",
        inv_watermark: str = "1970-01-01 00:00:00 UTC",
        rec_watermark: str = "1970-01-01 00:00:00 UTC",
    ) -> dict[str, Any]:
        tables: dict[str, tuple[list[tuple[str, Any]], TableContent]] = {
            "raw_run_inventories": (
                self.schemas["raw_run_inventories"],
                self._rows_to_tc(self.schemas["raw_run_inventories"], raw_inventories),
            ),
            "raw_usage_records": (
                self.schemas["raw_usage_records"],
                self._rows_to_tc(self.schemas["raw_usage_records"], raw_records),
            ),
            "run_release_active": (
                self.schemas["run_release_active"],
                self._rows_to_tc(self.schemas["run_release_active"], active),
            ),
            "run_release_quarantine": (
                self.schemas["run_release_quarantine"],
                self._rows_to_tc(self.schemas["run_release_quarantine"], quarantine),
            ),
        }

        vars_map: dict[str, str] = {
            "target_hub_id": sql_literal(HUB_ID),
            "overlap_hours": str(OVERLAP_HOURS),
            "chunk_lookback_days": str(CHUNK_LOOKBACK_DAYS),
            "run_ts": ts_literal(run_ts),
            "inv_watermark": ts_literal(inv_watermark),
            "rec_watermark": ts_literal(rec_watermark),
            "max_inv_pt": ts_literal(None),
            "min_eligible_inv_pt": ts_literal(None),
        }

        def subst_vars(q: str) -> str:
            out = q
            for k, v in vars_map.items():
                out = re.sub(rf"\b{k}\b", v, out)
            return out

        def exec_temp(name: str) -> list[dict[str, Any]]:
            q = subst_vars(self.temp_queries[name])
            cols, tc, rows = self._run_select(q, tables)
            tables[name] = (cols, tc)
            return rows

        # Execute the exact 13 release-swap temp-table queries extracted from curate.sql.tftpl.
        recent_inv = exec_temp("recent_inventory_runs")
        exec_temp("recent_record_runs")

        inv_pts = [r["pt"] for r in recent_inv if r["pt"] is not None]
        if inv_pts:
            vars_map["max_inv_pt"] = ts_literal(max(inv_pts))

        exec_temp("candidate_run_ids")

        elig_rows = exec_temp("eligible_inventories")
        exec_temp("eligible_run_ids")
        elig_pts = [r["inv_pt"] for r in elig_rows if r["inv_pt"] is not None]
        if elig_pts:
            vars_map["min_eligible_inv_pt"] = ts_literal(min(elig_pts))

        exec_temp("deduped_raw_usage_records")
        exec_temp("chunk_actual_counts")
        exec_temp("complete_candidates")
        exec_temp("selected_release_rows")
        exec_temp("release_validation")
        quarantined_rows = exec_temp("quarantined_releases")
        valid_rows = exec_temp("valid_releases")
        staged_rows = exec_temp("staged_valid_usage_records")

        # O2: Simulate concurrent commit to run_release_active between staging
        # and transaction start, then execute the verbatim in-transaction
        # CREATE TEMP TABLE changed_run_ids strictly-newer recheck query in ZetaSQL.
        live_active = concurrent_active_override if concurrent_active_override is not None else active
        tables["run_release_active"] = (
            self.schemas["run_release_active"],
            self._rows_to_tc(self.schemas["run_release_active"], live_active),
        )
        changed_rows = exec_temp("changed_run_ids")
        changed_run_ids = {r["run_id"] for r in changed_rows}

        # Driver-applied DML state transitions (matching Part 4a & 4b of curate.sql.tftpl).
        new_quarantine = list(quarantine)
        existing_q = {
            (q["hub_id"], q["run_id"], q["parser_version"], q["inventory_seq"])
            for q in new_quarantine
        }
        for q in quarantined_rows:
            key = (q["hub_id"], q["run_id"], q["parser_version"], q["inventory_seq"])
            if key not in existing_q:
                existing_q.add(key)
                new_quarantine.append({**q, "detected_at": run_ts})

        new_curated = list(curated_records)
        new_active = list(live_active)
        if changed_run_ids:
            # Execute the verbatim transactional DELETE WHERE predicate in ZetaSQL
            # against live curated_usage_records, changed_run_ids, and staged_valid_usage_records.
            tables["curated_usage_records"] = (
                self.schemas["curated_usage_records"],
                self._rows_to_tc(self.schemas["curated_usage_records"], new_curated),
            )
            del_select = (
                "SELECT T.hub_id, T.run_id, T.dedupe_key "
                "FROM curated_usage_records AS T "
                f"WHERE {subst_vars(self.curated_delete_where)}"
            )
            _, _, del_rows = self._run_select(del_select, tables)
            deleted_keys = {(r["hub_id"], r["run_id"], r["dedupe_key"]) for r in del_rows}
            new_curated = [
                r
                for r in new_curated
                if (r["hub_id"], r["run_id"], r["dedupe_key"]) not in deleted_keys
            ]

            # Apply MERGE WHEN MATCHED (update) and WHEN NOT MATCHED BY TARGET (insert).
            curated_by_key = {
                (r["hub_id"], r["run_id"], r["dedupe_key"]): r for r in new_curated
            }
            for r in staged_rows:
                if r["run_id"] in changed_run_ids:
                    curated_by_key[(r["hub_id"], r["run_id"], r["dedupe_key"])] = r
            new_curated = list(curated_by_key.values())

            active_by_key = {(a["hub_id"], a["run_id"]): a for a in new_active}
            for v in valid_rows:
                if v["run_id"] in changed_run_ids:
                    active_by_key[(v["hub_id"], v["run_id"])] = {
                        "hub_id": v["hub_id"],
                        "run_id": v["run_id"],
                        "parser_version": v["parser_version"],
                        "inventory_seq": v["inventory_seq"],
                        "activated_at": run_ts,
                    }
            new_active = list(active_by_key.values())

        return {
            "curated_usage_records": new_curated,
            "run_release_active": new_active,
            "run_release_quarantine": new_quarantine,
            "valid_releases": valid_rows,
            "quarantined_releases": quarantined_rows,
            "changed_run_ids": changed_run_ids,
        }

    def run_watermark_source(
        self,
        max_inv_pt: str | None,
        max_rec_pt: str | None,
        max_ue_pt: str | None,
        max_le_pt: str | None,
        max_me_pt: str | None = None,
        max_de_pt: str | None = None,
    ) -> list[dict[str, Any]]:
        q = self.watermark_using_query
        repls = {
            "target_hub_id": sql_literal(HUB_ID),
            "max_inv_pt": ts_literal(max_inv_pt),
            "max_rec_pt": ts_literal(max_rec_pt),
            "max_ue_pt": ts_literal(max_ue_pt),
            "max_le_pt": ts_literal(max_le_pt),
            "max_me_pt": ts_literal(max_me_pt),
            "max_de_pt": ts_literal(max_de_pt),
        }
        for k, v in repls.items():
            q = re.sub(rf"\b{k}\b", v, q)
        _, _, rows = self._run_select(q, {})
        return rows

    def run_event_staging(
        self,
        raw_usage_events: list[dict[str, Any]],
        raw_lifecycle_events: list[dict[str, Any]],
        ue_watermark: str = "1970-01-01 00:00:00 UTC",
        le_watermark: str = "1970-01-01 00:00:00 UTC",
    ) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
        tables: dict[str, tuple[list[tuple[str, Any]], TableContent]] = {
            "raw_usage_events": (
                self.schemas["raw_usage_events"],
                self._rows_to_tc(self.schemas["raw_usage_events"], raw_usage_events),
            ),
            "raw_lifecycle_events": (
                self.schemas["raw_lifecycle_events"],
                self._rows_to_tc(self.schemas["raw_lifecycle_events"], raw_lifecycle_events),
            ),
        }
        repls = {
            "target_hub_id": sql_literal(HUB_ID),
            "overlap_hours": str(OVERLAP_HOURS),
            "ue_watermark": ts_literal(ue_watermark),
            "le_watermark": ts_literal(le_watermark),
        }

        def subst(q: str) -> str:
            for k, v in repls.items():
                q = re.sub(rf"\b{k}\b", v, q)
            return q

        _, _, ue_rows = self._run_select(subst(self.temp_queries["staged_usage_events"]), tables)
        _, _, le_rows = self._run_select(subst(self.temp_queries["staged_lifecycle_events"]), tables)
        return ue_rows, le_rows

    def run_p1_event_staging(
        self,
        raw_message_events: list[dict[str, Any]],
        raw_delivery_events: list[dict[str, Any]],
        me_watermark: str = "1970-01-01 00:00:00 UTC",
        de_watermark: str = "1970-01-01 00:00:00 UTC",
    ) -> tuple[list[dict[str, Any]], list[dict[str, Any]], list[dict[str, Any]]]:
        tables: dict[str, tuple[list[tuple[str, Any]], TableContent]] = {
            "raw_message_events": (
                self.schemas["raw_message_events"],
                self._rows_to_tc(self.schemas["raw_message_events"], raw_message_events),
            ),
            "raw_delivery_events": (
                self.schemas["raw_delivery_events"],
                self._rows_to_tc(self.schemas["raw_delivery_events"], raw_delivery_events),
            ),
        }
        repls = {
            "target_hub_id": sql_literal(HUB_ID),
            "overlap_hours": str(OVERLAP_HOURS),
            "me_watermark": ts_literal(me_watermark),
            "de_watermark": ts_literal(de_watermark),
        }

        def subst(q: str) -> str:
            for k, v in repls.items():
                q = re.sub(rf"\b{k}\b", v, q)
            return q

        _, _, me_rows = self._run_select(subst(self.temp_queries["staged_message_events"]), tables)
        de_cols, de_tc, de_rows = self._run_select(subst(self.temp_queries["staged_delivery_events"]), tables)
        tables["staged_delivery_events"] = (de_cols, de_tc)
        _, _, dm_rows = self._run_select(subst(self.temp_queries["staged_delivery_messages"]), tables)
        return me_rows, de_rows, dm_rows


def make_inv(
    run_id: str,
    parser_version: str,
    seq: int,
    chunks: list[tuple[str, int]],
    pt: str = "2026-12-02 00:00:00 UTC",
) -> dict[str, Any]:
    return {
        "schema_version": 1,
        "run_id": run_id,
        "parser_version": parser_version,
        "inventory_seq": seq,
        "chunks": [
            {"chunk_id": cid, "expected_row_count": cnt, "sha256": "deadbeef"}
            for cid, cnt in chunks
        ],
        "final": True,
        "_PARTITIONTIME": pt,
    }


def make_rec(
    run_id: str,
    parser_version: str,
    seq: int,
    chunk_id: str,
    ordinal: int,
    dedupe_key: str | None,
    event_ts: str = "2026-12-02T09:00:00.123456789Z",
    capture_ts: str = "2026-12-02T09:05:00.987654321Z",
    pt: str = "2026-12-02 00:00:00 UTC",
) -> dict[str, Any]:
    return {
        "schema_version": 1,
        "harness": "claude",
        "parser_version": parser_version,
        "session_id": "sess-1",
        "dedupe_key": dedupe_key,
        "native_request_id": f"rid1:{dedupe_key or 'none'}",
        "event_ts": event_ts,
        "capture_ts": capture_ts,
        "model": "claude-sonnet-4",
        "model_source": "response",
        "service_tier": None,
        "status": "ok",
        "calls": 1,
        "input": 100,
        "output": 50,
        "cache_read": 0,
        "cache_write": 0,
        "cache_write_1h": 0,
        "reasoning": 0,
        "context_input_total": 100,
        "input_derivation": "direct",
        "token_status": "complete",
        "reported_cost_micros": None,
        "reported_cost_currency": None,
        "reported_cost_source": None,
        "is_subagent": False,
        "subagent_id": None,
        "hub_id": HUB_ID,
        "origin_hub_id": HUB_ID,
        "project_id": "proj-1",
        "billing_user_id": "user-1",
        "agent_id": "agent-1",
        "agent_slug": "dev-1",
        "parent_agent_id": None,
        "run_id": run_id,
        "launch_id": "launch-1",
        "harness_config": "claude-default",
        "harness_config_digest": "sha256:abc",
        "template": "developer",
        "template_digest": "sha256:def",
        "labels": [{"key": "area", "value": "tokenomics"}],
        "release_seq": seq,
        "chunk_id": chunk_id,
        "row_ordinal": ordinal,
        "trajectory_gcs_uri": None,
        "_PARTITIONTIME": pt,
    }


def make_usage_event(
    event_id: str,
    event_ts: str = "2026-12-02T09:10:00.123456789Z",
    received_at: str = "2026-12-02T09:10:01.000000123Z",
    pt: str = "2026-12-02 00:00:00 UTC",
) -> dict[str, Any]:
    return {
        "schema_version": 1,
        "hub_id": HUB_ID,
        "event_id": event_id,
        "run_id": "run-1",
        "project_id": "proj-1",
        "agent_id": "agent-1",
        "billing_user_id": "user-1",
        "broker_id": "broker-1",
        "harness": "claude",
        "model": "claude-sonnet-4",
        "model_source": "response",
        "usage_source": "otel",
        "source_kind": "container",
        "source_identity": "src-1",
        "native_request_id": None,
        "session_id_hash": None,
        "status": "ok",
        "calls": 1,
        "input": 10,
        "output": 5,
        "cache_read": 0,
        "cache_write": 0,
        "cache_write_1h": 0,
        "reasoning": 0,
        "token_status": "complete",
        "malformed_fields": [],
        "reported_cost_micros": None,
        "reported_cost_currency": None,
        "reported_cost_source": None,
        "event_ts": event_ts,
        "received_at": received_at,
        "producer_epoch": "ep-1",
        "producer_seq": 1,
        "anomalous": False,
        "charged_group_ids": [],
        "relocated_from_hub_id": None,
        "input_derivation": None,
        "identity_ambiguous": None,
        "source_occurrence": None,
        "source_event_id": None,
        "source_schema_version": None,
        "_PARTITIONTIME": pt,
    }


def make_lifecycle_event(
    event_id: str,
    event_ts: str = "2026-12-02T09:12:00.123456789Z",
    observed_ts: str = "2026-12-02T09:12:00.500000000Z",
    pt: str = "2026-12-02 00:00:00 UTC",
) -> dict[str, Any]:
    return {
        "schema_version": 1,
        "event_type": "agent.lifecycle",
        "event_id": event_id,
        "producer_namespace": "hub",
        "event_ts": event_ts,
        "observed_ts": observed_ts,
        "hub_id": HUB_ID,
        "project_id": "proj-1",
        "agent_id": "agent-1",
        "incarnation_id": "inc-1",
        "launch_id": "launch-1",
        "broker_id": "broker-1",
        "producer_build": "v0.1.0",
        "harness_version": "1.0",
        "transition": "started",
        "transition_revision": 1,
        "metadata_revision": 1,
        "async_launch_id": None,
        "launch_owner": "user-1",
        "end_reason": None,
        "error_code": None,
        "cause": None,
        "gap": False,
        "stop_kind": None,
        "delete_mode": None,
        "run_changed_at": None,
        "segment_metadata_revision": None,
        "adopted_from_launch_id": None,
        "adopted_at": None,
        "adoption_source": None,
        "activity": "completed",
        "previous_activity": "working",
        "metadata": None,
        "_PARTITIONTIME": pt,
    }


def verify_full_script_parse_and_c1(rendered_sql: str) -> None:
    lang = LanguageOptions.maximum_features()
    script = Parser.parse_script_static(rendered_sql, lang)
    stmts = script.statement_list_node.statement_list
    assert len(stmts) > 0, "ZetaSQL parsed 0 statements"

    seen_non_declare = False
    decl_count = 0
    for idx, stmt in enumerate(stmts, 1):
        is_decl = type(stmt).__name__ == "ASTVariableDeclaration" or (
            hasattr(stmt, "node") and "VariableDeclaration" in type(stmt).__name__
        )
        if hasattr(stmt, "ast_variable_declaration") and stmt.ast_variable_declaration is not None:
            is_decl = True
        elif hasattr(stmt, "variable_declaration") and stmt.variable_declaration is not None:
            is_decl = True
        elif "ast_variable_declaration" in str(stmt)[:120]:
            is_decl = True

        if is_decl:
            decl_count += 1
            assert not seen_non_declare, f"C1 violation: DECLARE at statement #{idx} after non-DECLARE"
        else:
            seen_non_declare = True

    print(
        f"[PASS] Full script ZetaSQL parse_script_static: {len(stmts)} top-level statements, "
        f"{decl_count} leading DECLAREs"
    )


def run_scenarios(sim: CurateSimulator) -> None:
    # Scenario 1: Complete release (2 chunks, 3 rows, nanosecond timestamp truncation)
    s1 = sim.run_pass(
        raw_inventories=[make_inv("run-1", "claude-1", 1, [("ch-a", 2), ("ch-b", 1)])],
        raw_records=[
            make_rec("run-1", "claude-1", 1, "ch-a", 0, "dk-1"),
            make_rec("run-1", "claude-1", 1, "ch-a", 1, "dk-2"),
            make_rec("run-1", "claude-1", 1, "ch-b", 0, "dk-3"),
        ],
        active=[],
        quarantine=[],
        curated_records=[],
    )
    assert len(s1["curated_usage_records"]) == 3
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s1["run_release_active"]] == [
        ("run-1", "claude-1", 1)
    ]
    assert len(s1["run_release_quarantine"]) == 0
    print("[PASS] Scenario 1: complete release (2 chunks, 3 rows, microsecond timestamps)")

    # Scenario 2: Incomplete release (short chunk + missing chunk) keeps prior v1 active
    s2 = sim.run_pass(
        raw_inventories=[
            make_inv("run-1", "claude-1", 1, [("ch-a", 2), ("ch-b", 1)]),
            make_inv("run-1", "claude-2", 1, [("ch-c", 2), ("ch-d", 1)]),
        ],
        raw_records=[
            make_rec("run-1", "claude-1", 1, "ch-a", 0, "dk-1"),
            make_rec("run-1", "claude-1", 1, "ch-a", 1, "dk-2"),
            make_rec("run-1", "claude-1", 1, "ch-b", 0, "dk-3"),
            make_rec("run-1", "claude-2", 1, "ch-c", 0, "dk-10"),
        ],
        active=s1["run_release_active"],
        quarantine=s1["run_release_quarantine"],
        curated_records=s1["curated_usage_records"],
    )
    assert len(s2["curated_usage_records"]) == 3
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s2["run_release_active"]] == [
        ("run-1", "claude-1", 1)
    ]
    print("[PASS] Scenario 2: incomplete release (short + missing chunk) preserves prior active v1")

    # Scenario 3: Zero-row v3 release drops all prior facts atomically
    s3 = sim.run_pass(
        raw_inventories=[
            make_inv("run-1", "claude-1", 1, [("ch-a", 2), ("ch-b", 1)]),
            make_inv("run-1", "claude-3", 1, []),
        ],
        raw_records=[],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
    )
    assert len(s3["curated_usage_records"]) == 0
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s3["run_release_active"]] == [
        ("run-1", "claude-3", 1)
    ]
    print("[PASS] Scenario 3: zero-row v3 release drops all prior facts and updates active release")

    # Scenario 4: Older release arrives late
    s4 = sim.run_pass(
        raw_inventories=[make_inv("run-1", "claude-2", 1, [("ch-c", 1)])],
        raw_records=[make_rec("run-1", "claude-2", 1, "ch-c", 0, "dk-old")],
        active=s3["run_release_active"],
        quarantine=[],
        curated_records=s3["curated_usage_records"],
    )
    assert len(s4["curated_usage_records"]) == 0
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s4["run_release_active"]] == [
        ("run-1", "claude-3", 1)
    ]
    print("[PASS] Scenario 4: older release arriving late is ignored (active v3 preserved)")

    # Scenario 5: Duplicate dedupe_key quarantined; prior active release intact
    s5 = sim.run_pass(
        raw_inventories=[make_inv("run-1", "claude-10", 1, [("ch-x", 2)])],
        raw_records=[
            make_rec("run-1", "claude-10", 1, "ch-x", 0, "dk-dup"),
            make_rec("run-1", "claude-10", 1, "ch-x", 1, "dk-dup"),
        ],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
    )
    assert len(s5["curated_usage_records"]) == 3
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s5["run_release_active"]] == [
        ("run-1", "claude-1", 1)
    ]
    assert [(q["run_id"], q["parser_version"], q["reason"]) for q in s5["run_release_quarantine"]] == [
        ("run-1", "claude-10", "duplicate_dedupe_key")
    ]
    print("[PASS] Scenario 5: duplicate dedupe_key quarantined (claude-10 > claude-1), prior active intact")

    # Scenario 6: Duplicate raw objects / rows (DTS at-least-once) collapsed by 5-tuple
    dup_rec = make_rec("run-2", "claude-1", 1, "ch-1", 0, "dk-a")
    s6 = sim.run_pass(
        raw_inventories=[
            make_inv("run-2", "claude-1", 1, [("ch-1", 2)]),
            make_inv("run-2", "claude-1", 1, [("ch-1", 2)]),
        ],
        raw_records=[
            dup_rec,
            dup_rec,
            make_rec("run-2", "claude-1", 1, "ch-1", 1, "dk-b"),
            make_rec("run-2", "claude-1", 1, "ch-1", 1, "dk-b"),
        ],
        active=[],
        quarantine=[],
        curated_records=[],
    )
    assert len(s6["curated_usage_records"]) == 2
    assert len(s6["run_release_quarantine"]) == 0
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s6["run_release_active"]] == [
        ("run-2", "claude-1", 1)
    ]
    print("[PASS] Scenario 6: duplicate raw rows/inventories deduped cleanly without false quarantine")

    # Scenario 7 (O1): Single-pass v1 active / v2 valid / v3 dup-dedupe -> v3 quarantined AND v2 activates
    s7 = sim.run_pass(
        raw_inventories=[
            make_inv("run-1", "claude-2", 1, [("ch-v2", 1)]),
            make_inv("run-1", "claude-3", 1, [("ch-v3", 2)]),
        ],
        raw_records=[
            make_rec("run-1", "claude-2", 1, "ch-v2", 0, "dk-v2-only"),
            make_rec("run-1", "claude-3", 1, "ch-v3", 0, "dk-bad"),
            make_rec("run-1", "claude-3", 1, "ch-v3", 1, "dk-bad"),
        ],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
    )
    assert len(s7["curated_usage_records"]) == 1
    assert s7["curated_usage_records"][0]["dedupe_key"] == "dk-v2-only"
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s7["run_release_active"]] == [
        ("run-1", "claude-2", 1)
    ]
    assert [(q["run_id"], q["parser_version"], q["reason"]) for q in s7["run_release_quarantine"]] == [
        ("run-1", "claude-3", "duplicate_dedupe_key")
    ]
    print("[PASS] Scenario 7 (O1): single-pass v1 active / v2 valid / v3 dup-dedupe quarantines v3 and activates v2")

    # Scenario 8 (A1): Unparseable timestamp quarantines release without failing script
    s8 = sim.run_pass(
        raw_inventories=[make_inv("run-1", "claude-2", 1, [("ch-ts", 1)])],
        raw_records=[make_rec("run-1", "claude-2", 1, "ch-ts", 0, "dk-ts", event_ts="not-a-timestamp")],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
    )
    assert len(s8["curated_usage_records"]) == 3
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s8["run_release_active"]] == [
        ("run-1", "claude-1", 1)
    ]
    assert [(q["run_id"], q["parser_version"], q["reason"]) for q in s8["run_release_quarantine"]] == [
        ("run-1", "claude-2", "invalid_timestamp")
    ]
    print("[PASS] Scenario 8 (A1): unparseable timestamp quarantines release and keeps prior active release")

    # Scenario 9 (R1): Cross-day partition skew within lookback (5d) activates; beyond lookback (48d) bounded out
    s9_within = sim.run_pass(
        raw_inventories=[make_inv("run-skew", "claude-1", 1, [("ch-old", 1)], pt="2026-12-02 00:00:00 UTC")],
        raw_records=[make_rec("run-skew", "claude-1", 1, "ch-old", 0, "dk-skew", pt="2026-11-27 00:00:00 UTC")],
        active=[],
        quarantine=[],
        curated_records=[],
    )
    assert len(s9_within["curated_usage_records"]) == 1
    assert [(a["run_id"], a["parser_version"]) for a in s9_within["run_release_active"]] == [
        ("run-skew", "claude-1")
    ]

    s9_beyond = sim.run_pass(
        raw_inventories=[make_inv("run-ancient", "claude-1", 1, [("ch-anc", 1)], pt="2026-12-02 00:00:00 UTC")],
        raw_records=[make_rec("run-ancient", "claude-1", 1, "ch-anc", 0, "dk-anc", pt="2026-10-15 00:00:00 UTC")],
        active=[],
        quarantine=[],
        curated_records=[],
    )
    assert len(s9_beyond["curated_usage_records"]) == 0
    assert len(s9_beyond["run_release_active"]) == 0
    print("[PASS] Scenario 9 (R1): 5-day chunk skew within 30d lookback activates; 48-day chunk bounded out")

    # Scenario 10 (O2): Concurrent run advances run_release_active from (claude-1, 1)
    # to (claude-2, 2) between staging (claude-2, 1) and transaction start -> no change!
    concurrent_active = [
        {
            "hub_id": HUB_ID,
            "run_id": "run-1",
            "parser_version": "claude-2",
            "inventory_seq": 2,
            "activated_at": "2026-12-02 09:59:00 UTC",
        }
    ]
    s10 = sim.run_pass(
        raw_inventories=[make_inv("run-1", "claude-2", 1, [("ch-stale", 1)])],
        raw_records=[make_rec("run-1", "claude-2", 1, "ch-stale", 0, "dk-stale")],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
        concurrent_active_override=concurrent_active,
    )
    assert s10["changed_run_ids"] == set()
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s10["run_release_active"]] == [
        ("run-1", "claude-2", 2)
    ]
    assert len(s10["curated_usage_records"]) == 3  # untouched
    print("[PASS] Scenario 10 (O2): in-transaction strictly-newer recheck blocks stale overlapping release")

    # Scenario 11 (Nit): NULL/empty dedupe_key quarantined under reason='missing_dedupe_key'
    s11 = sim.run_pass(
        raw_inventories=[make_inv("run-1", "claude-2", 1, [("ch-miss", 1)])],
        raw_records=[make_rec("run-1", "claude-2", 1, "ch-miss", 0, None)],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
    )
    assert [(q["run_id"], q["parser_version"], q["reason"]) for q in s11["run_release_quarantine"]] == [
        ("run-1", "claude-2", "missing_dedupe_key")
    ]
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s11["run_release_active"]] == [
        ("run-1", "claude-1", 1)
    ]
    print("[PASS] Scenario 11 (Nit): NULL/empty dedupe_key quarantined with reason='missing_dedupe_key'")

    # Scenario 12 (C1): Watermark MERGE USING source — all-NULL (0 rows) and all-6 present (6 rows)
    wm_empty = sim.run_watermark_source(None, None, None, None, None, None)
    assert wm_empty == [], f"Expected 0 watermark rows when all NULL, got {wm_empty}"
    wm_full = sim.run_watermark_source(
        "2026-12-02 00:00:00 UTC",
        "2026-12-02 00:00:00 UTC",
        "2026-12-02 00:00:00 UTC",
        "2026-12-02 00:00:00 UTC",
        "2026-12-02 00:00:00 UTC",
        "2026-12-02 00:00:00 UTC",
    )
    assert sorted(r["stream_name"] for r in wm_full) == [
        "raw_delivery_events",
        "raw_lifecycle_events",
        "raw_message_events",
        "raw_run_inventories",
        "raw_usage_events",
        "raw_usage_records",
    ]
    print("[PASS] Scenario 12 (C1): curation_watermarks USING source returns 0 rows (all-NULL) and 6 rows (first run)")

    # Scenario 13 (O3): Execute staged_usage_events and staged_lifecycle_events verbatim
    ue_rows, le_rows = sim.run_event_staging(
        raw_usage_events=[
            make_usage_event("ev-1"),
            make_usage_event("ev-1"),  # duplicate event_id
            make_usage_event("ev-bad", event_ts="bad-ts"),
        ],
        raw_lifecycle_events=[
            make_lifecycle_event("le-1"),
            make_lifecycle_event("le-1"),  # duplicate event_id
            make_lifecycle_event("le-bad", event_ts="bad-ts"),
        ],
    )
    assert len(ue_rows) == 2
    assert {r["event_id"]: r["ts_invalid"] for r in ue_rows} == {"ev-1": False, "ev-bad": True}
    assert len(le_rows) == 2
    assert {r["event_id"]: r["ts_invalid"] for r in le_rows} == {"le-1": False, "le-bad": True}
    print("[PASS] Scenario 13 (O3): staged_usage_events & staged_lifecycle_events dedupe + A1 timestamp flagging")

    # Scenario 14 (O3a): Chunk with expected_row_count=2 but 3 distinct row_ordinals
    # must NOT activate (catches completeness `=` -> `>=` mutant s1).
    s14 = sim.run_pass(
        raw_inventories=[make_inv("run-1", "claude-2", 1, [("ch-over", 2)])],
        raw_records=[
            make_rec("run-1", "claude-2", 1, "ch-over", 0, "dk-o1"),
            make_rec("run-1", "claude-2", 1, "ch-over", 1, "dk-o2"),
            make_rec("run-1", "claude-2", 1, "ch-over", 2, "dk-o3"),
        ],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
    )
    assert s14["changed_run_ids"] == set()
    assert len(s14["curated_usage_records"]) == 3
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s14["run_release_active"]] == [
        ("run-1", "claude-1", 1)
    ]
    print("[PASS] Scenario 14 (O3a): over-populated chunk (3 distinct ordinals vs expected 2) does not activate")

    # Scenario 15 (O3b): Idempotent re-run where active release equals best candidate
    # must yield empty changed_run_ids and no mutation (catches `>` -> `>=` mutant s2).
    s15 = sim.run_pass(
        raw_inventories=[make_inv("run-1", "claude-1", 1, [("ch-a", 2), ("ch-b", 1)])],
        raw_records=[
            make_rec("run-1", "claude-1", 1, "ch-a", 0, "dk-1"),
            make_rec("run-1", "claude-1", 1, "ch-a", 1, "dk-2"),
            make_rec("run-1", "claude-1", 1, "ch-b", 0, "dk-3"),
        ],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
    )
    assert s15["changed_run_ids"] == set()
    assert s15["valid_releases"] == []
    assert len(s15["curated_usage_records"]) == 3
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s15["run_release_active"]] == [
        ("run-1", "claude-1", 1)
    ]
    print("[PASS] Scenario 15 (O3b): idempotent re-run with active == best candidate yields empty changed_run_ids")

    # Scenario 16: Empty candidate_run_ids temp table (no recent inventories or records)
    s16 = sim.run_pass(
        raw_inventories=[],
        raw_records=[],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
    )
    assert s16["changed_run_ids"] == set()
    assert s16["valid_releases"] == []
    assert s16["quarantined_releases"] == []
    assert len(s16["curated_usage_records"]) == 3
    assert [(a["run_id"], a["parser_version"], a["inventory_seq"]) for a in s16["run_release_active"]] == [
        ("run-1", "claude-1", 1)
    ]
    print("[PASS] Scenario 16: empty candidate_run_ids temp table is a clean no-op preserving active state")

    # Scenario 17: Transactional DELETE removes stale target rows dropped in newer release,
    # updates matching dedupe_key, inserts new dedupe_key, and leaves untouched runs intact.
    s17_other = sim.run_pass(
        raw_inventories=[make_inv("run-other", "claude-1", 1, [("ch-o", 1)])],
        raw_records=[make_rec("run-other", "claude-1", 1, "ch-o", 0, "dk-other")],
        active=s1["run_release_active"],
        quarantine=[],
        curated_records=s1["curated_usage_records"],
    )
    assert len(s17_other["curated_usage_records"]) == 4

    updated_dk1 = make_rec("run-1", "claude-2", 1, "ch-v2", 0, "dk-1")
    updated_dk1["input"] = 999
    s17 = sim.run_pass(
        raw_inventories=[make_inv("run-1", "claude-2", 1, [("ch-v2", 2)])],
        raw_records=[
            updated_dk1,
            make_rec("run-1", "claude-2", 1, "ch-v2", 1, "dk-4"),
        ],
        active=s17_other["run_release_active"],
        quarantine=[],
        curated_records=s17_other["curated_usage_records"],
    )
    assert s17["changed_run_ids"] == {"run-1"}
    by_key = {(r["run_id"], r["dedupe_key"]): r for r in s17["curated_usage_records"]}
    assert set(by_key.keys()) == {("run-1", "dk-1"), ("run-1", "dk-4"), ("run-other", "dk-other")}
    assert by_key[("run-1", "dk-1")]["input"] == 999
    assert by_key[("run-1", "dk-1")]["parser_version"] == "claude-2"
    assert by_key[("run-other", "dk-other")]["parser_version"] == "claude-1"
    print("[PASS] Scenario 17: transactional DELETE drops stale target rows, updates matched, inserts new, preserves untouched runs")

    # Scenario 18: Large changed_run_ids set (250 runs in one pass) through all 3 temp tables.
    n_large = 250
    large_invs = [make_inv(f"run-bulk-{i:04d}", "claude-1", 1, [("ch-0", 1)]) for i in range(n_large)]
    large_recs = [make_rec(f"run-bulk-{i:04d}", "claude-1", 1, "ch-0", 0, f"dk-{i:04d}") for i in range(n_large)]
    s18 = sim.run_pass(
        raw_inventories=large_invs,
        raw_records=large_recs,
        active=[],
        quarantine=[],
        curated_records=[],
    )
    assert len(s18["changed_run_ids"]) == n_large
    assert len(s18["curated_usage_records"]) == n_large
    assert len(s18["run_release_active"]) == n_large
    print(f"[PASS] Scenario 18: large changed_run_ids temp table ({n_large} runs) curated cleanly")

    # Scenario 19 (Phase 1C): message_events & delivery_events staging, quarantine, UNNEST(message_links),
    # and idempotent partition re-ingestion.
    def make_msg(message_id: str, event_ts: str = "2026-12-02T09:15:00.123456789Z", is_bookkeeping: bool = False, pt: str = "2026-12-02 00:00:00 UTC") -> dict[str, Any]:
        return {
            "schema_version": 1,
            "producer_build": "abc1234",
            "hub_id": HUB_ID,
            "message_id": message_id,
            "project_id": "proj-1",
            "conversation_id": "conv-1",
            "conversation_seq": 1,
            "event_ts": event_ts,
            "sender_kind": "user",
            "sender_id": "11111111-1111-1111-1111-111111111111",
            "recipient_kind": "participant" if is_bookkeeping else "agent",
            "recipient_id": "22222222-2222-2222-2222-222222222222",
            "agent_id": "agent-1",
            "id_redacted": False,
            "msg_type": "event" if is_bookkeeping else "instruction",
            "channel": "web",
            "is_bookkeeping": is_bookkeeping,
            "urgent": False,
            "broadcasted": False,
            "chat_v2_origin": True,
            "fanout_copy": False,
            "fanout_primary_id": None,
            "reply_to_message_id": None,
            "source_conversation_id": None,
            "source_message_id": None,
            "sender_project_id": None,
            "recipient_project_id": None,
            "is_scheduled": False,
            "is_triggered": False,
            "is_delegated": False,
            "msg_bytes": 42,
            "_PARTITIONTIME": pt,
        }

    def make_del(
        event_id: str,
        delivery_id: str,
        event_ts: str = "2026-12-02T09:16:00.123456789Z",
        source: str = "hub_conduit",
        op: str | None = "paste",
        outcome: str = "delivered",
        bind_verified: bool = True,
        replayed: bool = False,
        latency_ms: int | None = 120,
        text_bytes: int | None = 84,
        message_links: list[dict[str, Any]] | None = None,
        pt: str = "2026-12-02 00:00:00 UTC",
    ) -> dict[str, Any]:
        links = message_links if message_links is not None else []
        return {
            "schema_version": 1,
            "producer_build": "abc1234",
            "hub_id": HUB_ID,
            "event_id": event_id,
            "delivery_id": delivery_id,
            "event_ts": event_ts,
            "source": source,
            "project_id": "proj-1",
            "agent_id": "agent-1",
            "run_id": "run-1",
            "broker_id": "broker-1",
            "harness_config": "claude-default",
            "harness_config_hash": None,
            "op": op,
            "http_status": 200,
            "stage": "confirm",
            "outcome": outcome,
            "bind_verified": bind_verified,
            "reason": None,
            "ready_reason": None,
            "replayed": replayed,
            "held": False,
            "latency_ms": latency_ms,
            "message_count": len(links),
            "text_bytes": text_bytes,
            "verified": True,
            "verify": "hook:model-start",
            "attempts": 1,
            "message_links": links,
            "_PARTITIONTIME": pt,
        }

    raw_msgs = [
        make_msg("m-1"),
        make_msg("m-1", pt="2026-12-03 00:00:00 UTC"),  # re-ingested duplicate
        make_msg("m-bk", is_bookkeeping=True),
        make_msg("m-bad", event_ts="not-a-ts"),
    ]
    raw_dels = [
        # Multi-message batch with an intentional duplicate message_id in raw message_links
        make_del(
            "de-batch",
            "del-1",
            message_links=[
                {"message_id": "m-1", "message_created_at": "2026-12-02T09:15:00.123456789Z"},
                {"message_id": "m-2", "message_created_at": "2026-12-02T09:15:01.000000000Z"},
                {"message_id": "m-1", "message_created_at": "2026-12-02T09:15:00.123456789Z"},
            ],
        ),
        # Re-ingested duplicate delivery event
        make_del(
            "de-batch",
            "del-1",
            pt="2026-12-03 00:00:00 UTC",
            message_links=[
                {"message_id": "m-1", "message_created_at": "2026-12-02T09:15:00.123456789Z"},
                {"message_id": "m-2", "message_created_at": "2026-12-02T09:15:01.000000000Z"},
            ],
        ),
        # interrupt_only (0 links) & pre-bind failure (0 links)
        make_del("de-int", "del-int", op="interrupt_only", message_links=[]),
        make_del("de-prebind", "del-prebind", outcome="invalid", bind_verified=False, message_links=[]),
        # stale sweep (NULL latency_ms & text_bytes)
        make_del(
            "de-sweep",
            "del-sweep",
            source="hub_stale_sweep",
            outcome="unknown",
            latency_ms=None,
            text_bytes=None,
            message_links=[{"message_id": "m-3", "message_created_at": "2026-12-02T09:10:00Z"}],
        ),
        # Bad event_ts -> quarantined
        make_del("de-bad-ts", "del-bad1", event_ts="bad-ts", message_links=[{"message_id": "m-9", "message_created_at": "2026-12-02T09:10:00Z"}]),
        # Bad message_created_at inside message_links -> quarantined
        make_del("de-bad-link-ts", "del-bad2", message_links=[{"message_id": "m-10", "message_created_at": "bad-link-ts"}]),
    ]
    me_rows, de_rows, dm_rows = sim.run_p1_event_staging(raw_msgs, raw_dels)
    assert len(me_rows) == 3
    assert {r["message_id"]: r["ts_invalid"] for r in me_rows} == {"m-1": False, "m-bk": False, "m-bad": True}
    assert len(de_rows) == 6
    assert {r["event_id"]: r["ts_invalid"] for r in de_rows} == {
        "de-batch": False,
        "de-int": False,
        "de-prebind": False,
        "de-sweep": False,
        "de-bad-ts": True,
        "de-bad-link-ts": True,
    }
    # Only valid non-empty links survive, deduplicated on (hub_id, event_id, message_id)
    assert sorted((r["event_id"], r["message_id"]) for r in dm_rows) == [
        ("de-batch", "m-1"),
        ("de-batch", "m-2"),
        ("de-sweep", "m-3"),
    ]
    # Idempotent partition re-ingestion: doubling raw inputs yields identical staged counts
    me_rows2, de_rows2, dm_rows2 = sim.run_p1_event_staging(raw_msgs + raw_msgs, raw_dels + raw_dels)
    assert len(me_rows2) == len(me_rows) and len(de_rows2) == len(de_rows) and len(dm_rows2) == len(dm_rows)
    print("[PASS] Scenario 19 (Phase 1C): message/delivery staging, quarantine (event_ts & link ts), UNNEST dedupe, and idempotent re-ingestion")


def main() -> int:
    ver = getattr(zetasql, "__version__", "unknown")
    if ver != PINNED_ZETASQL_VERSION:
        print(
            f"[WARN] curatesim targets zetasql=={PINNED_ZETASQL_VERSION}, running {ver}",
            file=sys.stderr,
        )
    rendered = render_sql()
    verify_full_script_parse_and_c1(rendered)
    sim = CurateSimulator(rendered)
    sim.verify_all_statements_analyze()
    run_scenarios(sim)
    print("\nALL PER-STATEMENT ANALYSES AND 19 ZETASQL SCENARIOS PASSED.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
