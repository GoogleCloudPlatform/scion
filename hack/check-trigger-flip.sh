#!/usr/bin/env bash
# Guard: every CreateTrigger, UpdateTrigger, UpdateTriggerStatus, and
# DeleteTrigger call site under pkg/hub/... outside allow-listed non-authoring
# maintenance/cascade/purge paths must pass through (*Server).agentAuthoringFlip
# (cli-shared-authoring-design.md §7.5, ptone/scion#10465).
#
# Exit codes: 0 pass, 1 findings, 2 could not analyse.

set -euo pipefail

cd "$(dirname "$0")/.." || exit 2

tmpbin=$(mktemp)
trap 'rm -f "$tmpbin"' EXIT

if ! go build -buildvcs=false -o "$tmpbin" ./hack/checktriggerflip 2>&1; then
  echo "ABORT: could not compile check-trigger-flip" >&2
  echo "  Nothing was analysed. This is a build failure, not a guard failure." >&2
  exit 2
fi

exec "$tmpbin" "$@"
