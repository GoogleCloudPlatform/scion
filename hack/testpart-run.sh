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

# testpart-run.sh runs part K of N of a single Go package's top-level tests
# using hack/testpart.sh, verifying both partition parity before running and
# that every selected top-level test prints a PASS or SKIP line.
#
# Usage:
#   hack/testpart-run.sh --part K --parts N [--tags TAGS] [--go-flag FLAG]... -- <pkg>

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

usage() {
	sed -n 's/^# \{0,1\}//; /^Usage:/,$p' "${BASH_SOURCE[0]}" | sed '/^set -euo/,$d' >&2
	exit 2
}

part=""
parts=""
tags=""
go_flags=()

while [ $# -gt 0 ]; do
	case "$1" in
	--part)
		[ $# -ge 2 ] || usage
		part=$2
		shift 2
		;;
	--parts)
		[ $# -ge 2 ] || usage
		parts=$2
		shift 2
		;;
	--tags)
		[ $# -ge 2 ] || usage
		tags=$2
		shift 2
		;;
	--go-flag)
		[ $# -ge 2 ] || usage
		go_flags+=("$2")
		shift 2
		;;
	--)
		shift
		break
		;;
	-h | --help)
		usage
		;;
	*)
		usage
		;;
	esac
done

[ -n "$part" ] && [ -n "$parts" ] && [ $# -eq 1 ] || usage
pkg=$1

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

tag_args=()
if [ -n "$tags" ]; then
	tag_args=(-tags "$tags")
fi

if ! go test "${tag_args[@]}" "${go_flags[@]}" -list '.*' "$pkg" >"$tmp/list" 2>&1; then
	cat "$tmp/list"
	echo "ERROR: testpart-run: could not list tests for $pkg" >&2
	exit 1
fi

"$SCRIPT_DIR/testpart.sh" parity "$parts" <"$tmp/list"
"$SCRIPT_DIR/testpart.sh" list "$part" "$parts" <"$tmp/list" >"$tmp/part"
regex=$("$SCRIPT_DIR/testpart.sh" regex "$part" "$parts" <"$tmp/list")

count=$(wc -l <"$tmp/part" | tr -d ' ')
echo "Running part $part of $parts of $pkg ($count top-level tests)..."

status=0
go test "${tag_args[@]}" "${go_flags[@]}" -v -run "$regex" "$pkg" 2>&1 | tee "$tmp/run.log" || status=${PIPESTATUS[0]}
if [ "$status" -ne 0 ]; then
	exit "$status"
fi

sed -nE 's/^--- (PASS|SKIP): ([^ ]+).*/\2/p' "$tmp/run.log" | LC_ALL=C sort -u >"$tmp/ran"
missing=$(LC_ALL=C comm -23 "$tmp/part" "$tmp/ran")
if [ -n "$missing" ]; then
	echo "ERROR: testpart-run: these tests of $pkg (part $part of $parts) printed no top-level PASS or SKIP line:" >&2
	echo "$missing" >&2
	exit 1
fi
