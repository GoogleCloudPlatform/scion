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

"""Offline ZetaSQL parser, analyzer, Go-oracle reference-evaluator, and
mutation-probe harness for the P8.3b BigQuery pricing seed tables and views
(`usage_priced`, `usage_priced_by_run`, `usage_priced_by_task`).

Dev-time verification tool (not a CI dependency). Uses the same pinned
`zetasql==0.1.5` virtualenv as `curatesim.py` and `viewsim.py`:

    python3 -m venv /tmp/zetasql-venv
    /tmp/zetasql-venv/bin/pip install -q "zetasql==0.1.5"
    /tmp/zetasql-venv/bin/python deploy/terraform/tools/curatesim/pricingsim.py

What this harness reports separately:
  1. PARSED (ZetaSQL Parser, maximum_features): the rendered per-snapshot
     `seed_pricing_snapshot.sql.tftpl` script and all 3 pricing views
     (`usage_priced`, `usage_priced_by_run`, `usage_priced_by_task`).
  2. ANALYZED (ZetaSQL Analyzer, maximum_features): all 5 MERGE statements
     from the rendered seed script and all 3 pricing views in DAG order against
     the checked-in JSON schemas and upstream view schemas, plus an analysis
     mutation probe confirming a bad column reference fails analysis.
  3. EXECUTED (ZetaSQL PreparedQuery reference evaluator vs. Go pkg/pricing
     oracle): executes `usage_priced`, `usage_priced_by_run`, and
     `usage_priced_by_task` verbatim over tables seeded from the real checked-in
     snapshot plus a test-only second snapshot, asserting exact decimal parity
     against the Go `pkg/pricing.Resolver` and `pkg/pricing.AggregateGroup`.
  4. MUTATION PROBES: confirms disabling whole-model-absent fallback, swapping
     override/reported precedence, changing `>` to `>=` on context thresholds,
     and allowing partial group sums each fail the parity/group assertions.
"""

from __future__ import annotations

import copy
import datetime as dt
from decimal import Decimal
import json
import pathlib
import re
import subprocess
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
SNAPSHOTS_DIR = REPO_ROOT / "pkg/pricing/snapshots"

PROJECT_ID = "example-project"
DATASET_ID = "scion_analytics_hub_prod_1_abc123"
HUB_ID = "hub-prod-1"
QUALIFIED_PREFIX = f"`{PROJECT_ID}.{DATASET_ID}."

PRICING_SEED_TABLES = (
    "pricing_snapshots",
    "model_prices",
    "model_aliases",
    "pricing_normalization",
    "unpriceable_models",
    "model_price_overrides",
)

UPSTREAM_VIEW_DAG = (
    "agent_dim_history",
    "agent_runs",
    "usage_rows",
    "agent_dim_current",
)

PRICING_VIEW_DAG = (
    "usage_priced",
    "usage_priced_by_run",
    "usage_priced_by_task",
)

EPOCH_DATE = dt.date(1970, 1, 1)
BIGNUMERIC_SCALE = Decimal("1e38")
NUMERIC_SCALE = Decimal("1e9")
# Tight tolerance (1e-12 USD = 1/1,000,000 of a micro-dollar) for exact decimal
# comparisons where rational division (reported scaling) has repeating digits.
EXACT_DEC_TOLERANCE = Decimal("1e-12")


def sql_escape(s: str) -> str:
    return s.replace("\\", "\\\\").replace("'", "\\'")


def render_view_template(filename: str) -> str:
    raw = (SQL_DIR / filename).read_text()
    rendered = raw.replace("${project_id}", PROJECT_ID).replace("${dataset_id}", DATASET_ID)
    unresolved = re.findall(r"\$\{[^}]+\}", rendered)
    assert not unresolved, f"{filename} has unresolved placeholders: {unresolved}"
    return rendered


def render_seed_sql(snap: dict[str, Any]) -> str:
    """Renders seed_pricing_snapshot.sql.tftpl identically to Terraform."""
    snap_date = snap["effective_date"]
    src = snap["source"]

    price_lines: list[str] = []
    for idx, p in enumerate(snap["prices"]):
        cr = f"CAST('{p['cache_read']}' AS BIGNUMERIC)" if p.get("cache_read") is not None else "CAST(NULL AS BIGNUMERIC)"
        cw5 = f"CAST('{p['cache_write_5m']}' AS BIGNUMERIC)" if p.get("cache_write_5m") is not None else "CAST(NULL AS BIGNUMERIC)"
        cw1 = f"CAST('{p['cache_write_1h']}' AS BIGNUMERIC)" if p.get("cache_write_1h") is not None else "CAST(NULL AS BIGNUMERIC)"
        sm = f"CAST('{p['speed_multiplier']}' AS BIGNUMERIC)" if p.get("speed_multiplier") is not None else "CAST(NULL AS BIGNUMERIC)"
        comma = "," if idx < len(snap["prices"]) - 1 else ""
        price_lines.append(
            f"    STRUCT('{sql_escape(p['model_key'])}', '{sql_escape(p['provider'])}', "
            f"'{sql_escape(p['service_tier'])}', {p['context_tier_threshold_tokens']}, "
            f"CAST('{p['input']}' AS BIGNUMERIC), CAST('{p['output']}' AS BIGNUMERIC), "
            f"{cr}, {cw5}, {cw1}, {sm}, '{sql_escape(p['pricing_source'])}', {p['priority']}){comma}"
        )

    aliases = sorted(snap.get("model_aliases", {}).items())
    alias_lines = [
        f"    STRUCT('{sql_escape(k)}', '{sql_escape(v)}'){',' if i < len(aliases) - 1 else ''}"
        for i, (k, v) in enumerate(aliases)
    ]

    norm = snap["normalization"]
    norm_rows: list[tuple[str, str, str | None, int]] = []
    for idx, pfx in enumerate(norm.get("strip_provider_prefixes", [])):
        norm_rows.append(("strip_provider_prefix", pfx, None, idx + 1))
    for idx, sfx in enumerate(norm.get("strip_suffixes", [])):
        norm_rows.append(("strip_suffix", sfx, None, idx + 1))
    for idx, (k, v) in enumerate(sorted(norm.get("service_tier_synonyms", {}).items())):
        norm_rows.append(("service_tier_synonym", k, v, idx + 1))
    norm_lines = [
        f"    STRUCT('{rt}', '{sql_escape(rv)}', "
        f"{repr(sql_escape(cv)) if cv is not None else 'CAST(NULL AS STRING)'}, {order})"
        f"{',' if i < len(norm_rows) - 1 else ''}"
        for i, (rt, rv, cv, order) in enumerate(norm_rows)
    ]

    unp = snap.get("unpriceable_models", [])
    unp_lines = [
        f"    STRUCT('{sql_escape(m)}'){',' if i < len(unp) - 1 else ''}"
        for i, m in enumerate(unp)
    ]

    return f"""BEGIN TRANSACTION;

MERGE `{PROJECT_ID}.{DATASET_ID}.pricing_snapshots` AS T
USING (
  SELECT
    DATE '{snap_date}' AS snapshot_date,
    {snap['schema_version']} AS schema_version,
    '{sql_escape(src['name'])}' AS source_name,
    '{sql_escape(src['repository'])}' AS source_repository,
    '{sql_escape(src['file'])}' AS source_file,
    '{sql_escape(src['commit_sha'])}' AS source_commit_sha,
    '{sql_escape(src['retrieved_at'])}' AS retrieved_at,
    '{sql_escape(src['license'])}' AS license,
    '{sql_escape(src['attribution'])}' AS attribution
) AS S
ON T.snapshot_date = S.snapshot_date
WHEN MATCHED THEN
  UPDATE SET
    schema_version = S.schema_version,
    source_name = S.source_name,
    source_repository = S.source_repository,
    source_file = S.source_file,
    source_commit_sha = S.source_commit_sha,
    retrieved_at = S.retrieved_at,
    license = S.license,
    attribution = S.attribution
WHEN NOT MATCHED BY TARGET THEN
  INSERT (snapshot_date, schema_version, source_name, source_repository, source_file, source_commit_sha, retrieved_at, license, attribution)
  VALUES (S.snapshot_date, S.schema_version, S.source_name, S.source_repository, S.source_file, S.source_commit_sha, S.retrieved_at, S.license, S.attribution);

MERGE `{PROJECT_ID}.{DATASET_ID}.model_prices` AS T
USING (
  SELECT
    DATE '{snap_date}' AS snapshot_date,
    r.model_key, r.provider, r.service_tier, r.context_tier_threshold_tokens,
    r.input_per_1m, r.output_per_1m, r.cache_read_per_1m, r.cache_write_5m_per_1m,
    r.cache_write_1h_per_1m, r.speed_multiplier, r.pricing_source, r.priority
  FROM UNNEST(ARRAY<STRUCT<
    model_key STRING, provider STRING, service_tier STRING,
    context_tier_threshold_tokens INT64, input_per_1m BIGNUMERIC, output_per_1m BIGNUMERIC,
    cache_read_per_1m BIGNUMERIC, cache_write_5m_per_1m BIGNUMERIC, cache_write_1h_per_1m BIGNUMERIC,
    speed_multiplier BIGNUMERIC, pricing_source STRING, priority INT64
  >>[
{chr(10).join(price_lines)}
  ]) AS r
) AS S
ON T.snapshot_date = S.snapshot_date
  AND T.model_key = S.model_key
  AND T.service_tier = S.service_tier
  AND T.context_tier_threshold_tokens = S.context_tier_threshold_tokens
  AND T.priority = S.priority
WHEN MATCHED THEN
  UPDATE SET
    provider = S.provider,
    input_per_1m = S.input_per_1m,
    output_per_1m = S.output_per_1m,
    cache_read_per_1m = S.cache_read_per_1m,
    cache_write_5m_per_1m = S.cache_write_5m_per_1m,
    cache_write_1h_per_1m = S.cache_write_1h_per_1m,
    speed_multiplier = S.speed_multiplier,
    pricing_source = S.pricing_source
WHEN NOT MATCHED BY TARGET THEN
  INSERT (snapshot_date, model_key, provider, service_tier, context_tier_threshold_tokens, input_per_1m, output_per_1m, cache_read_per_1m, cache_write_5m_per_1m, cache_write_1h_per_1m, speed_multiplier, pricing_source, priority)
  VALUES (S.snapshot_date, S.model_key, S.provider, S.service_tier, S.context_tier_threshold_tokens, S.input_per_1m, S.output_per_1m, S.cache_read_per_1m, S.cache_write_5m_per_1m, S.cache_write_1h_per_1m, S.speed_multiplier, S.pricing_source, S.priority)
WHEN NOT MATCHED BY SOURCE AND T.snapshot_date = DATE '{snap_date}' THEN
  DELETE;

MERGE `{PROJECT_ID}.{DATASET_ID}.model_aliases` AS T
USING (
  SELECT DATE '{snap_date}' AS snapshot_date, r.alias, r.model_key
  FROM UNNEST(ARRAY<STRUCT<alias STRING, model_key STRING>>[
{chr(10).join(alias_lines)}
  ]) AS r
) AS S
ON T.snapshot_date = S.snapshot_date AND T.alias = S.alias
WHEN MATCHED THEN UPDATE SET model_key = S.model_key
WHEN NOT MATCHED BY TARGET THEN INSERT (snapshot_date, alias, model_key) VALUES (S.snapshot_date, S.alias, S.model_key)
WHEN NOT MATCHED BY SOURCE AND T.snapshot_date = DATE '{snap_date}' THEN DELETE;

MERGE `{PROJECT_ID}.{DATASET_ID}.pricing_normalization` AS T
USING (
  SELECT DATE '{snap_date}' AS snapshot_date, r.rule_type, r.raw_value, r.canonical_value, r.rule_order
  FROM UNNEST(ARRAY<STRUCT<rule_type STRING, raw_value STRING, canonical_value STRING, rule_order INT64>>[
{chr(10).join(norm_lines)}
  ]) AS r
) AS S
ON T.snapshot_date = S.snapshot_date AND T.rule_type = S.rule_type AND T.raw_value = S.raw_value
WHEN MATCHED THEN UPDATE SET canonical_value = S.canonical_value, rule_order = S.rule_order
WHEN NOT MATCHED BY TARGET THEN INSERT (snapshot_date, rule_type, raw_value, canonical_value, rule_order) VALUES (S.snapshot_date, S.rule_type, S.raw_value, S.canonical_value, S.rule_order)
WHEN NOT MATCHED BY SOURCE AND T.snapshot_date = DATE '{snap_date}' THEN DELETE;

MERGE `{PROJECT_ID}.{DATASET_ID}.unpriceable_models` AS T
USING (
  SELECT DATE '{snap_date}' AS snapshot_date, r.model_key
  FROM UNNEST(ARRAY<STRUCT<model_key STRING>>[
{chr(10).join(unp_lines)}
  ]) AS r
) AS S
ON T.snapshot_date = S.snapshot_date AND T.model_key = S.model_key
WHEN NOT MATCHED BY TARGET THEN INSERT (snapshot_date, model_key) VALUES (S.snapshot_date, S.model_key)
WHEN NOT MATCHED BY SOURCE AND T.snapshot_date = DATE '{snap_date}' THEN DELETE;

COMMIT TRANSACTION;
"""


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


def encode_fixed_decimal(val: Decimal | str, scale: Decimal) -> bytes:
    d = val if isinstance(val, Decimal) else Decimal(str(val))
    scaled = int((d * scale).to_integral_exact())
    if scaled == 0:
        return b"\x00"
    nbytes = max(1, (scaled.bit_length() + 8) // 8)
    return scaled.to_bytes(nbytes, byteorder="little", signed=True)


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
    if kind == TypeKind.TYPE_DATE:
        d = val if isinstance(val, dt.date) else dt.date.fromisoformat(str(val))
        return ProtoValue(date_value=(d - EPOCH_DATE).days)
    if kind == TypeKind.TYPE_NUMERIC:
        return ProtoValue(numeric_value=encode_fixed_decimal(val, NUMERIC_SCALE))
    if kind == TypeKind.TYPE_BIGNUMERIC:
        return ProtoValue(bignumeric_value=encode_fixed_decimal(val, BIGNUMERIC_SCALE))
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
    if kind == TypeKind.TYPE_DATE:
        return (EPOCH_DATE + dt.timedelta(days=v.date_value)).isoformat()
    if kind == TypeKind.TYPE_NUMERIC:
        return Decimal(int.from_bytes(v.numeric_value, "little", signed=True)) / NUMERIC_SCALE
    if kind == TypeKind.TYPE_BIGNUMERIC:
        return Decimal(int.from_bytes(v.bignumeric_value, "little", signed=True)) / BIGNUMERIC_SCALE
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


def snapshots_to_seed_rows(snapshots: list[dict[str, Any]]) -> dict[str, list[dict[str, Any]]]:
    """Converts snapshot JSON dicts into rows for the 5 pricing seed tables."""
    out: dict[str, list[dict[str, Any]]] = {
        "pricing_snapshots": [],
        "model_prices": [],
        "model_aliases": [],
        "pricing_normalization": [],
        "unpriceable_models": [],
    }
    for snap in snapshots:
        sd = snap["effective_date"]
        src = snap["source"]
        out["pricing_snapshots"].append({
            "snapshot_date": sd,
            "schema_version": snap["schema_version"],
            "source_name": src["name"],
            "source_repository": src["repository"],
            "source_file": src["file"],
            "source_commit_sha": src["commit_sha"],
            "retrieved_at": src["retrieved_at"],
            "license": src["license"],
            "attribution": src["attribution"],
        })
        for p in snap["prices"]:
            out["model_prices"].append({
                "snapshot_date": sd,
                "model_key": p["model_key"],
                "provider": p["provider"],
                "service_tier": p["service_tier"],
                "context_tier_threshold_tokens": p["context_tier_threshold_tokens"],
                "input_per_1m": p["input"],
                "output_per_1m": p["output"],
                "cache_read_per_1m": p.get("cache_read"),
                "cache_write_5m_per_1m": p.get("cache_write_5m"),
                "cache_write_1h_per_1m": p.get("cache_write_1h"),
                "speed_multiplier": p.get("speed_multiplier"),
                "pricing_source": p["pricing_source"],
                "priority": p["priority"],
            })
        for alias, target in sorted(snap.get("model_aliases", {}).items()):
            out["model_aliases"].append({
                "snapshot_date": sd,
                "alias": alias,
                "model_key": target,
            })
        norm = snap["normalization"]
        for idx, pfx in enumerate(norm.get("strip_provider_prefixes", [])):
            out["pricing_normalization"].append({
                "snapshot_date": sd,
                "rule_type": "strip_provider_prefix",
                "raw_value": pfx,
                "canonical_value": None,
                "rule_order": idx + 1,
            })
        for idx, sfx in enumerate(norm.get("strip_suffixes", [])):
            out["pricing_normalization"].append({
                "snapshot_date": sd,
                "rule_type": "strip_suffix",
                "raw_value": sfx,
                "canonical_value": None,
                "rule_order": idx + 1,
            })
        for idx, (raw_t, canon_t) in enumerate(sorted(norm.get("service_tier_synonyms", {}).items())):
            out["pricing_normalization"].append({
                "snapshot_date": sd,
                "rule_type": "service_tier_synonym",
                "raw_value": raw_t,
                "canonical_value": canon_t,
                "rule_order": idx + 1,
            })
        for m in snap.get("unpriceable_models", []):
            out["unpriceable_models"].append({
                "snapshot_date": sd,
                "model_key": m,
            })
    return out


def build_second_test_snapshot(real_snap: dict[str, Any]) -> dict[str, Any]:
    """Synthesizes an in-memory second snapshot (2027-01-15) for multi-snapshot
    parity testing. Never written to pkg/pricing/snapshots/.
    """
    snap2 = copy.deepcopy(real_snap)
    snap2["effective_date"] = "2027-01-15"
    snap2["source"]["retrieved_at"] = "2027-01-15"
    snap2["source"]["commit_sha"] = "0000000000000000000000000000000000000002"

    new_prices = []
    for p in snap2["prices"]:
        # Drop gemini-2.5-flash completely -> tests whole-model-absent fallback.
        if p["model_key"] == "gemini-2.5-flash":
            continue
        # Drop gemini-2.5-pro flex tier AND priority 200k tier -> tests NO
        # partial fallback when model is present + cross-tier context guard!
        if p["model_key"] == "gemini-2.5-pro":
            if p["service_tier"] == "flex":
                continue
            if p["service_tier"] == "priority" and p["context_tier_threshold_tokens"] > 0:
                continue
        # Reprice claude-haiku-4-5 to verify LEAD() window switch!
        if p["model_key"] == "claude-haiku-4-5" and p["service_tier"] == "default":
            p = copy.deepcopy(p)
            p["input"] = "1.5"
            p["output"] = "7.5"
        new_prices.append(p)
    snap2["prices"] = new_prices

    # Remove any alias targeting dropped gemini-2.5-flash (if any).
    snap2["model_aliases"] = {
        k: v for k, v in snap2["model_aliases"].items() if v != "gemini-2.5-flash"
    }
    return snap2


def build_test_overrides() -> list[dict[str, Any]]:
    return [
        # 1. Windowed override with speed_multiplier on claude-haiku-4-5
        #    [2026-12-10T00:00:00Z, 2026-12-20T00:00:00Z)
        {
            "model_key": "claude-haiku-4-5",
            "provider": "anthropic",
            "service_tier": "default",
            "context_tier_threshold_tokens": 0,
            "effective_from": "2026-12-10T00:00:00Z",
            "effective_to": "2026-12-20T00:00:00Z",
            "input": "0.8",
            "output": "4",
            "cache_read": "0.08",
            "cache_write_5m": "1",
            "cache_write_1h": "1.6",
            "speed_multiplier": "1.5",
            "pricing_source": "operator_override",
            "priority": 100,
        },
        # 2. Open-ended override at threshold=0 beating catalog 200k tier on gemini-2.5-pro
        {
            "model_key": "gemini-2.5-pro",
            "provider": "gemini",
            "service_tier": "default",
            "context_tier_threshold_tokens": 0,
            "effective_from": "2027-02-01T00:00:00Z",
            "effective_to": None,
            "input": "1.1",
            "output": "6.6",
            "cache_read": "0.11",
            "cache_write_5m": None,
            "cache_write_1h": None,
            "speed_multiplier": None,
            "pricing_source": "operator_override",
            "priority": 100,
        },
        # 3. Partial override missing cache_write_1h rate on claude-fable-5
        #    -> falls through to reported USD when available, unpriced otherwise.
        {
            "model_key": "claude-fable-5",
            "provider": "anthropic",
            "service_tier": "default",
            "context_tier_threshold_tokens": 0,
            "effective_from": "2026-12-05T00:00:00Z",
            "effective_to": "2026-12-06T00:00:00Z",
            "input": "9",
            "output": "45",
            "cache_read": "0.9",
            "cache_write_5m": "11",
            "cache_write_1h": None,
            "speed_multiplier": None,
            "pricing_source": "operator_override",
            "priority": 100,
        },
    ]


def override_to_bq_row(ov: dict[str, Any]) -> dict[str, Any]:
    return {
        "model_key": ov["model_key"],
        "provider": ov["provider"],
        "service_tier": ov["service_tier"],
        "context_tier_threshold_tokens": ov["context_tier_threshold_tokens"],
        "effective_from": ov["effective_from"],
        "effective_to": ov.get("effective_to"),
        "input_per_1m": ov["input"],
        "output_per_1m": ov["output"],
        "cache_read_per_1m": ov.get("cache_read"),
        "cache_write_5m_per_1m": ov.get("cache_write_5m"),
        "cache_write_1h_per_1m": ov.get("cache_write_1h"),
        "speed_multiplier": ov.get("speed_multiplier"),
        "pricing_source": ov["pricing_source"],
        "priority": ov["priority"],
        "notes": "test override",
        "updated_at": "2026-12-02T00:00:00Z",
    }


def make_usage_row(
    row_key: str,
    model: str,
    event_ts: str,
    *,
    track: str = "t2",
    run_id: str = "run-parity",
    agent_id: str = "agent-1",
    harness: str = "codex",
    harness_config: str | None = "codex-default",
    service_tier: str | None = "default",
    calls: int = 1,
    input_tok: int | None = 1000,
    output_tok: int | None = 500,
    cache_read: int | None = 0,
    cache_write: int | None = 0,
    cache_write_1h: int | None = 0,
    reasoning: int | None = 0,
    context_input_total: int | None = None,
    reported_cost_micros: int | None = None,
    reported_cost_currency: str | None = None,
) -> dict[str, Any]:
    if track == "t1":
        harness_config = None
        service_tier = None
        context_input_total = None
    return {
        "hub_id": HUB_ID,
        "track": track,
        "row_key": row_key,
        "run_id": run_id,
        "project_id": "proj-1",
        "agent_id": agent_id,
        "billing_user_id": "user-1",
        "harness": harness,
        "harness_config": harness_config,
        "model": model,
        "service_tier": service_tier,
        "event_ts": event_ts,
        "calls": calls,
        "input": input_tok,
        "output": output_tok,
        "cache_read": cache_read,
        "cache_write": cache_write,
        "cache_write_1h": cache_write_1h,
        "reasoning": reasoning,
        "context_input_total": context_input_total,
        "reported_cost_micros": reported_cost_micros,
        "reported_cost_currency": reported_cost_currency,
    }


def build_parity_fixture_rows() -> list[dict[str, Any]]:
    """Comprehensive fixture covering every pricing rule in pkg/pricing/README.md."""
    return [
        # 1. Event BEFORE first snapshot (2026-12-02) -> uses snapshot 0 (all numeric cols non-zero incl. reasoning & cache_write_1h)
        make_usage_row("r01_before_first_snap", "claude-haiku-4-5", "2026-11-01T12:00:00Z",
                       input_tok=2000, output_tok=1000, cache_read=500, cache_write=400, cache_write_1h=100, reasoning=250),
        # 2. Exact first snapshot date + 5m/1h cache write split + cache savings + non-zero reasoning
        make_usage_row("r02_snap0_exact_cache", "claude-haiku-4-5", "2026-12-02T00:00:00Z",
                       input_tok=10000, output_tok=2000, cache_read=50000, cache_write=3000, cache_write_1h=1000, reasoning=400),
        # 3. Dot-versioned alias (claude-haiku-4.5 -> claude-haiku-4-5)
        make_usage_row("r03_alias_dot_version", "claude-haiku-4.5", "2026-12-03T10:00:00Z",
                       input_tok=1000, output_tok=500),
        # 4. Provider prefix stripping (anthropic/)
        make_usage_row("r04_prefix_anthropic", "anthropic/claude-haiku-4-5", "2026-12-03T10:01:00Z",
                       input_tok=1000, output_tok=500),
        # 5. Suffix stripping ([1m])
        make_usage_row("r05_suffix_1m", "claude-haiku-4-5[1m]", "2026-12-03T10:02:00Z",
                       input_tok=1000, output_tok=500),
        # 6. Combined provider prefix + alias + [1m] suffix (case-insensitive)
        make_usage_row("r06_prefix_alias_suffix", "  Anthropic/Claude-Haiku-4.5[1m] ", "2026-12-03T10:03:00Z",
                       input_tok=1000, output_tok=500),
        # 7. Reseller prefix MUST NOT be stripped (bedrock/ -> unpriced model_not_found)
        make_usage_row("r07_reseller_bedrock", "bedrock/claude-haiku-4-5", "2026-12-03T10:04:00Z",
                       input_tok=1000, output_tok=500),
        # 8. Service tier synonym: "standard" -> "default"
        make_usage_row("r08_tier_synonym_standard", "gemini-2.5-pro", "2026-12-03T10:05:00Z",
                       service_tier="Standard", input_tok=1000, output_tok=500, context_input_total=50000),
        # 9. Service tier synonym: "" -> "default"
        make_usage_row("r09_tier_synonym_empty", "gemini-2.5-pro", "2026-12-03T10:06:00Z",
                       service_tier="", input_tok=1000, output_tok=500, context_input_total=50000),
        # 10. Non-default service tier: priority
        make_usage_row("r10_tier_priority", "gemini-2.5-pro", "2026-12-03T10:07:00Z",
                       service_tier="priority", input_tok=1000, output_tok=500, context_input_total=50000),
        # 11. Non-default service tier: flex
        make_usage_row("r11_tier_flex", "gemini-2.5-pro", "2026-12-03T10:08:00Z",
                       service_tier="flex", input_tok=1000, output_tok=500, context_input_total=50000),
        # 12. Unknown service tier -> no_matching_tier
        make_usage_row("r12_tier_unknown", "gemini-2.5-pro", "2026-12-03T10:09:00Z",
                       service_tier="batch", input_tok=1000, output_tok=500, context_input_total=50000),
        # 13. Context threshold exact boundary: == 200000 MUST stay on base tier (strict >)
        make_usage_row("r13_ctx_eq_200k", "gemini-2.5-pro", "2026-12-03T10:10:00Z",
                       service_tier="default", input_tok=1000, output_tok=500, context_input_total=200000),
        # 14. Context threshold + 1: 200001 MUST select >200k tier
        make_usage_row("r14_ctx_gt_200k", "gemini-2.5-pro", "2026-12-03T10:11:00Z",
                       service_tier="default", input_tok=1000, output_tok=500, context_input_total=200001),
        # 15. Context threshold exact boundary on 100k model (claude-haiku-5-5): == 100000 -> base
        make_usage_row("r15_ctx_eq_100k", "claude-haiku-5-5", "2026-12-03T10:12:00Z",
                       input_tok=1000, output_tok=500, context_input_total=100000),
        # 16. Context threshold + 1 on 100k model: 100001 -> >100k tier
        make_usage_row("r16_ctx_gt_100k", "claude-haiku-5-5", "2026-12-03T10:13:00Z",
                       input_tok=1000, output_tok=500, context_input_total=100001),
        # 17. Missing cache_read rate -> unpriced (missing_cache_read_rate)
        make_usage_row("r17_missing_cache_read", "gemini-exp-1114", "2026-12-03T10:14:00Z",
                       input_tok=1000, output_tok=500, cache_read=100),
        # 18. Missing cache_write_5m rate -> unpriced (missing_cache_write_5m_rate)
        make_usage_row("r18_missing_cache_write_5m", "gemini-2.5-flash", "2026-12-03T10:15:00Z",
                       input_tok=1000, output_tok=500, cache_write=100, cache_write_1h=0),
        # 19. Missing cache_write_1h rate -> unpriced (missing_cache_write_1h_rate)
        make_usage_row("r19_missing_cache_write_1h", "gemini-2.5-flash", "2026-12-03T10:16:00Z",
                       input_tok=1000, output_tok=500, cache_write=100, cache_write_1h=100),
        # 20. Unpriceable bare family name (claude-sonnet)
        make_usage_row("r20_unpriceable_bare", "claude-sonnet", "2026-12-03T10:17:00Z",
                       input_tok=1000, output_tok=500),
        # 21. Unpriceable with provider prefix (anthropic/claude-opus)
        make_usage_row("r21_unpriceable_prefixed", "anthropic/claude-opus", "2026-12-03T10:18:00Z",
                       input_tok=1000, output_tok=500),
        # 22. Snapshot 2 (2027-01-15): updated price on claude-haiku-4-5
        make_usage_row("r22_snap1_new_price", "claude-haiku-4-5", "2027-01-15T00:00:00Z",
                       input_tok=1000, output_tok=500),
        # 23. Snapshot 2 (2027-01-15): whole-model-absent fallback for gemini-2.5-flash -> snap 0!
        make_usage_row("r23_snap1_absent_fallback", "gemini-2.5-flash", "2027-01-16T00:00:00Z",
                       input_tok=1000, output_tok=500, cache_read=200),
        # 24. Snapshot 2 (2027-01-15): dropped service tier (flex) on present model gemini-2.5-pro -> NO fallback!
        make_usage_row("r24_snap1_dropped_tier_no_fallback", "gemini-2.5-pro", "2027-01-16T00:00:00Z",
                       service_tier="flex", input_tok=1000, output_tok=500, context_input_total=50000),
        # 25. Snapshot 2 (2027-01-15): cross-tier context guard (priority has no 200k row, default has 200k) -> no_matching_tier!
        make_usage_row("r25_cross_tier_guard", "gemini-2.5-pro", "2027-01-16T00:00:00Z",
                       service_tier="priority", input_tok=1000, output_tok=500, context_input_total=250000),
        # 26. Override boundary: effective_from - 1s -> catalog
        make_usage_row("r26_ov_before_start", "claude-haiku-4-5", "2026-12-09T23:59:59Z",
                       input_tok=1000, output_tok=500),
        # 27. Override boundary: == effective_from (inclusive) with speed_multiplier=1.5 AND beats reported USD!
        make_usage_row("r27_ov_at_start_beats_reported", "claude-haiku-4-5", "2026-12-10T00:00:00Z",
                       input_tok=1000, output_tok=500, cache_read=200, reported_cost_micros=999999, reported_cost_currency="USD"),
        # 28. Override boundary: effective_to - 1s (inclusive)
        make_usage_row("r28_ov_before_end", "claude-haiku-4-5", "2026-12-19T23:59:59Z",
                       input_tok=1000, output_tok=500),
        # 29. Override boundary: == effective_to (exclusive) -> catalog
        make_usage_row("r29_ov_at_end_exclusive", "claude-haiku-4-5", "2026-12-20T00:00:00Z",
                       input_tok=1000, output_tok=500),
        # 30. Override priority beats catalog context tier (threshold=0 override on 250k context)
        make_usage_row("r30_ov_beats_cat_context_tier", "gemini-2.5-pro", "2027-02-02T00:00:00Z",
                       service_tier="default", input_tok=1000, output_tok=500, context_input_total=250000),
        # 31. Partial override cannot price (missing cache_write_1h) + reported USD -> falls through to reported!
        make_usage_row("r31_ov_fallthrough_to_reported", "claude-fable-5", "2026-12-05T12:00:00Z",
                       input_tok=1000, output_tok=500, cache_write=200, cache_write_1h=200,
                       reported_cost_micros=50000, reported_cost_currency="USD"),
        # 32. Partial override cannot price + NO reported USD -> unpriced (missing_cache_write_1h_rate)
        make_usage_row("r32_ov_missing_rate_no_reported", "claude-fable-5", "2026-12-05T12:00:00Z",
                       input_tok=1000, output_tok=500, cache_write=200, cache_write_1h=200),
        # 33. Reported USD with catalog breakdown -> proportional scaling
        make_usage_row("r33_reported_with_breakdown", "claude-haiku-4-5", "2026-12-03T12:00:00Z",
                       input_tok=10000, output_tok=2000, cache_read=5000,
                       reported_cost_micros=30000, reported_cost_currency="USD"),
        # 34. Reported USD without catalog breakdown (unknown model) -> total_cost_usd set, categories NULL
        make_usage_row("r34_reported_no_breakdown", "unknown-custom-model", "2026-12-03T12:01:00Z",
                       input_tok=1000, output_tok=500, reported_cost_micros=12345, reported_cost_currency=""),
        # 35. ReportedCostMicros = 0 -> valid $0.00 reported cost!
        make_usage_row("r35_reported_zero_micros", "claude-haiku-4-5", "2026-12-03T12:02:00Z",
                       input_tok=1000, output_tok=500, reported_cost_micros=0, reported_cost_currency="USD"),
        # 36. Non-USD reported currency ignored -> falls through to catalog
        make_usage_row("r36_reported_non_usd_ignored", "claude-haiku-4-5", "2026-12-03T12:03:00Z",
                       input_tok=1000, output_tok=500, reported_cost_micros=50000, reported_cost_currency="EUR"),
        # 37. Track 1 NULL columns (single call): service_tier=NULL->default, ctx=NULL->input+cache_read+cache_write (>200k!)
        make_usage_row("r37_t1_single_call_ctx_inferred", "gemini-2.5-pro", "2026-12-03T12:04:00Z",
                       track="t1", harness="claude", calls=1, input_tok=150000, output_tok=500, cache_read=60000),
        # 38. Track 1 NULL columns (aggregated calls > 1) on context-tiered model -> aggregated_calls_on_tiered_model
        make_usage_row("r38_t1_agg_tiered_unpriced", "gemini-2.5-pro", "2026-12-03T12:05:00Z",
                       track="t1", harness="claude", calls=3, input_tok=150000, output_tok=500, cache_read=60000),
        # 39. Track 1 NULL columns (aggregated calls > 1) on untiered model -> prices normally!
        make_usage_row("r39_t1_agg_untiered_priced", "claude-haiku-4-5", "2026-12-03T12:06:00Z",
                       track="t1", harness="claude", calls=3, input_tok=1000, output_tok=500),
        # 40. Malformed: negative calls
        make_usage_row("r40_malformed_neg_calls", "claude-haiku-4-5", "2026-12-03T12:07:00Z",
                       calls=-1, input_tok=1000, output_tok=500),
        # 41. Malformed: negative tokens
        make_usage_row("r41_malformed_neg_tokens", "claude-haiku-4-5", "2026-12-03T12:08:00Z",
                       input_tok=-10, output_tok=500),
        # 42. Malformed: cache_write_1h > cache_write
        make_usage_row("r42_malformed_inconsistent_cw", "claude-haiku-4-5", "2026-12-03T12:09:00Z",
                       input_tok=1000, output_tok=500, cache_write=100, cache_write_1h=200),
    ]


def build_group_fixture_rows() -> list[dict[str, Any]]:
    """Rows for testing usage_priced_by_run and usage_priced_by_task honesty."""
    return [
        # run-clean: two priced rows (t2 preferred for codex) + ignored t1 row (must NOT sum tracks!)
        # Sets non-zero reasoning and cache_write_1h to verify summable_tokens excludes subsets.
        make_usage_row("g1_t2_a", "claude-haiku-4-5", "2026-12-03T10:00:00Z",
                       track="t2", run_id="run-clean", agent_id="ag-clean", harness="codex",
                       input_tok=1000, output_tok=500, cache_read=2000, cache_write=300, cache_write_1h=100, reasoning=250),
        make_usage_row("g1_t2_b", "claude-haiku-4-5", "2026-12-03T10:01:00Z",
                       track="t2", run_id="run-clean", agent_id="ag-clean", harness="codex",
                       input_tok=2000, output_tok=1000, reasoning=150),
        make_usage_row("g1_t1_ignored", "claude-haiku-4-5", "2026-12-03T10:00:00Z",
                       track="t1", run_id="run-clean", agent_id="ag-clean", harness="codex",
                       input_tok=999999, output_tok=999999),
        # run-poisoned: 1 priced row + 1 token-bearing unpriced row -> total_cost_usd MUST be NULL!
        make_usage_row("g2_priced", "claude-haiku-4-5", "2026-12-03T11:00:00Z",
                       track="t2", run_id="run-poisoned", agent_id="ag-poison", harness="codex",
                       input_tok=1000, output_tok=500, reasoning=100),
        make_usage_row("g2_unpriced", "unknown-model-xyz", "2026-12-03T11:01:00Z",
                       track="t2", run_id="run-poisoned", agent_id="ag-poison", harness="codex",
                       input_tok=500, output_tok=200),
        # run-zero-tok: 1 priced row + 1 valid zero-token unpriced row -> MUST NOT poison total_cost_usd!
        make_usage_row("g3_priced", "claude-haiku-4-5", "2026-12-03T12:00:00Z",
                       track="t2", run_id="run-zero-tok", agent_id="ag-zero", harness="codex",
                       input_tok=1000, output_tok=500),
        make_usage_row("g3_zero_unpriced", "unknown-model-xyz", "2026-12-03T12:01:00Z",
                       track="t2", run_id="run-zero-tok", agent_id="ag-zero", harness="codex",
                       input_tok=0, output_tok=0),
        # run-malformed-zero: 1 priced row + 1 malformed zero-token row -> MUST poison total_cost_usd!
        make_usage_row("g4_priced", "claude-haiku-4-5", "2026-12-03T13:00:00Z",
                       track="t2", run_id="run-malformed-zero", agent_id="ag-mal", harness="codex",
                       input_tok=1000, output_tok=500),
        make_usage_row("g4_malformed", "claude-haiku-4-5", "2026-12-03T13:01:00Z",
                       track="t2", run_id="run-malformed-zero", agent_id="ag-mal", harness="codex",
                       calls=-1, input_tok=0, output_tok=0),
    ]


def invoke_go_oracle(
    snapshots: list[dict[str, Any]],
    overrides: list[dict[str, Any]],
    rows: list[dict[str, Any]],
    groups: dict[str, list[str]],
) -> dict[str, Any]:
    payload = {
        "snapshots": snapshots,
        "overrides": overrides,
        "rows": [
            {
                "row_key": r["row_key"],
                "model": r["model"] or "",
                "service_tier": r["service_tier"] or "",
                "event_ts": r["event_ts"],
                "calls": r["calls"] or 0,
                "input": r["input"],
                "output": r["output"],
                "cache_read": r["cache_read"],
                "cache_write": r["cache_write"],
                "cache_write_1h": r["cache_write_1h"],
                "context_input_total": r["context_input_total"],
                "reported_cost_micros": r["reported_cost_micros"],
                "reported_cost_currency": r["reported_cost_currency"] or "",
            }
            for r in rows
        ],
        "groups": groups,
    }
    proc = subprocess.run(
        ["go", "run", "-buildvcs=false", "./deploy/terraform/tools/pricingoracle"],
        cwd=REPO_ROOT,
        input=json.dumps(payload),
        text=True,
        capture_output=True,
        check=False,
    )
    if proc.returncode != 0:
        raise RuntimeError(f"pricingoracle failed (rc={proc.returncode}):\n{proc.stderr}")
    return json.loads(proc.stdout)


def assert_dec_equal(label: str, got: Decimal | None, want_str: str | None) -> None:
    if want_str is None:
        assert got is None, f"{label}: got {got}, want None"
        return
    assert got is not None, f"{label}: got None, want {want_str}"
    want = Decimal(want_str)
    diff = abs(got - want)
    assert diff <= EXACT_DEC_TOLERANCE, (
        f"{label}: decimal mismatch: got={got}, want={want}, diff={diff} > {EXACT_DEC_TOLERANCE}"
    )


class PricingSimulator:
    def __init__(self) -> None:
        self.lang = LanguageOptions.maximum_features()
        self.opts = AnalyzerOptions(language_options=self.lang)
        self.real_snap = json.loads((SNAPSHOTS_DIR / "2026-12-02.json").read_text())
        self.seed_sql = render_seed_sql(self.real_snap)
        self.upstream_view_sql = {v: render_view_template(f"{v}.sql.tftpl") for v in UPSTREAM_VIEW_DAG}
        self.pricing_view_sql = {v: render_view_template(f"{v}.sql.tftpl") for v in PRICING_VIEW_DAG}

        self.base_schemas: dict[str, list[tuple[str, Any]]] = {}
        for name in (
            "curated_usage_events",
            "curated_usage_records",
            "curated_lifecycle_events",
            "usage_source_precedence",
            *PRICING_SEED_TABLES,
        ):
            fields = json.loads((SCHEMAS_DIR / f"{name}.json").read_text())
            self.base_schemas[name] = [(f["name"], bq_field_to_type(f)) for f in fields]

    def _build_catalog(self, table_cols: dict[str, list[tuple[str, Any]]]):
        cb = CatalogBuilder("pricingsim").with_builtin_functions(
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
        Parser.parse_script_static(self.seed_sql, self.lang)
        parsed = ["seed_pricing_snapshot.sql.tftpl (script)"]
        for v in PRICING_VIEW_DAG:
            Parser.parse_statement_static(self.pricing_view_sql[v], self.lang)
            parsed.append(f"{v}.sql.tftpl")
        print(f"[PASS] PARSED ({len(parsed)}): {', '.join(parsed)}")

    def verify_analyze(self) -> dict[str, list[tuple[str, Any]]]:
        table_cols: dict[str, list[tuple[str, Any]]] = dict(self.base_schemas)

        # 1. Analyze every MERGE statement in the rendered seed script.
        merge_stmts = re.findall(r"(?is)\bMERGE\b.*?;", self.seed_sql)
        assert len(merge_stmts) == 5, f"expected 5 MERGE statements in seed SQL, got {len(merge_stmts)}"
        cat_seed = self._build_catalog(table_cols)
        for stmt in merge_stmts:
            Analyzer(self.opts, cat_seed).analyze_statement(self._rewrite_qualified(stmt))

        # 2. Register upstream views (usage_rows, agent_dim_current, agent_runs).
        for v in UPSTREAM_VIEW_DAG:
            q = self._rewrite_qualified(self.upstream_view_sql[v])
            cat = self._build_catalog(table_cols)
            with PreparedQuery.builder().set_sql(q).set_catalog(cat).set_analyzer_options(self.opts).prepare() as pq:
                table_cols[v] = [(c.name, c.type) for c in pq.columns]

        # 3. Analyze every new pricing view in DAG order.
        for v in PRICING_VIEW_DAG:
            q = self._rewrite_qualified(self.pricing_view_sql[v])
            cat = self._build_catalog(table_cols)
            Analyzer(self.opts, cat).analyze_statement(q)
            with PreparedQuery.builder().set_sql(q).set_catalog(cat).set_analyzer_options(self.opts).prepare() as pq:
                table_cols[v] = [(c.name, c.type) for c in pq.columns]

        # 4. Analysis mutation probe: bad column reference MUST fail analysis.
        bad_sql = self._rewrite_qualified(self.pricing_view_sql["usage_priced"]).replace(
            "reported_cost_currency,\n    COALESCE(calls < 0, FALSE)",
            "reported_cost_currency, nonexistent_pricing_col_probe,\n    COALESCE(calls < 0, FALSE)",
            1,
        )
        assert bad_sql != self._rewrite_qualified(self.pricing_view_sql["usage_priced"]), (
            "analysis mutation probe failed to inject bad column"
        )
        failed = False
        try:
            Analyzer(self.opts, self._build_catalog(table_cols)).analyze_statement(bad_sql)
        except Exception:
            failed = True
        assert failed, "analysis mutation probe: nonexistent column unexpectedly passed Analyzer!"

        print(
            "[PASS] ANALYZED (5 seed MERGEs + 3 pricing views: "
            "usage_priced, usage_priced_by_run, usage_priced_by_task) "
            "+ bad-column mutation probe failed as expected"
        )
        return table_cols

    def _build_eval_tables(
        self,
        table_cols: dict[str, list[tuple[str, Any]]],
        snapshots: list[dict[str, Any]],
        overrides: list[dict[str, Any]],
        usage_rows: list[dict[str, Any]],
    ) -> dict[str, tuple[list[tuple[str, Any]], TableContent]]:
        seed_rows = snapshots_to_seed_rows(snapshots)
        tables: dict[str, tuple[list[tuple[str, Any]], TableContent]] = {}
        for tname in ("pricing_snapshots", "model_prices", "model_aliases", "pricing_normalization", "unpriceable_models"):
            cols = table_cols[tname]
            tables[tname] = (cols, self._rows_to_tc(cols, seed_rows[tname]))
        ov_cols = table_cols["model_price_overrides"]
        tables["model_price_overrides"] = (ov_cols, self._rows_to_tc(ov_cols, [override_to_bq_row(o) for o in overrides]))
        ur_cols = table_cols["usage_rows"]
        tables["usage_rows"] = (ur_cols, self._rows_to_tc(ur_cols, usage_rows))

        prec_cols = table_cols["usage_source_precedence"]
        tables["usage_source_precedence"] = (
            prec_cols,
            self._rows_to_tc(prec_cols, [
                {"harness": "claude", "preferred_track": "t1", "notes": "C6", "updated_at": "2026-12-02T00:00:00Z"},
                {"harness": "codex", "preferred_track": "t2", "notes": "C6", "updated_at": "2026-12-02T00:00:00Z"},
            ]),
        )
        dim_cols = table_cols["agent_dim_current"]
        tables["agent_dim_current"] = (
            dim_cols,
            self._rows_to_tc(dim_cols, [
                {
                    "hub_id": HUB_ID, "agent_id": "ag-clean", "project_id": "proj-1",
                    "harness_config": "codex-default", "requested_template": "dev", "effective_template": "dev",
                    "labels": [{"key": "task", "value": "task-clean"}, {"key": "area", "value": "tokenomics"}],
                    "valid_from": "2026-12-03T09:00:00Z", "valid_to": None, "is_current": True,
                },
                {
                    "hub_id": HUB_ID, "agent_id": "ag-poison", "project_id": "proj-1",
                    "harness_config": "codex-default", "requested_template": "dev", "effective_template": "dev",
                    "labels": [{"key": "task", "value": "task-poisoned"}],
                    "valid_from": "2026-12-03T09:00:00Z", "valid_to": None, "is_current": True,
                },
            ]),
        )
        runs_cols = table_cols["agent_runs"]
        tables["agent_runs"] = (
            runs_cols,
            self._rows_to_tc(runs_cols, [
                {
                    "hub_id": HUB_ID, "agent_id": "ag-clean", "run_id": "run-clean",
                    "started_at": "2026-12-03T09:59:00Z", "stopped_at": "2026-12-03T10:05:00Z",
                    "duration_sec": 360, "task_completed_at": "2026-12-03T10:04:00Z",
                },
                {
                    "hub_id": HUB_ID, "agent_id": "ag-poison", "run_id": "run-poisoned",
                    "started_at": "2026-12-03T10:59:00Z", "stopped_at": "2026-12-03T11:05:00Z",
                    "duration_sec": 360, "task_completed_at": None,
                },
            ]),
        )
        return tables

    def _assert_parity(
        self,
        sql_rows: list[dict[str, Any]],
        oracle_rows: list[dict[str, Any]],
    ) -> None:
        by_key = {r["row_key"]: r for r in sql_rows}
        assert len(by_key) == len(oracle_rows), f"row count mismatch: sql={len(by_key)}, oracle={len(oracle_rows)}"
        for want in oracle_rows:
            rk = want["row_key"]
            got = by_key[rk]
            assert got["cost_source"] == want["cost_source"], f"{rk}: cost_source got={got['cost_source']} want={want['cost_source']}"
            want_canon = want["canonical_model"] or None
            assert got["canonical_model"] == want_canon, f"{rk}: canonical_model got={got['canonical_model']} want={want_canon}"
            assert got["unpriced_reason"] == want["unpriced_reason"], f"{rk}: unpriced_reason got={got['unpriced_reason']} want={want['unpriced_reason']}"
            assert got["malformed"] == want["malformed"], f"{rk}: malformed got={got['malformed']} want={want['malformed']}"
            assert got["summable_tokens"] == want["summable_tokens"], f"{rk}: summable_tokens got={got['summable_tokens']} want={want['summable_tokens']}"
            assert got["unpriced_tokens"] == want["unpriced_tokens"], f"{rk}: unpriced_tokens got={got['unpriced_tokens']} want={want['unpriced_tokens']}"
            assert got["pricing_source"] == want["pricing_source"], f"{rk}: pricing_source got={got['pricing_source']} want={want['pricing_source']}"
            assert got["matched_service_tier"] == want["matched_service_tier"], f"{rk}: matched_service_tier got={got['matched_service_tier']} want={want['matched_service_tier']}"
            assert got["matched_context_tier_threshold_tokens"] == want["matched_context_tier_threshold_tokens"], (
                f"{rk}: matched_threshold got={got['matched_context_tier_threshold_tokens']} want={want['matched_context_tier_threshold_tokens']}"
            )
            assert got["matched_priority"] == want["matched_priority"], f"{rk}: matched_priority got={got['matched_priority']} want={want['matched_priority']}"

            for col in (
                "total_cost_usd",
                "input_cost_usd",
                "output_cost_usd",
                "cache_read_cost_usd",
                "cache_write_5m_cost_usd",
                "cache_write_1h_cost_usd",
                "cache_savings_usd",
            ):
                assert_dec_equal(f"{rk}.{col}", got[col], want[col])

    def _assert_group_honesty(
        self,
        run_rows: list[dict[str, Any]],
        task_rows: list[dict[str, Any]],
        oracle_groups: dict[str, dict[str, Any]],
    ) -> None:
        by_run = {r["run_id"]: r for r in run_rows}
        for run_id, want in oracle_groups.items():
            got = by_run[run_id]
            assert got["priced_rows"] == want["priced_rows"], f"{run_id}: priced_rows got={got['priced_rows']} want={want['priced_rows']}"
            assert got["unpriced_rows"] == want["unpriced_rows"], f"{run_id}: unpriced_rows got={got['unpriced_rows']} want={want['unpriced_rows']}"
            assert got["unpriced_tokens"] == want["unpriced_tokens"], f"{run_id}: unpriced_tokens got={got['unpriced_tokens']} want={want['unpriced_tokens']}"
            assert_dec_equal(f"{run_id}.total_cost_usd", got["total_cost_usd"], want["total_cost_usd"])
            assert_dec_equal(f"{run_id}.priced_subtotal_usd", got["priced_subtotal_usd"], want["priced_subtotal_usd"])
            assert_dec_equal(f"{run_id}.cache_savings_usd", got["cache_savings_usd"], want["cache_savings_usd"])

        # Verify task rollup preserves all-or-nothing honesty without label fan-out,
        # and summable_tokens excludes reasoning and cache_write_1h subsets.
        assert by_run["run-clean"]["summable_tokens"] == (1000 + 500 + 2000 + 300) + (2000 + 1000), (
            f"run-clean summable_tokens={by_run['run-clean']['summable_tokens']} must exclude reasoning/cache_write_1h"
        )
        by_task = {t["task_key"]: t for t in task_rows}
        assert by_task["task-clean"]["total_cost_usd"] is not None
        assert by_task["task-clean"]["summable_tokens"] == (1000 + 500 + 2000 + 300) + (2000 + 1000)
        assert_dec_equal("task-clean.total_cost_usd", by_task["task-clean"]["total_cost_usd"], oracle_groups["run-clean"]["total_cost_usd"])
        assert by_task["task-poisoned"]["total_cost_usd"] is None
        assert by_task["task-poisoned"]["unpriced_rows"] == 1
        assert_dec_equal("task-poisoned.priced_subtotal_usd", by_task["task-poisoned"]["priced_subtotal_usd"], oracle_groups["run-poisoned"]["priced_subtotal_usd"])

    def verify_execute_and_mutations(self, table_cols: dict[str, list[tuple[str, Any]]]) -> None:
        snap2 = build_second_test_snapshot(self.real_snap)
        snapshots = [self.real_snap, snap2]
        overrides = build_test_overrides()

        parity_rows = build_parity_fixture_rows()
        group_rows = build_group_fixture_rows()
        all_rows = parity_rows + group_rows
        groups = {
            "run-clean": ["g1_t2_a", "g1_t2_b"],
            "run-poisoned": ["g2_priced", "g2_unpriced"],
            "run-zero-tok": ["g3_priced", "g3_zero_unpriced"],
            "run-malformed-zero": ["g4_priced", "g4_malformed"],
        }

        oracle = invoke_go_oracle(snapshots, overrides, all_rows, groups)
        oracle_parity = [r for r in oracle["rows"] if r["row_key"].startswith("r")]

        # Execute usage_priced over parity rows.
        tables_parity = self._build_eval_tables(table_cols, snapshots, overrides, parity_rows)
        _, _, priced_parity = self._run_select(self.pricing_view_sql["usage_priced"], tables_parity)
        self._assert_parity(priced_parity, oracle_parity)

        # Execute usage_priced -> usage_priced_by_run -> usage_priced_by_task over group rows.
        tables_group = self._build_eval_tables(table_cols, snapshots, overrides, group_rows)
        up_cols, up_tc, _ = self._run_select(self.pricing_view_sql["usage_priced"], tables_group)
        tables_group["usage_priced"] = (up_cols, up_tc)
        run_cols, run_tc, run_rows = self._run_select(self.pricing_view_sql["usage_priced_by_run"], tables_group)
        tables_group["usage_priced_by_run"] = (run_cols, run_tc)
        _, _, task_rows = self._run_select(self.pricing_view_sql["usage_priced_by_task"], tables_group)
        self._assert_group_honesty(run_rows, task_rows, oracle["groups"])

        print(
            f"[PASS] EXECUTED (Go-oracle exact parity: {len(parity_rows)}/42 usage_priced cases "
            f"across 2 snapshots + {len(groups)}/4 group-honesty runs + task rollup, tol={EXACT_DEC_TOLERANCE} USD)"
        )

        # --- Semantic Mutation Probes ---
        probes = [
            (
                "drop_whole_model_fallback",
                self.pricing_view_sql["usage_priced"].replace(
                    "ON sw.snapshot_date <= u.active_snapshot_date",
                    "ON sw.snapshot_date = u.active_snapshot_date",
                    1,
                ),
            ),
            (
                "swap_override_reported_precedence",
                self.pricing_view_sql["usage_priced"].replace(
                    "WHEN t.ov_prices_row THEN 'override'\n      WHEN t.has_ov_match AND NOT t.has_reported_usd THEN 'unpriced'\n      WHEN t.has_reported_usd THEN 'reported'",
                    "WHEN t.has_reported_usd THEN 'reported'\n      WHEN t.ov_prices_row THEN 'override'\n      WHEN t.has_ov_match AND NOT t.has_reported_usd THEN 'unpriced'",
                    1,
                ),
            ),
            (
                "gte_context_threshold",
                self.pricing_view_sql["usage_priced"].replace(
                    "AND u.lookup_context_input_total > mp.context_tier_threshold_tokens",
                    "AND u.lookup_context_input_total >= mp.context_tier_threshold_tokens",
                    1,
                ),
            ),
        ]
        for name, mutated_sql in probes:
            assert mutated_sql != self.pricing_view_sql["usage_priced"], f"probe {name} failed to mutate SQL"
            _, _, mut_rows = self._run_select(mutated_sql, tables_parity)
            caught = False
            try:
                self._assert_parity(mut_rows, oracle_parity)
            except AssertionError:
                caught = True
            assert caught, f"mutation probe {name} unexpectedly passed parity!"

        # Probe 4: allow partial group sums in usage_priced_by_run.
        mut_run_sql = self.pricing_view_sql["usage_priced_by_run"].replace(
            "IF(unpriced_rows = 0, priced_subtotal_usd, CAST(NULL AS BIGNUMERIC)) AS total_cost_usd",
            "priced_subtotal_usd AS total_cost_usd",
            1,
        )
        assert mut_run_sql != self.pricing_view_sql["usage_priced_by_run"], "probe partial_group_sum failed to mutate SQL"
        _, _, mut_run_rows = self._run_select(mut_run_sql, tables_group)
        caught_group = False
        try:
            self._assert_group_honesty(mut_run_rows, task_rows, oracle["groups"])
        except AssertionError:
            caught_group = True
        assert caught_group, "mutation probe partial_group_sum unexpectedly passed group honesty!"

        print(
            "[PASS] MUTATION PROBES (4/4 caught): "
            "drop_whole_model_fallback, swap_override_reported_precedence, "
            "gte_context_threshold, partial_group_sum"
        )


def main() -> int:
    if zetasql.__version__ != PINNED_ZETASQL_VERSION:
        print(
            f"ERROR: pricingsim requires zetasql=={PINNED_ZETASQL_VERSION}, got {zetasql.__version__}",
            file=sys.stderr,
        )
        return 2
    sim = PricingSimulator()
    sim.verify_parse()
    table_cols = sim.verify_analyze()
    sim.verify_execute_and_mutations(table_cols)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
