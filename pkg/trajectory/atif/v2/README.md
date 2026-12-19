# ATIF-v2.0 Go Types, Codec, and Schema Validation (`pkg/trajectory/atif/v2`)

This package provides Go types, streaming NDJSON encoding/decoding, normative
4-step format detection, and strict-writer / lenient-reader JSON Schema +
semantic validation for Harbor's **ATIF-v2.0** (Agent Trajectory Interchange
Format) specification.

## Provenance and License

- **Upstream project:** [Harbor Framework ATIF](https://github.com/harbor-framework/atif)
- **License:** Apache-2.0 (see [`LICENSE`](./LICENSE), copied from `harbor-framework/atif`)
- **Pinned commit:** `8fae085020bd737a3fc712cfbcae032cb8433c49` (tag `python-v2.0.0`, `atif==2.0.0`)
- **Vendored Draft 2020-12 JSON Schemas (`schemas/`):**
  - `schemas/atif-record.schema.json` (`https://atif.dev/schema/v2.0/atif-record.schema.json`)
  - `schemas/common-defs.schema.json` (`https://atif.dev/schema/v2.0/common-defs.schema.json`)
  - `schemas/canonical-actions.schema.json` (`https://atif.dev/schema/v2.0/canonical-actions.schema.json`)

All three schemas are embedded via `//go:embed schemas/*.json` and registered
under their canonical `$id` URIs with `github.com/santhosh-tekuri/jsonschema/v6`
so cross-file `$ref` resolution works completely offline with zero network calls.

## Regenerating Go Types

```bash
go generate ./pkg/trajectory/atif/v2/...
```

`gen_types.go` reads the three JSON Schema files under `schemas/` and generates
`types_gen.go` with deterministic type and field ordering matching the normative
schemas. Polymorphic and union types (`AtifRecord`, `ContentPart`,
`OutputContentPart`, `CanonicalAction`, `FieldModification`, `BlobReference`,
`MediaSource`) live in `unions.go`. `TestGeneratedTypesUpToDate` verifies that
`types_gen.go` matches a fresh generator run.

## Encoding, Decoding, and Strict vs. Lenient Validation

- **Streaming Encoder (`Encoder`):** Writes deterministic single-line JSON
  records terminated by `\n`, emitting strict JSON numbers (never stringified
  `int64`s) and rejecting lone UTF-16 surrogates.
- **Streaming Decoder (`Decoder`):** Uses `bufio.Reader` (not `bufio.Scanner`)
  enforcing ATIF v2.0's 16 MiB minimum single-line floor (`MaxReaderLineBytes`,
  configurable via `SetMaxLineBytes`), decoding with `UseNumber()` and rejecting
  lone UTF-16 surrogates.
- **4-Step Format Detector (`DetectFormat` / `DetectFormatBytes`):** Classifies
  `FormatV2NDJSON` (`trajectories` / `events`), `FormatV1JSON` (minified or
  pretty-printed), and `FormatV2EventsHeaderless` by inspecting the first
  non-empty line without relying on file extensions.
- **Strict Validation (`ValidateRecordJSON`, `ValidateStepJSON`,
  `ValidateTrajectoriesStream`, `ValidateEventsStream`):** Used for writers and
  strict conformance checks. Rejects unknown record types, stringified
  `int64`s, non-RFC 3339 timestamps, non-inclusive token metrics, integer
  overflows (`int32`/`int64`), invalid extension namespaces, and stream ordering
  or lineage violations.
- **Lenient Reader (`NewLenientDecoder`, `ParseRecordLenient`):** Accepts any
  `ATIF-v2.x` minor version, preserves/ignores unknown `DocumentMeta` fields,
  skips unknown `AtifRecord.type` lines, normalizes `protojson` decimal-string
  integer fields to JSON numbers, synthesizes a canonical `meta` header for
  headerless events streams, tolerates repeated compatible `meta` headers in
  concatenated event shards, and ignores an unterminated, unparseable final
  line at EOF in events streams — while still rejecting non-integer strings and
  lone UTF-16 surrogates.

## Schema Drift Check

`make check-atif-schema` invokes `hack/check-atif-v2-schema.sh` alongside
`hack/check-atif-schema.sh`. It creates a throwaway Python ≥ 3.12 venv from
`requirements-schema.txt` (hash-pinning `atif==2.0.0` plus its optional
`pydantic` validation extra) and cross-checks vendored conformance fixtures and
any golden `*.atif.jsonl` fixtures under `pkg/trajectory/convert/` against
Harbor's official `atif` Python SDK.

Locally, the check skips cleanly with exit 0 if `python3` (≥ 3.12), `venv`, or
PyPI network access is unavailable. Under CI (`CI=true`), any unavailability or
drift fails the job.
