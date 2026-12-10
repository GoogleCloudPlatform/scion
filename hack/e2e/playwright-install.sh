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
# Worst-case wall-time budget for N attempts with --attempt-timeout T,
# --backoff B, kill_after K (15s), and per-retry apt cleanup C (<=35s:
# up to 10s leftover-process reap + 25s dpkg repair [20s + 5s --kill-after];
# 0s for browser install):
#   N*(T + K) + B*N*(N-1)/2 + (N-1)*C
# Example budgets (N=3, K=15s, B=10s):
#   Chromium install      (T=140s, C=0s):  3*155 + 30      = 495s (8m15s < 10m step)
#   Chromium install-deps (T=140s, C=35s): 3*155 + 30 + 70 = 565s (9m25s < 10m step)
#   All-browsers install  (T=200s, C=0s):  3*215 + 30      = 675s (11m15s < 12m step)
#   All-browsers deps     (T=240s, C=35s): 3*255 + 30 + 70 = 865s (14m25s < 15m step)
#
# Usage:
#   playwright-install.sh [--max-attempts N] [--attempt-timeout SEC] [--backoff SEC] -- <playwright-args...>
set -euo pipefail

max_attempts=3
attempt_timeout=140
backoff=10
kill_after="${PLAYWRIGHT_KILL_AFTER:-15s}"
lock_wait_secs="${PLAYWRIGHT_LOCK_WAIT_SECS:-5}"
repair_timeout="${PLAYWRIGHT_REPAIR_TIMEOUT:-20s}"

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
if ! is_nonneg_int "$lock_wait_secs"; then
  echo "::error::playwright-install: PLAYWRIGHT_LOCK_WAIT_SECS must be a non-negative integer (got '$lock_wait_secs')" >&2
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

# Detect whether this invocation is `install-deps` (OS packages only, no browser
# download to ~/.cache/ms-playwright) vs any invocation that touches apt/dpkg.
# Only `install-deps` may elevate `timeout` itself under sudo so that SIGKILL
# can terminate root-owned apt-get/dpkg children without EPERM; browser
# downloads must stay unprivileged so binaries land in the runner's cache dir.
is_install_deps=0
if [ "$1" = "install-deps" ]; then
  is_install_deps=1
fi

uses_apt=0
for arg in "$@"; do
  if [ "$arg" = "install-deps" ] || [ "$arg" = "--with-deps" ]; then
    uses_apt=1
    break
  fi
done

run_elevated() {
  if [ "$(id -u)" -ne 0 ] && command -v sudo >/dev/null 2>&1; then
    sudo -n -- env "PATH=$PATH" "DEBIAN_FRONTEND=noninteractive" "$@"
  else
    env "DEBIAN_FRONTEND=noninteractive" "$@"
  fi
}

reap_leftover_apt() {
  if ! command -v pgrep >/dev/null 2>&1 || ! command -v pkill >/dev/null 2>&1; then
    return 0
  fi
  if ! pgrep -x 'apt-get|dpkg' >/dev/null 2>&1; then
    return 0
  fi

  echo "::warning::playwright-install: cleaning up leftover apt-get/dpkg processes before retry" >&2
  run_elevated pkill -TERM -x 'apt-get|dpkg' >/dev/null 2>&1 || true

  local waited=0
  while [ "$waited" -lt "$lock_wait_secs" ]; do
    if ! pgrep -x 'apt-get|dpkg' >/dev/null 2>&1; then
      return 0
    fi
    sleep 1
    waited=$((waited + 1))
  done

  if pgrep -x 'apt-get|dpkg' >/dev/null 2>&1; then
    run_elevated pkill -KILL -x 'apt-get|dpkg' >/dev/null 2>&1 || true
    waited=0
    while [ "$waited" -lt "$lock_wait_secs" ]; do
      if ! pgrep -x 'apt-get|dpkg' >/dev/null 2>&1; then
        return 0
      fi
      sleep 1
      waited=$((waited + 1))
    done
  fi
}

repair_dpkg_if_needed() {
  if ! command -v dpkg >/dev/null 2>&1; then
    return 0
  fi
  local audit_rc=0
  local audit_out=""
  audit_out="$(dpkg --audit 2>&1)" || audit_rc=$?
  if [ "$audit_rc" -ne 0 ] || [ -n "$audit_out" ]; then
    echo "playwright-install: repairing interrupted dpkg state before retry"
    local repair_rc=0
    run_elevated timeout --signal=TERM --kill-after=5s "$repair_timeout" dpkg --configure -a || repair_rc=$?
    if [ "$repair_rc" -ne 0 ]; then
      echo "::warning::playwright-install: dpkg --configure -a exited with code ${repair_rc}" >&2
    fi
  fi
}

rc=0
for ((attempt = 1; attempt <= max_attempts; attempt++)); do
  echo "playwright-install: attempt ${attempt}/${max_attempts} (timeout ${attempt_timeout}s): ${cmd[*]}"
  rc=0
  timeout_cmd=(timeout --signal=TERM --kill-after="$kill_after" "${attempt_timeout}s" "${cmd[@]}")
  if [ "$is_install_deps" -eq 1 ] && [ -z "${PLAYWRIGHT_BIN:-}" ] && [ "$(id -u)" -ne 0 ] && command -v sudo >/dev/null 2>&1; then
    # Elevate timeout itself with a minimal env (only PATH and DEBIAN_FRONTEND;
    # sudo's env_reset strips caller secrets) so Playwright skips inner sudo
    # and timeout can SIGTERM/SIGKILL root-owned apt-get/dpkg without EPERM.
    timeout_cmd=(sudo -n -- env "PATH=$PATH" "DEBIAN_FRONTEND=noninteractive" "${timeout_cmd[@]}")
  fi
  "${timeout_cmd[@]}" || rc=$?
  if [ "$rc" -eq 0 ]; then
    exit 0
  fi

  if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then
    echo "::warning::playwright-install: attempt ${attempt}/${max_attempts} timed out after ${attempt_timeout}s" >&2
  else
    echo "::warning::playwright-install: attempt ${attempt}/${max_attempts} failed with exit code ${rc}" >&2
  fi

  if [ "$attempt" -lt "$max_attempts" ]; then
    if [ "$uses_apt" -eq 1 ]; then
      if [ "$rc" -eq 124 ] || [ "$rc" -eq 137 ]; then
        reap_leftover_apt
      fi
      repair_dpkg_if_needed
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
