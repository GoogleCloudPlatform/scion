# Track 2 Trajectory Converters (`pkg/trajectory/convert`)

Whole-run, streaming, deterministic Go converters transform L0 native harness
transcripts into Track 2 L1 `usage_record`, `atif_step` (ATIF-v1.8), and
`session_meta` JSONL records.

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
  `^[a-z0-9-]+-[0-9]+$`). Leaving this empty tells `sciontool trajectory convert`
  that no converter exists yet and causes runs of `<h>` to be skipped cleanly as
  `skipped_no_converter`.
- **`RequestIDScope` / `RequestIDEvent`**: set when Track 1 emits native
  request IDs for `<h>` so `telemetrycontract.NativeRequestIDHashForHarness`
  produces the exact same `rid1:` hash as Track 1. Leave empty when Track 1
  has no native request IDs for `<h>`.

### 2. Converter package under `pkg/trajectory/convert/<h>/`

Create `pkg/trajectory/convert/<h>/` implementing `convert.Converter`:

- `Harness() string` returning `"<h>"`
- `ParserVersion() string` returning `"<h>-1"` (matching `ConverterParserVersion`)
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
- **Single emit choke point**: create `em, err := kit.NewEmitter(kit.Config{Harness, ParserVersion, AgentName, Sessions, ShapeGateRequestID}, emit)` and emit every record via `em.EmitStep`, `em.EmitUsage`, and `em.EmitAllSessionMeta`. `Emitter` enforces:
  - every encoded JSONL envelope `<= telemetrycontract.MaxNormalizerLineBytes` (1 MiB) in O(fields);
  - every line passes `ValidateUsageRecordLine`, `ValidateSessionMetaLine`, or `ValidateATIFStepLine` + `atifv18.ValidateStepJSON`;
  - oversized/invalid records degrade to valid marker forms preserving token metrics and incrementing `session_meta.stats.degraded_records`;
  - run-wide `dedupe_key` uniqueness via `kit.DedupeGuard` (O(requests), ~32–59 B/request; duplicates skipped and counted in `stats.duplicate_usage_skipped`);
  - at most one `session_meta` per `session_id` per run.
- **Session aggregation & step IDs**: use `kit.SessionTracker` (`em.Sessions()`):
  - **Call `Ensure` before emitting**: register every session via `Ensure(sid, relPath, isSub, parentSID, subID)` before emitting its steps or usage records so index-only suppression, stats, and `session_meta` stay aligned.
  - `Ensure` caps `session_id` at `<= 256` bytes (`h:<sha256-prefix>`) and marks sessions beyond `DefaultMaxSessionsPerRun` (10,000) as `index_only` (ATIF steps suppressed with `index_only_reason: "max_sessions_per_run_exceeded"`).
  - `NextStepID(sid)` allocates strictly monotonic 1-based ATIF `step_id`s per session across files and generations.
  - `RecordParseError(sid, msg)` populates `stats.parse_error = {count, first_error <= 256 chars}`.
  - Call `em.EmitAllSessionMeta(...)` **once** at the end of `Convert`: emitting a second `session_meta` for the same `session_id` returns an error so per-file stats can never be silently dropped.
  - **Claude-legacy overrides**: `claude-1` passes `MaxSessionIDBytes = 528` and `MaxSessionsPerRun = kit.UnlimitedSessions` via `kit.NewSessionTrackerWithLimits` to preserve pre-kit byte-identical output. New converters must leave both at their defaults (`256` bytes, `10,000` sessions/run per contract-v3 §F).
- **Identifiers & dedupe keys**: cap free-form strings at ingestion with `kit.CapIdentifier(s, kit.DefaultMaxIdentifierBytes)` and build injective keys with `kit.BuildDedupeKey(harness, parts...)` or `kit.BuildDedupeKeyLengthPrefixed(harness, parts...)`.
- **Type-tolerant native decoding**: decode loosely typed JSON fields with `kit.FlexString`, `kit.FlexBool`, `kit.FlexInt64Ptr`, `kit.FlexFloat64Ptr`, `kit.DecodeJSONObjectIfObject`, and `kit.DecodeJSONArrayIfArray` so unexpected JSON types on optional fields never drop a valid line.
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
   bytes, and byte-identical output over `>= 20` repeated conversions in one
   process).
3. **Fuzz target (`Fuzz<Harness>Converter`)**: call
   `kittest.CheckFuzzInvariants(t, New(), makeInput)` over raw bytes and
   structured adversarial inputs (escapable/control bytes, invalid UTF-8, huge
   fields, tool bursts, session switches, replays). Run for **>= 30 minutes**
   before review, report execution count, and check in any crashers as seed
   corpus.
4. **Memory slope test**: call `kittest.CheckMemorySlope(t, New(), makeInput, ...)`
   on a small-line synthetic stream at two sizes (e.g. 25 MiB and 100 MiB) to
   verify per-request heap growth and 2 GiB projection stay within bounds.
5. **Track 1 parity test** (when the harness emits native request IDs in
   Track 1): drive the real Track 1 decoder (`pkg/sciontool/telemetry`) and
   your Track 2 converter on the same synthetic inputs and assert identical
   `rid1:` hashes and matching per-`rid1` token totals.
