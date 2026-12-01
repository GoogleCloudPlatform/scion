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

# fastshard.sh assigns Go packages from stdin to disjoint CI shards according
# to hack/fastshard/shards.txt (ptone/scion#10301).
#
# Usage:
#   fastshard.sh [--manifest FILE] [--module PATH] shards
#   fastshard.sh [--manifest FILE] [--module PATH] packages SHARD_ID < pkgs.txt
#   fastshard.sh [--manifest FILE] [--module PATH] parts SHARD_ID
#   fastshard.sh [--manifest FILE] [--module PATH] workload SHARD_ID
#   fastshard.sh [--manifest FILE] [--module PATH] parity < pkgs.txt
#   fastshard.sh --selftest
#
# Subcommands:
#   shards            Print shard IDs in matrix order (one per line).
#   packages SHARD_ID Read package import paths on stdin and print those
#                     assigned to SHARD_ID (one per line).
#   parts SHARD_ID    Print "K N" (1-based part index and total parts;
#                     "1 1" for unsplit shards).
#   workload SHARD_ID Print the Go cache workload name ("fasttest-<group>").
#   parity            Read package import paths on stdin and verify the
#                     manifest covers every package in exactly one shard,
#                     has a valid final '*' rule, has no stale rules or
#                     patterns, only splits single-package shards, has no
#                     duplicate IDs, and satisfies setup-go-cache's workload
#                     prefix rule.
#   --selftest        Run fixture tests in hack/fastshard/testdata.

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/../.." && pwd)
MANIFEST="$SCRIPT_DIR/shards.txt"
MODULE=""

usage() {
	sed -n 's/^# \{0,1\}//; /^Usage:/,$p' "${BASH_SOURCE[0]}" | sed '/^set -euo/,$d' >&2
	exit 2
}

die() {
	echo "ERROR: fastshard: $*" >&2
	exit 1
}

resolve_module() {
	if [ -n "$MODULE" ]; then
		printf '%s\n' "$MODULE"
		return
	fi
	if [ -f "$REPO_ROOT/go.mod" ]; then
		awk '$1 == "module" { print $2; exit }' "$REPO_ROOT/go.mod"
	fi
}

# validate_and_parse runs the core awk parser/evaluator.
# Mode is one of: shards, parts, workload, packages, parity.
run_awk() {
	local mode=$1
	local arg=${2:-}
	local mod
	mod=$(resolve_module)
	[ -f "$MANIFEST" ] || die "manifest not found: $MANIFEST"

	awk -v mode="$mode" -v target="$arg" -v mod="$mod" -v mfile="$MANIFEST" '
	function fail(msg) {
		print "ERROR: fastshard: " msg > "/dev/stderr"
		bad = 1
	}
	function relpath(pkg) {
		if (mod != "") {
			if (pkg == mod) return "."
			if (index(pkg, mod "/") == 1) return substr(pkg, length(mod) + 2)
		}
		return pkg
	}
	function pat_match(rel, pat,   prefix) {
		if (pat == "*") return 1
		if (length(pat) >= 4 && substr(pat, length(pat) - 3) == "/...") {
			prefix = substr(pat, 1, length(pat) - 4)
			return (rel == prefix || index(rel, prefix "/") == 1)
		}
		return (rel == pat)
	}
	BEGIN {
		bad = 0
		nrules = 0
		nids = 0
		while ((rc = (getline line < mfile)) > 0) {
			lineno++
			sub(/#.*/, "", line)
			gsub(/^[ \t\r]+|[ \t\r]+$/, "", line)
			if (line == "") continue
			nf = split(line, f, /[ \t]+/)
			if (nf < 3) {
				fail(mfile ":" lineno ": expected <shard> <parts> <pattern...>")
				continue
			}
			grp = f[1]
			pts = f[2]
			if (grp !~ /^[a-z0-9][a-z0-9-]*$/) {
				fail(mfile ":" lineno ": invalid shard name \"" grp "\" (must match ^[a-z0-9][a-z0-9-]*$)")
				continue
			}
			if (pts !~ /^[1-9][0-9]*$/) {
				fail(mfile ":" lineno ": parts must be a positive integer for \"" grp "\", got \"" pts "\"")
				continue
			}
			if (grp in seen_group) {
				fail(mfile ":" lineno ": duplicate shard group \"" grp "\"")
				continue
			}
			seen_group[grp] = 1
			nrules++
			r_group[nrules] = grp
			r_parts[nrules] = pts + 0
			r_npats[nrules] = nf - 2
			r_has_star[nrules] = 0
			for (i = 3; i <= nf; i++) {
				p = f[i]
				r_pat[nrules, i - 2] = p
				r_pat_hits[nrules, i - 2] = 0
				if (p == "*") r_has_star[nrules] = 1
			}
			if (r_has_star[nrules] && r_npats[nrules] > 1) {
				fail(mfile ":" lineno ": catch-all \"*\" cannot be combined with other patterns")
			}
			if (r_has_star[nrules] && r_parts[nrules] > 1) {
				fail(mfile ":" lineno ": catch-all \"*\" rule cannot have parts > 1")
			}
			# Expand emitted shard IDs.
			if (r_parts[nrules] == 1) {
				id = grp
				if (id in seen_id) {
					fail(mfile ":" lineno ": duplicate shard id \"" id "\"")
				}
				seen_id[id] = nrules
				id_part[id] = 1
				id_parts[id] = 1
				id_group[id] = grp
				ids[++nids] = id
			} else {
				for (k = 1; k <= r_parts[nrules]; k++) {
					id = grp "-" k
					if (id in seen_id) {
						fail(mfile ":" lineno ": duplicate shard id \"" id "\"")
					}
					seen_id[id] = nrules
					id_part[id] = k
					id_parts[id] = r_parts[nrules]
					id_group[id] = grp
					ids[++nids] = id
				}
			}
		}
		close(mfile)
		if (nrules == 0) {
			fail(mfile ": manifest has no rules")
		} else {
			for (r = 1; r < nrules; r++) {
				if (r_has_star[r]) {
					fail(mfile ": catch-all \"*\" rule \"" r_group[r] "\" must be the last rule")
				}
			}
			if (!r_has_star[nrules]) {
				fail(mfile ": last rule \"" r_group[nrules] "\" must be the catch-all \"*\"")
			}
		}
		# Check setup-go-cache workload prefix rule: no workload fasttest-<a>
		# may be a prefix of fasttest-<b> followed by "-".
		for (i = 1; i <= nrules; i++) {
			wa = "fasttest-" r_group[i]
			if (wa == "fasttest") {
				fail(mfile ": workload name cannot be plain \"fasttest\"")
			}
			for (j = 1; j <= nrules; j++) {
				if (i == j) continue
				wb = "fasttest-" r_group[j]
				if (index(wb, wa "-") == 1) {
					fail(mfile ": cache workload \"" wb "\" starts with \"" wa "-\" (violates setup-go-cache prefix rule)")
				}
			}
		}

		if (bad) exit 1

		if (mode == "shards") {
			for (i = 1; i <= nids; i++) print ids[i]
			exit 0
		}
		if (mode == "parts") {
			if (!(target in seen_id)) {
				fail("unknown shard id \"" target "\"")
				exit 1
			}
			print id_part[target], id_parts[target]
			exit 0
		}
		if (mode == "workload") {
			if (!(target in seen_id)) {
				fail("unknown shard id \"" target "\"")
				exit 1
			}
			print "fasttest-" id_group[target]
			exit 0
		}
		if (mode == "packages") {
			if (!(target in seen_id)) {
				fail("unknown shard id \"" target "\"")
				exit 1
			}
			target_rule = seen_id[target]
		}
		npkgs = 0
	}
	{
		gsub(/^[ \t\r]+|[ \t\r]+$/, "")
		if ($0 == "") next
		pkg = $0
		if (pkg in seen_pkg) {
			if (mode == "parity") fail("duplicate package in input: " pkg)
			next
		}
		seen_pkg[pkg] = 1
		npkgs++
		rel = relpath(pkg)
		matched_rule = 0
		for (r = 1; r <= nrules; r++) {
			for (pi = 1; pi <= r_npats[r]; pi++) {
				if (pat_match(rel, r_pat[r, pi])) {
					if (matched_rule == 0) {
						matched_rule = r
						r_pkg_count[r]++
						r_pat_hits[r, pi]++
						if (mode == "packages" && r == target_rule) {
							print pkg
						}
					}
					break
				}
			}
			if (matched_rule > 0) break
		}
		if (matched_rule == 0) {
			unmatched++
			if (mode == "parity") fail("package matched no shard: " pkg)
		}
	}
	END {
		if (mode == "shards" || mode == "parts" || mode == "workload") exit bad
		if (bad) exit 1
		if (npkgs == 0) {
			fail("no packages on stdin")
			exit 1
		}
		if (mode == "packages") {
			if (r_pkg_count[target_rule] + 0 == 0) {
				fail("shard \"" target "\" matched 0 packages")
				exit 1
			}
			if (r_parts[target_rule] > 1 && r_pkg_count[target_rule] != 1) {
				fail("split shard \"" target "\" (parts=" r_parts[target_rule] ") must match exactly 1 package, matched " r_pkg_count[target_rule])
				exit 1
			}
			exit 0
		}
		# parity mode
		total_assigned = 0
		summary = ""
		for (r = 1; r <= nrules; r++) {
			cnt = r_pkg_count[r] + 0
			total_assigned += cnt
			if (!r_has_star[r]) {
				if (cnt == 0) {
					fail("stale rule \"" r_group[r] "\" matched 0 packages")
				} else {
					for (pi = 1; pi <= r_npats[r]; pi++) {
						if (r_pat_hits[r, pi] + 0 == 0) {
							fail("stale pattern \"" r_pat[r, pi] "\" in rule \"" r_group[r] "\" matched 0 packages")
						}
					}
				}
			}
			if (r_parts[r] > 1 && cnt != 1) {
				fail("rule \"" r_group[r] "\" has parts=" r_parts[r] " but matched " cnt " package(s) (must match exactly 1)")
			}
			entry = r_group[r] (r_parts[r] > 1 ? "(x" r_parts[r] ")" : "") "=" cnt
			summary = (summary == "" ? entry : summary ", " entry)
		}
		if (total_assigned != npkgs) {
			fail("assigned package count (" total_assigned ") != input count (" npkgs ")")
		}
		if (bad) exit 1
		printf "fastshard parity: %d shard(s) (%d group(s)) cover all %d package(s) (%s)\n", nids, nrules, npkgs, summary
	}
	'
}

run_selftest() {
	local self="${BASH_SOURCE[0]}"
	local td="$SCRIPT_DIR/testdata"
	local fails=0 out

	fail() {
		echo "FAIL: $*" >&2
		fails=$((fails + 1))
	}

	[ -d "$td" ] || die "selftest testdata dir not found: $td"

	# 1. Valid manifest: shards, parts, workload, packages, parity.
	out=$("$self" --manifest "$td/valid.txt" --module example.com/mod shards | paste -sd ' ' -)
	[ "$out" = "agent-1 agent-2 runtime hub rest" ] || fail "shards: got '$out'"

	out=$("$self" --manifest "$td/valid.txt" --module example.com/mod parts agent-1)
	[ "$out" = "1 2" ] || fail "parts agent-1: got '$out'"

	out=$("$self" --manifest "$td/valid.txt" --module example.com/mod parts agent-2)
	[ "$out" = "2 2" ] || fail "parts agent-2: got '$out'"

	out=$("$self" --manifest "$td/valid.txt" --module example.com/mod parts runtime)
	[ "$out" = "1 1" ] || fail "parts runtime: got '$out'"

	out=$("$self" --manifest "$td/valid.txt" --module example.com/mod workload agent-2)
	[ "$out" = "fasttest-agent" ] || fail "workload agent-2: got '$out'"

	out=$("$self" --manifest "$td/valid.txt" --module example.com/mod packages agent-1 < "$td/pkgs.txt")
	[ "$out" = "example.com/mod/pkg/agent" ] || fail "packages agent-1: got '$out'"

	# Exact match pkg/agent must NOT capture pkg/agent/state (goes to rest).
	out=$("$self" --manifest "$td/valid.txt" --module example.com/mod packages rest < "$td/pkgs.txt" | paste -sd ' ' -)
	[ "$out" = "example.com/mod/pkg/agent/state example.com/mod/pkg/util" ] || fail "packages rest: got '$out'"

	out=$("$self" --manifest "$td/valid.txt" --module example.com/mod packages runtime < "$td/pkgs.txt" | paste -sd ' ' -)
	[ "$out" = "example.com/mod/pkg/runtime example.com/mod/pkg/runtime/docker example.com/mod/pkg/runtimebroker" ] || fail "packages runtime: got '$out'"

	if ! "$self" --manifest "$td/valid.txt" --module example.com/mod parity < "$td/pkgs.txt" >/dev/null; then
		fail "valid parity failed"
	fi

	# 2. Removing the '*' rule must fail parity.
	if "$self" --manifest "$td/no-star.txt" --module example.com/mod parity < "$td/pkgs.txt" >/dev/null 2>&1; then
		fail "no-star manifest unexpectedly passed"
	fi

	# 3. '*' rule not last must fail parity.
	if "$self" --manifest "$td/star-not-last.txt" --module example.com/mod parity < "$td/pkgs.txt" >/dev/null 2>&1; then
		fail "star-not-last manifest unexpectedly passed"
	fi

	# 4. Duplicate shard id (including group-1 colliding with split group) must fail.
	if "$self" --manifest "$td/dup-id.txt" --module example.com/mod parity < "$td/pkgs.txt" >/dev/null 2>&1; then
		fail "dup-id manifest unexpectedly passed"
	fi
	if "$self" --manifest "$td/dup-split-id.txt" --module example.com/mod parity < "$td/pkgs.txt" >/dev/null 2>&1; then
		fail "dup-split-id manifest unexpectedly passed"
	fi

	# 5. Stale rule / stale pattern that matches nothing must fail.
	if "$self" --manifest "$td/stale-rule.txt" --module example.com/mod parity < "$td/pkgs.txt" >/dev/null 2>&1; then
		fail "stale-rule manifest unexpectedly passed"
	fi
	if "$self" --manifest "$td/stale-pattern.txt" --module example.com/mod parity < "$td/pkgs.txt" >/dev/null 2>&1; then
		fail "stale-pattern manifest unexpectedly passed"
	fi

	# 6. parts > 1 on a shard matching > 1 package must fail.
	if "$self" --manifest "$td/multi-pkg-split.txt" --module example.com/mod parity < "$td/pkgs.txt" >/dev/null 2>&1; then
		fail "multi-pkg-split manifest unexpectedly passed"
	fi

	# 7. Cache workload prefix collision (tool vs tool-cmd) must fail.
	if "$self" --manifest "$td/workload-prefix.txt" --module example.com/mod parity < "$td/pkgs.txt" >/dev/null 2>&1; then
		fail "workload-prefix manifest unexpectedly passed"
	fi

	# 8. Empty stdin must fail parity.
	if "$self" --manifest "$td/valid.txt" --module example.com/mod parity </dev/null >/dev/null 2>&1; then
		fail "empty stdin unexpectedly passed parity"
	fi

	# 9. Unknown shard ID must fail parts/packages/workload.
	if "$self" --manifest "$td/valid.txt" --module example.com/mod parts bogus >/dev/null 2>&1; then
		fail "unknown shard unexpectedly passed parts"
	fi

	if [ "$fails" -ne 0 ]; then
		echo "fastshard selftest: $fails failure(s)" >&2
		return 1
	fi
	echo "fastshard selftest: ok"
}

while [ $# -gt 0 ]; do
	case "$1" in
	--selftest)
		run_selftest
		exit $?
		;;
	--manifest)
		[ $# -ge 2 ] || usage
		MANIFEST=$2
		shift 2
		;;
	--module)
		[ $# -ge 2 ] || usage
		MODULE=$2
		shift 2
		;;
	-h | --help)
		usage
		;;
	*)
		break
		;;
	esac
done

[ $# -ge 1 ] || usage
cmd=$1
shift

case "$cmd" in
shards)
	[ $# -eq 0 ] || usage
	run_awk shards "" </dev/null
	;;
parts | workload)
	[ $# -eq 1 ] || usage
	run_awk "$cmd" "$1" </dev/null
	;;
packages)
	[ $# -eq 1 ] || usage
	run_awk packages "$1"
	;;
parity)
	[ $# -eq 0 ] || usage
	run_awk parity ""
	;;
*)
	usage
	;;
esac
