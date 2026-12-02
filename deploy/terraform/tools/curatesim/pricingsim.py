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
mutation-probe harness for the P8.3b BigQuery pricing seed tables, override
validating/diagnostic views, and pricing views.

Dev-time verification tool (not a CI dependency). Uses the same pinned
`zetasql==0.1.5` virtualenv as `curatesim.py` and `viewsim.py`:

    python3 -m venv /tmp/zetasql-venv
    /tmp/zetasql-venv/bin/pip install -q "zetasql==0.1.5"
    /tmp/zetasql-venv/bin/python deploy/terraform/tools/curatesim/pricingsim.py

What this harness reports separately:
  1. PARSED (ZetaSQL Parser, maximum_features): Terraform-rendered
     `seed_pricing_snapshot.sql.tftpl` script across ALL `pkg/pricing/snapshots/*.json`
     and all 5 pricing views (`model_price_overrides_effective`,
     `model_price_overrides_issues`, `usage_priced`, `usage_priced_by_run`,
     `usage_priced_by_task`).
  2. ANALYZED (ZetaSQL Analyzer, maximum_features): all 5 MERGE statements
     from the verbatim Terraform-rendered seed script and all 5 pricing views
     in DAG order against checked-in schemas and upstream views (`usage_rows`,
     `usage_best`, `agent_dim_current`, `agent_runs`), plus a bad-column
     analysis mutation probe.
  3. EXECUTED (ZetaSQL PreparedQuery reference evaluator vs. Go pkg/pricing
     oracle):
     - Executes all 5 `USING (...)` SELECTs from the verbatim Terraform-rendered
       seed SQL and asserts exact row equality with `pkg/pricing/snapshots/*.json`,
       plus a control-character/newline escaping roundtrip probe (O6).
     - Executes `usage_priced` verbatim over 56+ parity & adversarial cases
       across all real snapshots + a synthetic second snapshot (in both forward
       and reversed row order for C1), asserting EXACT equality (diff == 0) on
       all unscaled costs and <= 1e-24 USD on reported-cost scaled categories (O1),
       plus strict 1:1 row count / zero fan-out (O2).
     - Executes `usage_best` -> `usage_priced_by_run` -> `usage_priced_by_task`
       including the INT64 overflow saturation group (R1) and non-zero
       `reasoning`/`cache_write_1h` subsets.
     - Executes all 11 operator-edit invalid/overlapping override scenarios
       through both Go `pricing.NewResolver` (must refuse) and SQL
       (`model_price_overrides_effective`, `model_price_overrides_issues`,
       `usage_priced`: zero fan-out, non-silent outcomes, no negative prices).
  4. MUTATION PROBES (5/5 semantic + 1 analysis):
     - bad column reference fails Analyzer
     - drop whole-model-absent fallback fails parity
     - swap override/reported precedence fails parity
     - `>=` on catalog context threshold fails parity
     - `>=` on override context threshold fails parity
     - allow partial group sums fails group honesty
"""

from __future__ import annotations

import copy
import datetime as dt
from decimal import Decimal
from fractions import Fraction
import json
import os
import pathlib
import re
import shutil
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
SNAPSHOTS_DIR = REPO_ROOT / "pkg/pricing/snapshots"

PROJECT_ID = "example-project"
DATASET_ID = "scion_analytics_hub_prod_1_abc123"
HUB_ID = "hub-prod-1"
QUALIFIED_PREFIX = f"`{PROJECT_ID}.{DATASET_ID}."

MAX_INT64 = 9223372036854775807

PRICING_SEED_TABLES = (
    "pricing_snapshots",
    "model_prices",
    "model_aliases",
    "pricing_normalization",
    "unpriceable_models",
    "model_price_overrides",
)

UPSTREAM_VIEW_DAG = (
    "usage_source_precedence_effective",
    "agent_dim_history",
    "agent_runs",
    "usage_rows",
    "agent_dim_current",
    "usage_best",
)

PRICING_VIEW_DAG = (
    "model_price_overrides_effective",
    "model_price_overrides_issues",
    "usage_priced",
    "usage_priced_by_run",
    "usage_priced_by_task",
)

EPOCH_DATE = dt.date(1970, 1, 1)
BIGNUMERIC_SCALE = Decimal("1e38")
NUMERIC_SCALE = Decimal("1e9")
# Reported-cost proportional scaling involves rational division rounded to
# BIGNUMERIC's 38 fractional digits; 1e-24 USD is 10^18x tighter than a
# micro-dollar while accommodating repeating decimals cleanly.
SCALED_FRAC_TOLERANCE = Fraction(1, 10**24)


def load_all_real_snapshots() -> list[dict[str, Any]]:
    files = sorted(SNAPSHOTS_DIR.glob("*.json"))
    assert files, f"no snapshot JSON files found in {SNAPSHOTS_DIR}"
    return [json.loads(p.read_text()) for p in files]


def render_view_template(filename: str) -> str:
    raw = (SQL_DIR / filename).read_text()
    rendered = raw.replace("${project_id}", PROJECT_ID).replace("${dataset_id}", DATASET_ID)
    unresolved = re.findall(r"\$\{[^}]+\}", rendered)
    assert not unresolved, f"{filename} has unresolved placeholders: {unresolved}"
    return rendered


def render_seed_sql_via_terraform(snapshots_dir: pathlib.Path) -> tuple[str, str]:
    """Renders seed_pricing_snapshot.sql.tftpl verbatim through Terraform's
    templatefile() using the exact same flattening logic as warehouse_pricing.tf.
    Falls back to Python only if terraform is absent from PATH.
    """
    tf_bin = shutil.which("terraform")
    if tf_bin is None and pathlib.Path("/tmp/bin/terraform").is_file():
        tf_bin = "/tmp/bin/terraform"

    if tf_bin is not None:
        with tempfile.TemporaryDirectory(prefix="pricingsim-tf-") as tmpdir:
            tmppath = pathlib.Path(tmpdir)
            tpl_path = SQL_DIR / "seed_pricing_snapshot.sql.tftpl"
            (tmppath / "main.tf").write_text(f"""
locals {{
  snapshot_files = sort(tolist(fileset({json.dumps(str(snapshots_dir))}, "*.json")))
  snapshots_list = [
    for fname in local.snapshot_files :
    jsondecode(file("{snapshots_dir}/${{fname}}"))
  ]
  all_prices = flatten([
    for snap in local.snapshots_list : [
      for p in snap.prices : {{
        snapshot_date                 = snap.effective_date
        model_key                     = p.model_key
        provider                      = p.provider
        service_tier                  = p.service_tier
        context_tier_threshold_tokens = p.context_tier_threshold_tokens
        input                         = p.input
        output                        = p.output
        cache_read                    = p.cache_read
        cache_write_5m                = p.cache_write_5m
        cache_write_1h                = p.cache_write_1h
        speed_multiplier              = try(p.speed_multiplier, null)
        pricing_source                = p.pricing_source
        priority                      = p.priority
      }}
    ]
  ])
  all_aliases = flatten([
    for snap in local.snapshots_list : [
      for alias in sort(keys(snap.model_aliases)) : {{
        snapshot_date = snap.effective_date
        alias         = alias
        model_key     = snap.model_aliases[alias]
      }}
    ]
  ])
  all_normalization = flatten([
    for snap in local.snapshots_list : concat(
      [for idx, prefix in snap.normalization.strip_provider_prefixes : {{ snapshot_date = snap.effective_date, rule_type = "strip_provider_prefix", raw_value = prefix, canonical_value = null, rule_order = idx + 1 }}],
      [for idx, suffix in snap.normalization.strip_suffixes : {{ snapshot_date = snap.effective_date, rule_type = "strip_suffix", raw_value = suffix, canonical_value = null, rule_order = idx + 1 }}],
      [for idx, raw_tier in sort(keys(snap.normalization.service_tier_synonyms)) : {{ snapshot_date = snap.effective_date, rule_type = "service_tier_synonym", raw_value = raw_tier, canonical_value = snap.normalization.service_tier_synonyms[raw_tier], rule_order = idx + 1 }}],
    )
  ])
  all_unpriceable = flatten([
    for snap in local.snapshots_list : [
      for m in snap.unpriceable_models : {{ snapshot_date = snap.effective_date, model_key = m }}
    ]
  ])
  seed_sql = templatefile({json.dumps(str(tpl_path))}, {{
    project_id        = {json.dumps(PROJECT_ID)}
    dataset_id        = {json.dumps(DATASET_ID)}
    snapshots         = local.snapshots_list
    all_prices        = local.all_prices
    all_aliases       = local.all_aliases
    all_normalization = local.all_normalization
    all_unpriceable   = local.all_unpriceable
  }})
}}
""")
            proc = subprocess.run(
                [tf_bin, "console"],
                cwd=tmppath,
                input="jsonencode(local.seed_sql)\n",
                text=True,
                capture_output=True,
                check=False,
            )
            if proc.returncode != 0:
                raise RuntimeError(f"terraform console failed (rc={proc.returncode}):\n{proc.stderr}")
            # terraform console prints a JSON-encoded string literal wrapped in quotes
            raw_line = proc.stdout.strip()
            rendered = json.loads(json.loads(raw_line))
            return rendered, f"terraform templatefile ({tf_bin})"

    raise RuntimeError("terraform binary not found on PATH or /tmp/bin/terraform (required for verbatim O3 seed verification)")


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
                "input_per_1m": Decimal(p["input"]),
                "output_per_1m": Decimal(p["output"]),
                "cache_read_per_1m": Decimal(p["cache_read"]) if p.get("cache_read") is not None else None,
                "cache_write_5m_per_1m": Decimal(p["cache_write_5m"]) if p.get("cache_write_5m") is not None else None,
                "cache_write_1h_per_1m": Decimal(p["cache_write_1h"]) if p.get("cache_write_1h") is not None else None,
                "speed_multiplier": Decimal(p["speed_multiplier"]) if p.get("speed_multiplier") is not None else None,
                "pricing_source": p["pricing_source"],
                "priority": p["priority"],
            })
        for alias, target in sorted(snap.get("model_aliases", {}).items()):
            out["model_aliases"].append({"snapshot_date": sd, "alias": alias, "model_key": target})
        norm = snap["normalization"]
        for idx, pfx in enumerate(norm.get("strip_provider_prefixes", [])):
            out["pricing_normalization"].append({
                "snapshot_date": sd, "rule_type": "strip_provider_prefix",
                "raw_value": pfx, "canonical_value": None, "rule_order": idx + 1,
            })
        for idx, sfx in enumerate(norm.get("strip_suffixes", [])):
            out["pricing_normalization"].append({
                "snapshot_date": sd, "rule_type": "strip_suffix",
                "raw_value": sfx, "canonical_value": None, "rule_order": idx + 1,
            })
        for idx, (raw_t, canon_t) in enumerate(sorted(norm.get("service_tier_synonyms", {}).items())):
            out["pricing_normalization"].append({
                "snapshot_date": sd, "rule_type": "service_tier_synonym",
                "raw_value": raw_t, "canonical_value": canon_t, "rule_order": idx + 1,
            })
        for m in snap.get("unpriceable_models", []):
            out["unpriceable_models"].append({"snapshot_date": sd, "model_key": m})
    return out


def build_second_test_snapshot(latest_real: dict[str, Any]) -> dict[str, Any]:
    """Synthesizes an in-memory second snapshot (2027-01-15) for multi-snapshot
    parity testing. Never written to pkg/pricing/snapshots/.
    """
    snap2 = copy.deepcopy(latest_real)
    snap2["effective_date"] = "2027-01-15"
    snap2["source"]["retrieved_at"] = "2027-01-15"
    snap2["source"]["commit_sha"] = "0000000000000000000000000000000000000002"

    new_prices = []
    for p in snap2["prices"]:
        if p["model_key"] == "gemini-2.5-flash":
            continue
        if p["model_key"] == "gemini-2.5-pro":
            if p["service_tier"] == "flex":
                continue
            if p["service_tier"] == "priority" and p["context_tier_threshold_tokens"] > 0:
                continue
        if p["model_key"] == "claude-haiku-4-5" and p["service_tier"] == "default":
            p = copy.deepcopy(p)
            p["input"] = "1.5"
            p["output"] = "7.5"
        new_prices.append(p)
    snap2["prices"] = new_prices
    snap2["model_aliases"] = {
        k: v for k, v in snap2["model_aliases"].items() if v != "gemini-2.5-flash"
    }
    return snap2


def build_test_overrides() -> list[dict[str, Any]]:
    return [
        # 1. Windowed override with speed_multiplier on claude-haiku-4-5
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
        # 2. Higher-priority override (priority=150 vs 100) on claude-haiku-4-5
        {
            "model_key": "claude-haiku-4-5",
            "provider": "anthropic",
            "service_tier": "default",
            "context_tier_threshold_tokens": 0,
            "effective_from": "2026-12-15T00:00:00Z",
            "effective_to": "2026-12-16T00:00:00Z",
            "input": "0.5",
            "output": "2.5",
            "cache_read": "0.05",
            "cache_write_5m": "0.6",
            "cache_write_1h": "1.0",
            "speed_multiplier": None,
            "pricing_source": "operator_override",
            "priority": 150,
        },
        # 3. Open-ended override at threshold=0 beating catalog 200k tier on gemini-2.5-pro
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
        # 4. Partial override missing cache_write_1h rate on claude-fable-5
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
        # 5. Context-tiered override on claude-haiku-5-5 (default base + 150k tier, priority base only -> tests override threshold ==/+1, cross-tier guard, aggregated tiered override!)
        {
            "model_key": "claude-haiku-5-5",
            "provider": "anthropic",
            "service_tier": "default",
            "context_tier_threshold_tokens": 0,
            "effective_from": "2026-12-07T00:00:00Z",
            "effective_to": "2026-12-08T00:00:00Z",
            "input": "0.4",
            "output": "2",
            "cache_read": "0.04",
            "cache_write_5m": "0.5",
            "cache_write_1h": "0.8",
            "speed_multiplier": None,
            "pricing_source": "operator_override",
            "priority": 100,
        },
        {
            "model_key": "claude-haiku-5-5",
            "provider": "anthropic",
            "service_tier": "default",
            "context_tier_threshold_tokens": 150000,
            "effective_from": "2026-12-07T00:00:00Z",
            "effective_to": "2026-12-08T00:00:00Z",
            "input": "0.9",
            "output": "4.5",
            "cache_read": "0.09",
            "cache_write_5m": "1.1",
            "cache_write_1h": "1.8",
            "speed_multiplier": None,
            "pricing_source": "operator_override",
            "priority": 100,
        },
        {
            "model_key": "claude-haiku-5-5",
            "provider": "anthropic",
            "service_tier": "priority",
            "context_tier_threshold_tokens": 0,
            "effective_from": "2026-12-07T00:00:00Z",
            "effective_to": "2026-12-08T00:00:00Z",
            "input": "0.7",
            "output": "3.5",
            "cache_read": "0.07",
            "cache_write_5m": "0.9",
            "cache_write_1h": "1.4",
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
    model: str | None,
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
    """56 parity + adversarial fixture rows covering every rule in pkg/pricing/README.md and O4."""
    return [
        # 1-42: Core pricing rules
        make_usage_row("r01_before_first_snap", "claude-haiku-4-5", "2026-11-01T12:00:00Z",
                       input_tok=2000, output_tok=1000, cache_read=500, cache_write=400, cache_write_1h=100, reasoning=250),
        make_usage_row("r02_snap0_exact_cache", "claude-haiku-4-5", "2026-12-02T00:00:00Z",
                       input_tok=10000, output_tok=2000, cache_read=50000, cache_write=3000, cache_write_1h=1000, reasoning=400),
        make_usage_row("r03_alias_dot_version", "claude-haiku-4.5", "2026-12-03T10:00:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r04_prefix_anthropic", "anthropic/claude-haiku-4-5", "2026-12-03T10:01:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r05_suffix_1m", "claude-haiku-4-5[1m]", "2026-12-03T10:02:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r06_prefix_alias_suffix", "  Anthropic/Claude-Haiku-4.5[1m] ", "2026-12-03T10:03:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r07_reseller_bedrock", "bedrock/claude-haiku-4-5", "2026-12-03T10:04:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r08_tier_synonym_standard", "gemini-2.5-pro", "2026-12-03T10:05:00Z",
                       service_tier="Standard", input_tok=1000, output_tok=500, context_input_total=50000),
        make_usage_row("r09_tier_synonym_empty", "gemini-2.5-pro", "2026-12-03T10:06:00Z",
                       service_tier="", input_tok=1000, output_tok=500, context_input_total=50000),
        make_usage_row("r10_tier_priority", "gemini-2.5-pro", "2026-12-03T10:07:00Z",
                       service_tier="priority", input_tok=1000, output_tok=500, context_input_total=50000),
        make_usage_row("r11_tier_flex", "gemini-2.5-pro", "2026-12-03T10:08:00Z",
                       service_tier="flex", input_tok=1000, output_tok=500, context_input_total=50000),
        make_usage_row("r12_tier_unknown", "gemini-2.5-pro", "2026-12-03T10:09:00Z",
                       service_tier="batch", input_tok=1000, output_tok=500, context_input_total=50000),
        make_usage_row("r13_ctx_eq_200k", "gemini-2.5-pro", "2026-12-03T10:10:00Z",
                       service_tier="default", input_tok=1000, output_tok=500, context_input_total=200000),
        make_usage_row("r14_ctx_gt_200k", "gemini-2.5-pro", "2026-12-03T10:11:00Z",
                       service_tier="default", input_tok=1000, output_tok=500, context_input_total=200001),
        make_usage_row("r15_ctx_eq_100k", "claude-haiku-5-5", "2026-12-03T10:12:00Z",
                       input_tok=1000, output_tok=500, context_input_total=100000),
        make_usage_row("r16_ctx_gt_100k", "claude-haiku-5-5", "2026-12-03T10:13:00Z",
                       input_tok=1000, output_tok=500, context_input_total=100001),
        make_usage_row("r17_missing_cache_read", "gemini-exp-1114", "2026-12-03T10:14:00Z",
                       input_tok=1000, output_tok=500, cache_read=100),
        make_usage_row("r18_missing_cache_write_5m", "gemini-2.5-flash", "2026-12-03T10:15:00Z",
                       input_tok=1000, output_tok=500, cache_write=100, cache_write_1h=0),
        make_usage_row("r19_missing_cache_write_1h", "gemini-2.5-flash", "2026-12-03T10:16:00Z",
                       input_tok=1000, output_tok=500, cache_write=100, cache_write_1h=100),
        make_usage_row("r20_unpriceable_bare", "claude-sonnet", "2026-12-03T10:17:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r21_unpriceable_prefixed", "anthropic/claude-opus", "2026-12-03T10:18:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r22_snap1_new_price", "claude-haiku-4-5", "2027-01-15T00:00:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r23_snap1_absent_fallback", "gemini-2.5-flash", "2027-01-16T00:00:00Z",
                       input_tok=1000, output_tok=500, cache_read=200),
        make_usage_row("r24_snap1_dropped_tier_no_fallback", "gemini-2.5-pro", "2027-01-16T00:00:00Z",
                       service_tier="flex", input_tok=1000, output_tok=500, context_input_total=50000),
        make_usage_row("r25_cross_tier_guard", "gemini-2.5-pro", "2027-01-16T00:00:00Z",
                       service_tier="priority", input_tok=1000, output_tok=500, context_input_total=250000),
        make_usage_row("r26_ov_before_start", "claude-haiku-4-5", "2026-12-09T23:59:59Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r27_ov_at_start_beats_reported", "claude-haiku-4-5", "2026-12-10T00:00:00Z",
                       input_tok=1000, output_tok=500, cache_read=200, reported_cost_micros=999999, reported_cost_currency="USD"),
        make_usage_row("r28_ov_before_end", "claude-haiku-4-5", "2026-12-19T23:59:59Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r29_ov_at_end_exclusive", "claude-haiku-4-5", "2026-12-20T00:00:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r30_ov_beats_cat_context_tier", "gemini-2.5-pro", "2027-02-02T00:00:00Z",
                       service_tier="default", input_tok=1000, output_tok=500, context_input_total=250000),
        make_usage_row("r31_ov_fallthrough_to_reported", "claude-fable-5", "2026-12-05T12:00:00Z",
                       input_tok=1000, output_tok=500, cache_write=200, cache_write_1h=200,
                       reported_cost_micros=50000, reported_cost_currency="USD"),
        make_usage_row("r32_ov_missing_rate_no_reported", "claude-fable-5", "2026-12-05T12:00:00Z",
                       input_tok=1000, output_tok=500, cache_write=200, cache_write_1h=200),
        make_usage_row("r33_reported_with_breakdown", "claude-haiku-4-5", "2026-12-03T12:00:00Z",
                       input_tok=10000, output_tok=2000, cache_read=5000,
                       reported_cost_micros=30000, reported_cost_currency="USD"),
        make_usage_row("r34_reported_no_breakdown", "unknown-custom-model", "2026-12-03T12:01:00Z",
                       input_tok=1000, output_tok=500, reported_cost_micros=12345, reported_cost_currency=""),
        make_usage_row("r35_reported_zero_micros", "claude-haiku-4-5", "2026-12-03T12:02:00Z",
                       input_tok=1000, output_tok=500, reported_cost_micros=0, reported_cost_currency="USD"),
        make_usage_row("r36_reported_non_usd_ignored", "claude-haiku-4-5", "2026-12-03T12:03:00Z",
                       input_tok=1000, output_tok=500, reported_cost_micros=50000, reported_cost_currency="EUR"),
        make_usage_row("r37_t1_single_call_ctx_inferred", "gemini-2.5-pro", "2026-12-03T12:04:00Z",
                       track="t1", harness="claude", calls=1, input_tok=150000, output_tok=500, cache_read=60000),
        make_usage_row("r38_t1_agg_tiered_unpriced", "gemini-2.5-pro", "2026-12-03T12:05:00Z",
                       track="t1", harness="claude", calls=3, input_tok=150000, output_tok=500, cache_read=60000),
        make_usage_row("r39_t1_agg_untiered_priced", "claude-haiku-4-5", "2026-12-03T12:06:00Z",
                       track="t1", harness="claude", calls=3, input_tok=1000, output_tok=500),
        make_usage_row("r40_malformed_neg_calls", "claude-haiku-4-5", "2026-12-03T12:07:00Z",
                       calls=-1, input_tok=1000, output_tok=500),
        make_usage_row("r41_malformed_neg_tokens", "claude-haiku-4-5", "2026-12-03T12:08:00Z",
                       input_tok=-10, output_tok=500),
        make_usage_row("r42_malformed_inconsistent_cw", "claude-haiku-4-5", "2026-12-03T12:09:00Z",
                       input_tok=1000, output_tok=500, cache_write=100, cache_write_1h=200),
        # 43-56: O4 adversarial cases
        # O4.1: context-tiered override == threshold (150000 -> base) and threshold + 1 (150001 -> 150k tier)
        make_usage_row("r43_ov_ctx_eq_150k", "claude-haiku-5-5", "2026-12-07T12:00:00Z",
                       input_tok=1000, output_tok=500, context_input_total=150000),
        make_usage_row("r44_ov_ctx_gt_150k", "claude-haiku-5-5", "2026-12-07T12:01:00Z",
                       input_tok=1000, output_tok=500, context_input_total=150001),
        # O4.2: override cross-tier guard (priority tier has no 150k row while default does -> no_matching_tier -> falls to catalog/unpriced)
        make_usage_row("r45_ov_cross_tier_guard", "claude-haiku-5-5", "2026-12-07T12:02:00Z",
                       service_tier="priority", input_tok=1000, output_tok=500, context_input_total=160000),
        # O4.3: aggregated calls on tiered override, without and with reported cost
        make_usage_row("r46_ov_agg_tiered_no_reported", "claude-haiku-5-5", "2026-12-07T12:03:00Z",
                       calls=2, input_tok=1000, output_tok=500, context_input_total=None),
        make_usage_row("r47_ov_agg_tiered_with_reported", "claude-haiku-5-5", "2026-12-07T12:04:00Z",
                       calls=2, input_tok=1000, output_tok=500, context_input_total=None,
                       reported_cost_micros=75000, reported_cost_currency="USD"),
        # O4.4: override resolved via alias + prefix + [1m]
        make_usage_row("r48_ov_alias_prefix_suffix", "anthropic/claude-haiku-4.5[1m]", "2026-12-11T12:00:00Z",
                       input_tok=1000, output_tok=500),
        # O4.5: override priority ordering (150 beats 100)
        make_usage_row("r49_ov_priority_150_beats_100", "claude-haiku-4-5", "2026-12-15T12:00:00Z",
                       input_tok=1000, output_tok=500),
        # O4.6: overflow-malformed row
        make_usage_row("r50_malformed_overflow", "claude-haiku-4-5", "2026-12-03T12:10:00Z",
                       input_tok=MAX_INT64 - 5, output_tok=10),
        # O4.7: negative reported_cost_micros (ignored -> catalog)
        make_usage_row("r51_neg_reported_micros", "claude-haiku-4-5", "2026-12-03T12:11:00Z",
                       input_tok=1000, output_tok=500, reported_cost_micros=-50, reported_cost_currency="USD"),
        # O4.8: NULL and blank model
        make_usage_row("r52_null_model", None, "2026-12-03T12:12:00Z",
                       input_tok=1000, output_tok=500),
        make_usage_row("r53_blank_model", "   ", "2026-12-03T12:13:00Z",
                       input_tok=1000, output_tok=500),
        # O4.9: reported cost where catalog is missing cache rate (total kept, categories NULL)
        make_usage_row("r54_reported_cat_missing_cache", "gemini-2.5-flash", "2026-12-03T12:14:00Z",
                       input_tok=1000, output_tok=500, cache_write=100, cache_write_1h=100,
                       reported_cost_micros=25000, reported_cost_currency=" usd "),
        # O4.10: cache_write NULL with cache_write_1h > 0
        make_usage_row("r55_cw_null_cw1h_pos", "claude-haiku-4-5", "2026-12-03T12:15:00Z",
                       input_tok=1000, output_tok=500, cache_write=None, cache_write_1h=200),
        # O4.11: 1 microsecond before snapshot 2 boundary (must use snapshot 0!)
        make_usage_row("r56_1us_before_snap1", "claude-haiku-4-5", "2027-01-14T23:59:59.999999Z",
                       input_tok=1000, output_tok=500),
    ]


def build_group_fixture_rows() -> list[dict[str, Any]]:
    """Rows for testing usage_best -> usage_priced_by_run -> usage_priced_by_task
    honesty, single-track precedence, and INT64 overflow saturation (R1).
    """
    return [
        # run-clean: two priced rows (t2 preferred for codex) + ignored t1 row
        make_usage_row("g1_t2_a", "claude-haiku-4-5", "2026-12-03T10:00:00Z",
                       track="t2", run_id="run-clean", agent_id="ag-clean", harness="codex",
                       input_tok=1000, output_tok=500, cache_read=2000, cache_write=300, cache_write_1h=100, reasoning=250),
        make_usage_row("g1_t2_b", "claude-haiku-4-5", "2026-12-03T10:01:00Z",
                       track="t2", run_id="run-clean", agent_id="ag-clean", harness="codex",
                       input_tok=2000, output_tok=1000, reasoning=150),
        make_usage_row("g1_t1_ignored", "claude-haiku-4-5", "2026-12-03T10:00:00Z",
                       track="t1", run_id="run-clean", agent_id="ag-clean", harness="codex",
                       input_tok=999999, output_tok=999999),
        # run-poisoned: 1 priced + 1 token-bearing unpriced -> total_cost_usd NULL
        make_usage_row("g2_priced", "claude-haiku-4-5", "2026-12-03T11:00:00Z",
                       track="t2", run_id="run-poisoned", agent_id="ag-poison", harness="codex",
                       input_tok=1000, output_tok=500, reasoning=100),
        make_usage_row("g2_unpriced", "unknown-model-xyz", "2026-12-03T11:01:00Z",
                       track="t2", run_id="run-poisoned", agent_id="ag-poison", harness="codex",
                       input_tok=500, output_tok=200),
        # run-zero-tok: 1 priced + 1 valid zero-token unpriced -> does NOT poison
        make_usage_row("g3_priced", "claude-haiku-4-5", "2026-12-03T12:00:00Z",
                       track="t2", run_id="run-zero-tok", agent_id="ag-zero", harness="codex",
                       input_tok=1000, output_tok=500),
        make_usage_row("g3_zero_unpriced", "unknown-model-xyz", "2026-12-03T12:01:00Z",
                       track="t2", run_id="run-zero-tok", agent_id="ag-zero", harness="codex",
                       input_tok=0, output_tok=0),
        # run-malformed-zero: 1 priced + 1 malformed zero-token -> MUST poison
        make_usage_row("g4_priced", "claude-haiku-4-5", "2026-12-03T13:00:00Z",
                       track="t2", run_id="run-malformed-zero", agent_id="ag-mal", harness="codex",
                       input_tok=1000, output_tok=500),
        make_usage_row("g4_malformed", "claude-haiku-4-5", "2026-12-03T13:01:00Z",
                       track="t2", run_id="run-malformed-zero", agent_id="ag-mal", harness="codex",
                       calls=-1, input_tok=0, output_tok=0),
        # run-overflow (R1): overflow-malformed row + token-bearing unpriced row -> must saturate at MaxInt64, not error!
        make_usage_row("g5_over", "claude-haiku-4-5", "2026-12-03T14:00:00Z",
                       track="t2", run_id="run-overflow", agent_id="ag-over", harness="codex",
                       input_tok=MAX_INT64 - 5, output_tok=10),
        make_usage_row("g5_unp", "unknown-model-xyz", "2026-12-03T14:01:00Z",
                       track="t2", run_id="run-overflow", agent_id="ag-over", harness="codex",
                       input_tok=15, output_tok=5),
    ]


def invoke_go_oracle(
    snapshots: list[dict[str, Any]],
    overrides: list[dict[str, Any]],
    rows: list[dict[str, Any]],
    groups: dict[str, list[str]],
    *,
    validate_only_err: bool = False,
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
        "validate_only_err": validate_only_err,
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


def assert_cost_equal(label: str, got: Decimal | None, want_rat_str: str | None, *, exact: bool) -> None:
    if want_rat_str is None:
        assert got is None, f"{label}: got {got}, want None"
        return
    assert got is not None, f"{label}: got None, want {want_rat_str}"
    got_frac = Fraction(got)
    want_frac = Fraction(want_rat_str)
    diff = abs(got_frac - want_frac)
    if exact:
        assert diff == 0, f"{label}: exact mismatch: got={got} ({got_frac}), want={want_rat_str}, diff={float(diff):.3e}"
    else:
        assert diff <= SCALED_FRAC_TOLERANCE, (
            f"{label}: scaled mismatch: got={got}, want={want_rat_str}, diff={float(diff):.3e} > {float(SCALED_FRAC_TOLERANCE):.3e}"
        )


class PricingSimulator:
    def __init__(self) -> None:
        self.lang = LanguageOptions.maximum_features()
        self.opts = AnalyzerOptions(language_options=self.lang)
        self.real_snapshots = load_all_real_snapshots()
        self.seed_sql, self.seed_renderer = render_seed_sql_via_terraform(SNAPSHOTS_DIR)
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
        # C1 structural guard: no unordered ROW_NUMBER() OVER () anywhere.
        assert "ROW_NUMBER() OVER ()" not in self.pricing_view_sql["usage_priced"], (
            "usage_priced.sql.tftpl must not use nondeterministic ROW_NUMBER() OVER ()"
        )
        Parser.parse_script_static(self.seed_sql, self.lang)
        parsed = [f"seed_pricing_snapshot.sql.tftpl via {self.seed_renderer}"]
        for v in PRICING_VIEW_DAG:
            Parser.parse_statement_static(self.pricing_view_sql[v], self.lang)
            parsed.append(f"{v}.sql.tftpl")
        print(f"[PASS] PARSED ({len(parsed)}): {', '.join(parsed)}")

    def verify_analyze(self) -> dict[str, list[tuple[str, Any]]]:
        table_cols: dict[str, list[tuple[str, Any]]] = dict(self.base_schemas)

        # 1. Analyze every MERGE statement in the verbatim Terraform-rendered seed script.
        merge_stmts = re.findall(r"(?is)\bMERGE\b.*?;", self.seed_sql)
        assert len(merge_stmts) == 5, f"expected 5 MERGE statements in seed SQL, got {len(merge_stmts)}"
        cat_seed = self._build_catalog(table_cols)
        for stmt in merge_stmts:
            Analyzer(self.opts, cat_seed).analyze_statement(self._rewrite_qualified(stmt))

        # 2. Register upstream views (usage_rows, usage_best, agent_dim_current, agent_runs).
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
            "[PASS] ANALYZED (5 Terraform-rendered seed MERGEs + 5 pricing views: "
            + ", ".join(PRICING_VIEW_DAG)
            + ") + bad-column mutation probe failed as expected"
        )
        return table_cols

    def verify_seed_sql_verbatim_and_escaping(self, table_cols: dict[str, list[tuple[str, Any]]]) -> None:
        """O3 + O6: Execute all 5 USING (...) SELECTs extracted verbatim from the
        Terraform-rendered seed SQL and compare row-for-row against the JSON
        snapshots, plus verify newline/quote/control-char escaping roundtrip.
        """
        expected = snapshots_to_seed_rows(self.real_snapshots)
        merge_pattern = re.compile(
            r"(?is)MERGE\s+`[^`]+\.([a-z_]+)`\s+AS\s+T\s+USING\s*\((.*?)\)\s+AS\s+S\s+ON\b"
        )
        matches = merge_pattern.findall(self.seed_sql)
        assert len(matches) == 5, f"expected 5 MERGE USING blocks, got {len(matches)}"
        empty_tables: dict[str, tuple[list[tuple[str, Any]], TableContent]] = {}
        counts = []
        for tbl_name, using_sql in matches:
            _, _, got_rows = self._run_select(using_sql.strip(), empty_tables)
            want_rows = expected[tbl_name]
            assert len(got_rows) == len(want_rows), f"seed {tbl_name}: got {len(got_rows)} rows, want {len(want_rows)}"
            for i, (g, w) in enumerate(zip(got_rows, want_rows)):
                assert g == w, f"seed {tbl_name}[{i}] mismatch:\n  got:  {g}\n  want: {w}"
            counts.append(f"{tbl_name}={len(got_rows)}")

        # O6: synthetic snapshot with newline, tab, quotes, backslash, and control char
        ctrl_snap = copy.deepcopy(self.real_snapshots[0])
        tricky = 'Line1\nLine2\t"quoted"\\slash\'single\x01ctrl'
        ctrl_snap["source"]["attribution"] = tricky
        ctrl_snap["prices"] = ctrl_snap["prices"][:1]
        ctrl_snap["model_aliases"] = {}
        ctrl_snap["unpriceable_models"] = []
        with tempfile.TemporaryDirectory(prefix="pricingsim-ctrl-") as tmpdir:
            (pathlib.Path(tmpdir) / f"{ctrl_snap['effective_date']}.json").write_text(json.dumps(ctrl_snap))
            ctrl_sql, _ = render_seed_sql_via_terraform(pathlib.Path(tmpdir))
        Parser.parse_script_static(ctrl_sql, self.lang)
        m_ctrl = merge_pattern.search(ctrl_sql)
        assert m_ctrl is not None
        _, _, ctrl_rows = self._run_select(m_ctrl.group(2).strip(), empty_tables)
        assert ctrl_rows[0]["attribution"] == tricky, (
            f"O6 escaping roundtrip failed: got {ctrl_rows[0]['attribution']!r}, want {tricky!r}"
        )
        print(f"[PASS] EXECUTED SEED VERBATIM ({', '.join(counts)}) + O6 newline/control-char escaping roundtrip")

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
                {
                    "hub_id": HUB_ID, "agent_id": "ag-over", "project_id": "proj-1",
                    "harness_config": "codex-default", "requested_template": "dev", "effective_template": "dev",
                    "labels": [{"key": "task", "value": "task-overflow"}],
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
                {
                    "hub_id": HUB_ID, "agent_id": "ag-over", "run_id": "run-overflow",
                    "started_at": "2026-12-03T13:59:00Z", "stopped_at": "2026-12-03T14:05:00Z",
                    "duration_sec": 360, "task_completed_at": None,
                },
            ]),
        )

        # Evaluate model_price_overrides_effective, usage_source_precedence_effective,
        # and usage_best as in the production DAG.
        eff_cols, eff_tc, _ = self._run_select(self.pricing_view_sql["model_price_overrides_effective"], tables)
        tables["model_price_overrides_effective"] = (eff_cols, eff_tc)
        pe_cols, pe_tc, _ = self._run_select(self.upstream_view_sql["usage_source_precedence_effective"], tables)
        tables["usage_source_precedence_effective"] = (pe_cols, pe_tc)
        ub_cols, ub_tc, _ = self._run_select(self.upstream_view_sql["usage_best"], tables)
        tables["usage_best"] = (ub_cols, ub_tc)
        return tables

    def _assert_parity(
        self,
        sql_rows: list[dict[str, Any]],
        oracle_rows: list[dict[str, Any]],
    ) -> None:
        # O2: strict 1:1 row count BEFORE dict construction (detects fan-out!).
        assert len(sql_rows) == len(oracle_rows), (
            f"row count / fan-out mismatch: sql={len(sql_rows)}, oracle={len(oracle_rows)}"
        )
        by_key: dict[str, dict[str, Any]] = {}
        for r in sql_rows:
            rk = r["row_key"]
            assert rk not in by_key, f"duplicate row_key {rk!r} in usage_priced output (fan-out!)"
            by_key[rk] = r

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

            # O1: total_cost_usd is ALWAYS exact (even for reported); category costs are
            # exact for catalog/override and <= 1e-24 USD for reported proportional scaling.
            assert_cost_equal(f"{rk}.total_cost_usd", got["total_cost_usd"], want["total_cost_usd"], exact=True)
            is_unscaled = want["cost_source"] != "reported"
            for col in (
                "input_cost_usd",
                "output_cost_usd",
                "cache_read_cost_usd",
                "cache_write_5m_cost_usd",
                "cache_write_1h_cost_usd",
                "cache_savings_usd",
            ):
                assert_cost_equal(f"{rk}.{col}", got[col], want[col], exact=is_unscaled)

    def _assert_group_honesty(
        self,
        run_rows: list[dict[str, Any]],
        task_rows: list[dict[str, Any]],
        oracle_groups: dict[str, dict[str, Any]],
    ) -> None:
        by_run = {r["run_id"]: r for r in run_rows}
        assert len(by_run) == len(run_rows), "duplicate run_id in usage_priced_by_run"
        for run_id, want in oracle_groups.items():
            got = by_run[run_id]
            assert got["priced_rows"] == want["priced_rows"], f"{run_id}: priced_rows got={got['priced_rows']} want={want['priced_rows']}"
            assert got["unpriced_rows"] == want["unpriced_rows"], f"{run_id}: unpriced_rows got={got['unpriced_rows']} want={want['unpriced_rows']}"
            assert got["unpriced_tokens"] == want["unpriced_tokens"], f"{run_id}: unpriced_tokens got={got['unpriced_tokens']} want={want['unpriced_tokens']}"
            assert_cost_equal(f"{run_id}.total_cost_usd", got["total_cost_usd"], want["total_cost_usd"], exact=True)
            assert_cost_equal(f"{run_id}.priced_subtotal_usd", got["priced_subtotal_usd"], want["priced_subtotal_usd"], exact=True)
            assert_cost_equal(f"{run_id}.cache_savings_usd", got["cache_savings_usd"], want["cache_savings_usd"], exact=True)

        # Verify SummableTokens excludes reasoning & cache_write_1h subsets.
        assert by_run["run-clean"]["summable_tokens"] == (1000 + 500 + 2000 + 300) + (2000 + 1000)
        # Verify R1 overflow saturation at run and task levels.
        assert by_run["run-overflow"]["unpriced_tokens"] == MAX_INT64
        assert by_run["run-overflow"]["unpriced_rows"] == 2
        assert by_run["run-overflow"]["total_cost_usd"] is None

        by_task = {t["task_key"]: t for t in task_rows}
        assert by_task["task-clean"]["total_cost_usd"] is not None
        assert by_task["task-clean"]["summable_tokens"] == (1000 + 500 + 2000 + 300) + (2000 + 1000)
        assert_cost_equal("task-clean.total_cost_usd", by_task["task-clean"]["total_cost_usd"], oracle_groups["run-clean"]["total_cost_usd"], exact=True)
        assert by_task["task-poisoned"]["total_cost_usd"] is None
        assert by_task["task-poisoned"]["unpriced_rows"] == 1
        assert_cost_equal("task-poisoned.priced_subtotal_usd", by_task["task-poisoned"]["priced_subtotal_usd"], oracle_groups["run-poisoned"]["priced_subtotal_usd"], exact=True)
        assert by_task["task-overflow"]["total_cost_usd"] is None
        assert by_task["task-overflow"]["unpriced_tokens"] == MAX_INT64
        assert by_task["task-overflow"]["unpriced_rows"] == 2

    def verify_operator_override_edits(self, table_cols: dict[str, list[tuple[str, Any]]]) -> None:
        """R3: Test every invalid/overlapping operator edit against BOTH Go
        NewResolver (must refuse) and SQL (validating + diagnostic views +
        usage_priced: zero fan-out, non-silent outcome, never negative price).
        """
        base_ov = {
            "model_key": "claude-haiku-4-5",
            "provider": "anthropic",
            "service_tier": "default",
            "context_tier_threshold_tokens": 0,
            "effective_from": "2026-12-10T00:00:00Z",
            "effective_to": "2026-12-20T00:00:00Z",
            "input": "2",
            "output": "10",
            "cache_read": "0.2",
            "cache_write_5m": "2.5",
            "cache_write_1h": "4",
            "speed_multiplier": None,
            "pricing_source": "operator_override",
            "priority": 100,
        }
        probe_usage = [
            make_usage_row("op_row", "claude-haiku-4-5", "2026-12-15T12:00:00Z", input_tok=1000, output_tok=500)
        ]

        cases: list[tuple[str, list[dict[str, Any]], str, str, str | None]] = [
            # (name, overrides, want_issue_reason, want_cost_source, want_unpriced_reason)
            ("exact_duplicate", [base_ov, copy.deepcopy(base_ov)], "overlapping_window", "unpriced", "ambiguous_override"),
            ("conflicting_same_start", [base_ov, {**base_ov, "input": "3"}], "overlapping_window", "unpriced", "ambiguous_override"),
            ("overlapping_windows", [base_ov, {**base_ov, "effective_from": "2026-12-12T00:00:00Z", "effective_to": "2026-12-25T00:00:00Z", "input": "3"}], "overlapping_window", "unpriced", "ambiguous_override"),
            ("tier_uppercase", [{**base_ov, "service_tier": "Default"}], "invalid_service_tier", "catalog", None),
            ("tier_standard_synonym", [{**base_ov, "service_tier": "standard"}], "invalid_service_tier", "catalog", None),
            ("model_uppercase", [{**base_ov, "model_key": "Claude-Haiku-4-5"}], "invalid_model_key", "catalog", None),
            ("model_whitespace", [{**base_ov, "model_key": " claude-haiku-4-5 "}], "invalid_model_key", "catalog", None),
            ("priority_below_100", [{**base_ov, "priority": 50}], "priority_below_100", "catalog", None),
            ("reversed_window", [{**base_ov, "effective_from": "2026-12-20T00:00:00Z", "effective_to": "2026-12-10T00:00:00Z"}], "invalid_effective_window", "catalog", None),
            ("targets_unpriceable", [{**base_ov, "model_key": "claude-sonnet"}], "targets_unpriceable_model", "catalog", None),
            ("negative_input_rate", [{**base_ov, "input": "-1"}], "negative_rate", "catalog", None),
            ("zero_speed_multiplier", [{**base_ov, "speed_multiplier": "0"}], "invalid_speed_multiplier", "catalog", None),
        ]

        for name, ovs, want_issue, want_src, want_reason in cases:
            # 1. Confirm Go NewResolver refuses the override set.
            go_res = invoke_go_oracle(self.real_snapshots, ovs, [], {}, validate_only_err=True)
            assert go_res.get("validation_error"), f"R3 case {name}: Go NewResolver unexpectedly accepted invalid override!"

            # 2. Confirm SQL diagnostic view surfaces the exact issue_reason,
            #    and usage_priced produces strictly 1 row with expected outcome.
            tables = self._build_eval_tables(table_cols, self.real_snapshots, ovs, probe_usage)
            _, _, issues = self._run_select(self.pricing_view_sql["model_price_overrides_issues"], tables)
            got_reasons = {r["issue_reason"] for r in issues}
            assert want_issue in got_reasons, f"R3 case {name}: expected issue {want_issue!r}, got {got_reasons}"

            _, _, priced = self._run_select(self.pricing_view_sql["usage_priced"], tables)
            assert len(priced) == 1, f"R3 case {name}: fan-out! got {len(priced)} rows"
            assert priced[0]["cost_source"] == want_src, f"R3 case {name}: cost_source got={priced[0]['cost_source']} want={want_src}"
            assert priced[0]["unpriced_reason"] == want_reason, f"R3 case {name}: unpriced_reason got={priced[0]['unpriced_reason']} want={want_reason}"
            if priced[0]["total_cost_usd"] is not None:
                assert priced[0]["total_cost_usd"] >= 0, f"R3 case {name}: negative total_cost_usd!"

        print(f"[PASS] OPERATOR OVERRIDE VALIDATION ({len(cases)}/{len(cases)} invalid/overlapping edits refused by Go, surfaced in issues view, 1:1 non-silent SQL output)")

    def verify_execute_and_mutations(self, table_cols: dict[str, list[tuple[str, Any]]]) -> None:
        snap2 = build_second_test_snapshot(self.real_snapshots[-1])
        snapshots = [*self.real_snapshots, snap2]
        overrides = build_test_overrides()

        parity_rows = build_parity_fixture_rows()
        group_rows = build_group_fixture_rows()
        all_rows = parity_rows + group_rows
        groups = {
            "run-clean": ["g1_t2_a", "g1_t2_b"],
            "run-poisoned": ["g2_priced", "g2_unpriced"],
            "run-zero-tok": ["g3_priced", "g3_zero_unpriced"],
            "run-malformed-zero": ["g4_priced", "g4_malformed"],
            "run-overflow": ["g5_over", "g5_unp"],
        }

        oracle = invoke_go_oracle(snapshots, overrides, all_rows, groups)
        oracle_parity = [r for r in oracle["rows"] if r["row_key"].startswith("r")]

        # Execute usage_priced over parity rows (forward AND reversed order for C1).
        tables_parity = self._build_eval_tables(table_cols, snapshots, overrides, parity_rows)
        _, _, priced_parity = self._run_select(self.pricing_view_sql["usage_priced"], tables_parity)
        self._assert_parity(priced_parity, oracle_parity)

        tables_parity_rev = self._build_eval_tables(table_cols, snapshots, overrides, list(reversed(parity_rows)))
        _, _, priced_parity_rev = self._run_select(self.pricing_view_sql["usage_priced"], tables_parity_rev)
        self._assert_parity(priced_parity_rev, oracle_parity)

        # Execute usage_priced -> usage_priced_by_run (via usage_best) -> usage_priced_by_task.
        tables_group = self._build_eval_tables(table_cols, snapshots, overrides, group_rows)
        up_cols, up_tc, _ = self._run_select(self.pricing_view_sql["usage_priced"], tables_group)
        tables_group["usage_priced"] = (up_cols, up_tc)
        run_cols, run_tc, run_rows = self._run_select(self.pricing_view_sql["usage_priced_by_run"], tables_group)
        tables_group["usage_priced_by_run"] = (run_cols, run_tc)
        _, _, task_rows = self._run_select(self.pricing_view_sql["usage_priced_by_task"], tables_group)
        self._assert_group_honesty(run_rows, task_rows, oracle["groups"])

        print(
            f"[PASS] EXECUTED (Go-oracle exact parity: {len(parity_rows)}/{len(parity_rows)} usage_priced cases "
            f"[forward + reversed order] across {len(snapshots)} snapshots + {len(groups)}/{len(groups)} group-honesty/overflow runs + task rollup; "
            f"unscaled=EXACT diff==0, scaled<={float(SCALED_FRAC_TOLERANCE):.0e} USD)"
        )

        # --- Semantic Mutation Probes (5/5) ---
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
                "gte_catalog_context_threshold",
                self.pricing_view_sql["usage_priced"].replace(
                    "AND u.lookup_context_input_total > mp.context_tier_threshold_tokens",
                    "AND u.lookup_context_input_total >= mp.context_tier_threshold_tokens",
                    1,
                ),
            ),
            (
                "gte_override_context_threshold",
                self.pricing_view_sql["usage_priced"].replace(
                    "AND u.lookup_context_input_total > ov.context_tier_threshold_tokens",
                    "AND u.lookup_context_input_total >= ov.context_tier_threshold_tokens",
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

        # Probe 5: allow partial group sums in usage_priced_by_run.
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
            "[PASS] MUTATION PROBES (5/5 caught): "
            "drop_whole_model_fallback, swap_override_reported_precedence, "
            "gte_catalog_context_threshold, gte_override_context_threshold, partial_group_sum"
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
    sim.verify_seed_sql_verbatim_and_escaping(table_cols)
    sim.verify_operator_override_edits(table_cols)
    sim.verify_execute_and_mutations(table_cols)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
