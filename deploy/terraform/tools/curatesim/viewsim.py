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
  1. PARSED (real ZetaSQL Parser, maximum_features): all 9 rendered view SQL
     files and the rendered `seed_usage_source_precedence.sql.tftpl` MERGE
     statement.
  2. ANALYZED (real ZetaSQL Analyzer, maximum_features): every view SELECT in
     DAG order against the checked-in schemas and upstream view output schemas,
     plus the `seed_usage_source_precedence.sql.tftpl` DML MERGE statement.
     Asserts exact C7 column names and types on `usage_rows`, and runs a
     mutation probe confirming a non-existent column fails analysis.
  3. EXECUTED (real ZetaSQL PreparedQuery reference evaluator): the precedence
     seed source SELECT and all 9 view SELECTs verbatim over scenario tables
     (including real `pkg/lifecycleevents`-derived fixtures from
     `testdata/lifecycle_run_scenarios.json`), plus mutation probes for
     no-summing, fallback, anti-fan-out, R1 subsets, R2 namespace, R4 deleted,
     R1 precedence dedupe, R2 `launch_failed` closure, and O2 run adoption.
"""

from __future__ import annotations

import datetime as dt
import json
import pathlib
import re
import subprocess
import sys
import tempfile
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
    "usage_source_precedence_effective",
    "run_aliases",
    "agent_dim_history",
    "agent_runs",
    "usage_rows",
    "agent_dim_current",
    "usage_best",
    "usage_reconciliation",
    "usage_by_run",
    "usage_by_task",
    "message_metadata",
    "message_bookkeeping_events",
    "delivery_attempts",
    "delivery_outcomes",
    "message_delivery_links",
]

LIFECYCLE_FIXTURE_PATH = pathlib.Path(__file__).resolve().parent / "testdata/lifecycle_run_scenarios.json"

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
            "curated_message_events",
            "curated_delivery_events",
            "curated_delivery_messages",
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
        message_events: list[dict[str, Any]] | None = None,
        delivery_events: list[dict[str, Any]] | None = None,
        delivery_messages: list[dict[str, Any]] | None = None,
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
            "curated_message_events": (
                self.base_schemas["curated_message_events"],
                self._rows_to_tc(self.base_schemas["curated_message_events"], message_events or []),
            ),
            "curated_delivery_events": (
                self.base_schemas["curated_delivery_events"],
                self._rows_to_tc(self.base_schemas["curated_delivery_events"], delivery_events or []),
            ),
            "curated_delivery_messages": (
                self.base_schemas["curated_delivery_messages"],
                self._rows_to_tc(self.base_schemas["curated_delivery_messages"], delivery_messages or []),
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
    run_id: str | None,
    agent_id: str,
    harness: str,
    model: str,
    event_ts: str,
    input_tok: int,
    output_tok: int,
    project_id: str = "proj-1",
    calls: int = 1,
    cache_read: int = 0,
    cache_write: int = 0,
    cache_write_1h: int = 5,
    reasoning: int = 10,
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
        "cache_read": cache_read,
        "cache_write": cache_write,
        "cache_write_1h": cache_write_1h,
        "reasoning": reasoning,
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
        "input_derivation": None,
        "identity_ambiguous": None,
        "source_occurrence": None,
        "source_event_id": None,
        "source_schema_version": None,
    }


def make_t2(
    dedupe_key: str,
    run_id: str | None,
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
    cache_read: int = 0,
    cache_write: int = 0,
    cache_write_1h: int = 5,
    reasoning: int = 10,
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
        "cache_read": cache_read,
        "cache_write": cache_write,
        "cache_write_1h": cache_write_1h,
        "reasoning": reasoning,
        "context_input_total": input_tok + cache_read + cache_write,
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
    segment_metadata_revision: int | None = None,
    broker_id: str = "broker-1",
    adopted_from_launch_id: str | None = None,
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
        "broker_id": broker_id,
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
        "segment_metadata_revision": segment_metadata_revision,
        "adopted_from_launch_id": adopted_from_launch_id,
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

    recon_by_key = {(r["row_grain"], r["run_id"], r["model"]): r for r in res1["usage_reconciliation"]}
    cl_main = recon_by_key[("run_model", "run-claude", "claude-sonnet-4")]
    assert cl_main["t1_total_tokens"] == 1000 and cl_main["t2_total_tokens"] == 1000
    assert cl_main["delta_total_tokens"] == 0 and cl_main["delta_total_tokens_pct"] == 0.0
    assert cl_main["both_tracks_present"] is True
    cl_help = recon_by_key[("run_model", "run-claude", "claude-haiku-4-5")]
    assert cl_help["t1_total_tokens"] == 200 and cl_help["t2_total_tokens"] == 0
    assert cl_help["delta_total_tokens"] == -200 and cl_help["delta_total_tokens_pct"] == -100.0
    assert cl_help["both_tracks_present"] is False
    cl_tot = recon_by_key[("run_total", "run-claude", None)]
    assert cl_tot["t1_total_tokens"] == 1200 and cl_tot["t2_total_tokens"] == 1000
    assert cl_tot["delta_total_tokens"] == -200 and cl_tot["both_tracks_present"] is True
    cx_rec = recon_by_key[("run_model", "run-codex", "gpt-5-codex")]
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
    assert by_task4["issue:ptone/scion#9263"]["total_tokens"] == 1500
    assert by_task4["issue:ptone/scion#9999"]["total_tokens"] == 1500
    assert by_task4["issue:ptone/scion#9263"]["total_tokens"] == by_task4["issue:ptone/scion#9999"]["total_tokens"]
    assert by_task4["issue:ptone/scion#9263"]["summed_agent_runtime_sec"] == 300
    assert by_task4["run:run-empty"]["labels"] == []
    assert by_task4["run:run-nodim"]["labels"] is None

    # Execute EXISTS label filter over usage_by_run verbatim in ZetaSQL.
    _, _, filtered4 = sim._run_select(
        "SELECT run_id, task_key, total_tokens FROM `usage_by_run` "
        "WHERE EXISTS (SELECT 1 FROM UNNEST(labels) AS l WHERE l.key = 'area' AND l.value = 'tokenomics')",
        tables4,
    )
    assert filtered4 == [{"run_id": "run-ml", "task_key": "issue:ptone/scion#9263", "total_tokens": 1500}]
    print("[PASS] Scenario 4: multi-label anti-fan-out (4 labels == 1 label spend), EXISTS filter on usage_by_run, and NULL vs [] labels verified")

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
    assert res7["usage_by_task"][0]["task_key"] == "pr:ptone/scion#10636"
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

    # Scenario 8 (R1 / P1): SummableTokens excludes reasoning & cache_write_1h subsets.
    s8_t1 = [
        make_t1(
            "e-p1", "run-p1", "ag-p1", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z",
            input_tok=100, output_tok=50, cache_read=0, cache_write=40, cache_write_1h=10, reasoning=20,
        )
    ]
    res8, _ = sim.eval_pipeline(s8_t1, [], [], seed_rows)
    assert res8["usage_by_run"][0]["total_tokens"] == 190
    assert res8["usage_by_run"][0]["reasoning"] == 20
    assert res8["usage_by_run"][0]["cache_write_1h"] == 10
    assert res8["usage_by_task"][0]["total_tokens"] == 190
    p1_recon = [r for r in res8["usage_reconciliation"] if r["row_grain"] == "run_total"][0]
    assert p1_recon["t1_total_tokens"] == 190 and p1_recon["t1_reasoning"] == 20 and p1_recon["t1_cache_write_1h"] == 10
    print("[PASS] Scenario 8 (R1/P1): total_tokens = 190 (reasoning=20 and cache_write_1h=10 kept as subsets, not double-counted)")

    # Scenario 9 (R2 / P2): Namespaced task_key keeps task=42 and pr=42 distinct.
    s9_lc = [
        make_lifecycle("lc-p2-a", "ag-p2-a", "created", 1, 1, "2026-12-02T10:00:00Z", include_metadata=True, labels=[{"key": "task", "value": "42"}]),
        make_lifecycle("lc-p2-b", "ag-p2-b", "created", 1, 1, "2026-12-02T10:00:00Z", include_metadata=True, labels=[{"key": "pr", "value": "42"}]),
    ]
    s9_t1 = [
        make_t1("e-p2-a", "run-p2-a", "ag-p2-a", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 70, 30),
        make_t1("e-p2-b", "run-p2-b", "ag-p2-b", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 150, 50),
    ]
    res9, _ = sim.eval_pipeline(s9_t1, [], s9_lc, seed_rows)
    by_task9 = {r["task_key"]: r for r in res9["usage_by_task"]}
    assert set(by_task9.keys()) == {"task:42", "pr:42"}, f"Expected 2 namespaced tasks, got {by_task9.keys()}"
    assert by_task9["task:42"]["total_tokens"] == 100 and by_task9["pr:42"]["total_tokens"] == 200
    print("[PASS] Scenario 9 (R2/P2): namespaced task_key keeps task:42 (100) and pr:42 (200) separate")

    # Scenario 10 (R3 / P3): Per-label spend filter at run grain (usage_by_run) attributes only matching agent.
    s10_lc = [
        make_lifecycle(
            "lc-p3-a", "ag-p3-a", "created", 1, 1, "2026-12-02T10:00:00Z", include_metadata=True,
            labels=[{"key": "task", "value": "T"}, {"key": "pr", "value": "1"}],
        ),
        make_lifecycle(
            "lc-p3-b", "ag-p3-b", "created", 1, 1, "2026-12-02T10:00:00Z", include_metadata=True,
            labels=[{"key": "task", "value": "T"}, {"key": "pr", "value": "2"}],
        ),
    ]
    s10_t1 = [
        make_t1("e-p3-a", "run-p3-a", "ag-p3-a", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 60, 40),
        make_t1("e-p3-b", "run-p3-b", "ag-p3-b", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 120, 80),
    ]
    res10, tables10 = sim.eval_pipeline(s10_t1, [], s10_lc, seed_rows)
    assert len(res10["usage_by_task"]) == 1 and res10["usage_by_task"][0]["total_tokens"] == 300
    _, _, pr1_runs = sim._run_select(
        "SELECT SUM(total_tokens) AS spend FROM `usage_by_run` "
        "WHERE EXISTS (SELECT 1 FROM UNNEST(labels) AS l WHERE l.key = 'pr' AND l.value = '1')",
        tables10,
    )
    assert pr1_runs == [{"spend": 100}], f"Expected pr=1 spend at run grain == 100, got {pr1_runs}"
    print("[PASS] Scenario 10 (R3/P3): EXISTS filter on usage_by_run returns pr=1 spend=100 (not task total 300)")

    # Scenario 11 (R4 / P6 + delete-while-running): first closure prevents post-stop deleted inflation.
    s11_lc = [
        # Run A: started 10:00, stopped 10:10, deleted 3 days later with same launch_id (no segment_metadata_revision).
        make_lifecycle("lc-p6-1", "ag-p6a", "started", 1, 1, "2026-12-02T10:00:00Z", launch_id="run-p6a"),
        make_lifecycle("lc-p6-2", "ag-p6a", "stopped", 2, 1, "2026-12-02T10:10:00Z", launch_id="run-p6a"),
        make_lifecycle("lc-p6-3", "ag-p6a", "deleted", 3, 1, "2026-12-05T10:00:00Z", launch_id="run-p6a", segment_metadata_revision=None),
        # Run B: delete-while-running (deleted closes the open segment, carries segment_metadata_revision=1).
        make_lifecycle("lc-p6-4", "ag-p6b", "started", 1, 1, "2026-12-02T10:00:00Z", launch_id="run-p6b"),
        make_lifecycle("lc-p6-5", "ag-p6b", "deleted", 2, 1, "2026-12-02T10:15:00Z", launch_id="run-p6b", segment_metadata_revision=1),
    ]
    res11, _ = sim.eval_pipeline([], [], s11_lc, seed_rows)
    runs11 = {r["run_id"]: r for r in res11["agent_runs"]}
    assert runs11["run-p6a"]["stopped_at"] == parse_dt("2026-12-02T10:10:00Z")
    assert runs11["run-p6a"]["duration_sec"] == 600
    assert runs11["run-p6b"]["stopped_at"] == parse_dt("2026-12-02T10:15:00Z")
    assert runs11["run-p6b"]["duration_sec"] == 900
    print("[PASS] Scenario 11 (R4/P6): post-stop deleted ignored (duration=600s); delete-while-running closes run (duration=900s)")

    # Scenario 12 (O1 NULL run_id, O2/P5 model-name divergence run_total, O3 harness parity).
    s12_t1 = [
        # O1: NULL run_id row stays in usage_rows, excluded from usage_best.
        make_t1("e-o1-null", None, "ag-o1", "claude", "claude-sonnet-4", "2026-12-02T10:00:00Z", 60, 40),
        # O2/P5: T1 reports dated model string, T2 reports undated model string.
        make_t1("e-p5-t1", "run-p5", "ag-p5", "claude", "claude-sonnet-4-20250514", "2026-12-02T10:01:00Z", 70, 30),
        # O3: T1 reports claude, T2 reports codex -> both usage_best and usage_reconciliation pick codex/t2.
        make_t1("e-o3-t1", "run-o3", "ag-o3", "claude", "gpt-5-codex", "2026-12-02T10:01:00Z", 50, 50),
    ]
    s12_t2 = [
        make_t2("dk-p5-t2", "run-p5", "ag-p5", "claude", "claude-sonnet-4", "2026-12-02T10:01:00Z", 70, 30),
        make_t2("dk-o3-t2", "run-o3", "ag-o3", "codex", "gpt-5-codex", "2026-12-02T10:01:00Z", 50, 50),
    ]
    res12, _ = sim.eval_pipeline(s12_t1, s12_t2, [], seed_rows)
    assert any(r["row_key"] == "e-o1-null" and r["run_id"] is None for r in res12["usage_rows"])
    assert not any(r["row_key"] == "e-o1-null" for r in res12["usage_best"])
    recon12 = {(r["row_grain"], r["run_id"], r["model"]): r for r in res12["usage_reconciliation"]}
    p5_tot = recon12[("run_total", "run-p5", None)]
    assert p5_tot["t1_total_tokens"] == 100 and p5_tot["t2_total_tokens"] == 100
    assert p5_tot["delta_total_tokens"] == 0 and p5_tot["delta_total_tokens_pct"] == 0.0
    assert p5_tot["both_tracks_present"] is True
    o3_best = [r for r in res12["usage_best"] if r["run_id"] == "run-o3"][0]
    o3_recon = recon12[("run_total", "run-o3", None)]
    assert o3_best["preferred_track"] == "t2" and o3_recon["preferred_track"] == "t2" and o3_recon["harness"] == "codex"
    print("[PASS] Scenario 12 (O1/O2/O3): NULL run_id coverage, run_total reconciles model-name drift, harness/preferred_track parity")

    # Scenario 13 (r2 R1): Duplicate, case/whitespace-variant, and invalid precedence rows never sum tracks.
    prec_dup = [
        {"harness": "codex", "preferred_track": "t2", "notes": "seed", "updated_at": "2026-01-01T00:00:00Z"},
        {"harness": "codex", "preferred_track": "t1", "notes": "operator insert", "updated_at": "2026-02-01T00:00:00Z"},
        {"harness": "  Codex  ", "preferred_track": "  T2  ", "notes": "latest variant", "updated_at": "2026-03-01T00:00:00Z"},
        {"harness": "codex", "preferred_track": "INVALID", "notes": "typo", "updated_at": "2026-04-01T00:00:00Z"},
        {"harness": "gemini-cli", "preferred_track": "bogus", "notes": "invalid only", "updated_at": "2026-04-01T00:00:00Z"},
    ]
    s13_t1 = [
        make_t1("e-r1-1", "run-r1-dup", "ag-r1", "  CODEX ", "gpt-5-codex", "2026-12-02T10:01:00Z", 100, 10),
        make_t1("e-r1-2", "run-r1-inv", "ag-r1b", "gemini-cli", "gemini-2.5-pro", "2026-12-02T10:01:00Z", 80, 20),
    ]
    s13_t2 = [
        make_t2("dk-r1-1", "run-r1-dup", "ag-r1", "codex", "gpt-5-codex", "2026-12-02T10:01:00Z", 90, 9),
        make_t2("dk-r1-2", "run-r1-inv", "ag-r1b", "gemini-cli", "gemini-2.5-pro", "2026-12-02T10:01:00Z", 70, 10),
    ]
    res13, _ = sim.eval_pipeline(s13_t1, s13_t2, [], prec_dup)
    by_run13 = {r["run_id"]: r for r in res13["usage_by_run"]}
    # Latest valid codex row is 2026-03-01 ('T2' -> 't2'); invalid 2026-04-01 row is excluded.
    assert by_run13["run-r1-dup"]["selected_track"] == "t2"
    assert by_run13["run-r1-dup"]["total_tokens"] == 99, f"Duplicate precedence summed tracks: {by_run13['run-r1-dup']['total_tokens']}"
    # gemini-cli has only an invalid row -> excluded -> defaults to 't1', source_fallback=False.
    assert by_run13["run-r1-inv"]["selected_track"] == "t1" and by_run13["run-r1-inv"]["source_fallback"] is False
    assert by_run13["run-r1-inv"]["total_tokens"] == 100
    # Reconciliation must not duplicate rows on duplicate precedence entries.
    recon13_dup = [r for r in res13["usage_reconciliation"] if r["run_id"] == "run-r1-dup" and r["row_grain"] == "run_total"]
    assert len(recon13_dup) == 1 and recon13_dup[0]["preferred_track"] == "t2"
    print("[PASS] Scenario 13 (r2 R1): duplicate/variant/invalid precedence rows deduplicated; single track selected, no summing")

    # Scenario 14 (r2 R2 + r3 R1/R2): All 10 real pkg/lifecycleevents-derived scenarios executed verbatim in ZetaSQL.
    derived_scenarios = json.loads(LIFECYCLE_FIXTURE_PATH.read_text())
    assert len(derived_scenarios) == 10, f"Expected 10 Go-derived lifecycle scenarios, got {len(derived_scenarios)}"
    for sc in derived_scenarios:
        res_sc, _ = sim.eval_pipeline([], [], sc["events"], seed_rows)
        got_runs = {r["run_id"]: r for r in res_sc["agent_runs"]}
        assert len(got_runs) == len(sc["expected"]), (
            f"Scenario {sc['name']}: got runs {sorted(got_runs.keys())}, want {[e['run_id'] for e in sc['expected']]}"
        )
        for exp in sc["expected"]:
            row = got_runs[exp["run_id"]]
            want_start = parse_dt(exp["started_at"]) if exp["started_at"] is not None else None
            want_stop = parse_dt(exp["stopped_at"]) if exp["stopped_at"] is not None else None
            assert row["started_at"] == want_start, f"{sc['name']}: started_at={row['started_at']}, want {want_start}"
            assert row["stopped_at"] == want_stop, f"{sc['name']}: stopped_at={row['stopped_at']}, want {want_stop}"
            assert row["duration_sec"] == exp["duration_sec"], f"{sc['name']}: duration_sec={row['duration_sec']}, want {exp['duration_sec']}"
            assert row["end_reason"] == exp["end_reason"], f"{sc['name']}: end_reason={row['end_reason']}, want {exp['end_reason']}"
    print(f"[PASS] Scenario 14 (r2+r3 fixed Observer scenarios): all {len(derived_scenarios)} real pkg/lifecycleevents-derived scenarios match agent_runs verbatim")

    # Scenario 15 (r2 O3): open_run_count distinguishes complete vs partial tasks.
    s15_lc = [
        make_lifecycle("lc-o3-1", "ag-o3a", "created", 1, 1, "2026-12-02T10:00:00Z", include_metadata=True, labels=[{"key": "task", "value": "partial"}]),
        make_lifecycle("lc-o3-2", "ag-o3a", "started", 2, 1, "2026-12-02T10:00:00Z", launch_id="run-o3a"),
        make_lifecycle("lc-o3-3", "ag-o3a", "stopped", 3, 1, "2026-12-02T10:10:00Z", launch_id="run-o3a"),
        make_lifecycle("lc-o3-4", "ag-o3b", "created", 1, 1, "2026-12-02T10:05:00Z", include_metadata=True, labels=[{"key": "task", "value": "partial"}]),
        make_lifecycle("lc-o3-5", "ag-o3b", "started", 2, 1, "2026-12-02T10:05:00Z", launch_id="run-o3b"),
        # ag-o3b has no stop yet (still running -> duration_sec IS NULL).
    ]
    s15_t1 = [
        make_t1("e-o3-a", "run-o3a", "ag-o3a", "claude", "claude-sonnet-4", "2026-12-02T10:02:00Z", 100, 50),
        make_t1("e-o3-b", "run-o3b", "ag-o3b", "claude", "claude-sonnet-4", "2026-12-02T10:07:00Z", 200, 50),
    ]
    res15, _ = sim.eval_pipeline(s15_t1, [], s15_lc, seed_rows)
    assert len(res15["usage_by_task"]) == 1
    assert res15["usage_by_task"][0]["run_count"] == 2
    assert res15["usage_by_task"][0]["open_run_count"] == 1
    assert res5["usage_by_task"][0]["open_run_count"] == 0
    print("[PASS] Scenario 15 (r2 O3): open_run_count=1 for partial task (0 for complete task)")

    # Scenario 16 (r3 R2 usage-side adoption remap): R0, R1, and R2 usage all unify on canonical run-da2.
    sc_da = next(s for s in derived_scenarios if s["name"] == "double_adopt")
    s16_t1 = [
        make_t1("e-da-0", "run-da0", "ag-da", "claude", "claude-sonnet-4", "2026-12-02T10:01:30Z", 70, 30),
        make_t1("e-da-1", "run-da1", "ag-da", "claude", "claude-sonnet-4", "2026-12-02T10:03:30Z", 140, 60),
        make_t1("e-da-2", "run-da2", "ag-da", "claude", "claude-sonnet-4", "2026-12-02T10:05:30Z", 210, 90),
    ]
    res16, _ = sim.eval_pipeline(s16_t1, [], sc_da["events"], seed_rows)
    assert len(res16["usage_by_run"]) == 1, f"Expected 1 canonical run, got {res16['usage_by_run']}"
    assert res16["usage_by_run"][0]["run_id"] == "run-da2"
    assert res16["usage_by_run"][0]["total_tokens"] == 600
    assert res16["usage_by_run"][0]["duration_sec"] == 600
    assert {r["raw_run_id"] for r in res16["usage_best"]} == {"run-da0", "run-da1", "run-da2"}
    assert {r["run_id"] for r in res16["usage_best"]} == {"run-da2"}
    assert len(res16["usage_by_task"]) == 1 and res16["usage_by_task"][0]["open_run_count"] == 0
    print("[PASS] Scenario 16 (r3 R2 usage remap): R0+R1+R2 usage unified on canonical run-da2 (600 tokens, 600s, 0 open runs)")

    # Scenario 17 (r3 mandatory >= 500-sequence randomized differential test vs Go reference oracle).
    diff_seed = 20261202
    diff_count = 500
    with tempfile.NamedTemporaryFile(suffix=".json", delete=False) as tf:
        diff_path = pathlib.Path(tf.name)
    try:
        subprocess.run(
            [
                "go", "test", "-buildvcs=false", "-count=1",
                "./deploy/terraform/tools/bqschemacheck",
                "-run", "^TestDifferentialCorpusGeneration$",
                f"-diff-corpus-out={diff_path}",
                f"-diff-corpus-seed={diff_seed}",
                f"-diff-corpus-count={diff_count}",
            ],
            cwd=REPO_ROOT,
            check=True,
            capture_output=True,
            text=True,
        )
        diff_corpus = json.loads(diff_path.read_text())
    finally:
        diff_path.unlink(missing_ok=True)

    def check_differential(sql_overrides: dict[str, str] | None = None) -> tuple[int, list[str]]:
        res_d, _ = sim.eval_pipeline([], [], diff_corpus["events"], seed_rows, sql_overrides=sql_overrides)
        got_map = {(r["hub_id"], r["agent_id"], r["run_id"]): r for r in res_d["agent_runs"]}
        exp_map = {(e["hub_id"], e["agent_id"], e["run_id"]): e for e in diff_corpus["expected"]}
        mismatches: list[str] = []
        if set(got_map.keys()) != set(exp_map.keys()):
            only_got = sorted(set(got_map.keys()) - set(exp_map.keys()))[:3]
            only_exp = sorted(set(exp_map.keys()) - set(got_map.keys()))[:3]
            mismatches.append(f"key set mismatch: got={len(got_map)} exp={len(exp_map)} only_got={only_got} only_exp={only_exp}")
        for k in sorted(set(got_map.keys()) & set(exp_map.keys())):
            g, e = got_map[k], exp_map[k]
            ws = parse_dt(e["started_at"]) if e["started_at"] is not None else None
            we = parse_dt(e["stopped_at"]) if e["stopped_at"] is not None else None
            wtc = parse_dt(e["task_completed_at"]) if e["task_completed_at"] is not None else None
            if (
                g["started_at"] != ws
                or g["stopped_at"] != we
                or g["duration_sec"] != e["duration_sec"]
                or g["has_open_segment"] != e["has_open_segment"]
                or g["task_completed_at"] != wtc
                or g["stop_kind"] != e["stop_kind"]
                or g["end_reason"] != e["end_reason"]
            ):
                mismatches.append(f"{k}: got=({g['started_at']},{g['stopped_at']},{g['duration_sec']},{g['has_open_segment']},{g['stop_kind']},{g['end_reason']}) want=({ws},{we},{e['duration_sec']},{e['has_open_segment']},{e['stop_kind']},{e['end_reason']})")
                if len(mismatches) >= 5:
                    break
        return len(exp_map), mismatches

    n_runs, diff_mismatches = check_differential()
    assert not diff_mismatches, f"Differential test failed (seed={diff_seed}): {diff_mismatches}"
    print(
        f"[PASS] Scenario 17 (r3 differential test): 100% match across {diff_corpus['sequences']} randomized Observer sequences "
        f"({len(diff_corpus['events'])} events, {n_runs} canonical runs, seed={diff_seed})"
    )

    # Scenario 18 (r4 O6 + O7):
    # (a) O6: seed MERGE ON LOWER(TRIM(T.harness)) = S.harness suppresses seed insert when
    #     target already contains a case/whitespace-variant operator row (' Claude ', 't2').
    assert "ON LOWER(TRIM(T.harness)) = S.harness" in sim.seed_sql, "Seed MERGE must match on LOWER(TRIM(T.harness)) = S.harness"
    existing_target = [{"harness": " Claude ", "preferred_track": "t2", "notes": "operator edit", "updated_at": parse_dt("2026-12-02T09:00:00Z")}]
    existing_keys = {r["harness"].strip().lower() for r in existing_target}
    merged_prec = list(existing_target) + [r for r in seed_rows if r["harness"].strip().lower() not in existing_keys]
    assert sum(1 for r in merged_prec if r["harness"].strip().lower() == "claude") == 1, "Seed MERGE must not insert duplicate claude row"
    res18_seed, _ = sim.eval_pipeline([], [], [], merged_prec)
    eff18 = {r["harness"]: r["preferred_track"] for r in res18_seed["usage_source_precedence_effective"]}
    assert eff18["claude"] == "t2", f"Expected operator ' Claude ' -> t2 preserved, got {eff18['claude']}"

    # (b) O7: Same Track 2 dedupe_key (row_key) harvested under pre-adoption run-da0 and
    #     post-adoption run-da2 is deduplicated to 1 row in usage_best and usage_reconciliation,
    #     preferring the row where raw_run_id = run_id (run-da2).
    s18_t2 = [
        make_t2("dk-shared-1", "run-da0", "ag-da", "codex", "gpt-5", "2026-12-02T10:02:00Z", 200, 50),
        make_t2("dk-shared-1", "run-da2", "ag-da", "codex", "gpt-5", "2026-12-02T10:06:00Z", 200, 50),
    ]
    res18, _ = sim.eval_pipeline([], s18_t2, sc_da["events"], seed_rows)
    assert len(res18["usage_best"]) == 1, f"Expected 1 deduped usage_best row, got {res18['usage_best']}"
    assert res18["usage_best"][0]["run_id"] == "run-da2"
    assert res18["usage_best"][0]["raw_run_id"] == "run-da2"
    assert res18["usage_by_run"][0]["total_tokens"] == 250
    rec18_tot = [r for r in res18["usage_reconciliation"] if r["row_grain"] == "run_total"]
    assert len(rec18_tot) == 1 and rec18_tot[0]["t2_total_tokens"] == 250 and rec18_tot[0]["t2_rows"] == 1
    print("[PASS] Scenario 18 (r4 O6+O7): seed MERGE preserves ' Claude ' edit; alias-remapped duplicate row_key counted once (250 tokens)")

    # --- Scenario 19: Cross-run Track 2 replay deduplication & run-window attribution ---
    s19_lc = [
        # ag-replay: run-r1 [10:00, 10:10), run-r2 [10:20, 10:30), run-r3 [10:40, 10:50), run-r4 [11:00, open)
        make_lifecycle("ev-19-1", "ag-replay", "started", 1, 1, "2026-12-03T10:00:00Z", launch_id="run-r1", include_metadata=True, harness="antigravity", harness_config="agy-default", labels=[{"key": "task", "value": "replay-12831"}]),
        make_lifecycle("ev-19-2", "ag-replay", "stopped", 2, 1, "2026-12-03T10:10:00Z", launch_id="run-r1"),
        make_lifecycle("ev-19-3", "ag-replay", "started", 3, 1, "2026-12-03T10:20:00Z", launch_id="run-r2"),
        make_lifecycle("ev-19-4", "ag-replay", "stopped", 4, 1, "2026-12-03T10:30:00Z", launch_id="run-r2"),
        make_lifecycle("ev-19-5", "ag-replay", "started", 5, 1, "2026-12-03T10:40:00Z", launch_id="run-r3"),
        make_lifecycle("ev-19-6", "ag-replay", "stopped", 6, 1, "2026-12-03T10:50:00Z", launch_id="run-r3"),
        make_lifecycle("ev-19-7", "ag-replay", "started", 7, 1, "2026-12-03T11:00:00Z", launch_id="run-r4"),
        # ag-other: separate agent reusing the exact same dedupe_key 'antigravity:dk-1'
        make_lifecycle("ev-19-8", "ag-other", "started", 1, 1, "2026-12-03T10:00:00Z", launch_id="run-other-1", include_metadata=True, harness="antigravity", harness_config="agy-default"),
        make_lifecycle("ev-19-9", "ag-other", "stopped", 2, 1, "2026-12-03T10:10:00Z", launch_id="run-other-1"),
    ]
    s19_t2 = [
        # 19a: dk-1 (1200 tok) and dk-2 (600 tok) originate in run-r1, replayed in run-r2 & run-r3;
        #      dk-3 (1000 tok) originates in run-r2, replayed in run-r3; run-r3 has zero new calls.
        make_t2("antigravity:dk-1", "run-r1", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:02:00Z", 1000, 200),
        make_t2("antigravity:dk-2", "run-r1", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:05:00Z", 500, 100),
        make_t2("antigravity:dk-1", "run-r2", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:02:00Z", 1000, 200),
        make_t2("antigravity:dk-2", "run-r2", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:05:00Z", 500, 100),
        make_t2("antigravity:dk-3", "run-r2", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:25:00Z", 800, 200),
        make_t2("antigravity:dk-1", "run-r3", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:02:00Z", 1000, 200),
        make_t2("antigravity:dk-2", "run-r3", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:05:00Z", 500, 100),
        make_t2("antigravity:dk-3", "run-r3", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:25:00Z", 800, 200),
        # 19b: clock-skewed call 15s before run-r2 started_at, replayed in run-r2 and run-r3 -> attributed to run-r2.
        make_t2("antigravity:dk-skew", "run-r3", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:19:45Z", 300, 50),
        make_t2("antigravity:dk-skew", "run-r2", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T10:19:45Z", 300, 50),
        # 19c: crash-tail call from 09:50:00 (outside all windows), captured in run-r2 & run-r3 -> attributed to earliest started_at (run-r2).
        make_t2("antigravity:dk-crash", "run-r3", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T09:50:00Z", 200, 50),
        make_t2("antigravity:dk-crash", "run-r2", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T09:50:00Z", 200, 50),
        # 19d: open run (has_open_segment=True, stopped_at=NULL) call at 11:05:00 -> attributed to run-r4.
        make_t2("antigravity:dk-open", "run-r3", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T11:05:00Z", 400, 100),
        make_t2("antigravity:dk-open", "run-r4", "ag-replay", "antigravity", "gemini-2.5-pro", "2026-12-03T11:05:00Z", 400, 100),
        # 19e: different agent with identical dedupe_key -> NOT collapsed across agents.
        make_t2("antigravity:dk-1", "run-other-1", "ag-other", "antigravity", "gemini-2.5-pro", "2026-12-03T10:03:00Z", 900, 100),
        # 19f: NULL agent_id fallback -> NOT collapsed across distinct runs.
        make_t2("antigravity:dk-null", "run-null-1", None, "antigravity", "gemini-2.5-pro", "2026-12-03T10:01:00Z", 100, 20),
        make_t2("antigravity:dk-null", "run-null-2", None, "antigravity", "gemini-2.5-pro", "2026-12-03T10:01:00Z", 100, 20),
    ]
    res19, _ = sim.eval_pipeline([], s19_t2, s19_lc, seed_rows)
    best19_replay = {r["row_key"]: r["run_id"] for r in res19["usage_best"] if r["agent_id"] == "ag-replay"}
    assert best19_replay == {
        "antigravity:dk-1": "run-r1",
        "antigravity:dk-2": "run-r1",
        "antigravity:dk-3": "run-r2",
        "antigravity:dk-skew": "run-r2",
        "antigravity:dk-crash": "run-r2",
        "antigravity:dk-open": "run-r4",
    }, f"Unexpected ag-replay cross-run dedupe attribution: {best19_replay}"
    # run-r3 had only replayed rows and must drop to 0 rows in usage_best and usage_by_run.
    assert not any(r["run_id"] == "run-r3" for r in res19["usage_best"]), "Replay-only run-r3 must have 0 rows in usage_best"
    assert not any(r["run_id"] == "run-r3" for r in res19["usage_by_run"]), "Replay-only run-r3 must have 0 rows in usage_by_run"
    # Different agent's identical dedupe_key preserved.
    best19_other = [r for r in res19["usage_best"] if r["agent_id"] == "ag-other"]
    assert len(best19_other) == 1 and best19_other[0]["run_id"] == "run-other-1"
    # NULL agent_id rows fall back to canonical_run_id (both runs preserved).
    best19_null = sorted(r["run_id"] for r in res19["usage_best"] if r["agent_id"] is None)
    assert best19_null == ["run-null-1", "run-null-2"], f"NULL agent_id fallback failed: {best19_null}"
    # usage_by_run / usage_by_task totals for ag-replay: 1800 (r1) + 1600 (r2) + 500 (r4) = 3900.
    by_run19 = {r["run_id"]: r["total_tokens"] for r in res19["usage_by_run"] if r["agent_id"] == "ag-replay"}
    assert by_run19 == {"run-r1": 1800, "run-r2": 1600, "run-r4": 500}, f"Unexpected usage_by_run totals: {by_run19}"
    by_task19 = {r["task_key"]: r["total_tokens"] for r in res19["usage_by_task"]}
    assert by_task19["task:replay-12831"] == 3900, f"Unexpected usage_by_task total: {by_task19}"
    # usage_reconciliation parity for ag-replay.
    rec19_tot = {r["run_id"]: (r["t2_rows"], r["t2_total_tokens"]) for r in res19["usage_reconciliation"] if r["row_grain"] == "run_total" and r["agent_id"] == "ag-replay"}
    assert rec19_tot == {"run-r1": (2, 1800), "run-r2": (3, 1600), "run-r4": (1, 500)}, f"Unexpected reconciliation totals: {rec19_tot}"
    print("[PASS] Scenario 19 (cross-run Track 2 dedupe): replay across 3 runs + ±60s skew + crash tail + open run + cross-agent isolation + NULL agent_id fallback verified (3900 tokens)")

    # --- Scenario 20 (Phase 1C): Message & Delivery Views, Edge Cases, and v5 Q3.sql Structural Gate ---
    def make_msg_cur(
        message_id: str,
        event_ts: str,
        is_bookkeeping: bool = False,
        fanout_copy: bool = False,
    ) -> dict[str, Any]:
        return {
            "schema_version": 1,
            "producer_build": "build-1",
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
            "agent_id": "ag-p1",
            "id_redacted": False,
            "msg_type": "event" if is_bookkeeping else "instruction",
            "channel": "web",
            "is_bookkeeping": is_bookkeeping,
            "urgent": False,
            "broadcasted": False,
            "chat_v2_origin": True,
            "fanout_copy": fanout_copy,
            "fanout_primary_id": None,
            "reply_to_message_id": None,
            "source_conversation_id": None,
            "source_message_id": None,
            "sender_project_id": None,
            "recipient_project_id": None,
            "is_scheduled": False,
            "is_triggered": False,
            "is_delegated": False,
            "msg_bytes": 64,
        }

    def make_del_cur(
        event_id: str,
        delivery_id: str,
        event_ts: str,
        source: str = "hub_conduit",
        op: str | None = "paste",
        stage: str | None = "confirm",
        outcome: str = "delivered",
        bind_verified: bool = True,
        replayed: bool = False,
        latency_ms: int | None = 150,
        message_count: int = 1,
        text_bytes: int | None = 64,
        verified: bool | None = True,
        verify: str | None = "hook:model-start",
        attempts: int | None = 1,
        run_id: str | None = "run-p1-old",
        harness_config: str | None = None,
    ) -> dict[str, Any]:
        return {
            "schema_version": 1,
            "producer_build": "build-1",
            "hub_id": HUB_ID,
            "event_id": event_id,
            "delivery_id": delivery_id,
            "event_ts": event_ts,
            "source": source,
            "project_id": "proj-1",
            "agent_id": "ag-p1",
            "run_id": run_id,
            "broker_id": "broker-1",
            "harness_config": harness_config,
            "harness_config_hash": None,
            "op": op,
            "http_status": 200,
            "stage": stage,
            "outcome": outcome,
            "bind_verified": bind_verified,
            "reason": None,
            "ready_reason": None,
            "replayed": replayed,
            "held": False,
            "latency_ms": latency_ms,
            "message_count": message_count,
            "text_bytes": text_bytes,
            "verified": verified,
            "verify": verify,
            "attempts": attempts,
            "message_links": [],
        }

    def make_dm_cur(
        event_id: str,
        delivery_id: str,
        message_id: str,
        message_created_at: str | None,
        event_ts: str,
        batch_message_count: int,
        outcome: str = "delivered",
        replayed: bool = False,
    ) -> dict[str, Any]:
        return {
            "hub_id": HUB_ID,
            "event_id": event_id,
            "delivery_id": delivery_id,
            "message_id": message_id,
            "message_created_at": message_created_at,
            "event_ts": event_ts,
            "project_id": "proj-1",
            "agent_id": "ag-p1",
            "run_id": "run-p1-old",
            "source": "hub_conduit",
            "stage": "confirm",
            "outcome": outcome,
            "replayed": replayed,
            "verified": True,
            "verify": "hook:model-start",
            "attempts": 1,
            "latency_ms": 150,
            "batch_message_count": batch_message_count,
        }

    # Lifecycle events for ag-p1:
    #   - rev 1 valid [2026-12-02T23:00:00Z, 2026-12-03T00:00:00Z): harness_config='cfg-v1', template='tpl-v1', broker='broker-v1'
    #   - rev 2 valid [2026-12-03T00:00:00Z, NULL): harness_config='cfg-v2', template='tpl-v2', broker='broker-v2'
    #   - run adoption: run-p1-old -> run-p1-canon
    s20_lc = [
        make_lifecycle(
            "lc-p1-1", "ag-p1", "created", 1, 1, "2026-12-02T23:00:00Z",
            launch_id="run-p1-old", include_metadata=True, harness="claude", harness_config="cfg-v1",
            template="tpl-v1", broker_id="broker-v1",
        ),
        make_lifecycle(
            "lc-p1-2", "ag-p1", "reconfigured", 2, 2, "2026-12-03T00:00:00Z",
            launch_id="run-p1-canon", adopted_from_launch_id="run-p1-old",
            include_metadata=True, harness="claude", harness_config="cfg-v2",
            template="tpl-v2", broker_id="broker-v2",
        ),
    ]
    swap_ts = "2026-12-02T23:30:00Z"
    s20_msgs = [
        make_msg_cur("msg-b1", "2026-12-02T23:40:00Z"),
        make_msg_cur("msg-b2", "2026-12-02T23:41:00Z"),
        make_msg_cur("msg-xmid", "2026-12-02T23:59:50Z"),  # cross-midnight message
        make_msg_cur("msg-replay", "2026-12-03T00:05:00Z"),
        make_msg_cur("msg-sweep", "2026-12-03T00:10:00Z"),
        make_msg_cur("msg-conflict", "2026-12-03T00:15:00Z"),
        make_msg_cur("msg-bk", "2026-12-03T00:20:00Z", is_bookkeeping=True),
    ]
    s20_dels = [
        # 1. Multi-message batch (>1) + retry after unbind (not_ready then delivered) + replay (replayed=True)
        make_del_cur("ev-b-retry", "del-batch", "2026-12-02T23:42:00Z", stage="ready", outcome="not_ready", message_count=2, latency_ms=20),
        make_del_cur("ev-b-ok", "del-batch", "2026-12-02T23:43:00Z", outcome="delivered", message_count=2, latency_ms=3200),
        make_del_cur("ev-b-rep", "del-batch", "2026-12-02T23:44:00Z", outcome="delivered", replayed=True, message_count=2, latency_ms=0),
        # 2. Cross-midnight delivery at exact rev2 valid_from boundary (2026-12-03T00:00:00Z) with unavailable verify (NULL)
        make_del_cur("ev-xmid", "del-xmid", "2026-12-03T00:00:00Z", outcome="unconfirmed", verified=False, verify=None, attempts=2, message_count=1, latency_ms=4100),
        # 3. Replay-only delivery (no non-replayed terminal event) -> replay_only=True, original_latency_ms=NULL
        make_del_cur("ev-reponly", "del-reponly", "2026-12-03T00:06:00Z", outcome="delivered", replayed=True, message_count=1, latency_ms=0),
        # 4. Stale sweep (text_bytes=NULL, latency_ms=NULL) beats transient not_ready
        make_del_cur("ev-sw-nr", "del-sweep", "2026-12-03T00:11:00Z", stage="ready", outcome="not_ready", message_count=1, latency_ms=10),
        make_del_cur("ev-sw-ok", "del-sweep", "2026-12-03T00:12:00Z", source="hub_stale_sweep", stage="unknown", outcome="unknown", message_count=1, latency_ms=None, text_bytes=None, verified=None, verify=None, attempts=None),
        # 5. Outcome conflict (delivered vs unconfirmed on same delivery_id -> has_outcome_conflict=True; later event_ts wins)
        make_del_cur("ev-conf-1", "del-conflict", "2026-12-03T00:16:00Z", outcome="unconfirmed", verified=False, verify=None, message_count=1, latency_ms=5000),
        make_del_cur("ev-conf-2", "del-conflict", "2026-12-03T00:17:00Z", outcome="delivered", message_count=1, latency_ms=200),
        # 6. Pre-enable message link (message_created_at < swap_ts, absent from curated_message_events)
        make_del_cur("ev-pre", "del-pre", "2026-12-02T23:35:00Z", outcome="delivered", message_count=1, latency_ms=100),
        # 7. interrupt_only (0 links, bind_verified=True) & pre-bind failure (0 links, bind_verified=False)
        make_del_cur("ev-int", "del-int", "2026-12-03T00:25:00Z", op="interrupt_only", outcome="delivered", bind_verified=True, message_count=0, latency_ms=50),
        make_del_cur("ev-prebind", "del-prebind", "2026-12-03T00:26:00Z", outcome="invalid", bind_verified=False, message_count=0, latency_ms=5),
    ]
    s20_dms = [
        # Batch links for all 3 attempts on del-batch
        make_dm_cur("ev-b-retry", "del-batch", "msg-b1", "2026-12-02T23:40:00Z", "2026-12-02T23:42:00Z", 2, outcome="not_ready"),
        make_dm_cur("ev-b-retry", "del-batch", "msg-b2", "2026-12-02T23:41:00Z", "2026-12-02T23:42:00Z", 2, outcome="not_ready"),
        make_dm_cur("ev-b-ok", "del-batch", "msg-b1", "2026-12-02T23:40:00Z", "2026-12-02T23:43:00Z", 2),
        make_dm_cur("ev-b-ok", "del-batch", "msg-b2", "2026-12-02T23:41:00Z", "2026-12-02T23:43:00Z", 2),
        make_dm_cur("ev-b-rep", "del-batch", "msg-b1", "2026-12-02T23:40:00Z", "2026-12-02T23:44:00Z", 2, replayed=True),
        make_dm_cur("ev-b-rep", "del-batch", "msg-b2", "2026-12-02T23:41:00Z", "2026-12-02T23:44:00Z", 2, replayed=True),
        # Cross-midnight
        make_dm_cur("ev-xmid", "del-xmid", "msg-xmid", "2026-12-02T23:59:50Z", "2026-12-03T00:00:00Z", 1, outcome="unconfirmed"),
        # Replay-only
        make_dm_cur("ev-reponly", "del-reponly", "msg-replay", "2026-12-03T00:05:00Z", "2026-12-03T00:06:00Z", 1, replayed=True),
        # Stale sweep
        make_dm_cur("ev-sw-nr", "del-sweep", "msg-sweep", "2026-12-03T00:10:00Z", "2026-12-03T00:11:00Z", 1, outcome="not_ready"),
        make_dm_cur("ev-sw-ok", "del-sweep", "msg-sweep", "2026-12-03T00:10:00Z", "2026-12-03T00:12:00Z", 1, outcome="unknown"),
        # Conflict
        make_dm_cur("ev-conf-1", "del-conflict", "msg-conflict", "2026-12-03T00:15:00Z", "2026-12-03T00:16:00Z", 1, outcome="unconfirmed"),
        make_dm_cur("ev-conf-2", "del-conflict", "msg-conflict", "2026-12-03T00:15:00Z", "2026-12-03T00:17:00Z", 1, outcome="delivered"),
        # Pre-enable message (created at 23:00 < swap 23:30, absent from s20_msgs)
        make_dm_cur("ev-pre", "del-pre", "msg-pre-enable", "2026-12-02T23:00:00Z", "2026-12-02T23:35:00Z", 1),
    ]

    res20, tables20 = sim.eval_pipeline(
        [], [], s20_lc, seed_rows,
        message_events=s20_msgs,
        delivery_events=s20_dels,
        delivery_messages=s20_dms,
    )
    assert len(res20["message_metadata"]) == 6
    assert len(res20["message_bookkeeping_events"]) == 1 and res20["message_bookkeeping_events"][0]["message_id"] == "msg-bk"
    assert len(res20["delivery_attempts"]) == len(s20_dels)
    assert all(r["canonical_run_id"] == "run-p1-canon" for r in res20["delivery_attempts"])

    out20 = {r["delivery_id"]: r for r in res20["delivery_outcomes"]}
    assert len(out20) == 8, f"Expected 8 canonical deliveries, got {len(out20)}"
    # Batch: non-replayed delivered (ev-b-ok) beats not_ready and replay; falls in rev1 [23:00, 00:00)
    assert out20["del-batch"]["event_id"] == "ev-b-ok"
    assert out20["del-batch"]["replay_only"] is False
    assert out20["del-batch"]["has_outcome_conflict"] is False
    assert out20["del-batch"]["original_latency_ms"] == 3200
    assert out20["del-batch"]["effective_harness_config"] == "cfg-v1"
    assert out20["del-batch"]["effective_template"] == "tpl-v1"
    assert out20["del-batch"]["effective_broker_id"] == "broker-v1"
    assert out20["del-batch"]["canonical_run_id"] == "run-p1-canon"
    # Cross-midnight at exact boundary 00:00:00Z falls in rev2 [00:00, NULL)
    assert out20["del-xmid"]["effective_harness_config"] == "cfg-v2"
    assert out20["del-xmid"]["effective_broker_id"] == "broker-v2"
    assert out20["del-xmid"]["verify"] is None and out20["del-xmid"]["verified"] is False
    # Replay-only: replay_only=True, original_latency_ms=NULL
    assert out20["del-reponly"]["replay_only"] is True
    assert out20["del-reponly"]["original_latency_ms"] is None
    # Stale sweep beats not_ready, preserves NULL latency_ms & text_bytes
    assert out20["del-sweep"]["event_id"] == "ev-sw-ok"
    assert out20["del-sweep"]["latency_ms"] is None and out20["del-sweep"]["text_bytes"] is None
    # Outcome conflict: has_outcome_conflict=True, tie-broken by event_ts DESC -> ev-conf-2
    assert out20["del-conflict"]["event_id"] == "ev-conf-2"
    assert out20["del-conflict"]["has_outcome_conflict"] is True
    # message_delivery_links joins winning event_id only (7 links total across the 6 message-bearing deliveries)
    links20 = {(r["delivery_id"], r["message_id"]): r for r in res20["message_delivery_links"]}
    assert len(links20) == 7
    assert links20[("del-batch", "msg-b1")]["event_id"] == "ev-b-ok"
    assert links20[("del-batch", "msg-b2")]["event_id"] == "ev-b-ok"
    assert links20[("del-conflict", "msg-conflict")]["event_id"] == "ev-conf-2"
    assert links20[("del-pre", "msg-pre-enable")]["created_ts"] is None
    assert links20[("del-pre", "msg-pre-enable")]["message_created_at"] == parse_dt("2026-12-02T23:00:00Z")

    # Execute verified v5 Q3.sql structural gate on clean fixture!
    v5_q3_sql = f"""
    WITH d AS (
     SELECT 'attempt' grain,producer_build,event_id,delivery_id,op,bind_verified,message_count
     FROM `delivery_attempts`
     WHERE hub_id='{HUB_ID}' AND event_ts>=TIMESTAMP '{swap_ts}' AND event_ts<TIMESTAMP_ADD(TIMESTAMP '{swap_ts}',INTERVAL 7 DAY)
     UNION ALL
     SELECT 'canonical',producer_build,event_id,delivery_id,op,bind_verified,message_count
     FROM `delivery_outcomes`
     WHERE hub_id='{HUB_ID}' AND event_ts>=TIMESTAMP '{swap_ts}' AND event_ts<TIMESTAMP_ADD(TIMESTAMP '{swap_ts}',INTERVAL 7 DAY)
    ), l AS (
     SELECT 'attempt' grain,event_id,delivery_id,message_id,message_created_at
     FROM `curated_delivery_messages`
     WHERE hub_id='{HUB_ID}' AND event_ts>=TIMESTAMP '{swap_ts}' AND event_ts<TIMESTAMP_ADD(TIMESTAMP '{swap_ts}',INTERVAL 7 DAY)
     UNION ALL
     SELECT 'canonical',event_id,delivery_id,message_id,message_created_at
     FROM `message_delivery_links`
     WHERE hub_id='{HUB_ID}' AND event_ts>=TIMESTAMP '{swap_ts}' AND event_ts<TIMESTAMP_ADD(TIMESTAMP '{swap_ts}',INTERVAL 7 DAY)
    ), m AS (
     SELECT DISTINCT message_id FROM `curated_message_events`
     WHERE hub_id='{HUB_ID}' AND event_ts<TIMESTAMP_ADD(TIMESTAMP '{swap_ts}',INTERVAL 7 DAY)
    ), members AS (
     SELECT l.event_id,l.delivery_id,l.message_id,
     COUNTIF(grain='attempt') a, COUNTIF(grain='canonical') c,
     COUNTIF(grain='attempt' AND message_created_at<TIMESTAMP '{swap_ts}') pa,
     COUNTIF(grain='canonical' AND message_created_at<TIMESTAMP '{swap_ts}') pc,
     COUNTIF(grain='attempt' AND (message_created_at IS NULL OR (message_created_at>=TIMESTAMP '{swap_ts}' AND m.message_id IS NULL))) ma,
     COUNTIF(grain='canonical' AND (message_created_at IS NULL OR (message_created_at>=TIMESTAMP '{swap_ts}' AND m.message_id IS NULL))) mc
     FROM l LEFT JOIN m ON l.message_id=m.message_id GROUP BY 1,2,3
    ), batches AS (
     SELECT event_id,delivery_id,SUM(a) na,SUM(c) nc,
     COUNTIF(a>0 AND NULLIF(message_id,'') IS NOT NULL) ua,
     COUNTIF(c>0 AND NULLIF(message_id,'') IS NOT NULL) uc,
     SUM(ma) ma,SUM(mc) mc,SUM(pa) pa,SUM(pc) pc,
     COUNTIF(a!=c) differing_members
     FROM members GROUP BY 1,2
    ), checks AS (
     SELECT d.*, COUNT(*) OVER(PARTITION BY grain,IF(grain='attempt',event_id,delivery_id)) copies,
     IF(grain='attempt',na,nc) n,IF(grain='attempt',ua,uc) u,
     IF(grain='attempt',ma,mc) missing,IF(grain='attempt',pa,pc) pre,differing_members
     FROM d LEFT JOIN batches USING(event_id,delivery_id)
    ), orphan AS (
     SELECT l.grain,COUNT(*) n FROM l LEFT JOIN d USING(grain,event_id,delivery_id)
     WHERE d.event_id IS NULL GROUP BY 1
    )
    SELECT grain,producer_build,COUNT(checks.grain) batch_rows,
     COUNTIF(checks.grain IS NOT NULL AND (copies!=1 OR NULLIF(event_id,'') IS NULL OR NULLIF(delivery_id,'') IS NULL)) bad_key_rows,
     COUNTIF(COALESCE(n,0)!=COALESCE(u,0)) bad_link_batches,
     COUNTIF(checks.grain IS NOT NULL AND (message_count IS DISTINCT FROM COALESCE(u,0)
       OR bind_verified IS NULL OR ((op='interrupt_only' OR NOT bind_verified) AND message_count!=0)
       OR (bind_verified AND op IS DISTINCT FROM 'interrupt_only' AND message_count<1))) bad_batches,
     COUNTIF(grain='canonical' AND differing_members>0) winner_mismatches,
     SUM(COALESCE(pre,0)) pre_enable_links,
     SUM(COALESCE(missing,0)) unresolved_message_links,
     COALESCE(MAX(orphan.n_orphan),0) orphan_event_links_for_grain
    FROM checks FULL JOIN (SELECT grain,n n_orphan FROM orphan) orphan USING(grain)
    GROUP BY 1,2
    """
    _, _, q3_clean = sim._run_select(v5_q3_sql, tables20)
    q3_by_grain = {r["grain"]: r for r in q3_clean}
    assert set(q3_by_grain.keys()) == {"attempt", "canonical"}
    for g in ("attempt", "canonical"):
        row = q3_by_grain[g]
        assert row["bad_key_rows"] == 0, f"Q3 clean {g}: bad_key_rows={row['bad_key_rows']}"
        assert row["bad_link_batches"] == 0, f"Q3 clean {g}: bad_link_batches={row['bad_link_batches']}"
        assert row["bad_batches"] == 0, f"Q3 clean {g}: bad_batches={row['bad_batches']}"
        assert row["winner_mismatches"] == 0, f"Q3 clean {g}: winner_mismatches={row['winner_mismatches']}"
        assert row["pre_enable_links"] == 1, f"Q3 clean {g}: pre_enable_links={row['pre_enable_links']}"
        assert row["unresolved_message_links"] == 0, f"Q3 clean {g}: unresolved_message_links={row['unresolved_message_links']}"
        assert row["orphan_event_links_for_grain"] == 0, f"Q3 clean {g}: orphan_event_links={row['orphan_event_links_for_grain']}"

    # Fault injection on v5 Q3.sql: missing post-enable message + orphan link + bad message_count
    s20_dels_fault = list(s20_dels) + [
        make_del_cur("ev-fault-post", "del-fault-post", "2026-12-03T00:30:00Z", outcome="delivered", message_count=2),
    ]
    s20_dms_fault = list(s20_dms) + [
        make_dm_cur("ev-fault-post", "del-fault-post", "msg-missing-post", "2026-12-03T00:29:00Z", "2026-12-03T00:30:00Z", 2),
        make_dm_cur("ev-orphan", "del-orphan", "msg-b1", "2026-12-02T23:40:00Z", "2026-12-03T00:31:00Z", 1),
    ]
    _, tables20_fault = sim.eval_pipeline(
        [], [], s20_lc, seed_rows,
        message_events=s20_msgs,
        delivery_events=s20_dels_fault,
        delivery_messages=s20_dms_fault,
    )
    _, _, q3_fault = sim._run_select(v5_q3_sql, tables20_fault)
    q3_fault_by_grain = {r["grain"]: r for r in q3_fault}
    assert q3_fault_by_grain["attempt"]["bad_batches"] >= 1
    assert q3_fault_by_grain["attempt"]["unresolved_message_links"] >= 1
    assert q3_fault_by_grain["attempt"]["orphan_event_links_for_grain"] >= 1
    assert q3_fault_by_grain["canonical"]["bad_batches"] >= 1
    assert q3_fault_by_grain["canonical"]["unresolved_message_links"] >= 1
    print("[PASS] Scenario 20 (Phase 1C): all 5 message/delivery views, edge cases (batch, replay, retry, pre-bind, interrupt_only, cross-midnight, pre-enable, stale sweep, conflict, SCD2 boundary), and v5 Q3.sql clean+fault checks passed")

    # --- Mutation Probes ---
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

    # Probe C: Anti-fan-out guard in usage_by_run (CROSS JOIN UNNEST multiplies spend by label count).
    mut_fanout_sql = sim.view_sql["usage_by_run"].replace(
        f"LEFT JOIN {QUALIFIED_PREFIX}agent_runs` AS r",
        f"CROSS JOIN UNNEST(dim.labels) AS fanout_l\n  LEFT JOIN {QUALIFIED_PREFIX}agent_runs` AS r",
    )
    assert mut_fanout_sql != sim.view_sql["usage_by_run"]
    mut_res4, _ = sim.eval_pipeline(s4_t1, [], s4_lc, seed_rows, sql_overrides={"usage_by_run": mut_fanout_sql})
    mut_by_task4 = {r["task_key"]: r for r in mut_res4["usage_by_task"]}
    assert mut_by_task4["issue:ptone/scion#9263"]["total_tokens"] == 6000, (
        f"Anti-fan-out mutation probe expected 4x inflation (6000), got {mut_by_task4['issue:ptone/scion#9263']['total_tokens']}"
    )

    # Probe D (r1 R1): Re-adding reasoning + cache_write_1h inflates P1 from 190 to 220.
    mut_r1_sql = sim.view_sql["usage_by_run"].replace(
        "COALESCE(input, 0) + COALESCE(output, 0) + COALESCE(cache_read, 0) + COALESCE(cache_write, 0)",
        "COALESCE(input, 0) + COALESCE(output, 0) + COALESCE(cache_read, 0) + COALESCE(cache_write, 0) + COALESCE(cache_write_1h, 0) + COALESCE(reasoning, 0)",
    )
    assert mut_r1_sql != sim.view_sql["usage_by_run"]
    mut_res8, _ = sim.eval_pipeline(s8_t1, [], [], seed_rows, sql_overrides={"usage_by_run": mut_r1_sql})
    assert mut_res8["usage_by_run"][0]["total_tokens"] == 220, f"R1 mutation expected 220, got {mut_res8['usage_by_run'][0]['total_tokens']}"

    # Probe E (r1 R2): Removing task_key namespace collapses task=42 and pr=42 into 1 row.
    mut_r2_sql = sim.view_sql["usage_by_run"].replace(
        "WHEN task_label IS NOT NULL THEN CONCAT('task:', task_label)\n"
        "    WHEN issue_label IS NOT NULL THEN CONCAT('issue:', issue_label)\n"
        "    WHEN pr_label IS NOT NULL THEN CONCAT('pr:', pr_label)",
        "WHEN task_label IS NOT NULL THEN task_label\n"
        "    WHEN issue_label IS NOT NULL THEN issue_label\n"
        "    WHEN pr_label IS NOT NULL THEN pr_label",
    )
    assert mut_r2_sql != sim.view_sql["usage_by_run"]
    mut_res9, _ = sim.eval_pipeline(s9_t1, [], s9_lc, seed_rows, sql_overrides={"usage_by_run": mut_r2_sql})
    assert len(mut_res9["usage_by_task"]) == 1, f"R2 mutation expected collapse to 1 row, got {len(mut_res9['usage_by_task'])}"

    # Probe F (r2 R1): Removing QUALIFY dedupe in usage_source_precedence_effective causes duplicate codex rows to sum tracks.
    mut_prec_sql = sim.view_sql["usage_source_precedence_effective"].replace(
        "QUALIFY ROW_NUMBER() OVER (\n"
        "  PARTITION BY LOWER(TRIM(harness))\n"
        "  ORDER BY updated_at DESC, LOWER(TRIM(preferred_track)) ASC\n"
        ") = 1",
        "",
    )
    assert mut_prec_sql != sim.view_sql["usage_source_precedence_effective"]
    mut_res13, _ = sim.eval_pipeline(
        s13_t1, s13_t2, [], prec_dup, sql_overrides={"usage_source_precedence_effective": mut_prec_sql}
    )
    mut_by_run13 = {r["run_id"]: r for r in mut_res13["usage_by_run"]}
    assert mut_by_run13["run-r1-dup"]["total_tokens"] > 99

    # Probe G (r2 R2): Dropping launch_failed from agent_runs fails differential test & started_launch_failed.
    mut_lf_sql = sim.view_sql["agent_runs"].replace("'stopped', 'halted', 'launch_failed'", "'stopped', 'halted'")
    assert mut_lf_sql != sim.view_sql["agent_runs"]
    _, lf_mismatches = check_differential(sql_overrides={"agent_runs": mut_lf_sql})
    assert lf_mismatches, "Dropping launch_failed did not fail differential test"

    # Probe H (r3 R1 open-segment check): Removing prev_is_start = TRUE guard fails differential test.
    mut_openseg_sql = sim.view_sql["agent_runs"].replace(
        "OR ((NOT is_start) AND prev_is_start = TRUE)",
        "OR (NOT is_start)",
    )
    assert mut_openseg_sql != sim.view_sql["agent_runs"]
    _, openseg_mismatches = check_differential(sql_overrides={"agent_runs": mut_openseg_sql})
    assert openseg_mismatches, "Removing open-segment check did not fail differential test"

    # Probe I (r3 R2 single-hop adoption): Capping run_aliases at 1 hop fails differential test & double_adopt.
    mut_1hop_sql = sim.view_sql["run_aliases"].replace("WHERE c.hop_count < 16", "WHERE c.hop_count < 1")
    assert mut_1hop_sql != sim.view_sql["run_aliases"]
    _, hop_mismatches = check_differential(sql_overrides={"run_aliases": mut_1hop_sql})
    assert hop_mismatches, "Capping run_aliases at 1 hop did not fail differential test"

    # Probe J (r3 R1 drop second segment): Taking MIN instead of SUM over closed segments fails differential test.
    mut_1seg_sql = sim.view_sql["agent_runs"].replace(
        "SUM(GREATEST(0, TIMESTAMP_DIFF(seg_stop, seg_start, SECOND)))",
        "MIN(GREATEST(0, TIMESTAMP_DIFF(seg_stop, seg_start, SECOND)))",
    )
    assert mut_1seg_sql != sim.view_sql["agent_runs"]
    _, seg_mismatches = check_differential(sql_overrides={"agent_runs": mut_1seg_sql})
    assert seg_mismatches, "Dropping second segment duration did not fail differential test"

    # Probe K (r4 O7 row_key dedupe): Removing QUALIFY dedupe in usage_best doubles remapped duplicate row_key (250 -> 500).
    mut_o7_sql, mut_o7_n = re.subn(
        r"QUALIFY ROW_NUMBER\(\) OVER \(.*?\)\s*=\s*1",
        "",
        sim.view_sql["usage_best"],
        count=1,
        flags=re.DOTALL,
    )
    assert mut_o7_n == 1 and mut_o7_sql != sim.view_sql["usage_best"]
    mut_res18, _ = sim.eval_pipeline([], s18_t2, sc_da["events"], seed_rows, sql_overrides={"usage_best": mut_o7_sql})
    assert mut_res18["usage_by_run"][0]["total_tokens"] == 500, (
        f"O7 mutation probe expected 500 tokens, got {mut_res18['usage_by_run'][0]['total_tokens']}"
    )

    # Probe L (cross-run T2 dedupe): Partitioning by canonical_run_id instead of agent_id inflates Scenario 19 (3900 -> 9600).
    mut_xrun_sql = sim.view_sql["usage_best"].replace(
        "WHEN u.track = 't2' AND u.agent_id IS NOT NULL AND u.agent_id != '' THEN u.agent_id",
        "WHEN u.track = 't2' AND u.agent_id IS NOT NULL AND u.agent_id != '' THEN COALESCE(ra.canonical_run_id, u.run_id)",
    )
    assert mut_xrun_sql != sim.view_sql["usage_best"]
    mut_res19, _ = sim.eval_pipeline([], s19_t2, s19_lc, seed_rows, sql_overrides={"usage_best": mut_xrun_sql})
    mut_task19 = {r["task_key"]: r["total_tokens"] for r in mut_res19["usage_by_task"]}
    assert mut_task19["task:replay-12831"] > 3900, (
        f"Cross-run T2 dedupe mutation probe did not inflate tokens: {mut_task19['task:replay-12831']}"
    )

    print(
        "[PASS] Mutation probes caught (13): analysis non-existent col, no-summing (1200 -> 2200), fallback (True -> False), "
        "fan-out (1500 -> 6000), r1 R1 subsets (190 -> 220), r1 R2 namespace (2 -> 1 rows), "
        f"r2 R1 precedence dedupe (99 -> {mut_by_run13['run-r1-dup']['total_tokens']}), "
        "r2 R2 launch_failed (diff fail), r3 R1 open-segment guard (diff fail), "
        "r3 R2 single-hop adoption (diff fail), r3 R1 drop second segment (diff fail), "
        f"r4 O7 row_key dedupe (250 -> 500), cross-run T2 dedupe (3900 -> {mut_task19['task:replay-12831']})"
    )
    print("[PASS] All P8.2c view parse, analysis, execution, differential, and mutation checks passed.")


if __name__ == "__main__":
    try:
        run_all()
    except Exception as exc:
        print(f"[FAIL] {exc}", file=sys.stderr)
        raise
