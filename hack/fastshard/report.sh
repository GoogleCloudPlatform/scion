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

# report.sh summarizes a fast-test shard run into $GITHUB_STEP_SUMMARY (wall
# time, watchdog margin, and top-5 slowest packages or tests) and emits a
# GitHub Actions ::warning when wall time exceeds deadline/3 (ptone/scion#10301).
#
# Usage:
#   hack/fastshard/report.sh --shard ID --wall SECS --deadline SECS --log FILE [--split] [--summary FILE]
#   hack/fastshard/report.sh --selftest

set -euo pipefail

usage() {
	sed -n 's/^# \{0,1\}//; /^Usage:/,$p' "${BASH_SOURCE[0]}" | sed '/^set -euo/,$d' >&2
	exit 2
}

is_nonneg_int() {
	case "$1" in
	'' | *[!0-9]*) return 1 ;;
	esac
}

is_pos_int() {
	case "$1" in
	'' | *[!0-9]* | 0*) return 1 ;;
	esac
}

run_selftest() {
	local self="${BASH_SOURCE[0]}"
	local tmp fails=0 out
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' RETURN

	fail() {
		echo "FAIL: $*" >&2
		fails=$((fails + 1))
	}

	# 1. Package-level shard under budget: no warning, top-5 sorted descending.
	cat >"$tmp/pkg.log" <<'EOF'
?   	github.com/GoogleCloudPlatform/scion/pkg/foo/notests	[no test files]
ok  	github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate	0.76s
ok  	github.com/GoogleCloudPlatform/scion/pkg/runtime	230.50s
ok  	github.com/GoogleCloudPlatform/scion/pkg/runtimebroker	188.67s
ok  	github.com/GoogleCloudPlatform/scion/pkg/runtime/cloudrun	1.44s
ok  	github.com/GoogleCloudPlatform/scion/pkg/runtimebroker/harvest	0.68s
ok  	github.com/GoogleCloudPlatform/scion/pkg/runtime/tiny	0.01s
EOF
	: >"$tmp/summary1.md"
	out=$("$self" --shard runtime --wall 240 --deadline 900 --log "$tmp/pkg.log" --summary "$tmp/summary1.md" 2>&1)
	if grep -qF "::warning" <<<"$out"; then
		fail "under-budget shard emitted warning: $out"
	fi
	# shellcheck disable=SC2016 # literal Markdown backticks
	if ! grep -qF 'Margin:** `3.75x`' "$tmp/summary1.md"; then
		fail "summary1 missing expected margin 3.75x: $(cat "$tmp/summary1.md")"
	fi
	# shellcheck disable=SC2016 # literal Markdown backticks
	if ! grep -qF '| `pkg/runtime` | 230.50s |' "$tmp/summary1.md"; then
		fail "summary1 missing top package pkg/runtime"
	fi
	if grep -qF 'pkg/runtime/tiny' "$tmp/summary1.md"; then
		fail "summary1 included 6th package (should cap at top 5)"
	fi

	# 2. Split shard over budget (> deadline/3): emits ::warning, parses top-level tests only.
	cat >"$tmp/split.log" <<'EOF'
=== RUN   TestAlpha
    --- PASS: TestAlpha/subtest (99.00s)
--- PASS: TestAlpha (12.50s)
=== RUN   TestBeta
--- PASS: TestBeta (45.25s)
=== RUN   TestGamma
--- SKIP: TestGamma (0.01s)
ok  	github.com/GoogleCloudPlatform/scion/pkg/agent	310.00s
EOF
	: >"$tmp/summary2.md"
	out=$("$self" --shard agent-1 --wall 305 --deadline 900 --log "$tmp/split.log" --split --summary "$tmp/summary2.md" 2>&1)
	if ! grep -qF "::warning title=fast-test shard over budget::agent-1 took 305s (margin 2.95x < 3x of the 900s watchdog); rebalance per hack/fastshard/README.md" <<<"$out"; then
		fail "over-budget shard missing expected warning: $out"
	fi
	# shellcheck disable=SC2016 # literal Markdown backticks
	if ! grep -qF '| `TestBeta` | 45.25s |' "$tmp/summary2.md"; then
		fail "summary2 missing top test TestBeta: $(cat "$tmp/summary2.md")"
	fi
	if grep -qF 'TestAlpha/subtest' "$tmp/summary2.md"; then
		fail "summary2 included indented subtest"
	fi

	# 3. Large logs (> pipe buffer) must not fail with SIGPIPE under pipefail (ptone/scion#10950).
	awk 'BEGIN { for (i = 1; i <= 5000; i++) printf "ok  \tgithub.com/GoogleCloudPlatform/scion/pkg/large/p%04d\t%.2fs\n", i, i / 100 }' >"$tmp/large-pkg.log"
	: >"$tmp/summary3.md"
	if ! out=$("$self" --shard large-pkg --wall 100 --deadline 900 --log "$tmp/large-pkg.log" --summary "$tmp/summary3.md" 2>&1); then
		fail "large package-level shard failed (possible SIGPIPE): $out"
	else
		# shellcheck disable=SC2016 # literal Markdown backticks
		if ! grep -qF '| `pkg/large/p5000` | 50.00s |' "$tmp/summary3.md"; then
			fail "summary3 missing top package pkg/large/p5000: $(cat "$tmp/summary3.md")"
		fi
		if grep -qF 'pkg/large/p4995' "$tmp/summary3.md"; then
			fail "summary3 included 6th package (should cap at top 5)"
		fi
	fi

	awk 'BEGIN { for (i = 1; i <= 5000; i++) printf "--- PASS: TestLarge%04d (%.2fs)\n", i, i / 100 }' >"$tmp/large-split.log"
	: >"$tmp/summary4.md"
	if ! out=$("$self" --shard large-split --wall 100 --deadline 900 --log "$tmp/large-split.log" --split --summary "$tmp/summary4.md" 2>&1); then
		fail "large split shard failed (possible SIGPIPE): $out"
	else
		# shellcheck disable=SC2016 # literal Markdown backticks
		if ! grep -qF '| `TestLarge5000` | 50.00s |' "$tmp/summary4.md"; then
			fail "summary4 missing top test TestLarge5000: $(cat "$tmp/summary4.md")"
		fi
		if grep -qF 'TestLarge4995' "$tmp/summary4.md"; then
			fail "summary4 included 6th test (should cap at top 5)"
		fi
	fi

	if [ "$fails" -ne 0 ]; then
		echo "fastshard report selftest: $fails failure(s)" >&2
		return 1
	fi
	echo "fastshard report selftest: ok"
}

shard=""
wall=""
deadline=900
log_file=""
split=0
summary_file="${GITHUB_STEP_SUMMARY:-}"

while [ $# -gt 0 ]; do
	case "$1" in
	--selftest)
		run_selftest
		exit $?
		;;
	--shard)
		[ $# -ge 2 ] || usage
		shard=$2
		shift 2
		;;
	--wall)
		[ $# -ge 2 ] || usage
		wall=$2
		shift 2
		;;
	--deadline)
		[ $# -ge 2 ] || usage
		deadline=$2
		shift 2
		;;
	--log)
		[ $# -ge 2 ] || usage
		log_file=$2
		shift 2
		;;
	--split)
		split=1
		shift
		;;
	--summary)
		[ $# -ge 2 ] || usage
		summary_file=$2
		shift 2
		;;
	-h | --help)
		usage
		;;
	*)
		usage
		;;
	esac
done

[ -n "$shard" ] && [ -n "$wall" ] || usage
is_nonneg_int "$wall" || { echo "ERROR: --wall must be a non-negative integer: $wall" >&2; exit 2; }
is_pos_int "$deadline" || { echo "ERROR: --deadline must be a positive integer: $deadline" >&2; exit 2; }

budget=$((deadline / 3))
if [ "$wall" -gt 0 ]; then
	margin=$(awk -v d="$deadline" -v w="$wall" 'BEGIN { printf "%.2f", d / w }')
else
	margin=">999"
fi

top_rows=""
if [ -n "$log_file" ] && [ -f "$log_file" ]; then
	if [ "$split" -eq 1 ]; then
		top_rows=$(
			awk '
			/^--- (PASS|FAIL|SKIP): [^ ]+ \([0-9]+(\.[0-9]+)?s\)/ {
				name = $3
				dur = $4
				gsub(/[()s]/, "", dur)
				printf "%.2f\t%s\n", dur + 0, name
			}
			' "$log_file" | LC_ALL=C sort -t$'\t' -k1,1nr | awk 'NR<=5'
		)
	else
		top_rows=$(
			awk '
			/^(ok|FAIL)[[:space:]]+[^[:space:]]+[[:space:]]+[0-9]+(\.[0-9]+)?s/ {
				pkg = $2
				sub(/^github\.com\/GoogleCloudPlatform\/scion\//, "", pkg)
				dur = $3
				sub(/s$/, "", dur)
				printf "%.2f\t%s\n", dur + 0, pkg
			}
			' "$log_file" | LC_ALL=C sort -t$'\t' -k1,1nr | awk 'NR<=5'
		)
	fi
fi

col_label="Top 5 packages"
if [ "$split" -eq 1 ]; then
	col_label="Top 5 tests"
fi

report=$(
	cat <<EOF
### Fast test shard: \`${shard}\`

- **Wall time:** \`${wall}s\`
- **Watchdog deadline:** \`${deadline}s\`
- **Margin:** \`${margin}x\` (target: >= 3.00x, i.e. <= ${budget}s)

| ${col_label} | Elapsed |
|---|---:|
EOF
	if [ -n "$top_rows" ]; then
		while IFS=$'\t' read -r dur name; do
			# shellcheck disable=SC2016 # literal Markdown backticks
			printf '| `%s` | %ss |\n' "$name" "$dur"
		done <<<"$top_rows"
	else
		echo "| _(no timing lines captured)_ | — |"
	fi
	echo ""
)

if [ -n "$summary_file" ]; then
	printf '%s\n' "$report" >>"$summary_file"
else
	printf '%s\n' "$report"
fi

echo "fastshard report: shard=${shard} wall=${wall}s deadline=${deadline}s margin=${margin}x"

if [ $((wall * 3)) -gt "$deadline" ]; then
	echo "::warning title=fast-test shard over budget::${shard} took ${wall}s (margin ${margin}x < 3x of the ${deadline}s watchdog); rebalance per hack/fastshard/README.md"
fi
