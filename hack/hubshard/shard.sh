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

# shard.sh builds, tests and vets one pkg/hub test shard (see README.md).
# The make targets test-hub-shard, build-hub-shard, vet-hub-shard and the
# pkg/hub Postgres targets call it; CI runs those targets.
#
# Every command first builds hack/hubshard once into a temporary directory
# (go build; every later hubshard call runs that binary, where go run would
# build it again), writes the shard overlay there (hubshard -overlay, which
# also prints the shard sizes) and compiles with go -overlay. The working
# tree is never modified, and the temporary directory is removed on exit.
#
# Usage:
#   shard.sh test K [--nosqlite] [--race] [-v|--verbose] [-run PATTERN] [--keep-binary[=PATH]]
#       Compile shard K (go test -c), check that the binary's test list is
#       exactly what hubshard -list K expects, then run that binary (no
#       second compile), skipping the common files' tests outside shard 1.
#       With -v / --verbose, passes -test.v directly to the binary without
#       collapsing output through run_skip_summary.
#       With -run PATTERN (or --run PATTERN / -run=PATTERN), passes
#       -test.run=PATTERN to the binary; fails non-zero before compiling if
#       PATTERN matches no tests in shard K, naming the shard(s) that hold
#       matching tests (or reporting that no shard matches).
#       With --keep-binary (or --keep-binary=PATH), keeps the compiled test
#       binary instead of deleting it on exit (see HUB_SHARD_KEEP_BINARY).
#       By default (without -v), the binary runs with -test.v; its stdout is
#       rebuilt as without -test.v and followed by a sorted summary of the
#       skipped top-level tests (run_skip_summary in lib.sh). Pass/fail and
#       the exit status are unchanged; stdout is rebuilt from -test.v and
#       matches the non-verbose output except in the cases documented there.
#       Running the binary skips the vet checks go test runs before a test
#       (go test's built-in vet pass). CI vets every shard fully (make
#       vet-hub-shard; make hubshard-parity checks those vets cover every
#       pkg/hub test file); local make test-hub-shard(s) runs and the
#       nightly Full Test Suite and Race Detection loops do not vet.
#   shard.sh build K [--nosqlite] [--race] [--keep-binary[=PATH]]
#       Compile shard K only (binary discarded unless --keep-binary or
#       HUB_SHARD_KEEP_BINARY is set).
#   shard.sh vet K
#       go vet shard K with -tags no_sqlite and with -tags 'integration
#       tzcontract': together, the shards' vets cover every file the
#       module-wide vets (make lint, make vet-integration) cover.
#   shard.sh postgres K|all [--filter-shard] TAGS TEST...
#       Run the named tests (the shard binary with -test.v and -test.run)
#       in the shard that holds each (in every shard holding one for
#       "all"), with build tags TAGS ("" for default/SQLite tags, or for
#       example no_sqlite or integration). Despite the subcommand name
#       (from its Makefile Postgres callers), it compiles only with TAGS
#       and does not enable Postgres on its own: Postgres-backed tests
#       still require SCION_TEST_POSTGRES_DSN or SCION_TEST_POSTGRES_URL
#       (and skip/fail without them). Run labels report the actual tags
#       and whether a Postgres env var is set.
#       With an explicit shard K (not "all"), fails before compiling if
#       any named test is not in shard K, naming the shard(s) that hold
#       it. Pass --filter-shard to run only the listed tests that fall in
#       shard K (exiting 0 if none do, used by Makefile shard targets).
#       Fails if a name is in no test file, if any selected test skips,
#       or if a named test prints no PASS line.
#
# Environment:
#   HUB_SHARD_TIMEOUT     the test binary's -test.timeout for "test" (default 30m)
#   HUB_SHARD_P           go build -p for the compiles (default 1: one package
#                         at a time keeps the peak at the pkg/hub compile)
#   GOGC                  for the compiles, the hubshard build and calls and
#                         the -test.list check (default 25, as HUB_TEST_GOGC
#                         in the Makefile). The "test" runs inherit GOGC (Go's
#                         default unless set); the short "postgres" runs use
#                         the compile GOGC.
#   HUB_SHARD_RUN_GOGC    optional GOGC for the test runs ("test" and
#                         "postgres"), overriding the above
#   HUB_SHARD_KEEP_BINARY keep the compiled shard test binary instead of
#                         deleting it on exit: set to 1 or true to save under
#                         a new temp directory (printed to stdout), to a
#                         directory path to save as <dir>/hub-shard-K.test,
#                         or to a file path (for "postgres all", suffixed
#                         .shard-K)
#   HUB_SHARD_DEADLINE    optional Unix time in seconds: every step runs under
#                         timeout(1) until 60 seconds before it (see lib.sh)

set -euo pipefail

orig_pwd=$PWD
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"
# shellcheck source=hack/hubshard/lib.sh
. "$root/hack/hubshard/lib.sh"

usage() {
	sed -n '/^# Usage:/,/^$/{ s/^# \{0,1\}//; p; }' "${BASH_SOURCE[0]}" | sed '$d' >&2
	exit 2
}

die() {
	echo "ERROR: $*" >&2
	exit 1
}

[ $# -ge 2 ] || usage
cmd=$1
shard=$2
shift 2

case "$shard" in
all) [ "$cmd" = postgres ] || die "shard 'all' is only for postgres" ;;
'' | *[!0-9]*) die "shard must be a number (or 'all' for postgres): $shard" ;;
esac

timeout=${HUB_SHARD_TIMEOUT:-30m}
par=${HUB_SHARD_P:-1}
build_gogc=${GOGC:-25}
# run_gogc is empty when the test runs inherit the caller's GOGC.
run_gogc=${HUB_SHARD_RUN_GOGC:-}

goroot_bin="$(step go env GOROOT)/bin"

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

build_hubshard "$root" "$tmp/hubshard" "$build_gogc"

hubshard() {
	step env GOGC="$build_gogc" "$tmp/hubshard" "$@"
}

echo "== pkg/hub shard overlay"
hubshard -overlay "$tmp/overlay" >&2
overlay="$tmp/overlay/overlay.json"

# with_tags joins the extra tags and the shard tags with commas.
with_tags() {
	local k=$1 extra=$2
	if [ -n "$extra" ]; then
		echo "$extra,hubshard,hubshard_$k"
	else
		echo "hubshard,hubshard_$k"
	fi
}

nosqlite=
race=
verbose=
run_pattern=
has_run=
case "${HUB_SHARD_KEEP_BINARY:-}" in
'' | 0 | false) keep_binary= ;;
*) keep_binary=$HUB_SHARD_KEEP_BINARY ;;
esac
parse_flags() {
	while [ $# -gt 0 ]; do
		case "$1" in
		--nosqlite) nosqlite=no_sqlite ;;
		--race) race=-race ;;
		-v | --verbose) verbose=1 ;;
		--keep-binary) keep_binary=1 ;;
		--keep-binary=*)
			case "${1#*=}" in
			'' | 0 | false) keep_binary= ;;
			*) keep_binary=${1#*=} ;;
			esac
			;;
		-run | --run)
			[ $# -ge 2 ] || die "$1 requires a pattern"
			run_pattern=$2
			has_run=1
			shift
			;;
		-run=* | --run=*)
			run_pattern=${1#*=}
			has_run=1
			;;
		*) die "unknown flag: $1" ;;
		esac
		shift
	done
}

compile() {
	local k=$1 extra=$2 out=$3
	echo "== compile pkg/hub shard $k (tags: $(with_tags "$k" "$extra"))"
	mkdir -p "$out"
	step env GOGC="$build_gogc" go test -c -p "$par" ${race:+"$race"} -overlay "$overlay" \
		-tags "$(with_tags "$k" "$extra")" -o "$out/" ./pkg/hub
}

# keep_compiled_binary SHARD SRC moves SRC to the caller-requested destination
# when keep_binary is set, prints its path, and sets kept_bin to the absolute
# path of the binary to execute. When keep_binary is empty, kept_bin stays SRC
# (inside $tmp, deleted on exit).
keep_dir=
kept_bin=
keep_compiled_binary() {
	local k=$1 src=$2 dest target tmp_base
	if [ -z "$keep_binary" ]; then
		kept_bin=$src
		return
	fi
	if [ "$keep_binary" = 1 ] || [ "$keep_binary" = true ]; then
		if [ -z "$keep_dir" ]; then
			tmp_base=${TMPDIR:-/tmp}
			keep_dir=$(mktemp -d "${tmp_base%/}/hubshard-bin.XXXXXX")
		fi
		dest="$keep_dir/hub-shard-$k.test"
	else
		target=$keep_binary
		case "$target" in
		/*) ;;
		*) target="$orig_pwd/$target" ;;
		esac
		case "$target" in
		*/)
			mkdir -p "$target"
			dest="${target%/}/hub-shard-$k.test"
			;;
		*)
			if [ -d "$target" ]; then
				dest="${target%/}/hub-shard-$k.test"
			elif [ "$cmd" = postgres ] && [ "$shard" = all ]; then
				mkdir -p "$(dirname "$target")"
				dest="${target}.shard-$k"
			else
				mkdir -p "$(dirname "$target")"
				dest=$target
			fi
			;;
		esac
	fi
	mv "$src" "$dest"
	kept_bin=$dest
	echo "== kept pkg/hub shard $k test binary: $dest"
}

# run_binary runs a compiled shard test binary the way go test runs it:
# from the package directory, with $(go env GOROOT)/bin first on PATH (so
# a test that execs go gets the same toolchain) and -test.paniconexit0
# (go test always passes both). The tests run with the caller's GOGC (Go's
# default unless set), or HUB_SHARD_RUN_GOGC when that is set. Compiling
# once and running the binary avoids a second compile and link of the
# shard (go test would relink it). The
# exit status is the binary's: non-zero on a failed test, a panic or
# -test.timeout. Prints an ok/FAIL line like go test's. With
# skip_summary set, the binary runs under run_skip_summary (lib.sh), which
# adds a summary of the skipped tests before that line; pass/fail and the
# exit status are unchanged.
skip_summary=
run_binary() {
	local bin=$1 label=$2 start rc
	shift 2
	start=$(date +%s)
	rc=0
	(cd pkg/hub && ${skip_summary:+run_skip_summary} step env PATH="$goroot_bin:$PATH" ${run_gogc:+GOGC="$run_gogc"} "$bin" -test.paniconexit0 "$@") || rc=$?
	if [ "$rc" -eq 0 ]; then
		echo "ok  	$label	$(($(date +%s) - start))s"
	else
		echo "FAIL	$label	$(($(date +%s) - start))s (exit $rc)"
	fi
	return "$rc"
}

case "$cmd" in
build)
	parse_flags "$@"
	[ -z "$has_run" ] || die "-run is only valid for test"
	[ -z "$verbose" ] || die "-v is only valid for test"
	compile "$shard" "$nosqlite" "$tmp/bin"
	keep_compiled_binary "$shard" "$tmp/bin/hub.test"
	;;

test)
	parse_flags "$@"
	if [ -n "$run_pattern" ]; then
		hubshard -tags "$nosqlite" -match "$run_pattern" >"$tmp/matched"
		shard_matches=$(awk -v k="$shard" '$2 == k {print $1}' "$tmp/matched")
		if [ -z "$shard_matches" ]; then
			tag_label=${nosqlite:-default}
			if [ -s "$tmp/matched" ]; then
				other_shards=$(awk '{print $2}' "$tmp/matched" | sort -nu | paste -sd ',' -)
				total_matches=$(wc -l <"$tmp/matched" | tr -d ' ')
				echo "ERROR: -run '$run_pattern' matches no tests in pkg/hub shard $shard (tags: $tag_label); matching test(s) are in shard(s): $other_shards" >&2
				awk 'NR <= 10 {printf "  %s (shard %s)\n", $1, $2}' "$tmp/matched" >&2
				if [ "$total_matches" -gt 10 ]; then
					echo "  ... ($total_matches matching tests total)" >&2
				fi
				exit 1
			fi
			case "$run_pattern" in
			*[[:space:]]*)
				echo "WARNING: -run pattern '$run_pattern' contains whitespace; separate multiple test names with '|' (e.g. 'TestA|TestB'), not spaces." >&2
				;;
			esac
			die "-run '$run_pattern' matches no tests in any pkg/hub shard (tags: $tag_label)"
		fi
		other_matches=$(awk -v k="$shard" '$2 != k {print $2}' "$tmp/matched")
		if [ -n "$other_matches" ]; then
			other_count=$(printf '%s\n' "$other_matches" | wc -l | tr -d ' ')
			other_shards=$(printf '%s\n' "$other_matches" | sort -nu | paste -sd ',' -)
			echo "NOTE: -run '$run_pattern' also matches $other_count test(s) in other pkg/hub shard(s): $other_shards" >&2
		fi
	fi
	compile "$shard" "$nosqlite" "$tmp/bin"
	keep_compiled_binary "$shard" "$tmp/bin/hub.test"

	# The binary must hold exactly the tests the tool expects: a file
	# that go/build placed differently from the tool, or a test that
	# exists only in the binary, fails here instead of silently going
	# missing. -test.list runs TestMain's setup but no test.
	echo "== check the shard $shard test list"
	# Only test names count: TestMain's helpers may print to stdout.
	(cd pkg/hub && step env GOGC="$build_gogc" "$kept_bin" -test.list '.*') |
		{ grep -E '^(Test|Benchmark|Fuzz|Example)[^[:space:]]*$' || true; } | LC_ALL=C sort >"$tmp/got"
	hubshard -tags "$nosqlite" -list "$shard" | LC_ALL=C sort >"$tmp/want"
	if ! diff -u "$tmp/want" "$tmp/got" >"$tmp/list.diff"; then
		cat "$tmp/list.diff" >&2
		die "the shard $shard binary's test list differs from hubshard -list $shard (- expected, + compiled)"
	fi
	echo "shard $shard compiles $(wc -l <"$tmp/got") tests, as expected"

	skip=$(hubshard -tags "$nosqlite" -skip "$shard")
	run_args=(-test.count=1 -test.timeout="$timeout")
	if [ -n "$skip" ]; then
		run_args+=(-test.skip="$skip")
	fi
	if [ -n "$run_pattern" ]; then
		run_args+=(-test.run="$run_pattern")
	fi
	echo "== run pkg/hub shard $shard (the binary checked above)"
	if [ -n "$verbose" ]; then
		run_args+=(-test.v)
		run_binary "$kept_bin" "pkg/hub shard $shard (tags: $(with_tags "$shard" "$nosqlite"))" \
			"${run_args[@]}"
	else
		skip_summary=1 run_binary "$kept_bin" "pkg/hub shard $shard (tags: $(with_tags "$shard" "$nosqlite"))" \
			"${run_args[@]}"
	fi
	;;

vet)
	[ $# -eq 0 ] || usage
	for extra in no_sqlite integration,tzcontract; do
		echo "== go vet pkg/hub shard $shard (tags: $(with_tags "$shard" "$extra"))"
		step env GOGC="$build_gogc" go vet -p "$par" -overlay "$overlay" -tags "$(with_tags "$shard" "$extra")" ./pkg/hub
	done
	;;

postgres)
	filter_shard=
	while [ $# -gt 0 ]; do
		case "$1" in
		--filter-shard)
			filter_shard=1
			shift
			;;
		--)
			shift
			break
			;;
		-*)
			die "unknown flag: $1"
			;;
		*)
			break
			;;
		esac
	done
	[ $# -ge 2 ] || usage
	tags=$1
	shift
	if [ -n "${TAGS:-}" ] && [ "$TAGS" != "$tags" ]; then
		echo "WARNING: TAGS='$TAGS' in the environment is ignored by 'shard.sh postgres'; using positional tags argument '$tags' (pass tags as the 3rd argument: shard.sh postgres $shard '$TAGS' ...)." >&2
	fi
	for arg in "$@"; do
		case "$arg" in
		*[[:space:]]*)
			echo "WARNING: test name argument '$arg' contains whitespace; pass each test name as a separate argument (not a space-joined string; in zsh, use \${=var} or an array instead of unquoted \$var)." >&2
			;;
		esac
	done
	if [ -n "${SCION_TEST_POSTGRES_DSN:-}" ] || [ -n "${SCION_TEST_POSTGRES_URL:-}" ]; then
		pg_env_desc="Postgres env set"
	else
		pg_env_desc="no Postgres env"
		echo "NOTE: neither SCION_TEST_POSTGRES_DSN nor SCION_TEST_POSTGRES_URL is set; running targeted tests without a Postgres database (tests requiring Postgres will skip and fail)." >&2
	fi
	# Fails (set -e) if a name is in no test file compiled with $tags.
	hubshard -tags "$tags" -locate "$@" >"$tmp/located"
	if [ "$shard" != all ] && [ -z "$filter_shard" ]; then
		other_located=$(awk -v k="$shard" '$2 != k' "$tmp/located")
		if [ -n "$other_located" ]; then
			tag_label=${tags:-default}
			other_shards=$(printf '%s\n' "$other_located" | awk '{print $2}' | sort -nu | paste -sd ',' -)
			echo "ERROR: named test(s) not in pkg/hub shard $shard (tags: $tag_label); located in shard(s): $other_shards" >&2
			printf '%s\n' "$other_located" | awk '{printf "  %s (shard %s)\n", $1, $2}' >&2
			exit 1
		fi
	fi
	if [ "$shard" = all ]; then
		shards=$(awk '{print $2}' "$tmp/located" | sort -nu)
	else
		shards=$shard
	fi
	ran=0
	for k in $shards; do
		names=$(awk -v k="$k" '$2 == k {print $1}' "$tmp/located")
		[ -n "$names" ] || continue
		ran=1
		regex="^($(echo "$names" | paste -sd '|' -))\$"
		log="$tmp/postgres-$k.log"
		if [ -n "$tags" ]; then
			tag_desc="tags: $(with_tags "$k" "$tags")"
		else
			tag_desc="default/SQLite tags: $(with_tags "$k" "$tags")"
		fi
		run_label="pkg/hub shard $k ($tag_desc; $pg_env_desc)"
		echo "== targeted tests in $run_label: $(echo "$names" | tr '\n' ' ')"
		compile "$k" "$tags" "$tmp/bin-$k"
		keep_compiled_binary "$k" "$tmp/bin-$k/hub.test"
		# The selected tests are short; they run with the compile GOGC,
		# as they did when go test built and ran them in one command
		# (or with HUB_SHARD_RUN_GOGC when that is set).
		GOGC=$build_gogc run_binary "$kept_bin" "$run_label" \
			-test.count=1 -test.timeout=20m -test.v -test.run="$regex" 2>&1 | tee "$log"
		if grep -qE '^[[:space:]]*--- SKIP' "$log"; then
			die "one or more targeted pkg/hub tests were skipped -- see '--- SKIP' lines above."
		fi
		for t in $names; do
			grep -qE "^[[:space:]]*--- PASS: $t( |\$)" "$log" || die "$t did not pass."
		done
	done
	if [ "$ran" = 0 ]; then
		if [ -n "$filter_shard" ]; then
			echo "no listed test is in pkg/hub shard $shard"
		else
			die "no listed test is in pkg/hub shard $shard"
		fi
	fi
	;;

*)
	usage
	;;
esac
