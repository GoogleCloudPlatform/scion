#!/usr/bin/env bash
# Guard: every trigger re-attribution and AuthorityCeiling / InitiatorAttribution
# write under pkg/hub/... must go through (*Server).reattributeTriggerRevision
# (mixed-rule-arrays-design.md §11.6, ptone/scion#9916, ptone/scion#9990).
#
# Runs hack/checktriggerreattribution, which type-checks every package under
# ./pkg/hub/... that is pkg/hub or transitively imports pkg/store. It is wired
# into `make ci-full` and its own CI step rather than a pkg/hub shard test,
# because type-checking pkg/hub compiles export data for pkg/hub and its
# dependency closure.
#
# Exit codes: 0 pass, 1 findings, 2 could not analyse. Builds the program
# instead of `go run`, which would collapse exit 2 into 1.

set -euo pipefail

cd "$(dirname "$0")/.." || exit 2

tmpbin=$(mktemp)
trap 'rm -f "$tmpbin"' EXIT

if ! go build -buildvcs=false -o "$tmpbin" ./hack/checktriggerreattribution 2>&1; then
  echo "ABORT: could not compile check-trigger-reattribution" >&2
  echo "  Nothing was analysed. This is a build failure, not a guard failure." >&2
  exit 2
fi

exec "$tmpbin" "$@"
