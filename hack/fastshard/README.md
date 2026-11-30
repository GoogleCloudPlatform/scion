# `hack/fastshard` — Fast CI Test Shards

Splits `make test-fast-ci` (`go test -tags no_sqlite` over every non-`pkg/hub`
package) into parallel package-group shards in `.github/workflows/ci.yml`
(`ptone/scion#10301`), keeping every shard at **≥ 3x margin (≤ 300s)** under
the **900s (15m)** hang watchdog (`hack/ci/hangwatch.sh`) without raising the
watchdog budget.

`make test-fast-ci` itself is unchanged for local developer runs. To run a
single shard locally (for example in a 2-CPU agent container), run:

```bash
make test-fast-ci-shard SHARD=<id>
```

## Manifest (`shards.txt`)

`shards.txt` assigns packages from `non_hub_pkgs no_sqlite` to disjoint shards
using ordered rules (**first matching rule wins**):

```text
# shard       parts  patterns (module-relative; "x/..." = x and below; exact otherwise)
agent         2      pkg/agent
runtime       1      pkg/runtime/...  pkg/runtimebroker/...
trajectory    1      pkg/trajectory/...
tool-cmd      1      pkg/sciontool/...  cmd/...
hub           1      pkg/hub/...
rest          1      *
```

### Design invariants (enforced by `make fastshard-parity`)

1. **Zero dropped tests:** the input package list is identical to
   `make test-fast-ci` (`non_hub_pkgs no_sqlite`). Every package is assigned to
   exactly one shard, and the final rule must be the catch-all `*` (`parts = 1`),
   so newly added packages land in `rest` automatically.
2. **No stale rules:** every non-`*` rule and pattern must match at least one
   package.
3. **Test-name splitting (`parts > 1`):** allowed only on a shard that matches
   **exactly one package**. `hack/testpart-run.sh` delegates to
   `hack/testpart.sh` (deterministic round-robin over sorted top-level test
   names), runs `testpart.sh parity N` before executing, and verifies every
   selected top-level test prints `--- PASS` or `--- SKIP`.
4. **Matrix↔manifest lockstep:** every `Go tests (fast) <shard>` CI leg verifies
   that `fast-test.strategy.matrix.shard` matches `fastshard.sh shards` in exact
   count and order (`strategy.job-index` / `strategy.job-total`).
5. **Cache-workload prefix safety:** each shard group uses Go cache workload
   `fasttest-<group>` (split parts share one workload and only part 1 saves).
   `fastshard.sh parity` rejects any pair of group names where `fasttest-<a>`
   is a prefix of `fasttest-<b>-` (matching `setup-go-cache`).
6. **Future `pkg/hub/*` landing zone:** `pkg/hub/...` (excluding `pkg/hub`
   itself) has its own `hub` shard so packages extracted out of `pkg/hub` under
   `ptone/scion#10119` land in one isolated, visible shard.

## Baseline Estimates (2026-11-30, upstream `3fdba234`)

Estimated from upstream `main` runs `142005498184` (CI fast) and `141947693653`
(CI slow) on `ubuntu-latest` (4 vCPU), prior to fork CI measurement:

| Shard | Packages | Pkg-time sum | Slowest package | Est. exec wall | Est. margin vs 900s (incl. ~60s compile) |
|---|---|---:|---|---:|---:|
| `agent-1`, `agent-2` | `pkg/agent` (1 pkg, ~1,100 tests/part) | 334s (383s) total | — | ~167s (~191s) each | ~3.6x–4.0x |
| `runtime` | `pkg/runtime/...`, `pkg/runtimebroker/...` | ~422s | `pkg/runtime` 230.5s | ~231s | ~3.1x |
| `trajectory` | `pkg/trajectory/...` | 438.7s | `convert/codex` 119.5s | ~120s (~145s) | ~4.4x–5.0x |
| `tool-cmd` | `pkg/sciontool/...`, `cmd/...` | ~395s | `sciontool/telemetry` 139.7s | ~140s | ~4.5x |
| `hub` | `pkg/hub/...` (excl. `pkg/hub`) | 46.5s (57.5s) | `trigger/github` 10–16s | ~20s | >10x (sized for `#10119` growth) |
| `rest` | all other non-hub packages (`*`) | ~560s | `hack/pkgmove` 96s (129s) | ~140s (~170s) | ~4.0x |

## Runtime Balance Check (`report.sh`)

Every `Go tests (fast) <shard>` job runs `hack/fastshard/report.sh` (`if: always()`)
after `Run Tests`. It appends the shard's wall time, watchdog margin
(`deadline / wall`), and top-5 slowest packages (or top-5 slowest top-level
tests for split shards) to `$GITHUB_STEP_SUMMARY`, and emits a non-blocking
`::warning title=fast-test shard over budget::` annotation whenever
`wall > deadline / 3` (> 300s under the 900s watchdog).

## Rebalancing Procedure

When a shard routinely exceeds 300s (margin < 3x):

1. **Multi-package shard** (e.g. `hub` after `pkg/hub/*` extractions, `runtime`,
   or `rest`):
   - Inspect the shard's `Shard report` step summary to identify the heaviest
     package(s) or subtree.
   - Add a new rule above `rest` in `hack/fastshard/shards.txt` (avoiding cache
     workload prefix collisions, e.g. do not add both `hub` and `hub-authz`;
     use `hub-core` and `hub-authz` instead).
   - Update `fast-test.strategy.matrix.shard` in `.github/workflows/ci.yml` to
     match `./hack/fastshard/fastshard.sh shards` in exact order.
2. **Single-package floor** (e.g. `pkg/agent` or `pkg/runtime`):
   - Give the package its own exact-match rule with `parts` bumped (e.g. `2` → `3`).
   - Update `fast-test.strategy.matrix.shard` in `.github/workflows/ci.yml` to
     add `<group>-3` in manifest order.
3. **Verify locally:**
   ```bash
   make fastshard-selftest fastshard-parity
   ./hack/check-fork-ci-gate.sh
   ```
