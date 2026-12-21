#!/bin/bash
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

# Unit tests for hack/check-web-assets-commit.sh.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHECK="${SCRIPT_DIR}/check-web-assets-commit.sh"

TMPDIR_TEST="$(mktemp -d)"
trap 'rm -rf "${TMPDIR_TEST}"' EXIT

SHA_A="1111111111111111111111111111111111111111"
SHA_B="2222222222222222222222222222222222222222"

fail() {
    printf 'FAIL: %s\n' "$1" >&2
    exit 1
}

run_case() {
    local name="$1"
    local stamp_file="$2"
    local go_commit="$3"
    local expect_pattern="$4"

    local out err rc
    err="$(mktemp "${TMPDIR_TEST}/err.XXXXXX")"
    rc=0
    out="$("${CHECK}" "${stamp_file}" "${go_commit}" 2>"${err}")" || rc=$?
    local err_text
    err_text="$(cat "${err}")"

    if [ "${rc}" -ne 0 ]; then
        fail "${name}: expected exit 0 (warn-only), got ${rc} (stderr: ${err_text})"
    fi
    if [ -n "${out}" ]; then
        fail "${name}: expected empty stdout, got: ${out}"
    fi
    if [ -z "${expect_pattern}" ]; then
        if [ -n "${err_text}" ]; then
            fail "${name}: expected no warning on stderr, got: ${err_text}"
        fi
    else
        if ! printf '%s' "${err_text}" | grep -qE "${expect_pattern}"; then
            fail "${name}: expected stderr matching /${expect_pattern}/, got: ${err_text}"
        fi
    fi
    printf 'PASS: %s\n' "${name}"
}

STAMP="${TMPDIR_TEST}/.build-commit"

# 1. Exact match -> no warning
printf '%s\n' "${SHA_A}" > "${STAMP}"
run_case "exact match" "${STAMP}" "${SHA_A}" ""

# 2. Matching base commit with -dirty suffix -> no mismatch warning
printf '%s-dirty\n' "${SHA_A}" > "${STAMP}"
run_case "matching commit with -dirty" "${STAMP}" "${SHA_A}" ""

# 3. Mismatched commit -> warns with both commits, still exits 0
printf '%s\n' "${SHA_B}" > "${STAMP}"
run_case "mismatched commit" "${STAMP}" "${SHA_A}" "WARNING:.*${SHA_B}.*${SHA_A}"

# 4. Mismatched dirty commit -> warns, still exits 0
printf '%s-dirty\n' "${SHA_B}" > "${STAMP}"
run_case "mismatched dirty commit" "${STAMP}" "${SHA_A}" "WARNING:.*${SHA_B}-dirty.*${SHA_A}"

# 5. Missing stamp file -> warns, still exits 0
rm -f "${STAMP}"
run_case "missing stamp file" "${STAMP}" "${SHA_A}" "WARNING:.*not found"

# 6. Empty stamp file -> warns, still exits 0
: > "${STAMP}"
run_case "empty stamp file" "${STAMP}" "${SHA_A}" "WARNING:.*empty or unknown"

# 7. Unknown stamp file -> warns, still exits 0
printf 'unknown\n' > "${STAMP}"
run_case "unknown stamp file" "${STAMP}" "${SHA_A}" "WARNING:.*empty or unknown"

# 8. Unknown Go commit -> warns, still exits 0
printf '%s\n' "${SHA_A}" > "${STAMP}"
run_case "unknown go commit" "${STAMP}" "unknown" "WARNING:.*Go build commit is unknown"

printf 'All check-web-assets-commit tests passed.\n'
