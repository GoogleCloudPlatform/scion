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

# Warn-only check that the embedded web client assets stamp matches the Go
# build commit. Intended for the main embedded-web build path (`make build`).
# Never fails the build (always exits 0).
#
# Usage: hack/check-web-assets-commit.sh [stamp-file] [go-commit]

set -euo pipefail

STAMP_FILE="${1:-web/dist/client/.build-commit}"
if [ "$#" -ge 2 ]; then
    GO_COMMIT="$2"
else
    GO_COMMIT="$(git rev-parse HEAD 2>/dev/null || echo "unknown")"
fi
GO_COMMIT="$(printf '%s' "${GO_COMMIT}" | tr -d '\r\n' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"

if [ ! -f "${STAMP_FILE}" ]; then
    printf 'WARNING: web assets commit stamp not found at %s; embedded web assets may be missing or stale (run "make web" or "make all").\n' \
        "${STAMP_FILE}" >&2
    exit 0
fi

WEB_COMMIT="$(head -c 129 "${STAMP_FILE}" | tr -d '\r\n' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"

if [ -z "${WEB_COMMIT}" ] || [ "${WEB_COMMIT}" = "unknown" ] || ! printf '%s' "${WEB_COMMIT}" | grep -qE '^[0-9a-f]{7,64}(-dirty)?$'; then
    printf 'WARNING: web assets commit stamp at %s is empty or unknown; cannot verify embedded web assets match Go build commit (%s).\n' \
        "${STAMP_FILE}" "${GO_COMMIT:-unknown}" >&2
    exit 0
fi

if [ -z "${GO_COMMIT}" ] || [ "${GO_COMMIT}" = "unknown" ]; then
    printf 'WARNING: Go build commit is unknown; cannot verify embedded web assets commit (%s).\n' \
        "${WEB_COMMIT}" >&2
    exit 0
fi

WEB_COMMIT_BASE="${WEB_COMMIT%-dirty}"
if [ "${WEB_COMMIT_BASE}" != "${GO_COMMIT}" ]; then
    printf 'WARNING: embedded web assets commit (%s) does not match Go build commit (%s); run "make web" or "make all" to rebuild web assets.\n' \
        "${WEB_COMMIT}" "${GO_COMMIT}" >&2
fi

exit 0
