#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# End-to-end selftest for hack/hubshard/shard.sh -run handling (make
# hubshard-shard-run-selftest). Builds a tiny self-contained temporary module
# with a minimal pkg/hub package and copies hack/hubshard into it, so the real
# shard.sh, hubshard binary, overlay, and go test -c run in a couple of seconds.

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
unset HUB_SHARD_DEADLINE

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

repo="$tmp/repo"
mkdir -p "$repo/hack/hubshard" "$repo/pkg/hub"

cat >"$repo/go.mod" <<'EOF'
module example.com/hubshardtest

go 1.21
EOF

for f in "$root"/hack/hubshard/*.go; do
	case "$f" in
	*_test.go) continue ;;
	esac
	cp "$f" "$repo/hack/hubshard/"
done
cp "$root/hack/hubshard/shard.sh" "$root/hack/hubshard/lib.sh" "$root/hack/hubshard/hubshard.sh" "$repo/hack/hubshard/"
chmod +x "$repo/hack/hubshard/shard.sh" "$repo/hack/hubshard/hubshard.sh"

cat >"$repo/pkg/hub/doc.go" <<'EOF'
package hub
EOF

cat >"$repo/pkg/hub/common_helpers_test.go" <<'EOF'
package hub

import "testing"

func sharedHelper() {}

func TestCommonHelper(t *testing.T) {
	sharedHelper()
}
EOF

# Create 10 independent test files so tests land across shards 1..10.
for i in 01 02 03 04 05 06 07 08 09 10; do
	cat >"$repo/pkg/hub/f${i}_test.go" <<EOF
package hub

import (
	"os"
	"testing"
)

func TestShardFile${i}(t *testing.T) {
	sharedHelper()
	t.Run("sub", func(t *testing.T) {})
}

func TestShardFile${i}Other(t *testing.T) {
	sharedHelper()
	if os.Getenv("HUBSHARD_FAIL_OTHER") == "1" {
		t.Fatal("other test must not run when -run excludes it")
	}
}
EOF
done

cat >"$repo/pkg/hub/sqlite_only_test.go" <<'EOF'
//go:build !no_sqlite

package hub

import "testing"

func TestSQLiteOnly(t *testing.T) {
	sharedHelper()
}
EOF

fails=0
fail() {
	echo "FAIL: $*" >&2
	fails=$((fails + 1))
}

assert_contains() {
	local name=$1 file=$2 needle=$3
	if ! grep -Fq -- "$needle" "$file"; then
		fail "$name: expected $(basename "$file") to contain '$needle'"
		cat "$file" >&2
	fi
}

assert_not_contains() {
	local name=$1 file=$2 needle=$3
	if grep -Fq -- "$needle" "$file"; then
		fail "$name: did not expect $(basename "$file") to contain '$needle'"
		cat "$file" >&2
	fi
}

# Locate tests dynamically so the selftest does not hardcode shard numbers.
(cd "$repo" && ./hack/hubshard/hubshard.sh -locate \
	TestShardFile01 TestShardFile02 TestShardFile03 TestShardFile04 TestShardFile05 \
	TestShardFile06 TestShardFile07 TestShardFile08 TestShardFile09 TestShardFile10 \
	TestCommonHelper TestSQLiteOnly) >"$tmp/located"

other_test=$(awk '$2 != 1 && $1 ~ /^TestShardFile/ {print $1; exit}' "$tmp/located")
other_shard=$(awk -v t="$other_test" '$1 == t {print $2; exit}' "$tmp/located")
sqlite_shard=$(awk '$1 == "TestSQLiteOnly" {print $2; exit}' "$tmp/located")

if [ -z "$other_test" ] || [ -z "$other_shard" ] || [ -z "$sqlite_shard" ]; then
	echo "FATAL: failed to locate test shards:" >&2
	cat "$tmp/located" >&2
	exit 1
fi

run_shard() {
	local out=$1 err=$2
	shift 2
	local rc=0
	(cd "$repo" && ./hack/hubshard/shard.sh "$@") >"$out" 2>"$err" || rc=$?
	return "$rc"
}

# 1. Wrong-shard -run fails non-zero before compiling and names the right shard.
rc=0
run_shard "$tmp/out1" "$tmp/err1" test 1 -run "$other_test" || rc=$?
[ "$rc" -ne 0 ] || fail "wrong-shard -run: expected non-zero exit, got 0"
assert_contains "wrong-shard -run" "$tmp/err1" "matches no tests in pkg/hub shard 1"
assert_contains "wrong-shard -run" "$tmp/err1" "shard(s): $other_shard"
assert_contains "wrong-shard -run" "$tmp/err1" "$other_test (shard $other_shard)"
assert_not_contains "wrong-shard -run" "$tmp/out1" "== compile pkg/hub"

# 2. Common-file test requested in shard 2 fails non-zero and points to shard 1.
rc=0
run_shard "$tmp/out2" "$tmp/err2" test 2 -run '^TestCommonHelper$' || rc=$?
[ "$rc" -ne 0 ] || fail "common-test wrong shard: expected non-zero exit, got 0"
assert_contains "common-test wrong shard" "$tmp/err2" "shard(s): 1"
assert_contains "common-test wrong shard" "$tmp/err2" "TestCommonHelper (shard 1)"

# 3. Subtest pattern in wrong shard fails non-zero and points to the right shard.
rc=0
run_shard "$tmp/out3" "$tmp/err3" test 1 "--run=^${other_test}\$/sub" || rc=$?
[ "$rc" -ne 0 ] || fail "subtest wrong shard: expected non-zero exit, got 0"
assert_contains "subtest wrong shard" "$tmp/err3" "shard(s): $other_shard"

# 4. Matching-shard -run succeeds and passes -test.run to the binary (so the
# sibling *Other test that fails under HUBSHARD_FAIL_OTHER=1 does not run).
rc=0
HUBSHARD_FAIL_OTHER=1 run_shard "$tmp/out4" "$tmp/err4" test "$other_shard" -run "^${other_test}\$" || rc=$?
[ "$rc" -eq 0 ] || fail "matching-shard -run: expected exit 0, got $rc (stderr: $(cat "$tmp/err4"))"
assert_contains "matching-shard -run" "$tmp/out4" "ok  	pkg/hub shard $other_shard"
assert_not_contains "matching-shard -run" "$tmp/out4" "no tests to run"
assert_not_contains "matching-shard -run" "$tmp/err4" "also matches"

# 5. Normal shard run without -run behaves unchanged.
rc=0
run_shard "$tmp/out5" "$tmp/err5" test 1 || rc=$?
[ "$rc" -eq 0 ] || fail "normal shard run: expected exit 0, got $rc (stderr: $(cat "$tmp/err5"))"
assert_contains "normal shard run" "$tmp/out5" "ok  	pkg/hub shard 1"
assert_contains "normal shard run" "$tmp/out5" "== tests run: "
assert_contains "normal shard run" "$tmp/out5" "== skipped tests: none"

# 6. Non-existent -run pattern fails non-zero cleanly.
rc=0
run_shard "$tmp/out6" "$tmp/err6" test 1 -run TestDoesNotExistAnywhere || rc=$?
[ "$rc" -ne 0 ] || fail "non-existent -run: expected non-zero exit, got 0"
assert_contains "non-existent -run" "$tmp/err6" "matches no tests in any pkg/hub shard (tags: default)"

# 7. --nosqlite excludes !no_sqlite tests and reports tags: no_sqlite.
rc=0
run_shard "$tmp/out7" "$tmp/err7" test "$sqlite_shard" --nosqlite -run TestSQLiteOnly || rc=$?
[ "$rc" -ne 0 ] || fail "nosqlite excluded test: expected non-zero exit, got 0"
assert_contains "nosqlite excluded test" "$tmp/err7" "matches no tests in any pkg/hub shard (tags: no_sqlite)"

# 8. Invalid regex fails non-zero cleanly.
rc=0
run_shard "$tmp/out8" "$tmp/err8" test 1 -run '[invalid' || rc=$?
[ "$rc" -ne 0 ] || fail "invalid regex: expected non-zero exit, got 0"
assert_contains "invalid regex" "$tmp/err8" "invalid -run pattern"

# 9. -run is rejected by build.
rc=0
run_shard "$tmp/out9" "$tmp/err9" build 1 -run TestCommonHelper || rc=$?
[ "$rc" -ne 0 ] || fail "build -run: expected non-zero exit, got 0"
assert_contains "build -run" "$tmp/err9" "-run is only valid for test"

# 10. Pattern matching both this shard and other shards succeeds and prints a note.
rc=0
run_shard "$tmp/out10" "$tmp/err10" test "$other_shard" -run '^TestShardFile' || rc=$?
[ "$rc" -eq 0 ] || fail "multi-shard -run: expected exit 0, got $rc (stderr: $(cat "$tmp/err10"))"
assert_contains "multi-shard -run" "$tmp/out10" "ok  	pkg/hub shard $other_shard"
assert_contains "multi-shard -run" "$tmp/err10" "NOTE: -run '^TestShardFile' also matches"

# 11. Makefile test-hub-shard preserves literal $ and single quotes in RUN=,
# omits -run when RUN is unset, and passes -v only when VERBOSE is set.
make -n -C "$root" test-hub-shard SHARD=1 RUN='^TestA$/sub|^TestB$' >"$tmp/make1" 2>&1
assert_contains "make RUN with dollar" "$tmp/make1" "-run '^TestA\$/sub|^TestB\$'"
make -n -C "$root" test-hub-shard SHARD=1 RUN="it's" >"$tmp/make2" 2>&1
assert_contains "make RUN with quote" "$tmp/make2" "-run 'it'\''s'"
env -u RUN -u VERBOSE make -n -C "$root" test-hub-shard SHARD=1 >"$tmp/make3" 2>&1
assert_not_contains "make without RUN" "$tmp/make3" "-run"
assert_not_contains "make without VERBOSE" "$tmp/make3" " -v"
env -u RUN make -n -C "$root" test-hub-shard SHARD=1 VERBOSE=1 >"$tmp/make4" 2>&1
assert_contains "make with VERBOSE=1" "$tmp/make4" " -v"

# 12. -v passes -test.v directly without collapsing through run_skip_summary,
# and is rejected by build.
rc=0
run_shard "$tmp/out12" "$tmp/err12" test "$other_shard" -v -run "^${other_test}\$" || rc=$?
[ "$rc" -eq 0 ] || fail "verbose test: expected exit 0, got $rc (stderr: $(cat "$tmp/err12"))"
assert_contains "verbose test" "$tmp/out12" "=== RUN   $other_test"
assert_contains "verbose test" "$tmp/out12" "--- PASS: $other_test"
assert_not_contains "verbose test" "$tmp/out12" "== tests run:"
assert_not_contains "verbose test" "$tmp/out12" "== skipped tests:"
rc=0
run_shard "$tmp/out12b" "$tmp/err12b" build 1 -v || rc=$?
[ "$rc" -ne 0 ] || fail "build -v: expected non-zero exit, got 0"
assert_contains "build -v" "$tmp/err12b" "-v is only valid for test"

# 13. Keep-binary option: --keep-binary=PATH and HUB_SHARD_KEEP_BINARY=1 preserve
# a runnable test binary, while default mode does not print a kept path.
assert_not_contains "default does not keep binary" "$tmp/out5" "== kept pkg/hub shard"
kept_path="$tmp/kept-hub.test"
rc=0
run_shard "$tmp/out13" "$tmp/err13" test "$other_shard" --keep-binary="$kept_path" -run "^${other_test}\$" || rc=$?
[ "$rc" -eq 0 ] || fail "keep-binary=PATH: expected exit 0, got $rc (stderr: $(cat "$tmp/err13"))"
assert_contains "keep-binary=PATH" "$tmp/out13" "== kept pkg/hub shard $other_shard test binary: $kept_path"
if [ ! -x "$kept_path" ]; then
	fail "keep-binary=PATH: expected executable binary at $kept_path"
else
	(cd "$repo/pkg/hub" && "$kept_path" -test.v -test.run "^${other_test}\$") >"$tmp/rerun13" 2>&1 || fail "keep-binary=PATH: rerun failed"
	assert_contains "keep-binary=PATH rerun" "$tmp/rerun13" "--- PASS: $other_test"
fi
rc=0
HUB_SHARD_KEEP_BINARY=1 TMPDIR="$tmp" run_shard "$tmp/out13b" "$tmp/err13b" build 1 || rc=$?
[ "$rc" -eq 0 ] || fail "HUB_SHARD_KEEP_BINARY=1 build: expected exit 0, got $rc (stderr: $(cat "$tmp/err13b"))"
kept_auto=$(sed -n 's/^== kept pkg\/hub shard 1 test binary: //p' "$tmp/out13b")
if [ -z "$kept_auto" ] || [ ! -x "$kept_auto" ]; then
	fail "HUB_SHARD_KEEP_BINARY=1 build: expected executable kept binary, got '$kept_auto'"
fi
rc=0
HUB_SHARD_KEEP_BINARY=true TMPDIR="$tmp/" run_shard "$tmp/out13c" "$tmp/err13c" build 1 || rc=$?
[ "$rc" -eq 0 ] || fail "HUB_SHARD_KEEP_BINARY=true build: expected exit 0, got $rc (stderr: $(cat "$tmp/err13c"))"
kept_true=$(sed -n 's/^== kept pkg\/hub shard 1 test binary: //p' "$tmp/out13c")
if [ -z "$kept_true" ] || [ ! -x "$kept_true" ] || [ "$kept_true" = "$repo/true" ]; then
	fail "HUB_SHARD_KEEP_BINARY=true build: expected auto temp binary, got '$kept_true'"
fi
assert_not_contains "HUB_SHARD_KEEP_BINARY=true no double slash" "$tmp/out13c" "//hubshard-bin."

# 14. hubshard.sh -locate prints known names even when an unknown name fails the call.
rc=0
(cd "$repo" && ./hack/hubshard/hubshard.sh -locate "$other_test" TestNoSuchName TestCommonHelper) >"$tmp/out14" 2>"$tmp/err14" || rc=$?
[ "$rc" -ne 0 ] || fail "partial -locate: expected non-zero exit, got 0"
assert_contains "partial -locate stdout" "$tmp/out14" "$other_test $other_shard"
assert_contains "partial -locate stdout" "$tmp/out14" "TestCommonHelper 1"
assert_contains "partial -locate stderr" "$tmp/err14" "TestNoSuchName"

# 15. shard.sh postgres warns when TAGS env var differs from positional tags arg,
# and stays quiet when they match.
rc=0
TAGS=integration run_shard "$tmp/out15" "$tmp/err15" postgres "$other_shard" "" "$other_test" || rc=$?
[ "$rc" -eq 0 ] || fail "postgres TAGS mismatch: expected exit 0, got $rc (stderr: $(cat "$tmp/err15"))"
assert_contains "postgres TAGS mismatch" "$tmp/err15" "WARNING: TAGS='integration' in the environment is ignored by 'shard.sh postgres'"
rc=0
TAGS=integration run_shard "$tmp/out15b" "$tmp/err15b" postgres "$other_shard" integration "$other_test" || rc=$?
[ "$rc" -eq 0 ] || fail "postgres TAGS match: expected exit 0, got $rc (stderr: $(cat "$tmp/err15b"))"
assert_not_contains "postgres TAGS match" "$tmp/err15b" "WARNING: TAGS="

# 16. Space-joined test names emit separator warnings in both postgres and -run.
rc=0
run_shard "$tmp/out16" "$tmp/err16" postgres all "" "$other_test TestCommonHelper" || rc=$?
[ "$rc" -ne 0 ] || fail "postgres space-joined: expected non-zero exit, got 0"
assert_contains "postgres space-joined" "$tmp/err16" "WARNING: test name argument '$other_test TestCommonHelper' contains whitespace"
assert_contains "postgres space-joined" "$tmp/err16" "separate argument"
rc=0
run_shard "$tmp/out16b" "$tmp/err16b" test "$other_shard" -run "$other_test TestCommonHelper" || rc=$?
[ "$rc" -ne 0 ] || fail "-run space-joined: expected non-zero exit, got 0"
assert_contains "-run space-joined" "$tmp/err16b" "WARNING: -run pattern '$other_test TestCommonHelper' contains whitespace"
assert_contains "-run space-joined" "$tmp/err16b" "separate multiple test names with '|'"

# 17. shard.sh with no args prints usage including both Usage: and Environment:.
rc=0
(cd "$repo" && ./hack/hubshard/shard.sh) >"$tmp/out17" 2>"$tmp/err17" || rc=$?
[ "$rc" -eq 2 ] || fail "usage exit: expected 2, got $rc"
assert_contains "usage --keep-binary" "$tmp/err17" "--keep-binary"
assert_contains "usage Environment header" "$tmp/err17" "Environment:"
assert_contains "usage HUB_SHARD_TIMEOUT" "$tmp/err17" "HUB_SHARD_TIMEOUT"
assert_contains "usage HUB_SHARD_KEEP_BINARY" "$tmp/err17" "HUB_SHARD_KEEP_BINARY"

# 18. hubshard.sh -locate with no or empty test names fails fast before go build.
mkdir -p "$tmp/no-go"
cat >"$tmp/no-go/go" <<'EOF'
#!/usr/bin/env bash
echo "ERROR: go was invoked unexpectedly" >&2
exit 99
EOF
chmod +x "$tmp/no-go/go"

check_locate_fast_fail() {
	local name=$1 want=$2
	shift 2
	local out="$tmp/out18_${name}" err="$tmp/err18_${name}" rc=0
	(cd "$repo" && PATH="$tmp/no-go:$PATH" ./hack/hubshard/hubshard.sh "$@") >"$out" 2>"$err" || rc=$?
	[ "$rc" -eq 1 ] || fail "locate fast-fail ($name): expected exit 1, got $rc (stderr: $(cat "$err"))"
	[ ! -s "$out" ] || fail "locate fast-fail ($name): expected empty stdout, got: $(cat "$out")"
	assert_contains "locate fast-fail ($name)" "$err" "$want"
	assert_not_contains "locate fast-fail ($name) no go build" "$err" "go was invoked unexpectedly"
}

check_locate_fast_fail no_args "-locate needs at least one" -locate
check_locate_fast_fail flag_before "-locate needs at least one" -tags no_sqlite -locate
check_locate_fast_fail flag_after "-locate needs at least one" -locate -tags no_sqlite
check_locate_fast_fail double_dash "-locate needs at least one" -locate --
check_locate_fast_fail empty_arg "-locate needs at least one" -locate ""
check_locate_fast_fail empty_args "-locate needs at least one" -locate "" ""
check_locate_fast_fail whitespace_arg "-locate needs at least one" -locate "   "
check_locate_fast_fail mixed_leading_empty "empty test name argument" -locate "" "$other_test"
check_locate_fast_fail mixed_trailing_empty "empty test name argument" -locate "$other_test" ""

# 19. shard.sh postgres with an explicit shard K fails non-zero before compiling
# when no named test or only some named tests are in shard K, naming the shard(s)
# that hold them; "all" and "--filter-shard" remain supported.
rc=0
run_shard "$tmp/out19a" "$tmp/err19a" postgres 1 "" "$other_test" || rc=$?
[ "$rc" -ne 0 ] || fail "postgres wrong shard: expected non-zero exit, got 0"
assert_contains "postgres wrong shard" "$tmp/err19a" "not in pkg/hub shard 1 (tags: default)"
assert_contains "postgres wrong shard" "$tmp/err19a" "shard(s): $other_shard"
assert_contains "postgres wrong shard" "$tmp/err19a" "$other_test (shard $other_shard)"
assert_not_contains "postgres wrong shard no compile" "$tmp/out19a" "== compile pkg/hub"

rc=0
run_shard "$tmp/out19b" "$tmp/err19b" postgres 1 "" TestCommonHelper "$other_test" || rc=$?
[ "$rc" -ne 0 ] || fail "postgres mixed shards: expected non-zero exit, got 0"
assert_contains "postgres mixed shards" "$tmp/err19b" "not in pkg/hub shard 1 (tags: default)"
assert_contains "postgres mixed shards" "$tmp/err19b" "shard(s): $other_shard"
assert_contains "postgres mixed shards" "$tmp/err19b" "$other_test (shard $other_shard)"
assert_not_contains "postgres mixed shards excludes in-shard test" "$tmp/err19b" "TestCommonHelper (shard 1)"
assert_not_contains "postgres mixed shards no compile" "$tmp/out19b" "== compile pkg/hub"

rc=0
run_shard "$tmp/out19c" "$tmp/err19c" postgres all "" TestCommonHelper "$other_test" || rc=$?
[ "$rc" -eq 0 ] || fail "postgres all multi-shard: expected exit 0, got $rc (stderr: $(cat "$tmp/err19c"))"
assert_contains "postgres all shard 1" "$tmp/out19c" "--- PASS: TestCommonHelper"
assert_contains "postgres all other shard" "$tmp/out19c" "--- PASS: $other_test"

rc=0
run_shard "$tmp/out19d" "$tmp/err19d" postgres 1 --filter-shard "" "$other_test" || rc=$?
[ "$rc" -eq 0 ] || fail "postgres --filter-shard empty: expected exit 0, got $rc (stderr: $(cat "$tmp/err19d"))"
assert_contains "postgres --filter-shard empty" "$tmp/out19d" "no listed test is in pkg/hub shard 1"
assert_not_contains "postgres --filter-shard empty no compile" "$tmp/out19d" "== compile pkg/hub"

rc=0
run_shard "$tmp/out19e" "$tmp/err19e" postgres 1 --filter-shard "" TestCommonHelper "$other_test" || rc=$?
[ "$rc" -eq 0 ] || fail "postgres --filter-shard mixed: expected exit 0, got $rc (stderr: $(cat "$tmp/err19e"))"
assert_contains "postgres --filter-shard mixed runs in-shard" "$tmp/out19e" "--- PASS: TestCommonHelper"
assert_not_contains "postgres --filter-shard mixed skips out-of-shard" "$tmp/out19e" "--- PASS: $other_test"

rc=0
run_shard "$tmp/out19f" "$tmp/err19f" postgres all --filter-shard "" TestCommonHelper "$other_test" || rc=$?
[ "$rc" -eq 0 ] || fail "postgres all --filter-shard: expected exit 0, got $rc (stderr: $(cat "$tmp/err19f"))"
assert_contains "postgres all --filter-shard shard 1" "$tmp/out19f" "--- PASS: TestCommonHelper"
assert_contains "postgres all --filter-shard other shard" "$tmp/out19f" "--- PASS: $other_test"

# Makefile shard-slicing Postgres targets pass --filter-shard so CI shards
# holding none or a subset of the repo-wide list keep working.
SCION_TEST_POSTGRES_URL=x SCION_TEST_POSTGRES_DSN=x make -n -C "$root" test-hub-postgres-default SHARD=1 >"$tmp/make19a" 2>&1
assert_contains "make test-hub-postgres-default --filter-shard" "$tmp/make19a" "shard.sh postgres 1 --filter-shard \"\""
SCION_TEST_POSTGRES_URL=x SCION_TEST_POSTGRES_DSN=x make -n -C "$root" test-hub-postgres-integration SHARD=1 >"$tmp/make19b" 2>&1
assert_contains "make test-hub-postgres-integration --filter-shard" "$tmp/make19b" "shard.sh postgres 1 --filter-shard integration"

if [ "$fails" -ne 0 ]; then
	echo "hubshard shard -run selftest: $fails failure(s)" >&2
	exit 1
fi
echo "hubshard shard -run selftest: ok"
