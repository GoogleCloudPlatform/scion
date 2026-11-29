#!/usr/bin/env bash
# Flags NEW struct types embedding store.Store in pkg/hub/*_test.go.
#
# store.Store has ~988 methods, so each distinct struct embedding store.Store
# causes cmd/compile to synthesize ~1,976 promoted wrapper methods (~52-55 MB
# of compile RSS). In pkg/hub's sharded test suite, every new embed in a common
# helper file multiplies across all shards, and sharded embeds steadily grow
# per-shard peak RSS.
#
# Use hubstorefakes.HookStore (pkg/hub/internal/hubstorefakes) instead of
# defining a new struct embedding store.Store. HookStore embeds store.Store
# once in its own testsupport package and exposes per-method hook functions
# (plus an optional *hubtestutil.StoreFaultSwitch).
#
# Existing embeds are baselined per file in
# hack/hub-store-embeds-baseline.txt ("<file> | <count>"). No line numbers:
# entries survive unrelated edits. The gate fails when:
#   - a file has more store.Store embeds than its baseline entry (or has none),
#     or
#   - a file has FEWER than its baseline entry, or an entry matches no file:
#     the baseline is a ratchet, so lower the count (or delete the entry) in
#     the same change that migrates or removes embeds.
#
# Comment lines are ignored. LIMITATIONS: the check is textual and
# line-oriented. It matches standalone `store.Store` embed lines and single-line
# `struct{ store.Store }` declarations in top-level pkg/hub/*_test.go files.
# Counts are per file, so a change that removes one embed and adds another in
# the same file passes.
#
# Severity: FORMATTING-GRADE (test hygiene)
#   Missing rg:          exit 3 (nothing analysed; see hack/lib/require-tool.sh)
#   Scan root missing:   exit 4
#   Violations found:    exit 1
#   Clean:               exit 0
#
# Usage: hack/check-hub-store-embeds.sh [--self-test]
#
# See hack/LINT-CONVENTIONS.md for the conventions this script follows.
set -euo pipefail

cd "$(dirname "$0")/.."

# sort and join must agree on collation.
export LC_ALL=C

name="check-hub-store-embeds"

# shellcheck source=SCRIPTDIR/lib/require-tool.sh
source hack/lib/require-tool.sh
require_tool rg "$name" "ripgrep (rg)"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# Matches a struct field embedding store.Store, either on its own line
# (`\tstore.Store`) or in a single-line struct (`struct{ store.Store }`).
pattern='(struct[[:space:]]*\{[[:space:]]*store\.Store([[:space:];}]|$)|^[[:space:]]*store\.Store([[:space:]]*(//.*)?$))'

helper_hint() {
  echo "Do not add new structs embedding store.Store in pkg/hub/*_test.go." >&2
  echo "Use hubstorefakes.HookStore (pkg/hub/internal/hubstorefakes) instead:" >&2
  echo "HookStore embeds store.Store once and provides per-method hooks and an" >&2
  echo "optional *hubtestutil.StoreFaultSwitch without inflating cmd/compile RSS." >&2
}

# scan <root> <baseline> <label>
# Compares per-file counts under <root>/pkg/hub (*_test.go, top-level only)
# with <baseline>, whose paths are relative to <root>. Returns 0 clean,
# 1 violations, 4 when <root>/pkg/hub is missing.
scan() {
  local root="$1" baseline="$2" label="$3"
  if [[ ! -d "$root/pkg/hub" ]]; then
    echo "$name: scan root $root/pkg/hub is missing — NOTHING WAS ANALYSED" >&2
    return 4
  fi

  local actual="$work/actual" expected="$work/expected"

  # file:line:text -> drop comment lines -> per-file count.
  # rg exits 1 when nothing matches, which is a clean state here.
  (cd "$root" || exit 4
   rg -n --no-heading --color never --max-depth 1 -e "$pattern" --glob '*_test.go' pkg/hub 2>/dev/null || true) \
    | awk -F: '{ text = $0; sub(/^[^:]*:[^:]*:/, "", text); if (text !~ /^[[:space:]]*\/\//) n[$1]++ }
               END { for (f in n) print f " " n[f] }' \
    | sort >"$actual"

  # Baseline: "<file> | <count>", '#' comments and blank lines ignored.
  # A line that is not exactly "<file> | <number>" is a parse error, reported
  # as such (failing closed) rather than as a count mismatch.
  local parsed="$work/parsed"
  if ! awk -F'|' '{ sub(/\r$/, "") }
             /^[[:space:]]*(#|$)/ { next }
             { f = $1; c = $2; gsub(/[[:space:]]/, "", f); gsub(/[[:space:]]/, "", c)
               if (NF != 2 || f == "" || c !~ /^[0-9]+$/) {
                 printf "%s: baseline parse error at line %d: want \"<file> | <count>\", got: %s\n", name, NR, $0 > "/dev/stderr"
                 bad = 1; next
               }
               print f " " c }
             END { exit bad }' name="$name" \
    "$baseline" >"$parsed"; then
    echo "Fix the malformed line(s) in $baseline." >&2
    return 1
  fi
  sort "$parsed" >"$expected"

  local over under
  over="$(join -a1 -e0 -o '0,1.2,2.2' "$actual" "$expected" | awk '$2 > $3 { print "  " $1 ": " $2 " (baseline " $3 ")" }')"
  under="$(join -a2 -e0 -o '0,1.2,2.2' "$actual" "$expected" | awk '$2 < $3 { print "  " $1 ": " $2 " (baseline " $3 ")" }')"

  local total
  total="$(awk '{ s += $2 } END { print s + 0 }' "$actual")"
  echo "$name: analysed ${label}, ${total} store.Store embed(s) in pkg/hub/*_test.go" >&2

  local rc=0
  if [[ -n "$over" ]]; then
    echo "$name: new store.Store embed(s) in pkg/hub/*_test.go:" >&2
    echo "$over" >&2
    echo >&2
    helper_hint
    rc=1
  fi
  if [[ -n "$under" ]]; then
    echo "$name: baseline is stale (fewer embeds than recorded):" >&2
    echo "$under" >&2
    echo "Lower the count, or delete the entry, in $baseline." >&2
    rc=1
  fi
  return "$rc"
}

self_test() {
  local dir="$work/fixture" failed=0 rc out
  mkdir -p "$dir/pkg/hub/subpkg"

  cat >"$dir/pkg/hub/a_test.go" <<'EOF'
package hub
type multiLine struct {
	store.Store
	x int
}
type oneLine struct{ store.Store }
type namedField struct {
	s store.Store
}
// store.Store
EOF
  cat >"$dir/pkg/hub/a.go" <<'EOF'
package hub
type prod struct {
	store.Store
}
EOF
  cat >"$dir/pkg/hub/subpkg/sub_test.go" <<'EOF'
package subpkg
type sub struct {
	store.Store
}
EOF
  printf '# fixture\npkg/hub/a_test.go | 2\n' >"$dir/baseline"

  rc=0; scan "$dir" "$dir/baseline" fixture 2>/dev/null || rc=$?
  [[ $rc -eq 0 ]] || { echo "self-test FAIL: baseline match: rc=$rc (want 0)" >&2; failed=1; }

  printf 'type added struct{ store.Store }\n' >>"$dir/pkg/hub/a_test.go"
  rc=0; scan "$dir" "$dir/baseline" fixture 2>/dev/null || rc=$?
  [[ $rc -eq 1 ]] || { echo "self-test FAIL: new embed: rc=$rc (want 1)" >&2; failed=1; }

  printf 'package hub\ntype b struct {\n\tstore.Store\n}\n' >"$dir/pkg/hub/b_test.go"
  printf 'pkg/hub/a_test.go | 3\n' >"$dir/baseline"
  rc=0; scan "$dir" "$dir/baseline" fixture 2>/dev/null || rc=$?
  [[ $rc -eq 1 ]] || { echo "self-test FAIL: unbaselined file: rc=$rc (want 1)" >&2; failed=1; }

  printf 'pkg/hub/a_test.go | 3\npkg/hub/b_test.go | 2\n' >"$dir/baseline"
  rc=0; scan "$dir" "$dir/baseline" fixture 2>/dev/null || rc=$?
  [[ $rc -eq 1 ]] || { echo "self-test FAIL: stale count: rc=$rc (want 1)" >&2; failed=1; }

  printf 'pkg/hub/a_test.go | 3\npkg/hub/b_test.go | 1\npkg/hub/gone_test.go | 1\n' >"$dir/baseline"
  rc=0; scan "$dir" "$dir/baseline" fixture 2>/dev/null || rc=$?
  [[ $rc -eq 1 ]] || { echo "self-test FAIL: stale entry: rc=$rc (want 1)" >&2; failed=1; }

  printf 'pkg/hub/a_test.go | 3\npkg/hub/b_test.go | 1\n' >"$dir/baseline"
  rc=0; scan "$dir" "$dir/baseline" fixture 2>/dev/null || rc=$?
  [[ $rc -eq 0 ]] || { echo "self-test FAIL: updated baseline: rc=$rc (want 0)" >&2; failed=1; }

  printf 'pkg/hub/a_test.go 3\npkg/hub/b_test.go | 1\n' >"$dir/baseline"
  rc=0; out="$(scan "$dir" "$dir/baseline" fixture 2>&1)" || rc=$?
  [[ $rc -eq 1 && "$out" == *"baseline parse error at line 1"* && "$out" != *"new store.Store"* ]] ||
    { echo "self-test FAIL: malformed baseline: rc=$rc (want 1 with a parse error)" >&2; failed=1; }

  printf 'pkg/hub/a_test.go | 3\npkg/hub/b_test.go | one\n' >"$dir/baseline"
  rc=0; out="$(scan "$dir" "$dir/baseline" fixture 2>&1)" || rc=$?
  [[ $rc -eq 1 && "$out" == *"baseline parse error at line 2"* ]] ||
    { echo "self-test FAIL: non-numeric count: rc=$rc (want 1 with a parse error)" >&2; failed=1; }

  printf 'pkg/hub/a_test.go | 3\npkg/hub/b_test.go | 1\n' >"$dir/baseline"
  rc=0; scan "$dir/missing" "$dir/baseline" fixture 2>/dev/null || rc=$?
  [[ $rc -eq 4 ]] || { echo "self-test FAIL: missing root: rc=$rc (want 4)" >&2; failed=1; }

  if [[ $failed -ne 0 ]]; then
    return 1
  fi
  echo "$name: self-test passed" >&2
}

if [[ "${1:-}" == "--self-test" ]]; then
  self_test
  exit $?
fi

sha="$(git rev-parse --short HEAD 2>/dev/null || echo "unknown")"
if [[ "$sha" != "unknown" ]] && [[ -n "$(git status --porcelain 2>/dev/null)" ]]; then
  sha="${sha}-dirty"
fi

rc=0
scan . hack/hub-store-embeds-baseline.txt "$sha" || rc=$?
if [[ $rc -eq 0 ]]; then
  echo "$name: no new store.Store embeds"
fi
exit "$rc"
