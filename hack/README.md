# Hack

Developer convenience scripts for local development, testing, and infrastructure provisioning.

## Contents

### Scripts

| Script | Purpose |
|--------|---------|
| `setup.sh` | Set up an isolated test environment |
| `cleanup.sh` | Clean up test artifacts |
| `smoke_test.sh` | Run basic functionality smoke tests |
| `test_auth.sh` | Test authentication flows |
| `run-claude.sh` | Run the Claude harness locally |
| ~~`gce-demo-*.sh`~~ | Moved to [`scripts/starter-hub/`](../scripts/starter-hub/) |
| `create-cluster.sh` | Create a Kubernetes cluster |
| `merge-work.sh` | Merge agent work branches |
| `version.sh` | Display version information |

### Go Tools

| Tool | Purpose |
|------|---------|
| `go run ./hack/apitest` | Stress tests API-level multi-hub integration against shared Postgres DB |
| `go run ./hack/dbdiag` | Diagnoses database connection pool usage and active advisory locks |
| `go run ./hack/pkgmove` | Generates behaviour-preserving package moves (git mv, export renames, alias file, safety report); see [`pkgmove/README.md`](pkgmove/README.md) |
| `go run ./hack/minttoken` | Mints a long-lived user access-token JWT for local API integration testing |
| `go run ./hack/mcp-events-probe` | Probes MCP Events (`events/stream`) scenarios B2, B3, and B7 against a live MCP endpoint; see [`mcp-events-probe/README.md`](mcp-events-probe/README.md) |
| `go run ./hack/buildstats` | Measures compile/test cost (wall, user, peak RSS, actiongraph, compiler phases, test2json, dep counts) for refactor gates; see [`buildstats/README.md`](buildstats/README.md) |
| `go run ./hack/hubshard` (or `hubshard/hubshard.sh`, which builds it once into a temp dir) | Splits the pkg/hub tests into build-tag shards, generated as a `go build -overlay` (no committed tags); `-parity` checks every test runs in exactly one shard; see [`hubshard/README.md`](hubshard/README.md) |
| `go run ./hack/hubshard/extract` | Moves shared pkg/hub test helpers verbatim into `*_helpers_test.go` files and verifies the move (test sharding prep); see [`hubshard/extract/README.md`](hubshard/extract/README.md) |
| `hack/check-areadag.sh` (builds `./hack/areadag`) | Checks the pkg/hub package DAG declared in [`areadag/dag.txt`](areadag/dag.txt) (leaf, area and testsupport packages; testsupport only imported by tests and linked by no binary, module-wide, across build tags) against `go list` metadata; `--self-test` runs its fixtures |
| `go run ./hack/genreadonlystore` (`make gen-readonly-store` / `make check-readonly-store`) | Generates `pkg/hub/internal/dryrun/readonly_store_gen.go` from the flattened method set of `store.Store` and `pkg/hub/internal/dryrun/readonly_reads.txt`; `-check` gates drift in `make check-custom` and runs in CI job *ent generated code drift*. CI runs this on the PR merge ref at run time; a PR whose last run predates a generator-input change on main is not re-run automatically — rebase or re-run before merging when `store.Store` or the generator changed on main. |

### Kubernetes Test Manifests

| Manifests | Purpose |
|-----------|---------|
| `k8s-nfs/` | Pod and PV configurations for testing GKE NFS shared workspace mount scenarios |

These scripts and tools are for development and operations -- not end-user tooling.
