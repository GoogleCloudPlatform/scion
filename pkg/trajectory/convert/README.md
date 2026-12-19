# Track 2 Trajectory Converters (`pkg/trajectory/convert`)

Whole-run, streaming, deterministic Go converters transform L0 native harness
transcripts into Track 2 L1 `usage_record`, `atif_step` (`ATIF-v1.8`,
`interface_version: 1`) or `atif_v2_step` (`ATIF-v2.0`,
`interface_version: 2`), and `session_meta` JSONL records.

Isolation invariant (AC8): nothing in `pkg/hub` or `pkg/runtimebroker` may
import `pkg/trajectory/convert` or any of its subpackages (enforced by
`TestConverterNotImportedByHubOrBroker`).

## Adding a harness converter

Follow these five steps to add a converter for a new harness `<h>`:

### 1. Registry entry in `pkg/telemetrycontract/trajectory_l1.go`

Add or update `<h>` in `harnessTrajectoryRegistry` (`HarnessTrajectorySpec`):

- **`Rules`**: one or more `TrajectoryArtifactRule` entries defining the
  allow-listed home-relative `Root`, `Suffix`, optional `PathPattern`, and
  `Kind` (`jsonl_append`, `snapshot`, or `export`). Both the L0 shipper and
  the L1 `session_meta` path validator read from this registry.
- **`ConverterParserVersion`**: set to `"<h>-1"` (must match
  `^[a-z0-9-]+-[0-9]+$` and equal your converter's `ParserVersion()`). In
  production, `sciontool trajectory convert` dispatches strictly to converters
  registered in `pkg/trajectory/convert` (blank-imported in
  `cmd/sciontool/commands/internal_trajectory_convert.go`); runs for any
  harness without a registered converter are skipped cleanly as
  `skipped_no_converter`. Bidirectional parity between `ConverterParserVersion`
  and `convert.Register` is enforced by
  `TestInternalTrajectoryConvert_SpecConvertersAreRegistered`.
- **`RequestIDScope` / `RequestIDEvent`**: set when Track 1 emits native
  request IDs for `<h>` so `telemetrycontract.NativeRequestIDHashForHarness`
  produces the exact same `rid1:` hash as Track 1. Leave empty when Track 1
  has no native request IDs for `<h>`.

### 2. Converter package under `pkg/trajectory/convert/<h>/`

Create `pkg/trajectory/convert/<h>/` implementing `convert.Converter`:

- `Harness() string` returning `"<h>"`
- `ParserVersion() string` returning `"<h>-1"` (ATIF-v1.8, matching
  `ConverterParserVersion`) or `"<h>-2"` (ATIF-v2.0)
- `ATIFSchemaVersion() string` returning `telemetrycontract.ATIFSchemaVersionV18`
  (`"ATIF-v1.8"`) or `telemetrycontract.ATIFSchemaVersionV20` (`"ATIF-v2.0"`)
- `Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error`
- Register in `init()`:
  ```go
  func init() {
      convert.Register(New())
  }
  ```

Keep the package under `pkg/trajectory/convert/` so `isolation_test.go` (AC8)
covers it automatically.

### 3. Registration in `cmd/sciontool`

Add a blank import in `cmd/sciontool/commands/internal_trajectory_convert.go`:

```go
_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/<h>"
```

No edits to `pkg/trajectory/convjob/` are needed: parser-version resolution
and converter dispatch are registry-driven via `convert.Lookup` and
`telemetrycontract.HarnessTrajectorySpecFor`.

### 4. Use `pkg/trajectory/convert/kit`

Build your converter on `pkg/trajectory/convert/kit` so all Track 2 output
invariants hold by construction:

- **Sort inputs deterministically**: `files := kit.SortFiles(in.Files)`.
- **Single emit choke point**: for ATIF-v1.8 converters, create `em, err := kit.NewEmitter(kit.Config{Harness, ParserVersion, AgentName, WorkDir: in.WorkDir, Sessions, ShapeGateRequestID}, emit)` and emit every record via `em.EmitStep`, `em.EmitUsage`, and `em.EmitAllSessionMeta`. For ATIF-v2.0 converters, use `kit.NewEmitterV2` (`emit_v2.go`), which shares `DedupeGuard`, `SessionTracker`, path sanitization, and Tier A `usage_record` emission while emitting `atif_v2_step` and v2 `session_meta` records (recording `modified_fields` on progressive truncation). `Emitter` / `EmitterV2` enforce on the encoded wire form:
  - every encoded JSONL envelope `<= telemetrycontract.MaxNormalizerLineBytes` (1 MiB) in O(fields);
  - Per-byte UTF-8 sanitization (replacing each invalid byte individually with `U+FFFD`, matching Go `encoding/json` marshal/unmarshal wire semantics) on `session_id`, `dedupe_key`, degraded `session_meta.native_relative_path`, and `ShapeGateRequestID` output so invalid UTF-8 bytes cannot create wire duplicates, over-merge keys differing only in invalid-byte run length, or fail path validation (`CapIdentifier` does not rewrite UTF-8 on non-key fields). **Note on Go `json.Marshal` and invalid UTF-8:** Go's `encoding/json` escapes each invalid UTF-8 byte as the 6-byte sequence `\ufffd` (which decodes to 3-byte `U+FFFD`), differently from a literal `U+FFFD` rune; raw `len(s)` checks therefore understate wire length by up to 6× (3× after decoding). All length and validity checks must run on the sanitized or encoded wire form, never on raw input bytes;
  - every emitted line (normal, degraded, and minimal fallback) passes `ValidateUsageRecordLine`, `ValidateSessionMetaLine` / `ValidateSessionMetaV2Line`, or `ValidateATIFStepLine` + `atifv18.ValidateStepJSON` (v1.8) / `ValidateATIFV2StepLine` + `atifv2.ValidateStepJSON` (v2.0) before writing;
  - oversized/invalid records degrade to valid marker forms (capping `ShapeGateRequestID` output, preserving token metrics, and incrementing `session_meta.stats.degraded_records`), falling back to a minimal valid form or dropping+counting if even minimal validation fails;
  - sequential 1-based `step_id` per session (`step_id == prev + 1`, repairing out-of-sequence IDs and counting in `stats.degraded_records`, dropping on `math.MaxInt32` overflow);
  - run-wide `dedupe_key` uniqueness via `kit.DedupeGuard` keyed on the wire-form key with single-pass hashing (O(requests), ~32–59 B/request; duplicates skipped and counted in `stats.duplicate_usage_skipped`);
  - un-ensured session guard: emitting a step or usage record for a session never registered with `Sessions.Ensure` returns an error by default (configurable via `OnUnensuredSession`);
  - at most one `session_meta` per `session_id` per run.
- **Session aggregation & step IDs**: use `kit.SessionTracker` (`em.Sessions()`):
  - **Call `Ensure` before emitting, in first-emission order**: register every session via `Ensure(sid, relPath, isSub, parentSID, subID)` before emitting its steps or usage records so index-only suppression, stats, and `session_meta` stay aligned. **Ordering requirement for the 10,000-session cap:** `SessionTracker` counts sessions toward `DefaultMaxSessionsPerRun` (10,000) in `Ensure` order, whereas the convert job's stream parser (`pkg/trajectory/convjob/stream`) counts sessions in first-emitted-line order. Always call `Ensure` in the same order you first emit records for each session (do not pre-register all sessions in one order and emit records in another); otherwise a session within the kit's first 10,000 can be the 10,001st session seen by the convert job and have its ATIF steps degraded in production.
  - `Ensure` sanitizes `session_id` to valid UTF-8, hashes IDs longer than `256` bytes or already starting with `"h:"` into `h:<sha256-prefix>` so raw IDs cannot collide with hashed IDs, and marks sessions beyond `DefaultMaxSessionsPerRun` (10,000) as `index_only` (ATIF steps suppressed with `index_only_reason: "max_sessions_per_run_exceeded"`).
  - `NextStepID(sid)` allocates strictly monotonic 1-based ATIF `step_id`s per session across files and generations.
  - `RecordParseError(sid, msg)` populates `stats.parse_error = {count, first_error <= 256 chars}`.
  - Call `em.EmitAllSessionMeta(...)` **once** at the end of `Convert`: emitting a second `session_meta` for the same `session_id` returns an error so per-file stats can never be silently dropped.
  - **Claude-legacy overrides**: `claude-1` sets `MaxSessionIDBytes = 528`, `MaxSessionsPerRun = kit.UnlimitedSessions`, `AllowLegacySessionIDPrefix = true` (leaving pre-existing `"h:"` IDs unhashed), and a no-op `OnUnensuredSession` (for its deferred `pendingSess` path) to preserve pre-kit byte-identical output. New converters must leave all four at their strict defaults (`256` bytes, `10,000` sessions/run, `"h:"` hashing enabled, un-ensured session error enabled).
- **Identifiers & dedupe keys**: cap free-form strings at ingestion with `kit.CapIdentifier(s, kit.DefaultMaxIdentifierBytes)` and build injective keys with `kit.BuildDedupeKey(harness, parts...)` or `kit.BuildDedupeKeyLengthPrefixed(harness, parts...)`.
- **Type-tolerant native decoding**: decode loosely typed JSON fields with `kit.FlexString`, `kit.FlexBool`, `kit.FlexInt64Ptr`, `kit.FlexFloat64Ptr`, `kit.DecodeJSONObjectIfObject`, and `kit.DecodeJSONArrayIfArray` so unexpected JSON types on optional fields never drop a valid line. **Union-typed fields:** `kit.FlexString` silently drops JSON object values (decoding them as `""`), so any native field whose type can be a string *or* an object (for example, `model` appearing as `"x"` or `{"model_id":"x"}`) must be decoded into `json.RawMessage` with explicit handling for each shape.
- **Reference adapter sources**: when designing or verifying a harness converter against external reference adapters (such as Harbor or t3code), read the reference adapter source files directly at a recorded revision rather than relying on secondhand summaries.
- **Timestamps**: parse with `kit.NormalizeTimestampStrict`; never fabricate `1970-01-01T00:00:00Z` or `time.Now()`. If a usage event lacks a valid timestamp, record a parse error and skip it; on ATIF steps omit `timestamp`.
- **Bounded per-file memory**: use `kit.BoundedSet` for per-file UUID/call-ID dedupe and bound any open-turn or streaming-usage windows to O(1).

### 5. Required tests

Every converter PR must include:

1. **Golden & unit tests**: synthetic, scrubbed fixtures under `testdata/`
   verifying harness-specific semantics (streaming collapse, subagents, tool
   calls/results, error rows, version gating, multi-generation continuity).
2. **Conformance harness (`pkg/trajectory/convert/kit/kittest`)**: call
   `kittest.CheckConformance(t, New(), makeInput, nil)` on realistic and
   hostile inputs (asserts no error/panic, `<= 1 MiB` lines, L1 + ATIF schema
   validity, unique `dedupe_key`, one `session_meta` per session, `session_id <= 256`
   bytes, production `convert.SeekableLineTracker` wrapping, non-seekable
   `io.Reader` handling — converters with any in-memory non-seekable buffer
   must supply `ConformanceOptions.MakeLargeInput` to exercise streams larger
   than that buffer — `WorkDir`-independent output, and
   byte-identical output over `>= 20` repeated conversions in one process).
3. **Fuzz target (`Fuzz<Harness>Converter`)**: call
   `kittest.CheckFuzzInvariants(t, New(), makeInput)` over raw bytes and
   structured adversarial inputs (escapable/control bytes, invalid UTF-8, huge
   fields, tool bursts, session switches, replays). Keep seed inputs compact
   (small representative fixtures rather than megabyte blobs) and run with
   `-run='^$' -fuzzminimizetime=1s` (for example,
   `go test -buildvcs=false -run='^$' -fuzz=Fuzz<Harness>Converter -fuzztime=30m -fuzzminimizetime=1s ./pkg/trajectory/convert/<h>`)
   so converter fuzz runs are not dominated by Go's default 1-minute corpus
   minimization. Run for **>= 30 minutes** before review, report execution
   count, and check in any crashers as seed corpus.
4. **Memory slope test**: call `kittest.CheckMemorySlope(t, New(), makeInput, ...)`
   on a small-line synthetic stream at two sizes (e.g. 25 MiB and 100 MiB) to
   verify per-request heap growth and 2 GiB projection stay within bounds.
5. **Track 1 parity test** (when the harness emits native request IDs in
   Track 1): drive the real Track 1 decoder (`pkg/sciontool/telemetry`) and
   your Track 2 converter on the same synthetic inputs and assert identical
   `rid1:` hashes and matching per-`rid1` token totals.

## Contract invariants enforced by `kittest`

`kittest.ValidateOutputLines` uses `stream.VerifyConverterStream` — the convert
job's **real** per-line acceptance path (`pkg/trajectory/convjob/stream`:
`Parser.ProcessLine`, `Finalize`, `OrderSessions`, `AssignATIFObjects`, and
`BuildAndValidateATIFToFile`) — as its primary oracle, asserting zero dropped
lines, zero duplicate-usage merges, zero dropped steps, zero degraded sessions,
zero missing `session_meta` sessions, and zero ATIF validation errors
(wrapper-owned `parsed_offsets` and `state` lines are appended automatically by
the oracle).

In addition to the convert job oracle, every converter output rule in contract
v1 §2/§3 and contract-v3 §E/§F maps to an explicit check in
`pkg/trajectory/convert/kit/kittest` (each pinned by a negative test in
`kittest_test.go`):

| # | Contract | Invariant | `kittest` check |
|---|---|---|---|
| 1 | v1 §2, §3 | Encoded JSONL line `<= MaxNormalizerLineBytes` (1 MiB) | `stream.VerifyConverterStream` + `ValidateOutputLines` byte length check |
| 2 | v1 §2, §3 | Valid JSON object with known `type` (`usage_record`, `atif_step` for v1.8 or `atif_v2_step` for v2.0, `session_meta`) | `stream.VerifyConverterStream` + envelope decode & type switch |
| 3 | v1 §3 | `usage_record` closed field allowlist, zero Hub-owned dimension fields, `<harness>:` `dedupe_key` prefix, valid RFC3339 `event_ts`, valid `status`/`calls >= 1`/`token_status`/`input_derivation`, non-negative ints, no int64 overflow | `stream.VerifyConverterStream` + `ValidateUsageRecordLine` + `strippedDims == 0` |
| 4 | v3 §E | Run-wide unique `dedupe_key` across all files and generations | `stream.VerifyConverterStream` (`DuplicateUsageMerged == 0`) + `seenDedupe` map |
| 5 | v1 §3 | `atif_step` / `atif_v2_step` structural rules, sequential 1-based `step_id` per session/trajectory (`step_id == prev + 1`), ATIF-v1.8 or ATIF-v2.0 JSON Schema, `extra.scion` (v1.8) / `extensions["io.scion.trajectory"]` (v2.0) allowlist | `stream.VerifyConverterStream` (`DroppedSteps == 0`, `ATIFErrors == nil`) + `ValidateATIFStepLine`/`atifv18.ValidateStepJSON` (v1.8) or `ValidateATIFV2StepLine`/`atifv2.ValidateStepJSON` (v2.0) + sequential check |
| 6 | v1 §3, v3 §E | `session_meta` closed allowlist, valid `native_relative_path`, valid `agent`, `stats <= 64 KiB` | `stream.VerifyConverterStream` + `ValidateSessionMetaLine` (v1.8) / `ValidateSessionMetaV2Line` (v2.0) |
| 7 | v3 §E | `session_meta.stats.parse_error` (when present) is an object with only `count` (integer `>= 1`) and optional `first_error` (string `<= 256` runes) | `validateSessionMetaStatsParseError` |
| 8 | v3 §F | Non-empty `session_id <= MaxSessionIDBytes` (default `256`; `528` for `claude-1` legacy) on all record types | Non-empty + length check on `usage_record`, `atif_step`/`atif_v2_step`, `session_meta` |
| 9 | v3 §F | Exactly one `session_meta` per `session_id` per run covering every session that emitted `atif_step`/`atif_v2_step` or `usage_record` (no duplicates, no orphans) | `stream.VerifyConverterStream` (`MissingMetaSessions == nil`) + `metaSessions` uniqueness + `stepSessions`/`usageSessions` coverage |
| 10 | v3 §F | Sessions-per-run cap (`MaxSessionsPerRun`, default `10,000`; `kit.UnlimitedSessions` for `claude-1` legacy): at most cap sessions emit `atif_step`/`atif_v2_step`; extra sessions carry `stats.index_only=true` and non-empty `index_only_reason` | `stream.VerifyConverterStream` + session cap check in `ValidateOutputLines` |
| 11 | v3 §F | Determinism: byte-identical output over `>= 20` repeated in-process conversions (including reversed `in.Files` order, production `SeekableLineTracker` wrapping, and varied `WorkDir`) plus non-seekable `io.Reader` conformance | `CheckConformance` loop (`MinDeterminismRuns = 20`), `WorkDir` variation, `SeekableLineTracker` & non-seekable passes |
| 12 | v3 §F | Non-empty output unless explicitly opted in via `ConformanceOptions.AllowEmpty` | `len(first.Lines) == 0` guard in `CheckConformance` |
| 13 | v3 §E, §F | Bounded streaming memory: live heap growth per request `<= MaxBytesPerRequest` and projected 2 GiB heap `<= MaxProjected2GiBMiB`, sampled across all record types during `Convert` | `CheckMemorySlope` |
