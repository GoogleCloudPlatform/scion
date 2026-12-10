#!/usr/bin/env bash
# Guard: every DispatchAgentEventPayload.AgentRole and AgentRoleSource write
# under pkg/hub/... must go through (*Server).nextDispatchRole (ptone/scion#9837 §8).
#
# Runs hack/checkdispatchrole, which type-checks pkg/hub and any subpackage
# importing pkg/hub or pkg/hub/internal/firepayload via go/packages + go/types.
# Wired into `make ci-full` and its own CI step (mirroring
# hack/check-trigger-reattribution.sh).
#
# Exit codes: 0 pass, 1 findings, 2 could not analyse.

set -euo pipefail

cd "$(dirname "$0")/.." || exit 2

tmpbin=$(mktemp)
trap 'rm -f "$tmpbin"' EXIT

if ! go build -buildvcs=false -o "$tmpbin" ./hack/checkdispatchrole 2>&1; then
  echo "ABORT: could not compile check-dispatch-role" >&2
  echo "  Nothing was analysed. This is a build failure, not a guard failure." >&2
  exit 2
fi

exec "$tmpbin" "$@"
