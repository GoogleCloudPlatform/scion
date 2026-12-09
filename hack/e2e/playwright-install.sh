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

# Runs `npx playwright <args...>` with a per-attempt timeout and bounded
# retries with linear backoff, so a stalled browser or apt-get download
# fails fast and retries instead of consuming the whole job timeout.
#
# Usage:
#   playwright-install.sh [--max-attempts N] [--attempt-timeout SEC] [--backoff SEC] -- <playwright-args...>
set -euo pipefail

max_attempts=3
attempt_timeout=180
backoff=10
kill_after="${PLAYWRIGHT_KILL_AFTER:-15s}"

is_pos_int() {
  [[ "$1" =~ ^[1-9][0-9]*$ ]]
}

is_nonneg_int() {
  [[ "$1" =~ ^[0-9]+$ ]]
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --max-attempts)
      [ "$#" -ge 2 ] || { echo "::error::playwright-install: --max-attempts requires a value" >&2; exit 2; }
      max_attempts="$2"
      shift 2
      ;;
    --attempt-timeout)
      [ "$#" -ge 2 ] || { echo "::error::playwright-install: --attempt-timeout requires a value" >&2; exit 2; }
      attempt_timeout="$2"
      shift 2
      ;;
    --backoff)
      [ "$#" -ge 2 ] || { echo "::error::playwright-install: --backoff requires a value" >&2; exit 2; }
      backoff="$2"
      shift 2
      ;;
    --)
      shift
      break
      ;;
    *)
      echo "::error::playwright-install: unknown option '$1' (pass '--' before playwright arguments)" >&2
      exit 2
      ;;
  esac
done

if ! is_pos_int "$max_attempts"; then
  echo "::error::playwright-install: --max-attempts must be a positive integer (got '$max_attempts')" >&2
  exit 2
fi
if ! is_pos_int "$attempt_timeout"; then
  echo "::error::playwright-install: --attempt-timeout must be a positive integer (got '$attempt_timeout')" >&2
  exit 2
fi
if ! is_nonneg_int "$backoff"; then
  echo "::error::playwright-install: --backoff must be a non-negative integer (got '$backoff')" >&2
  exit 2
fi
if [ "$#" -eq 0 ]; then
  echo "::error::playwright-install: missing playwright arguments after '--'" >&2
  exit 2
fi

if [ -n "${PLAYWRIGHT_BIN:-}" ]; then
  cmd=("$PLAYWRIGHT_BIN" "$@")
else
  cmd=(npx playwright "$@")
fi

# Detect whether this invocation installs OS packages via apt/dpkg so we can
# repair an interrupted dpkg transaction before retrying.
uses_apt=0
for arg in "$@"; do
  if [ "$arg" = "install-deps" ] || [ "$arg" = "--with-deps" ]; then
    uses_apt=1
    break
  fi
done

rc=0
for ((attempt = 1; attempt <= max_attempts; attempt++)); do
  echo "playwright-install: attempt ${attempt}/${max_attempts} (timeout ${attempt_timeout}s): ${cmd[*]}"
  rc=0
  timeout --signal=TERM --kill-after="$kill_after" "${attempt_timeout}s" "${cmd[@]}" || rc=$?
  if [ "$rc" -eq 0 ]; then
    exit 0
  fi

  if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then
    echo "::warning::playwright-install: attempt ${attempt}/${max_attempts} timed out after ${attempt_timeout}s" >&2
  else
    echo "::warning::playwright-install: attempt ${attempt}/${max_attempts} failed with exit code ${rc}" >&2
  fi

  if [ "$attempt" -lt "$max_attempts" ]; then
    if [ "$uses_apt" -eq 1 ] && command -v dpkg >/dev/null 2>&1; then
      if [ -n "$(dpkg --audit 2>/dev/null || true)" ]; then
        echo "playwright-install: repairing interrupted dpkg state before retry"
        if command -v sudo >/dev/null 2>&1; then
          sudo dpkg --configure -a || true
        else
          dpkg --configure -a || true
        fi
      fi
    fi
    sleep_secs=$((backoff * attempt))
    if [ "$sleep_secs" -gt 0 ]; then
      echo "playwright-install: retrying in ${sleep_secs}s..."
      sleep "$sleep_secs"
    fi
  fi
done

echo "::error::playwright-install: failed after ${max_attempts} attempts (last exit code ${rc}): ${cmd[*]}" >&2
exit "$rc"
