# Harbor ATIF v2.0 Conformance Fixtures

Vendored static JSON/JSONL conformance fixtures from
[`harbor-framework/atif`](https://github.com/harbor-framework/atif) at commit
`8fae085020bd737a3fc712cfbcae032cb8433c49` (tag `python-v2.0.0`, Apache-2.0).

All fixtures are treated strictly as untrusted static test data.

## Included Subsets

- `trajectories/valid/` (6 cases) — full strict stream validation and codec round-trip
- `trajectories/invalid/` (26 cases) — full strict stream rejection
- `events/valid/` (15 cases) — record schema and event-stream validation
- `events/invalid/` (23 cases) — record schema and event-stream rejection
- `reader/` (5 cases) — lenient reader forward-compat, headerless events,
  repeated meta shards, truncated final line, and `protojson` integer coercion

## Intentionally Deferred Subsets (Follow-Up Issue)

The following upstream conformance suites are intentionally omitted in Phase 1
and deferred to the follow-up tracking issue:

- `consolidation/` (23 cases) — `.atif-e.jsonl` 3-phase DAG stream consolidation
- `hydration/` (9 cases) — `.atif.tar.zst` archive extraction and content-addressed blob hydration
- `migration/` (11 cases) — mechanical v1.8 -> v2.0 batch migration
- Any `.zst` reader fixtures — Zstandard decompression is out of scope for `#12112`
