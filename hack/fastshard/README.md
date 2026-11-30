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

## Measured Fork CI Timings (2026-11-30, `ptone/scion#10312`)

Measured across fork CI runs on `ubuntu-latest` (4 vCPU, cold Go cache absorbed
by the `Prebuild test binaries` step via `make build-fast-ci-shard` so the 900s
hang watchdog and `Shard report` measure test execution cleanly):

| Shard | Packages | Run 1 (`46493522518`) | Run 2 (`46499462460`) | Worst margin vs 900s |
|---|---|---:|---:|---:|
| `agent-1` | `pkg/agent` (part 1/2, 1,102 tests) | 109s (8.26x) | 144s (6.25x) | 6.25x |
| `agent-2` | `pkg/agent` (part 2/2, 1,102 tests) | 112s (8.04x) | 149s (6.04x) | 6.04x |
| `runtime` | `pkg/runtime/...`, `pkg/runtimebroker/...` (5 pkgs) | 283s (3.18x) | 233s (3.86x) | 3.18x |
| `trajectory` | `pkg/trajectory/...` (13 pkgs) | 150s (6.00x) | 147s (6.12x) | 6.00x |
| `tool-cmd` | `pkg/sciontool/...`, `cmd/...` (40 pkgs) | 163s (5.52x) | 153s (5.88x) | 5.52x |
| `hub` | `pkg/hub/...` excl. `pkg/hub` (32 pkgs) | 22s (40.91x) | 17s (52.94x) | 40.91x |
| `rest` | all other non-hub packages (`*`, 349 pkgs) | 273s (3.30x) | 243s (3.70x) | 3.30x |

Every shard stays ≤ 300s (≥ 3x margin under the 900s watchdog), with `runtime`
(`pkg/runtime` single-package floor) and `rest` as the binding shards.

## Prebuild Step (`make build-fast-ci-shard`)

In `.github/workflows/ci.yml`, each `fast-test` leg runs `make build-fast-ci-shard`
(`go test -tags no_sqlite -count=1 -exec true`) before `Run Tests`. `-exec true`
populates `GOCACHE` and downloads modules without executing `TestMain` or
caching test results, preventing cold-cache compilation (on fork PRs or after
`go.sum` bumps) from eating into the 900s `Run Tests` hang watchdog.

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
