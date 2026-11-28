# ATIF-v1.8 Go Types and Schema (`pkg/trajectory/atif/v1_8`)

This package provides Go types, lossless decoding, canonical encoding, and
runtime JSON Schema + semantic validation for Harbor's **ATIF-v1.8** (Agent
Trajectory Interchange Format) specification.

## Provenance and License

- **Upstream project:** [Harbor Framework](https://github.com/harbor-framework/harbor)
- **License:** Apache-2.0 (see [`LICENSE`](./LICENSE), copied from `harbor==0.27.0`)
- **Pinned version:** `harbor==0.27.0`
- **Export command:**

```bash
python3 -m venv /tmp/harbor-schema-venv
/tmp/harbor-schema-venv/bin/pip install --require-hashes --no-deps -r pkg/trajectory/atif/v1_8/requirements-schema.txt
/tmp/harbor-schema-venv/bin/python -c '
import json
from harbor.models.trajectories import Trajectory
print(json.dumps(Trajectory.model_json_schema(), indent=2, sort_keys=True))
' > pkg/trajectory/atif/v1_8/schema.json
```

## Regenerating Go Types

```bash
go generate ./pkg/trajectory/atif/v1_8/...
```

`gen_types.go` reads `schema.json` and generates `types_gen.go` with stable
field ordering matching Harbor's Pydantic `model_fields` declaration order.
`TestGeneratedTypesUpToDate` verifies `types_gen.go` matches a fresh generator
run.

## Encoding and Lossless Decoding

- **Encoding:** All writers MUST use `EncodeTrajectory` / `EncodeStep` (or
  `EncodeTrajectoryIndent` for fixtures) so byte-identical determinism holds
  across writers.
- **Decoding:** Callers decoding external or stored ATIF JSON MUST call
  `ValidateTrajectoryJSON` / `ValidateStepJSON` first and then decode with
  `ParseTrajectory` / `ParseStep` (which use `json.Decoder.UseNumber` and
  `DisallowUnknownFields`) rather than plain `json.Unmarshal`. `Parse*` is
  lossless only for input that passes `Validate*JSON`: Go's `encoding/json`
  matches struct field names case-insensitively even under
  `DisallowUnknownFields` (e.g. `"Extra"` matches `extra`), whereas JSON Schema
  enforces exact-case `additionalProperties: false`. Using `UseNumber` keeps
  integers above 2^53 inside `extra`, `tool_calls[].arguments`, and
  `tool_definitions` verbatim without `float64` precision loss.
- **Empty objects and arrays (`omitempty`):** Empty optional maps (e.g.
  `"extra": {}`) and empty optional arrays (e.g. `"tool_calls": []`,
  `"prompt_token_ids": []`, `"subagent_trajectory_ref": []`,
  `"tool_definitions": []`) are omitted on re-encode because optional fields
  use `omitempty`. Note that Harbor distinguishes `[]` from `None` on list
  fields.
- **Stricter-than-Harbor validation contract:** Go validation is intentionally
  stricter than Harbor Pydantic in three areas (the safe direction for
  producers; third-party exporters must conform to the stricter rules):
  - **Timestamps:** Go accepts RFC 3339 (with/without fractional seconds),
    space-separated datetime, naive datetime, and `YYYY-MM-DD` with year ≥ 1
    and offset strictly within `(-24h, +24h)`. It rejects offset forms without
    colons (`+0000`, `+05`), minute/hour-only precision (`2026-11-28T20:00`,
    `2026-11-28T20`), basic format (`20261128T200000`), space before `Z`, and
    week dates. Scion producers always emit RFC 3339 UTC timestamps.
  - **`AudioSource.media_type`:** Go enforces the canonical JSON Schema enum
    and does not normalize Harbor's before-validator aliases (e.g. `audio/mp3`,
    `audio/x-wav`, uppercase or whitespace-padded spellings).
  - **Scalar types:** Go rejects Pydantic lax coercions (e.g. stringified ints
    or booleans, floats for integer fields, `NaN`, integers exceeding `int64`,
    or an empty `""` subagent `trajectory_id`).

## Schema Drift Check

`make check-atif-schema` (implemented by `hack/check-atif-schema.sh`) creates a
throwaway Python ≥ 3.12 venv from `requirements-schema.txt`, re-exports
`Trajectory.model_json_schema()`, diffs it against `schema.json`, validates
valid fixtures under `pkg/trajectory/atif/v1_8/testdata/valid/` and golden
`*.atif.json` fixtures under `pkg/trajectory/convert/` against Harbor's
Pydantic models, and verifies that every negative fixture under
`pkg/trajectory/atif/v1_8/testdata/invalid/` is rejected by both Go and Harbor
Pydantic.

Locally, the check skips with a clear message if `python3` (≥ 3.12), `venv`,
or PyPI network access is unavailable. In CI (`CI=true`), any unavailability
or diff fails the job.
