// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package kit provides the shared foundation for Track 2 L1 harness converters
// under pkg/trajectory/convert/.
//
// Every converter built on kit gets the Track 2 output invariants by
// construction so each harness package only needs to implement its native
// transcript semantics:
//
//   - Single emit choke point (Emitter): guarantees every emitted JSONL
//     envelope is <= telemetrycontract.MaxNormalizerLineBytes (1 MiB), passes
//     the matching L1 validator (ValidateUsageRecordLine, ValidateSessionMetaLine,
//     ValidateATIFStepLine) and ATIF-v1.8 JSON Schema, and degrades oversized
//     or invalid records to a valid marker form preserving token metrics while
//     counting them in session_meta.stats.degraded_records. Envelope shrinking
//     runs in O(fields) without quadratic re-marshalling.
//   - Identifier capping/hashing at ingestion (CapIdentifier, CapSessionID):
//     replaces oversized strings deterministically with "h:<32-hex-sha256>".
//   - Injective dedupe_key construction (EscapeDedupePart, BuildDedupeKey,
//     BuildDedupeKeyLengthPrefixed) and a run-wide uniqueness guard
//     (DedupeGuard): skips duplicate usage records and counts them in stats.
//     Memory is O(requests) using 16-byte SHA-256 prefix keys (~32 B/request
//     steady-state map overhead; ~59 B/request including GC/table slack, or
//     ~100 MiB at the 2 GiB raw transcript cap).
//   - Run-wide session aggregation (SessionTracker): guarantees exactly ONE
//     session_meta per session_id per run with stats aggregated across all
//     files and generations, session_id capped at <= 256 bytes, per-run session
//     cap (default 10,000, beyond which extra sessions become index-only with
//     a counted reason), and stats.parse_error = {count, first_error <= 256 chars}.
//   - Type-tolerant JSON decoding helpers (FlexString, FlexBool, FlexInt64Ptr,
//     FlexFloat64Ptr, DecodeJSONObjectIfObject, DecodeJSONArrayIfArray) so
//     loosely typed native fields never turn valid lines into parse errors.
//   - Monotonic ATIF step IDs per session across files and generations
//     (SessionTracker.NextStepID) and strict timestamp parsing
//     (NormalizeTimestampStrict) that never fabricates synthetic timestamps.
//
// Isolation invariant (AC8): this package lives under pkg/trajectory/convert/
// and must never be imported by pkg/hub or pkg/runtimebroker.
package kit
