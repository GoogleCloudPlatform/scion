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

# hubshard.sh runs hack/hubshard with the given arguments, like
# go run ./hack/hubshard, but builds the tool into a temporary directory
# (removed on exit) first and runs that binary from the current directory
# (the repository root, as for go run). The make targets and CI call it.
#
# Usage: hubshard.sh [hubshard flags...]   (see README.md)
#
# Environment:
#   GOGC                for the build and the tool (default 25: the tool
#                       only parses; see shard.sh)
#   HUB_SHARD_DEADLINE  optional; see lib.sh

set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/hubshard/lib.sh
. "$here/lib.sh"

# Fail fast before compiling ./hack/hubshard when -locate has no non-empty
# test name arguments (e.g. from an empty grep expansion).
check_locate_args() {
	local locate=0 other_mode=0
	local positional=()
	local arg
	while [ $# -gt 0 ]; do
		arg=$1
		case "$arg" in
		--)
			shift
			while [ $# -gt 0 ]; do
				positional+=("$1")
				shift
			done
			break
			;;
		-h | -help | --help)
			return 0
			;;
		-locate | --locate | \
			-locate=true | --locate=true | -locate=1 | --locate=1 | \
			-locate=t | --locate=t | -locate=T | --locate=T | \
			-locate=TRUE | --locate=TRUE | -locate=True | --locate=True)
			locate=1
			shift
			;;
		-locate=false | --locate=false | -locate=0 | --locate=0 | \
			-locate=f | --locate=f | -locate=F | --locate=F | \
			-locate=FALSE | --locate=FALSE | -locate=False | --locate=False)
			locate=0
			shift
			;;
		-locate=* | --locate=*)
			# Invalid boolean value: let hubshard's flag parser report it.
			return 0
			;;
		-parity | --parity | -parity=* | --parity=* | \
			-shards | --shards | -shards=* | --shards=* | \
			-untag | --untag | -untag=* | --untag=*)
			other_mode=1
			shift
			;;
		-v | --v | -v=* | --v=*)
			shift
			;;
		-overlay=* | --overlay=* | -list=* | --list=* | \
			-skip=* | --skip=* | -match=* | --match=* | -dumpgraph=* | --dumpgraph=*)
			other_mode=1
			shift
			;;
		-overlay | --overlay | -list | --list | \
			-skip | --skip | -match | --match | -dumpgraph | --dumpgraph)
			other_mode=1
			shift
			[ $# -gt 0 ] || return 0
			shift
			;;
		-dir=* | --dir=* | -root=* | --root=* | -n=* | --n=* | \
			-tags=* | --tags=* | -maxgroupdiv=* | --maxgroupdiv=*)
			shift
			;;
		-dir | --dir | -root | --root | -n | --n | \
			-tags | --tags | -maxgroupdiv | --maxgroupdiv)
			shift
			[ $# -gt 0 ] || return 0
			shift
			;;
		-)
			while [ $# -gt 0 ]; do
				positional+=("$1")
				shift
			done
			break
			;;
		-*)
			# Unknown flag: let hubshard's flag parser report it.
			return 0
			;;
		*)
			while [ $# -gt 0 ]; do
				positional+=("$1")
				shift
			done
			break
			;;
		esac
	done

	if [ "$locate" -ne 1 ] || [ "$other_mode" -ne 0 ]; then
		return 0
	fi

	if [ "${#positional[@]}" -eq 0 ]; then
		echo "hubshard: test name arguments go with -locate, and -locate needs at least one" >&2
		exit 1
	fi

	local non_empty=0 trimmed
	for arg in "${positional[@]}"; do
		trimmed=${arg#"${arg%%[![:space:]]*}"}
		if [ -n "$trimmed" ]; then
			non_empty=$((non_empty + 1))
		fi
	done

	if [ "$non_empty" -eq 0 ]; then
		echo "hubshard: test name arguments go with -locate, and -locate needs at least one" >&2
		exit 1
	fi
	if [ "$non_empty" -lt "${#positional[@]}" ]; then
		echo "hubshard: -locate: empty test name argument" >&2
		exit 1
	fi
}

check_locate_args "$@"

gogc=${GOGC:-25}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

build_hubshard "$here/../.." "$tmp/hubshard" "$gogc"
step env GOGC="$gogc" "$tmp/hubshard" "$@"
