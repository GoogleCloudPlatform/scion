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

# Unit tests for hack/e2e/playwright-install.sh.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TARGET="$SCRIPT_DIR/playwright-install.sh"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

fail=0
pass=0

assert_eq() {
  local label="$1" got="$2" want="$3"
  if [ "$got" != "$want" ]; then
    echo "FAIL: $label: got '$got', want '$want'" >&2
    fail=$((fail + 1))
  else
    pass=$((pass + 1))
  fi
}

assert_contains() {
  local label="$1" haystack="$2" needle="$3"
  if [[ "$haystack" != *"$needle"* ]]; then
    echo "FAIL: $label: output does not contain '$needle'" >&2
    echo "--- output ---" >&2
    echo "$haystack" >&2
    echo "--------------" >&2
    fail=$((fail + 1))
  else
    pass=$((pass + 1))
  fi
}

# 1. Succeeds on first attempt and forwards arguments verbatim.
FAKE_OK="$TMP_DIR/fake-ok.sh"
ARGS_FILE="$TMP_DIR/args.txt"
COUNT_OK="$TMP_DIR/count-ok.txt"
cat > "$FAKE_OK" <<EOF
#!/usr/bin/env bash
echo 1 >> "$COUNT_OK"
printf '%s\n' "\$@" > "$ARGS_FILE"
exit 0
EOF
chmod +x "$FAKE_OK"

rc=0
out="$(PLAYWRIGHT_BIN="$FAKE_OK" "$TARGET" --max-attempts 3 --attempt-timeout 5 --backoff 0 -- install --no-shell chromium 2>&1)" || rc=$?
assert_eq "ok exit code" "$rc" "0"
assert_eq "ok attempt count" "$(wc -l < "$COUNT_OK" | tr -d ' ')" "1"
assert_eq "ok forwarded args" "$(tr '\n' ' ' < "$ARGS_FILE")" "install --no-shell chromium "

# 2. Hung first attempt times out fast and succeeds on retry.
FAKE_HANG_THEN_OK="$TMP_DIR/fake-hang-then-ok.sh"
COUNT_HANG="$TMP_DIR/count-hang.txt"
cat > "$FAKE_HANG_THEN_OK" <<EOF
#!/usr/bin/env bash
echo 1 >> "$COUNT_HANG"
n="\$(wc -l < "$COUNT_HANG" | tr -d ' ')"
if [ "\$n" -eq 1 ]; then
  sleep 30
fi
exit 0
EOF
chmod +x "$FAKE_HANG_THEN_OK"

rc=0
out="$(PLAYWRIGHT_BIN="$FAKE_HANG_THEN_OK" PLAYWRIGHT_KILL_AFTER=1s "$TARGET" --max-attempts 3 --attempt-timeout 1 --backoff 0 -- install-deps chromium 2>&1)" || rc=$?
assert_eq "hang-then-ok exit code" "$rc" "0"
assert_eq "hang-then-ok attempt count" "$(wc -l < "$COUNT_HANG" | tr -d ' ')" "2"
assert_contains "hang-then-ok timeout warning" "$out" "timed out after 1s"

# 3. Persistent non-zero failure stops at max-attempts with clear error.
FAKE_FAIL="$TMP_DIR/fake-fail.sh"
COUNT_FAIL="$TMP_DIR/count-fail.txt"
cat > "$FAKE_FAIL" <<EOF
#!/usr/bin/env bash
echo 1 >> "$COUNT_FAIL"
exit 42
EOF
chmod +x "$FAKE_FAIL"

rc=0
out="$(PLAYWRIGHT_BIN="$FAKE_FAIL" "$TARGET" --max-attempts 3 --attempt-timeout 5 --backoff 0 -- install chromium 2>&1)" || rc=$?
assert_eq "persistent-fail exit code" "$rc" "42"
assert_eq "persistent-fail attempt count" "$(wc -l < "$COUNT_FAIL" | tr -d ' ')" "3"
assert_contains "persistent-fail error annotation" "$out" "::error::playwright-install: failed after 3 attempts"

# 4. Persistent timeout stops at max-attempts and returns timeout status (124).
FAKE_ALWAYS_HANG="$TMP_DIR/fake-always-hang.sh"
COUNT_ALWAYS_HANG="$TMP_DIR/count-always-hang.txt"
cat > "$FAKE_ALWAYS_HANG" <<EOF
#!/usr/bin/env bash
echo 1 >> "$COUNT_ALWAYS_HANG"
sleep 30
EOF
chmod +x "$FAKE_ALWAYS_HANG"

rc=0
out="$(PLAYWRIGHT_BIN="$FAKE_ALWAYS_HANG" PLAYWRIGHT_KILL_AFTER=1s "$TARGET" --max-attempts 2 --attempt-timeout 1 --backoff 0 -- install chromium 2>&1)" || rc=$?
assert_eq "always-hang exit code" "$rc" "124"
assert_eq "always-hang attempt count" "$(wc -l < "$COUNT_ALWAYS_HANG" | tr -d ' ')" "2"
assert_contains "always-hang error annotation" "$out" "::error::playwright-install: failed after 2 attempts"

# 5. Argument validation rejects invalid bounds or missing subcommand.
rc=0
out="$(PLAYWRIGHT_BIN="$FAKE_OK" "$TARGET" --max-attempts 0 -- install chromium 2>&1)" || rc=$?
assert_eq "invalid max-attempts rejected" "$((rc != 0))" "1"

rc=0
out="$(PLAYWRIGHT_BIN="$FAKE_OK" "$TARGET" --attempt-timeout 0 -- install chromium 2>&1)" || rc=$?
assert_eq "invalid attempt-timeout rejected" "$((rc != 0))" "1"

rc=0
out="$(PLAYWRIGHT_BIN="$FAKE_OK" "$TARGET" --max-attempts 3 --attempt-timeout 5 -- 2>&1)" || rc=$?
assert_eq "missing command rejected" "$((rc != 0))" "1"

echo "test-playwright-install: ${pass} passed, ${fail} failed"
exit "$fail"
