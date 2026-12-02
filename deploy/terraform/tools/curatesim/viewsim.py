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

"""Offline ZetaSQL parser, analyzer, reference-evaluator, and mutation-probe
harness for the P8.2c BigQuery views and usage_source_precedence seed.

Dev-time verification tool (not a CI dependency). Uses the same pinned
`zetasql==0.1.5` virtualenv as `curatesim.py`:

    python3 -m venv /tmp/zetasql-venv
    /tmp/zetasql-venv/bin/pip install -q "zetasql==0.1.5"
    /tmp/zetasql-venv/bin/python deploy/terraform/tools/curatesim/viewsim.py

What this harness parses vs. analyzes vs. executes:
  1. PARSED (real ZetaSQL Parser, maximum_features): all 7 rendered view SQL
     files and the rendered `seed_usage_source_precedence.sql.tftpl` MERGE
     statement.
  2. ANALYZED (real ZetaSQL Analyzer, maximum_features): every view SELECT in
     DAG order against the checked-in schemas and upstream view output schemas,
     plus the `seed_usage_source_precedence.sql.tftpl` DML MERGE statement.
     Asserts exact C7 column names and types on `usage_rows`, and runs a
     mutation probe confirming a non-existent column fails analysis.
  3. EXECUTED (real ZetaSQL PreparedQuery reference evaluator): the precedence
     seed source SELECT and all 7 view SELECTs verbatim over scenario tables
     covering: both tracks present (precedence, no summing), preferred track
     missing (fallback flag), unknown harness default, multi-label run
     (anti-fan-out + EXISTS filtering + NULL vs [] labels), concurrent
     multi-agent task (wall clock vs summed runtime), run without
     activity_changed (NULL task_completed_at) vs first completed, and SCD2
     mid-run label change (current vs history attribution). Also runs mutation
     probes for no-summing, fallback, and anti-fan-out.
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
SQL_DIR = MODULE_DIR / "sql"
SCHEMAS_DIR = MODULE_DIR / "schemas"

PROJECT_ID = "example-project"
DATASET_ID = "scion_analytics_hub_prod_1_abc123"
HUB_ID = "hub-prod-1"
QUALIFIED_PREFIX = f"`{PROJECT_ID}.{DATASET_ID}."

# Views in strict topological dependency order.
VIEW_DAG = [
    "agent_dim_history",
    "agent_runs",
    "usage_rows",
    "agent_dim_current",
    "usage_best",
    "usage_reconciliation",
    "usage_by_task",
]

# Contract C6 exact precedence seed expectations.
EXPECTED_C6_PRECEDENCE = {
    "claude": "t1",
    "copilot": "t1",
    "gemini-cli": "t1",
    "codex": "t2",
    "pi": "t2",
    "muse-code": "t2",
    "grok-build": "t2",
    "antigravity": "t2",
    "opencode": "t2",
}

# Contract C7 exact usage_rows columns and ZetaSQL TypeKinds.
EXPECTED_USAGE_ROWS_SCHEMA = [
    ("hub_id", TypeKind.TYPE_STRING),
    ("track", TypeKind.TYPE_STRING),
    ("row_key", TypeKind.TYPE_STRING),
    ("run_id", TypeKind.TYPE_STRING),
    ("project_id", TypeKind.TYPE_STRING),
    ("agent_id", TypeKind.TYPE_STRING),
    ("billing_user_id", TypeKind.TYPE_STRING),
    ("harness", TypeKind.TYPE_STRING),
    ("harness_config", TypeKind.TYPE_STRING),
    ("model", TypeKind.TYPE_STRING),
    ("service_tier", TypeKind.TYPE_STRING),
    ("event_ts", TypeKind.TYPE_TIMESTAMP),
    ("calls", TypeKind.TYPE_INT64),
    ("input", TypeKind.TYPE_INT64),
    ("output", TypeKind.TYPE_INT64),
    ("cache_read", TypeKind.TYPE_INT64),
    ("cache_write", TypeKind.TYPE_INT64),
    ("cache_write_1h", TypeKind.TYPE_INT64),
    ("reasoning", TypeKind.TYPE_INT64),
    ("context_input_total", TypeKind.TYPE_INT64),
    ("reported_cost_micros", TypeKind.TYPE_INT64),
    ("reported_cost_currency", TypeKind.TYPE_STRING),
]


def render_template(filename: str) -> str:
    raw = (SQL_DIR / filename).read_text()
    rendered = raw.replace("${project_id}", PROJECT_ID).replace("${dataset_id}", DATASET_ID)
    unresolved = re.findall(r"\$\{[^}]+\}", rendered)
    assert not unresolved, f"{filename} has unresolved placeholders: {unresolved}"
    return rendered


def strip_comments(sql: str) -> str:
    return re.sub(r"(?m)--.*$", "", sql)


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


class ViewSimulator:
    def __init__(self):
        self.lang = LanguageOptions.maximum_features()
        self.opts = AnalyzerOptions(language_options=self.lang)
        self.view_sql: dict[str, str] = {
            v: render_template(f"{v}.sql.tftpl") for v in VIEW_DAG
        }
        self.seed_sql: str = render_template("seed_usage_source_precedence.sql.tftpl")
        self.base_schemas: dict[str, list[tuple[str, Any]]] = {}
        for name in (
            "curated_usage_events",
            "curated_usage_records",
            "curated_lifecycle_events",
            "usage_source_precedence",
        ):
            fields = json.loads((SCHEMAS_DIR / f"{name}.json").read_text())
            self.base_schemas[name] = [(f["name"], bq_field_to_type(f)) for f in fields]

    def _build_catalog(self, table_cols: dict[str, list[tuple[str, Any]]]):
        cb = CatalogBuilder("viewsim").with_builtin_functions(
            ZetaSQLBuiltinFunctionOptions(language_options=self.lang)
        )
        for tname, cols in table_cols.items():
            tb = TableBuilder(tname)
            for cname, ctype in cols:
                tb.add_column(cname, ctype)
            cb.add_table(tb.build())
        return cb.build()

    def _rows_to_tc(self, cols: list[tuple[str, Any]], rows: list[dict[str, Any]]) -> TableContent:
        proto_rows = [
            TableData.Row(cell=[py_to_proto_value(r.get(cname), ctype) for cname, ctype in cols])
            for r in rows
        ]
        return TableContent(table_data=TableData(row=proto_rows))

    def _rewrite_qualified(self, sql: str) -> str:
        return sql.replace(QUALIFIED_PREFIX, "`")

    def _run_select(
        self,
        sql: str,
        tables: dict[str, tuple[list[tuple[str, Any]], TableContent]],
    ) -> tuple[list[tuple[str, Any]], TableContent, list[dict[str, Any]]]:
        rewritten = self._rewrite_qualified(sql)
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

    def verify_parse(self) -> None:
        parsed_names: list[str] = []
        for v in VIEW_DAG:
            Parser.parse_statement_static(self.view_sql[v], self.lang)
            parsed_names.append(f"{v}.sql.tftpl")
        Parser.parse_statement_static(self.seed_sql, self.lang)
        parsed_names.append("seed_usage_source_precedence.sql.tftpl")
        print(f"[PASS] PARSED ({len(parsed_names)} statements): {', '.join(parsed_names)}")

    def verify_analyze(self) -> dict[str, list[tuple[str, Any]]]:
        table_cols: dict[str, list[tuple[str, Any]]] = dict(self.base_schemas)

        # Analyze seed MERGE statement against usage_source_precedence schema.
        Analyzer(self.opts, self._build_catalog(table_cols)).analyze_statement(
            self._rewrite_qualified(self.seed_sql)
        )

        # Analyze every view in DAG order and register its exact output schema.
        for v in VIEW_DAG:
            q = self._rewrite_qualified(self.view_sql[v])
            cat = self._build_catalog(table_cols)
            Analyzer(self.opts, cat).analyze_statement(q)
            with (
                PreparedQuery.builder()
                .set_sql(q)
                .set_catalog(cat)
                .set_analyzer_options(self.opts)
                .prepare()
            ) as pq:
                table_cols[v] = [(c.name, c.type) for c in pq.columns]

        # Assert usage_rows output matches contract C7 column list & types verbatim.
        got_usage_rows = [(name, ctype.type_kind) for name, ctype in table_cols["usage_rows"]]
        assert got_usage_rows == EXPECTED_USAGE_ROWS_SCHEMA, (
            f"usage_rows schema mismatch:\n  got:  {got_usage_rows}\n  want: {EXPECTED_USAGE_ROWS_SCHEMA}"
        )

        # Mutation probe: a non-existent column reference MUST fail analysis.
        bad_sql = self._rewrite_qualified(self.view_sql["usage_rows"]).replace(
            "reported_cost_currency\nFROM",
            "reported_cost_currency, nonexistent_column_probe\nFROM",
            1,
        )
        assert "nonexistent_column_probe" in bad_sql
        failed_as_expected = False
        try:
            Analyzer(self.opts, self._build_catalog(self.base_schemas)).analyze_statement(bad_sql)
        except Exception as exc:
            if "nonexistent_column_probe" in str(exc):
                failed_as_expected = True
            else:
                raise
        assert failed_as_expected, "Mutation probe failed: non-existent column did not fail ZetaSQL analysis"

        print(
            f"[PASS] ANALYZED ({len(VIEW_DAG)} views + 1 seed MERGE) against checked-in schemas; "
            f"usage_rows matches C7 ({len(EXPECTED_USAGE_ROWS_SCHEMA)} cols); "
            f"non-existent column mutation probe rejected"
        )
        return table_cols

    def extract_seed_using_query(self) -> str:
        clean = strip_comments(self.seed_sql)
        m = re.search(r"USING\s*\((.*?)\)\s*AS\s+S\b", clean, re.IGNORECASE | re.DOTALL)
        assert m is not None, "Could not extract USING (...) SELECT from seed_usage_source_precedence.sql.tftpl"
        return m.group(1).strip()

    def eval_pipeline(
        self,
        usage_events: list[dict[str, Any]],
        usage_records: list[dict[str, Any]],
        lifecycle_events: list[dict[str, Any]],
        precedence_rows: list[dict[str, Any]],
        sql_overrides: dict[str, str] | None = None,
    ) -> tuple[dict[str, list[dict[str, Any]]], dict[str, tuple[list[tuple[str, Any]], TableContent]]]:
        tables: dict[str, tuple[list[tuple[str, Any]], TableContent]] = {
            "curated_usage_events": (
                self.base_schemas["curated_usage_events"],
                self._rows_to_tc(self.base_schemas["curated_usage_events"], usage_events),
            ),
            "curated_usage_records": (
                self.base_schemas["curated_usage_records"],
                self._rows_to_tc(self.base_schemas["curated_usage_records"], usage_records),
            ),
            "curated_lifecycle_events": (
                self.base_schemas["curated_lifecycle_events"],
                self._rows_to_tc(self.base_schemas["curated_lifecycle_events"], lifecycle_events),
            ),
            "usage_source_precedence": (
                self.base_schemas["usage_source_precedence"],
                self._rows_to_tc(self.base_schemas["usage_source_precedence"], precedence_rows),
            ),
        }
        overrides = sql_overrides or {}
        results: dict[str, list[dict[str, Any]]] = {}
        for v in VIEW_DAG:
            q = overrides.get(v, self.view_sql[v])
            cols, tc, rows = self._run_select(q, tables)
            tables[v] = (cols, tc)
            results[v] = rows
        return results, tables


def make_t1(
    event_id: str,
    run_id: str,
    agent_id: str,
    harness: str,
    model: str,
    event_ts: str,
    input_tok: int,
    output_tok: int,
    project_id: str = "proj-1",
    calls: int = 1,
) -> dict[str, Any]:
    return {
        "schema_version": 1,
        "hub_id": HUB_ID,
        "event_id": event_id,
        "run_id": run_id,
        "project_id": project_id,
        "agent_id": agent_id,
        "billing_user_id": "user-1",
        "broker_id": "broker-1",
        "harness": harness,
        "model": model,
        "model_source": "response",
        "usage_source": "otel",
        "source_kind": "container",
        "source_identity": "src-1",
        "native_request_id": None,
        "session_id_hash": None,
        "status": "ok",
        "calls": calls,
        "input": input_tok,
        "output": output_tok,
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
        "received_at": event_ts,
        "producer_epoch": "ep-1",
        "producer_seq": 1,
        "anomalous": False,
        "charged_group_ids": [],
        "relocated_from_hub_id": None,
    }


def make_t2(
    dedupe_key: str,
    run_id: str,
    agent_id: str,
    harness: str,
    model: str,
    event_ts: str,
    input_tok: int,
    output_tok: int,
    project_id: str = "proj-1",
    harness_config: str = "default-cfg",
    service_tier: str | None = "default",
    calls: int = 1,
) -> dict[str, Any]:
    return {
        "schema_version": 1,
        "harness": harness,
        "parser_version": f"{harness}-1",
        "session_id": "sess-1",
        "dedupe_key": dedupe_key,
        "native_request_id": f"rid1:{dedupe_key}",
        "event_ts": event_ts,
        "capture_ts": event_ts,
        "model": model,
        "model_source": "response",
        "service_tier": service_tier,
        "status": "ok",
        "calls": calls,
        "input": input_tok,
        "output": output_tok,
        "cache_read": 0,
        "cache_write": 0,
        "cache_write_1h": 0,
        "reasoning": 0,
        "context_input_total": input_tok,
        "input_derivation": "direct",
        "token_status": "complete",
        "reported_cost_micros": None,
        "reported_cost_currency": None,
        "reported_cost_source": None,
        "is_subagent": False,
        "subagent_id": None,
        "hub_id": HUB_ID,
        "origin_hub_id": HUB_ID,
        "project_id": project_id,
        "billing_user_id": "user-1",
        "agent_id": agent_id,
        "agent_slug": f"slug-{agent_id}",
        "parent_agent_id": None,
        "run_id": run_id,
        "launch_id": run_id,
        "harness_config": harness_config,
        "harness_config_digest": "sha256:abc",
        "template": "developer",
        "template_digest": "sha256:def",
        "labels": [],
        "release_seq": 1,
        "chunk_id": "chunk-1",
        "row_ordinal": 0,
        "trajectory_gcs_uri": None,
    }


def make_lifecycle(
    event_id: str,
    agent_id: str,
    transition: str,
    transition_revision: int,
    metadata_revision: int,
    event_ts: str,
    launch_id: str | None = None,
    activity: str | None = None,
    previous_activity: str | None = None,
    labels: list[dict[str, str]] | None = None,
    include_metadata: bool = False,
    project_id: str = "proj-1",
    harness: str = "claude",
    harness_config: str = "claude-default",
    template: str = "developer",
) -> dict[str, Any]:
    metadata = None
    if include_metadata:
        metadata = {
            "name": f"Agent {agent_id}",
            "slug": f"slug-{agent_id}",
            "requested_template": template,
            "requested_template_id": f"tpl-{template}",
            "requested_template_hash": "sha256:tpl",
            "requested_model": "claude-sonnet-4",
            "requested_model_alias": "large",
            "harness": harness,
            "harness_config": harness_config,
            "profile": "default",
            "runtime": "docker",
            "creator_principal_type": "user",
            "creator_principal_id": "user-1",
            "parent_agent_id": None,
            "effective_template": template,
            "effective_template_hash": "sha256:tpl",
            "effective_model": "claude-sonnet-4",
            "effective_harness": harness,
            "harness_config_revision": "rev-1",
            "harness_config_source": "builtin",
            "effective_broker_build": "v0.4.0",
            "labels": labels if labels is not None else [],
        }
    return {
        "schema_version": 1,
        "event_type": "agent.lifecycle",
        "event_id": event_id,
        "producer_namespace": f"scion-hub/{HUB_ID}",
        "event_ts": event_ts,
        "observed_ts": event_ts,
        "hub_id": HUB_ID,
        "project_id": project_id,
        "agent_id": agent_id,
        "incarnation_id": "1",
        "launch_id": launch_id,
        "broker_id": "broker-1",
        "producer_build": "v0.4.0",
        "harness_version": "1.0",
        "transition": transition,
        "transition_revision": transition_revision,
        "metadata_revision": metadata_revision,
        "async_launch_id": None,
        "launch_owner": "user-1",
        "end_reason": None,
        "error_code": None,
        "cause": None,
        "gap": None,
        "stop_kind": "stopped" if transition == "stopped" else None,
        "delete_mode": "soft" if transition == "deleted" else None,
        "run_changed_at": None,
        "segment_metadata_revision": None,
        "adopted_from_launch_id": None,
        "adopted_at": None,
        "adoption_source": None,
        "activity": activity,
        "previous_activity": previous_activity,
        "metadata": metadata,
    }


def run_all() -> None:
    if zetasql.__version__ != PINNED_ZETASQL_VERSION:
        raise RuntimeError(
            f"viewsim.py requires zetasql=={PINNED_ZETASQL_VERSION}, found {zetasql.__version__}"
        )

    sim = ViewSimulator()

    # 1. PARSE all SQL files.
    sim.verify_parse()

    # 2. ANALYZE all views + seed MERGE + usage_rows C7 schema + non-existent column probe.
    sim.verify_analyze()

    # 3. EXECUTE seed source SELECT verbatim -> verify exact C6 precedence table.
    _, _, seed_rows = sim._run_select(sim.extract_seed_using_query(), {})
    seed_map = {r["harness"]: r["preferred_track"] for r in seed_rows}
    assert seed_map == EXPECTED_C6_PRECEDENCE, f"Seed mismatch: {seed_map} != {EXPECTED_C6_PRECEDENCE}"
    assert seed_map["claude"] == "t1", "C6 binding decision: claude must be t1"
    print(f"[PASS] EXECUTED seed_usage_source_precedence: {len(seed_rows)} rows match C6 (claude=t1)")

    # Scenario 1: Both tracks present (precedence, no summing) + reconciliation + Claude helper drift.
    s1_t1 = [
        make_t1("e-cl-main", "run-claude", "ag-cl", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 700, 300),
        make_t1("e-cl-help", "run-claude", "ag-cl", "claude", "claude-haiku-4-5", "2026-12-02T10:02:00Z", 150, 50),
        make_t1("e-cx-1", "run-codex", "ag-cx", "codex", "gpt-5-codex", "2026-12-02T10:01:00Z", 400, 100),
    ]
    s1_t2 = [
        # Claude Track 2 has main model (1000 tokens) but excludes helper model (0 tokens).
        make_t2("dk-cl-main", "run-claude", "ag-cl", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 700, 300),
        # Codex Track 2 has 600 tokens vs Track 1's 500 tokens.
        make_t2("dk-cx-1", "run-codex", "ag-cx", "codex", "gpt-5-codex", "2026-12-02T10:01:00Z", 450, 150),
    ]
    res1, _ = sim.eval_pipeline(s1_t1, s1_t2, [], seed_rows)
    best_cl = [r for r in res1["usage_best"] if r["run_id"] == "run-claude"]
    best_cx = [r for r in res1["usage_best"] if r["run_id"] == "run-codex"]
    assert {r["track"] for r in best_cl} == {"t1"}, f"Claude must pick t1 only: {best_cl}"
    assert all(r["source_fallback"] is False for r in best_cl)
    assert sum(r["input"] + r["output"] for r in best_cl) == 1200, "Must NOT sum t1 + t2 for claude"
    assert {r["track"] for r in best_cx} == {"t2"}, f"Codex must pick t2 only: {best_cx}"
    assert all(r["source_fallback"] is False for r in best_cx)
    assert sum(r["input"] + r["output"] for r in best_cx) == 600, "Must NOT sum t1 + t2 for codex"

    recon_by_key = {(r["run_id"], r["model"]): r for r in res1["usage_reconciliation"]}
    cl_main = recon_by_key[("run-claude", "claude-sonnet-4")]
    assert cl_main["t1_total_tokens"] == 1000 and cl_main["t2_total_tokens"] == 1000
    assert cl_main["delta_total_tokens"] == 0 and cl_main["delta_total_tokens_pct"] == 0.0
    assert cl_main["both_tracks_present"] is True
    cl_help = recon_by_key[("run-claude", "claude-haiku-4-5")]
    assert cl_help["t1_total_tokens"] == 200 and cl_help["t2_total_tokens"] == 0
    assert cl_help["delta_total_tokens"] == -200 and cl_help["delta_total_tokens_pct"] == -100.0
    assert cl_help["both_tracks_present"] is False
    cx_rec = recon_by_key[("run-codex", "gpt-5-codex")]
    assert cx_rec["t1_total_tokens"] == 500 and cx_rec["t2_total_tokens"] == 600
    assert cx_rec["delta_total_tokens"] == 100 and abs(cx_rec["delta_total_tokens_pct"] - 20.0) < 1e-9
    print("[PASS] Scenario 1: both tracks present -> precedence honored (claude=t1, codex=t2), no summing, reconciliation delta verified")

    # Scenario 2: Preferred track missing -> single-track fallback with source_fallback=True.
    s2_t1 = [make_t1("e-cx-only", "run-cx-fb", "ag-cx2", "codex", "gpt-5-codex", "2026-12-02T10:01:00Z", 300, 100)]
    s2_t2 = [make_t2("dk-cl-only", "run-cl-fb", "ag-cl2", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 500, 200)]
    res2, _ = sim.eval_pipeline(s2_t1, s2_t2, [], seed_rows)
    by_run2 = {r["run_id"]: r for r in res2["usage_best"]}
    assert by_run2["run-cx-fb"]["track"] == "t1" and by_run2["run-cx-fb"]["preferred_track"] == "t2"
    assert by_run2["run-cx-fb"]["source_fallback"] is True
    assert by_run2["run-cl-fb"]["track"] == "t2" and by_run2["run-cl-fb"]["preferred_track"] == "t1"
    assert by_run2["run-cl-fb"]["source_fallback"] is True
    print("[PASS] Scenario 2: preferred track missing -> fallback track selected with source_fallback=True")

    # Scenario 3: Unknown harness default ('t1') + fallback to 't2' when only t2 present.
    s3_t1 = [make_t1("e-unk-1", "run-unk-both", "ag-u1", "future-harness", "m1", "2026-12-02T10:01:00Z", 100, 50)]
    s3_t2 = [
        make_t2("dk-unk-1", "run-unk-both", "ag-u1", "future-harness", "m1", "2026-12-02T10:01:00Z", 999, 1),
        make_t2("dk-unk-2", "run-unk-t2only", "ag-u2", "future-harness", "m1", "2026-12-02T10:02:00Z", 250, 50),
    ]
    res3, _ = sim.eval_pipeline(s3_t1, s3_t2, [], seed_rows)
    by_run3 = {r["run_id"]: r for r in res3["usage_best"]}
    assert by_run3["run-unk-both"]["track"] == "t1"
    assert by_run3["run-unk-both"]["preferred_track"] == "t1"
    assert by_run3["run-unk-both"]["source_fallback"] is False
    assert by_run3["run-unk-t2only"]["track"] == "t2"
    assert by_run3["run-unk-t2only"]["preferred_track"] == "t1"
    assert by_run3["run-unk-t2only"]["source_fallback"] is True
    print("[PASS] Scenario 3: unknown harness defaults to t1 (no fallback when t1 present, fallback=True when only t2)")

    # Scenario 4: Multi-label run (anti-fan-out) + EXISTS filtering + NULL vs [] labels.
    s4_lc = [
        # Multi-label agent (4 labels).
        make_lifecycle(
            "lc-ml-1", "ag-ml", "created", 1, 1, "2026-12-02T10:00:00Z",
            include_metadata=True,
            labels=[
                {"key": "issue", "value": "ptone/scion#9263"},
                {"key": "area", "value": "tokenomics"},
                {"key": "pr", "value": "ptone/scion#10636"},
                {"key": "team", "value": "core"},
            ],
        ),
        make_lifecycle("lc-ml-2", "ag-ml", "started", 2, 1, "2026-12-02T10:00:10Z", launch_id="run-ml"),
        make_lifecycle("lc-ml-3", "ag-ml", "stopped", 3, 1, "2026-12-02T10:05:10Z", launch_id="run-ml"),
        # Single-label agent with identical usage.
        make_lifecycle(
            "lc-sl-1", "ag-sl", "created", 1, 1, "2026-12-02T10:00:00Z",
            include_metadata=True,
            labels=[{"key": "issue", "value": "ptone/scion#9999"}],
        ),
        make_lifecycle("lc-sl-2", "ag-sl", "started", 2, 1, "2026-12-02T10:00:10Z", launch_id="run-sl"),
        make_lifecycle("lc-sl-3", "ag-sl", "stopped", 3, 1, "2026-12-02T10:05:10Z", launch_id="run-sl"),
        # Empty-labels agent ([]).
        make_lifecycle(
            "lc-empty-1", "ag-empty", "created", 1, 1, "2026-12-02T10:00:00Z",
            include_metadata=True, labels=[],
        ),
    ]
    s4_t1 = [
        make_t1("e-ml-1", "run-ml", "ag-ml", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 600, 400),
        make_t1("e-ml-2", "run-ml", "ag-ml", "claude", "claude-sonnet-4", "2026-12-02T10:02:00Z", 300, 200),
        make_t1("e-sl-1", "run-sl", "ag-sl", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 600, 400),
        make_t1("e-sl-2", "run-sl", "ag-sl", "claude", "claude-sonnet-4", "2026-12-02T10:02:00Z", 300, 200),
        make_t1("e-empty-1", "run-empty", "ag-empty", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 100, 50),
        # Agent with NO lifecycle dim row -> labels is NULL.
        make_t1("e-nodim-1", "run-nodim", "ag-nodim", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 80, 20),
    ]
    res4, tables4 = sim.eval_pipeline(s4_t1, [], s4_lc, seed_rows)
    by_task4 = {r["task_key"]: r for r in res4["usage_by_task"]}
    assert by_task4["ptone/scion#9263"]["total_tokens"] == 1500
    assert by_task4["ptone/scion#9999"]["total_tokens"] == 1500
    assert by_task4["ptone/scion#9263"]["total_tokens"] == by_task4["ptone/scion#9999"]["total_tokens"]
    assert by_task4["ptone/scion#9263"]["summed_agent_runtime_sec"] == 300
    assert by_task4["run:run-empty"]["labels"] == []
    assert by_task4["run:run-nodim"]["labels"] is None

    # Execute EXISTS label filter over usage_by_task verbatim in ZetaSQL.
    _, _, filtered4 = sim._run_select(
        "SELECT task_key, total_tokens FROM `usage_by_task` "
        "WHERE EXISTS (SELECT 1 FROM UNNEST(labels) AS l WHERE l.key = 'area' AND l.value = 'tokenomics')",
        tables4,
    )
    assert filtered4 == [{"task_key": "ptone/scion#9263", "total_tokens": 1500}]
    print("[PASS] Scenario 4: multi-label anti-fan-out (4 labels == 1 label spend), EXISTS filter, and NULL vs [] labels verified")

    # Scenario 5: Concurrent multi-agent task (wall clock vs summed runtime).
    s5_lc = [
        make_lifecycle("lc-a1", "ag-a", "created", 1, 1, "2026-12-02T10:00:00Z", include_metadata=True, labels=[{"key": "issue", "value": "ptone/scion#9263"}]),
        make_lifecycle("lc-a2", "ag-a", "started", 2, 1, "2026-12-02T10:00:00Z", launch_id="run-a"),
        make_lifecycle("lc-a3", "ag-a", "stopped", 3, 1, "2026-12-02T10:10:00Z", launch_id="run-a"),
        make_lifecycle("lc-b1", "ag-b", "created", 1, 1, "2026-12-02T10:05:00Z", include_metadata=True, labels=[{"key": "issue", "value": "ptone/scion#9263"}]),
        make_lifecycle("lc-b2", "ag-b", "started", 2, 1, "2026-12-02T10:05:00Z", launch_id="run-b"),
        make_lifecycle("lc-b3", "ag-b", "stopped", 3, 1, "2026-12-02T10:15:00Z", launch_id="run-b"),
    ]
    s5_t1 = [
        make_t1("e-a1", "run-a", "ag-a", "claude", "claude-sonnet-4", "2026-12-02T10:03:00Z", 700, 300),
        make_t1("e-b1", "run-b", "ag-b", "claude", "claude-sonnet-4", "2026-12-02T10:08:00Z", 1500, 500),
    ]
    res5, _ = sim.eval_pipeline(s5_t1, [], s5_lc, seed_rows)
    assert len(res5["usage_by_task"]) == 1
    t5 = res5["usage_by_task"][0]
    assert t5["run_count"] == 2 and t5["agent_count"] == 2
    assert t5["total_tokens"] == 3000
    assert t5["task_wall_clock_sec"] == 900, f"Expected 900s wall clock, got {t5['task_wall_clock_sec']}"
    assert t5["summed_agent_runtime_sec"] == 1200, f"Expected 1200s summed runtime, got {t5['summed_agent_runtime_sec']}"
    print("[PASS] Scenario 5: concurrent multi-agent task (task_wall_clock_sec=900 vs summed_agent_runtime_sec=1200)")

    # Scenario 6: Run without activity_changed (NULL task_completed_at) vs first completed + launchless exclusion.
    s6_lc = [
        make_lifecycle("lc-noact-1", "ag-1", "started", 1, 1, "2026-12-02T10:00:00Z", launch_id="run-noact"),
        make_lifecycle("lc-noact-2", "ag-1", "stopped", 2, 1, "2026-12-02T10:04:00Z", launch_id="run-noact"),
        make_lifecycle("lc-act-1", "ag-2", "started", 1, 1, "2026-12-02T10:00:00Z", launch_id="run-act"),
        make_lifecycle("lc-act-2", "ag-2", "activity_changed", 2, 1, "2026-12-02T10:02:00Z", launch_id="run-act", activity="working", previous_activity="idle"),
        make_lifecycle("lc-act-3", "ag-2", "activity_changed", 3, 1, "2026-12-02T10:06:00Z", launch_id="run-act", activity="completed", previous_activity="working"),
        make_lifecycle("lc-act-4", "ag-2", "activity_changed", 4, 1, "2026-12-02T10:08:00Z", launch_id="run-act", activity="completed", previous_activity="idle"),
        make_lifecycle("lc-act-5", "ag-2", "stopped", 5, 1, "2026-12-02T10:10:00Z", launch_id="run-act"),
        # Launch-less event must not appear in agent_runs.
        make_lifecycle("lc-nol-1", "ag-3", "created", 1, 1, "2026-12-02T10:00:00Z", launch_id=None, include_metadata=True),
    ]
    res6, _ = sim.eval_pipeline([], [], s6_lc, seed_rows)
    runs6 = {r["run_id"]: r for r in res6["agent_runs"]}
    assert set(runs6.keys()) == {"run-noact", "run-act"}
    assert runs6["run-noact"]["task_completed_at"] is None
    assert runs6["run-noact"]["duration_sec"] == 240
    assert runs6["run-act"]["task_completed_at"] == parse_dt("2026-12-02T10:06:00Z")
    assert runs6["run-act"]["duration_sec"] == 600
    print("[PASS] Scenario 6: NULL task_completed_at without activity_changed, first completed picked, launch-less excluded")

    # Scenario 7: SCD2 label change mid-run (current vs history attribution + duplicate metadata_revision dedup).
    s7_lc = [
        make_lifecycle(
            "lc-s7-1", "ag-s7", "created", 1, 1, "2026-12-02T10:00:00Z",
            include_metadata=True, labels=[{"key": "area", "value": "tokenomics"}],
        ),
        make_lifecycle("lc-s7-2", "ag-s7", "started", 2, 1, "2026-12-02T10:00:30Z", launch_id="run-s7"),
        make_lifecycle(
            "lc-s7-3", "ag-s7", "metadata_changed", 3, 2, "2026-12-02T10:05:00Z",
            include_metadata=True,
            labels=[{"key": "area", "value": "tokenomics"}, {"key": "pr", "value": "ptone/scion#10636"}],
        ),
        make_lifecycle("lc-s7-4", "ag-s7", "stopped", 4, 2, "2026-12-02T10:10:00Z", launch_id="run-s7"),
        # Deleted snapshot repeating metadata_revision=2 must NOT create a spurious 3rd SCD2 row.
        make_lifecycle(
            "lc-s7-5", "ag-s7", "deleted", 5, 2, "2026-12-02T10:12:00Z",
            include_metadata=True,
            labels=[{"key": "area", "value": "tokenomics"}, {"key": "pr", "value": "ptone/scion#10636"}],
        ),
    ]
    s7_t1 = [
        make_t1("e-s7-1", "run-s7", "ag-s7", "claude", "claude-sonnet-4", "2026-12-02T10:02:00Z", 400, 100),
        make_t1("e-s7-2", "run-s7", "ag-s7", "claude", "claude-sonnet-4", "2026-12-02T10:07:00Z", 500, 200),
    ]
    res7, tables7 = sim.eval_pipeline(s7_t1, [], s7_lc, seed_rows)
    hist7 = sorted(res7["agent_dim_history"], key=lambda r: r["metadata_revision"])
    assert len(hist7) == 2, f"Expected 2 SCD2 versions (deduped deleted rev=2), got {len(hist7)}"
    assert hist7[0]["valid_from"] == parse_dt("2026-12-02T10:00:00Z")
    assert hist7[0]["valid_to"] == parse_dt("2026-12-02T10:05:00Z")
    assert hist7[0]["is_current"] is False
    assert hist7[1]["valid_from"] == parse_dt("2026-12-02T10:05:00Z")
    assert hist7[1]["valid_to"] is None
    assert hist7[1]["is_current"] is True
    assert len(res7["agent_dim_current"]) == 1
    assert res7["agent_dim_current"][0]["metadata_revision"] == 2

    # Current attribution in usage_by_task: entire run (1200 tokens) attributed to final pr= label.
    assert len(res7["usage_by_task"]) == 1
    assert res7["usage_by_task"][0]["task_key"] == "ptone/scion#10636"
    assert res7["usage_by_task"][0]["total_tokens"] == 1200

    # Point-in-time attribution via agent_dim_history: call 1 -> rev 1 (no pr=), call 2 -> rev 2 (pr=).
    _, _, pit7 = sim._run_select(
        "SELECT u.row_key, h.metadata_revision, "
        "(SELECT l.value FROM UNNEST(h.labels) AS l WHERE l.key = 'pr' LIMIT 1) AS pr_label "
        "FROM `usage_best` AS u "
        "JOIN `agent_dim_history` AS h "
        "  ON h.hub_id = u.hub_id AND h.agent_id = u.agent_id "
        "  AND u.event_ts >= h.valid_from AND (h.valid_to IS NULL OR u.event_ts < h.valid_to) "
        "ORDER BY u.row_key",
        tables7,
    )
    assert pit7 == [
        {"row_key": "e-s7-1", "metadata_revision": 1, "pr_label": None},
        {"row_key": "e-s7-2", "metadata_revision": 2, "pr_label": "ptone/scion#10636"},
    ]
    print("[PASS] Scenario 7: SCD2 mid-run label change (final-labels in usage_by_task vs point-in-time in agent_dim_history)")

    # --- Mutation Probes (no-summing, fallback, fan-out) ---
    # Probe A: No-summing guard in usage_best.
    mut_nosum_sql = sim.view_sql["usage_best"].replace("AND rp.selected_track = u.track", "")
    assert mut_nosum_sql != sim.view_sql["usage_best"]
    mut_res1, _ = sim.eval_pipeline(s1_t1, s1_t2, [], seed_rows, sql_overrides={"usage_best": mut_nosum_sql})
    mut_cl_sum = sum(r["input"] + r["output"] for r in mut_res1["usage_best"] if r["run_id"] == "run-claude")
    assert mut_cl_sum == 2200 and mut_cl_sum != 1200, f"No-summing mutation probe did not inflate tokens: {mut_cl_sum}"

    # Probe B: Fallback guard in usage_best.
    mut_fb_sql = sim.view_sql["usage_best"].replace("ELSE TRUE", "ELSE FALSE")
    assert mut_fb_sql != sim.view_sql["usage_best"]
    mut_res2, _ = sim.eval_pipeline(s2_t1, s2_t2, [], seed_rows, sql_overrides={"usage_best": mut_fb_sql})
    assert all(r["source_fallback"] is False for r in mut_res2["usage_best"]), "Fallback mutation probe did not flip flag"

    # Probe C: Anti-fan-out guard in usage_by_task (CROSS JOIN UNNEST multiplies spend by label count).
    mut_fanout_sql = sim.view_sql["usage_by_task"].replace(
        f"LEFT JOIN {QUALIFIED_PREFIX}agent_runs` AS r",
        f"CROSS JOIN UNNEST(dim.labels) AS fanout_l\n  LEFT JOIN {QUALIFIED_PREFIX}agent_runs` AS r",
    )
    assert mut_fanout_sql != sim.view_sql["usage_by_task"]
    mut_res4, _ = sim.eval_pipeline(s4_t1, [], s4_lc, seed_rows, sql_overrides={"usage_by_task": mut_fanout_sql})
    mut_by_task4 = {r["task_key"]: r for r in mut_res4["usage_by_task"]}
    assert mut_by_task4["ptone/scion#9263"]["total_tokens"] == 6000, (
        f"Anti-fan-out mutation probe expected 4x inflation (6000), got {mut_by_task4['ptone/scion#9263']['total_tokens']}"
    )
    print("[PASS] Mutation probes caught: no-summing (1200 -> 2200), fallback flag (True -> False), fan-out (1500 -> 6000)")
    print("[PASS] All P8.2c view parse, analysis, execution, and mutation checks passed.")


if __name__ == "__main__":
    try:
        run_all()
    except Exception as exc:
        print(f"[FAIL] {exc}", file=sys.stderr)
        raise
