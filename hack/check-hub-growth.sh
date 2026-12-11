#!/usr/bin/env bash
# check-hub-growth: top-level pkg/hub/*.go production file & (*Server) method
# growth guard (hack/hubgrowth, see ptone/scion#11630).
#
# WHAT IT CHECKS
# Parses top-level pkg/hub/*.go production files with go/parser (stdlib only;
# no go list, no type-checking, never compiles pkg/hub tests) and enforces:
#   - Rule 1: No new unbaselined top-level pkg/hub/*.go production files.
#   - Rule 2: No increase in (*Server) / (Server) method counts per file.
#   - Rule 3: Strict ratchet-down (deleted files or lowered counts must be
#             recorded via ./hack/check-hub-growth.sh --update).
#   - Rule 4: deps_*.go (*Server)/(Server) methods are <= 15 lines.
#   - Rule 5: zz_alias_*.go files declare 0 (*Server)/(Server) methods.
#   - Rule 6: Fail closed on missing pkg/hub, 0 prod files, malformed/unsorted
#             baseline, symlinked .go files, or Go syntax errors.
#
# Top-level pkg/hub/*_test.go files are ignored.
#
# USAGE
#   ./hack/check-hub-growth.sh                         # verify against baseline
#   ./hack/check-hub-growth.sh --self-test             # run unit & fixture tests
#   ./hack/check-hub-growth.sh --update                # ratchet down baseline
#   ./hack/check-hub-growth.sh --update --allow-growth # regenerate allowing growth
#
# SEVERITY: guard-grade (missing root or 0 candidates exits 4).
#
# EXIT CODES (per hack/LINT-CONVENTIONS.md)
#   0  analysed, no violations (or --self-test / --update succeeded)
#   1  analysed, violations found (or --update refused growth)
#   2  RESERVED (never returned by this script)
#   3  could not analyse (go missing, compile failure, bad baseline, parse error)
#   4  could not analyse (pkg/hub missing or 0 production .go files)
#   5  usage error (unknown flag or invalid flag combination)
set -euo pipefail

cd "$(dirname "$0")/.." || exit 3

# shellcheck source=SCRIPTDIR/lib/require-tool.sh
source "hack/lib/require-tool.sh"
require_tool go check-hub-growth

self_test=0
update=0
allow_growth=0

for arg in "$@"; do
  case "$arg" in
    --self-test)
      self_test=1
      ;;
    --update)
      update=1
      ;;
    --allow-growth)
      allow_growth=1
      ;;
    *)
      echo "usage: $0 [--self-test | --update [--allow-growth]]" >&2
      exit 5
      ;;
  esac
done

if [[ "$self_test" -eq 1 && ( "$update" -eq 1 || "$allow_growth" -eq 1 ) ]]; then
  echo "check-hub-growth: --self-test cannot be combined with --update or --allow-growth" >&2
  exit 5
fi
if [[ "$allow_growth" -eq 1 && "$update" -eq 0 ]]; then
  echo "check-hub-growth: --allow-growth requires --update" >&2
  exit 5
fi

if [[ "$self_test" -eq 1 ]]; then
  exec go test -buildvcs=false -count=1 ./hack/hubgrowth/...
fi

provenance() {
  local sha
  sha="$(git rev-parse --short HEAD 2>/dev/null || echo "unknown")"
  if [[ "$sha" != "unknown" && -n "$(git status --porcelain 2>/dev/null)" ]]; then
    sha="${sha}-dirty"
  fi
  printf '%s' "$sha"
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

if ! go build -buildvcs=false -o "$tmp/hubgrowth" ./hack/hubgrowth; then
  echo "check-hub-growth: could not compile the checker — NOTHING WAS ANALYSED" >&2
  exit 3
fi

cmd_args=(
  -root .
  -baseline hack/hub-toplevel-baseline.txt
  -provenance "$(provenance)"
)
if [[ "$update" -eq 1 ]]; then
  cmd_args+=(-update)
fi
if [[ "$allow_growth" -eq 1 ]]; then
  cmd_args+=(-allow-growth)
fi

set +e
"$tmp/hubgrowth" "${cmd_args[@]}"
rc=$?
set -e
case "$rc" in
  0 | 1 | 3 | 4 | 5) exit "$rc" ;;
  *)
    echo "check-hub-growth: unexpected checker exit $rc — NOTHING WAS ANALYSED" >&2
    exit 3
    ;;
esac
