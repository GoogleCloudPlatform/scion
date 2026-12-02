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

"""Offline ZetaSQL parser + reference-evaluator harness for curate.sql.tftpl.

Dev-time verification tool (not a CI dependency). Requires `pip install zetasql`
in a temporary virtualenv (e.g. `/tmp/zetasql-venv`).

What this harness executes vs. parses vs. simulates:
  1. PARSED (real ZetaSQL parser, maximum_features): the entire rendered
     `curate.sql.tftpl` script (all top-level statements), plus an AST check
     that every `DECLARE` precedes all non-`DECLARE` statements (C1).
  2. EXECUTED (real ZetaSQL PreparedQuery reference evaluator): all 12
     release-selection, deduplication, completeness, timestamp-parsing,
     validation, quarantine, and valid-release `CREATE TEMP TABLE ... AS
     <SELECT>` queries extracted verbatim from `curate.sql.tftpl` (zero
     hand-maintained SQL copy).
  3. SIMULATED IN PYTHON (driver): DML `MERGE` statements (`curated_usage_records`
     with `WHEN NOT MATCHED BY SOURCE ... THEN DELETE`, `run_release_active`,
     `run_release_quarantine`) and `BEGIN TRANSACTION ... COMMIT TRANSACTION`,
     because ZetaSQL's `PreparedQuery` executes queries rather than DML/scripts.
"""

from __future__ import annotations

import datetime as dt
import json
import pathlib
import re
import sys
from typing import Any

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


def inline_temp_functions(query: str, funcs: dict[str, tuple[str, str]]) -> str:
    """Inline single-arg TEMP FUNCTION calls into a standalone SELECT for PreparedQuery."""
    out = query
    for fname, (param, body) in funcs.items():
        # Match fname(arg_expr) where arg_expr has no nested parens.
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
        self.lang = LanguageOptions.maximum_features()
        self.opts = AnalyzerOptions(language_options=self.lang)
        self.funcs = extract_temp_functions(rendered_sql)
        self.temp_queries = extract_temp_tables(rendered_sql)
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

    def _run_select(
        self,
        sql: str,
        tables: dict[str, tuple[list[tuple[str, Any]], TableContent]],
    ) -> tuple[list[tuple[str, Any]], TableContent, list[dict[str, Any]]]:
        # Rewrite qualified table references `project.dataset.tbl` -> tbl for the flat SimpleCatalog.
        rewritten = sql.replace(QUALIFIED_PREFIX, "`")
        rewritten = inline_temp_functions(rewritten, self.funcs)

        cb = CatalogBuilder("sim").with_builtin_functions(
            ZetaSQLBuiltinFunctionOptions(language_options=self.lang)
        )
        tc_map: dict[str, TableContent] = {}
        for tname, (cols, tc) in tables.items():
            tb = TableBuilder(tname)
            for cname, ctype in cols:
                tb.add_column(cname, ctype)
            cb.add_table(tb.build())
            tc_map[tname] = tc

        cat = cb.build()
        with (
            PreparedQuery.builder()
            .set_sql(rewritten)
            .set_catalog(cat)
            .set_analyzer_options(self.opts)
            .set_table_content(tc_map)
            .prepare()
        ) as pq:
            # Call the raw WASM EvaluateQuery RPC so google.protobuf.Timestamp
            # seconds/nanos are preserved (zetasql-py 0.1.5 ProtoModel drops them).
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

    def run_pass(
        self,
        raw_inventories: list[dict[str, Any]],
        raw_records: list[dict[str, Any]],
        active: list[dict[str, Any]],
        quarantine: list[dict[str, Any]],
        curated_records: list[dict[str, Any]],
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
            "candidate_run_ids": sql_literal([]),
            "eligible_run_ids": sql_literal([]),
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

        # Execute the exact 12 temp-table queries extracted from curate.sql.tftpl.
        recent_inv = exec_temp("recent_inventory_runs")
        exec_temp("recent_record_runs")

        inv_pts = [r["pt"] for r in recent_inv if r["pt"] is not None]
        if inv_pts:
            max_pt = max(inv_pts)
            vars_map["max_inv_pt"] = ts_literal(
                max_pt.strftime("%Y-%m-%d %H:%M:%S UTC") if isinstance(max_pt, dt.datetime) else str(max_pt)
            )

        cand_rows = exec_temp("candidate_runs")
        vars_map["candidate_run_ids"] = sql_literal([r["run_id"] for r in cand_rows])

        elig_rows = exec_temp("eligible_inventories")
        vars_map["eligible_run_ids"] = sql_literal(sorted({r["run_id"] for r in elig_rows}))
        elig_pts = [r["inv_pt"] for r in elig_rows if r["inv_pt"] is not None]
        if elig_pts:
            min_pt = min(elig_pts)
            vars_map["min_eligible_inv_pt"] = ts_literal(
                min_pt.strftime("%Y-%m-%d %H:%M:%S UTC") if isinstance(min_pt, dt.datetime) else str(min_pt)
            )

        exec_temp("deduped_raw_usage_records")
        exec_temp("chunk_actual_counts")
        exec_temp("complete_candidates")
        exec_temp("selected_release_rows")
        exec_temp("release_validation")
        quarantined_rows = exec_temp("quarantined_releases")
        valid_rows = exec_temp("valid_releases")
        staged_rows = exec_temp("staged_valid_usage_records")

        # Driver-applied MERGE state transitions (matching Part 4a & 4b of curate.sql.tftpl).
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

        changed_run_ids = {v["run_id"] for v in valid_rows}
        new_curated = list(curated_records)
        new_active = list(active)
        if changed_run_ids:
            # MERGE WHEN NOT MATCHED BY SOURCE AND hub_id=HUB_ID AND run_id IN changed_run_ids THEN DELETE
            # + MATCHED UPDATE + NOT MATCHED INSERT
            new_curated = [
                r
                for r in new_curated
                if not (r["hub_id"] == HUB_ID and r["run_id"] in changed_run_ids)
            ]
            new_curated.extend(staged_rows)

            active_by_key = {(a["hub_id"], a["run_id"]): a for a in new_active}
            for v in valid_rows:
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
        }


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
    dedupe_key: str,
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
        "native_request_id": f"rid1:{dedupe_key}",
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


def verify_full_script_parse_and_c1(rendered_sql: str) -> None:
    lang = LanguageOptions.maximum_features()
    script = Parser.parse_script_static(rendered_sql, lang)
    stmts = script.statement_list_node.statement_list
    assert len(stmts) > 0, "ZetaSQL parsed 0 statements"

    # C1: verify all ASTVariableDeclaration nodes appear before any non-DECLARE statement.
    seen_non_declare = False
    decl_count = 0
    for idx, stmt in enumerate(stmts, 1):
        is_decl = type(stmt).__name__ == "ASTVariableDeclaration" or (
            hasattr(stmt, "node") and "VariableDeclaration" in type(stmt).__name__
        )
        # In zetasql-py, ASTStatement is a union wrapper; check variable_declaration_node.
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
        f"{decl_count} leading DECLAREs (C1 verified)"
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
            # claude-2 has only 1 of 2 rows in ch-c, and 0 of 1 in ch-d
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

    # Scenario 4: Older release arrives late (claude-2 arrives while claude-3 is active; also claude-10 > claude-2)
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
            make_inv("run-2", "claude-1", 1, [("ch-1", 2)]),  # duplicate inventory
        ],
        raw_records=[
            dup_rec,
            dup_rec,  # duplicate row from re-loaded object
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

    # Scenario 9 (R1): Cross-day partition skew within lookback (5d) activates; beyond lookback (45d) bounded out
    s9_within = sim.run_pass(
        raw_inventories=[
            make_inv("run-skew", "claude-1", 1, [("ch-old", 1)], pt="2026-12-02 00:00:00 UTC"),
        ],
        raw_records=[
            make_rec("run-skew", "claude-1", 1, "ch-old", 0, "dk-skew", pt="2026-11-27 00:00:00 UTC"),
        ],
        active=[],
        quarantine=[],
        curated_records=[],
    )
    assert len(s9_within["curated_usage_records"]) == 1
    assert [(a["run_id"], a["parser_version"]) for a in s9_within["run_release_active"]] == [
        ("run-skew", "claude-1")
    ]

    s9_beyond = sim.run_pass(
        raw_inventories=[
            make_inv("run-ancient", "claude-1", 1, [("ch-anc", 1)], pt="2026-12-02 00:00:00 UTC"),
        ],
        raw_records=[
            make_rec("run-ancient", "claude-1", 1, "ch-anc", 0, "dk-anc", pt="2026-10-15 00:00:00 UTC"),
        ],
        active=[],
        quarantine=[],
        curated_records=[],
    )
    assert len(s9_beyond["curated_usage_records"]) == 0
    assert len(s9_beyond["run_release_active"]) == 0
    print("[PASS] Scenario 9 (R1): 5-day chunk skew within 30d lookback activates; 48-day chunk bounded out")


def main() -> int:
    rendered = render_sql()
    verify_full_script_parse_and_c1(rendered)
    sim = CurateSimulator(rendered)
    run_scenarios(sim)
    print("\nALL 9 ZETASQL SCENARIOS PASSED.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
