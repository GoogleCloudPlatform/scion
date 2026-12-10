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

# 6. Linear backoff sleeps backoff * attempt between retries.
BACKOFF_BIN="$TMP_DIR/backoff-bin"
SLEEP_LOG="$TMP_DIR/sleep-log.txt"
mkdir -p "$BACKOFF_BIN"
cat > "$BACKOFF_BIN/sleep" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$SLEEP_LOG"
exit 0
EOF
chmod +x "$BACKOFF_BIN/sleep"

rc=0
out="$(PATH="$BACKOFF_BIN:$PATH" PLAYWRIGHT_BIN="$FAKE_FAIL" "$TARGET" --max-attempts 3 --attempt-timeout 5 --backoff 7 -- install chromium 2>&1)" || rc=$?
assert_eq "backoff exit code" "$rc" "42"
assert_eq "backoff sleep calls" "$(tr '\n' ',' < "$SLEEP_LOG")" "7,14,"
assert_contains "backoff retry log" "$out" "retrying in 7s"

# 7. SIGKILL escalation (exit 137) when child ignores SIGTERM.
FAKE_IGNORE_TERM="$TMP_DIR/fake-ignore-term.sh"
cat > "$FAKE_IGNORE_TERM" <<'EOF'
#!/usr/bin/env bash
trap '' TERM
sleep 30
EOF
chmod +x "$FAKE_IGNORE_TERM"

rc=0
out="$(PLAYWRIGHT_BIN="$FAKE_IGNORE_TERM" PLAYWRIGHT_KILL_AFTER=1s "$TARGET" --max-attempts 1 --attempt-timeout 1 --backoff 0 -- install chromium 2>&1)" || rc=$?
assert_eq "sigkill exit code 137" "$rc" "137"
assert_contains "sigkill timeout warning" "$out" "timed out after 1s"

# 8. install-deps elevates timeout itself via sudo -n -- env when non-root,
# preserving PATH and DEBIAN_FRONTEND=noninteractive without leaking secrets;
# browser install and root UID do not invoke sudo.
SUDO_BIN="$TMP_DIR/sudo-bin"
SUDO_LOG="$TMP_DIR/sudo-args.txt"
NPX_LOG="$TMP_DIR/npx-args.txt"
NPX_ENV="$TMP_DIR/npx-env.txt"
FAKE_UID_FILE="$TMP_DIR/fake-uid.txt"
mkdir -p "$SUDO_BIN"
echo "1000" > "$FAKE_UID_FILE"

cat > "$SUDO_BIN/id" <<EOF
#!/usr/bin/env bash
if [ "\${1:-}" = "-u" ]; then
  cat "$FAKE_UID_FILE"
  exit 0
fi
exec /usr/bin/id "\$@"
EOF

# Stub sudo models env_reset: records argv, strips caller env except PATH,
# and executes the command after '--'.
cat > "$SUDO_BIN/sudo" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$SUDO_LOG"
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    -n) shift ;;
    --) shift; break ;;
    *) break ;;
  esac
done
exec /usr/bin/env -i "PATH=\$PATH" "\$@"
EOF

cat > "$SUDO_BIN/timeout" <<'EOF'
#!/usr/bin/env bash
# Skip timeout options and duration, then exec the wrapped command.
while [ "$#" -gt 0 ]; do
  case "$1" in
    --signal=*|--kill-after=*) shift ;;
    *) shift; break ;;
  esac
done
exec "$@"
EOF

cat > "$SUDO_BIN/npx" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$NPX_LOG"
/usr/bin/env > "$NPX_ENV"
exit 0
EOF
chmod +x "$SUDO_BIN/id" "$SUDO_BIN/sudo" "$SUDO_BIN/timeout" "$SUDO_BIN/npx"

# 8a. Non-root install-deps uses sudo -> env -> timeout -> npx without leaking secrets.
: > "$SUDO_LOG"
: > "$NPX_LOG"
: > "$NPX_ENV"
rc=0
out="$(PATH="$SUDO_BIN:$PATH" SUPER_SECRET_TOKEN="canary-secret-123" "$TARGET" --max-attempts 2 --attempt-timeout 30 --backoff 0 -- install-deps chromium 2>&1)" || rc=$?
assert_eq "sudo-wrap install-deps exit code" "$rc" "0"
assert_contains "sudo-wrap order" "$(cat "$SUDO_LOG")" "-n -- env PATH=$SUDO_BIN:"
assert_contains "sudo-wrap DEBIAN_FRONTEND" "$(cat "$SUDO_LOG")" "DEBIAN_FRONTEND=noninteractive timeout --signal=TERM --kill-after=15s 30s npx playwright install-deps chromium"
assert_eq "sudo-wrap npx args" "$(cat "$NPX_LOG")" "playwright install-deps chromium"
assert_contains "sudo-wrap npx PATH preserved" "$(cat "$NPX_ENV")" "PATH=$SUDO_BIN:"
assert_contains "sudo-wrap npx DEBIAN_FRONTEND" "$(cat "$NPX_ENV")" "DEBIAN_FRONTEND=noninteractive"
if grep -q "SUPER_SECRET_TOKEN" "$NPX_ENV"; then
  echo "FAIL: sudo-wrap leaked SUPER_SECRET_TOKEN into elevated env" >&2
  fail=$((fail + 1))
else
  pass=$((pass + 1))
fi

# 8b. Non-root browser install must NOT invoke sudo (would write to /root/.cache).
: > "$SUDO_LOG"
: > "$NPX_LOG"
rc=0
out="$(PATH="$SUDO_BIN:$PATH" "$TARGET" --max-attempts 2 --attempt-timeout 30 --backoff 0 -- install --no-shell chromium 2>&1)" || rc=$?
assert_eq "no-sudo on browser install exit code" "$rc" "0"
assert_eq "no-sudo on browser install sudo not called" "$(wc -l < "$SUDO_LOG" | tr -d ' ')" "0"
assert_eq "no-sudo on browser install npx args" "$(cat "$NPX_LOG")" "playwright install --no-shell chromium"

# 8c. Root UID must NOT invoke sudo even on install-deps.
echo "0" > "$FAKE_UID_FILE"
: > "$SUDO_LOG"
: > "$NPX_LOG"
rc=0
out="$(PATH="$SUDO_BIN:$PATH" "$TARGET" --max-attempts 2 --attempt-timeout 30 --backoff 0 -- install-deps chromium 2>&1)" || rc=$?
assert_eq "root install-deps exit code" "$rc" "0"
assert_eq "root install-deps sudo not called" "$(wc -l < "$SUDO_LOG" | tr -d ' ')" "0"

# 9. dpkg repair runs dpkg --configure -a with DEBIAN_FRONTEND=noninteractive
# under sudo + timeout when dpkg --audit reports issues or exits non-zero.
DPKG_BIN="$TMP_DIR/dpkg-bin"
DPKG_LOG="$TMP_DIR/dpkg-log.txt"
DPKG_SUDO_LOG="$TMP_DIR/dpkg-sudo-log.txt"
DPKG_AUDIT_MODE="$TMP_DIR/dpkg-audit-mode.txt"
COUNT_DPKG="$TMP_DIR/count-dpkg.txt"
FAKE_FAIL_ONCE="$TMP_DIR/fake-fail-once.sh"
mkdir -p "$DPKG_BIN"

cat > "$FAKE_FAIL_ONCE" <<EOF
#!/usr/bin/env bash
echo 1 >> "$COUNT_DPKG"
n="\$(wc -l < "$COUNT_DPKG" | tr -d ' ')"
if [ "\$n" -eq 1 ]; then
  exit 1
fi
exit 0
EOF

cat > "$DPKG_BIN/id" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "-u" ]; then
  echo "1000"
  exit 0
fi
exec /usr/bin/id "$@"
EOF

cat > "$DPKG_BIN/sudo" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$DPKG_SUDO_LOG"
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    -n) shift ;;
    --) shift; break ;;
    *) break ;;
  esac
done
exec /usr/bin/env -i "PATH=\$PATH" "\$@"
EOF

cat > "$DPKG_BIN/dpkg" <<EOF
#!/usr/bin/env bash
printf '%s|DEBIAN_FRONTEND=%s\n' "\$*" "\${DEBIAN_FRONTEND:-}" >> "$DPKG_LOG"
if [ "\${1:-}" = "--audit" ]; then
  mode="\$(cat "$DPKG_AUDIT_MODE")"
  if [ "\$mode" = "output" ]; then
    echo "The following packages have been unpacked but not yet configured."
    exit 0
  elif [ "\$mode" = "error" ]; then
    exit 2
  fi
  exit 0
fi
exit 0
EOF
chmod +x "$FAKE_FAIL_ONCE" "$DPKG_BIN/id" "$DPKG_BIN/sudo" "$DPKG_BIN/dpkg"

# 9a. dpkg --audit returns non-empty output -> runs sudo timeout dpkg --configure -a.
echo "output" > "$DPKG_AUDIT_MODE"
: > "$COUNT_DPKG"
: > "$DPKG_LOG"
: > "$DPKG_SUDO_LOG"
rc=0
out="$(PATH="$DPKG_BIN:$PATH" PLAYWRIGHT_BIN="$FAKE_FAIL_ONCE" "$TARGET" --max-attempts 2 --attempt-timeout 5 --backoff 0 -- install-deps chromium 2>&1)" || rc=$?
assert_eq "dpkg-repair output exit code" "$rc" "0"
assert_contains "dpkg-repair audit called" "$(cat "$DPKG_LOG")" "--audit|"
assert_contains "dpkg-repair configure called with DEBIAN_FRONTEND" "$(cat "$DPKG_LOG")" "--configure -a|DEBIAN_FRONTEND=noninteractive"
assert_contains "dpkg-repair via sudo and timeout" "$(cat "$DPKG_SUDO_LOG")" "DEBIAN_FRONTEND=noninteractive timeout"

# 9b. dpkg --audit exits non-zero with empty stdout -> still repairs.
echo "error" > "$DPKG_AUDIT_MODE"
: > "$COUNT_DPKG"
: > "$DPKG_LOG"
: > "$DPKG_SUDO_LOG"
rc=0
out="$(PATH="$DPKG_BIN:$PATH" PLAYWRIGHT_BIN="$FAKE_FAIL_ONCE" "$TARGET" --max-attempts 2 --attempt-timeout 5 --backoff 0 -- install-deps chromium 2>&1)" || rc=$?
assert_eq "dpkg-repair error exit code" "$rc" "0"
assert_contains "dpkg-repair error triggers configure" "$(cat "$DPKG_LOG")" "--configure -a|DEBIAN_FRONTEND=noninteractive"

# 9c. Browser-only install never calls dpkg.
echo "output" > "$DPKG_AUDIT_MODE"
: > "$COUNT_DPKG"
: > "$DPKG_LOG"
rc=0
out="$(PATH="$DPKG_BIN:$PATH" PLAYWRIGHT_BIN="$FAKE_FAIL_ONCE" "$TARGET" --max-attempts 2 --attempt-timeout 5 --backoff 0 -- install --no-shell chromium 2>&1)" || rc=$?
assert_eq "no-dpkg on browser install exit code" "$rc" "0"
assert_eq "no-dpkg on browser install dpkg not called" "$(wc -l < "$DPKG_LOG" | tr -d ' ')" "0"

# 10. Leftover apt-get/dpkg processes after an install-deps timeout are
# terminated via exact-name pgrep/pkill (under sudo when non-root), escalating
# from SIGTERM to SIGKILL when a child ignores SIGTERM, before the next attempt.
LOCK_BIN="$TMP_DIR/lock-bin"
PGREP_LOG="$TMP_DIR/pgrep-log.txt"
PKILL_LOG="$TMP_DIR/pkill-log.txt"
PKILL_MODE="$TMP_DIR/pkill-mode.txt"
LOCK_STATE="$TMP_DIR/lock-state.txt"
COUNT_LOCK="$TMP_DIR/count-lock.txt"
FAKE_TIMEOUT_ONCE="$TMP_DIR/fake-timeout-once.sh"
mkdir -p "$LOCK_BIN"

cat > "$FAKE_TIMEOUT_ONCE" <<EOF
#!/usr/bin/env bash
echo 1 >> "$COUNT_LOCK"
n="\$(wc -l < "$COUNT_LOCK" | tr -d ' ')"
if [ "\$n" -eq 1 ]; then
  sleep 30
fi
if [ -f "$LOCK_STATE" ]; then
  echo "apt lock still held on retry" >&2
  exit 99
fi
exit 0
EOF

cat > "$LOCK_BIN/id" <<'EOF'
#!/usr/bin/env bash
if [ "${1:-}" = "-u" ]; then
  echo "1000"
  exit 0
fi
exec /usr/bin/id "$@"
EOF

cat > "$LOCK_BIN/sudo" <<'EOF'
#!/usr/bin/env bash
while [ "$#" -gt 0 ]; do
  case "$1" in
    -n) shift ;;
    --) shift; break ;;
    *) break ;;
  esac
done
exec /usr/bin/env -i "PATH=$PATH" "$@"
EOF

# Stub pgrep honours its arguments: only exact-name '-x apt-get|dpkg' matches
# the simulated leftover apt process.
cat > "$LOCK_BIN/pgrep" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$PGREP_LOG"
if [ "\$#" -ne 2 ] || [ "\$1" != "-x" ] || [ "\$2" != "apt-get|dpkg" ]; then
  exit 2
fi
if [ -f "$LOCK_STATE" ]; then
  echo "99999"
  exit 0
fi
exit 1
EOF

# Stub pkill models TERM vs KILL and exact-name '-x apt-get|dpkg' matching.
cat > "$LOCK_BIN/pkill" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "$PKILL_LOG"
mode="\$(cat "$PKILL_MODE")"
if [ "\$#" -ne 3 ] || [ "\$2" != "-x" ] || [ "\$3" != "apt-get|dpkg" ]; then
  exit 2
fi
case "\$1" in
  -TERM)
    if [ "\$mode" = "term-exits" ]; then
      rm -f "$LOCK_STATE"
    fi
    exit 0
    ;;
  -KILL)
    rm -f "$LOCK_STATE"
    exit 0
    ;;
  *)
    exit 2
    ;;
esac
EOF

cat > "$LOCK_BIN/dpkg" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod +x "$FAKE_TIMEOUT_ONCE" "$LOCK_BIN/id" "$LOCK_BIN/sudo" "$LOCK_BIN/pgrep" "$LOCK_BIN/pkill" "$LOCK_BIN/dpkg"

# 10a. Child exits on SIGTERM: exact-match pgrep/pkill clears lock without SIGKILL.
echo "term-exits" > "$PKILL_MODE"
touch "$LOCK_STATE"
: > "$COUNT_LOCK"
: > "$PGREP_LOG"
: > "$PKILL_LOG"
rc=0
out="$(PATH="$LOCK_BIN:$PATH" PLAYWRIGHT_BIN="$FAKE_TIMEOUT_ONCE" PLAYWRIGHT_KILL_AFTER=1s PLAYWRIGHT_LOCK_WAIT_SECS=1 "$TARGET" --max-attempts 2 --attempt-timeout 1 --backoff 0 -- install-deps chromium 2>&1)" || rc=$?
assert_eq "leftover-apt term exit code" "$rc" "0"
assert_eq "leftover-apt term attempt count" "$(wc -l < "$COUNT_LOCK" | tr -d ' ')" "2"
assert_eq "leftover-apt term lock cleared" "$([ -f "$LOCK_STATE" ] && echo held || echo cleared)" "cleared"
assert_eq "leftover-apt term pgrep exact match" "$(sort -u "$PGREP_LOG")" "-x apt-get|dpkg"
assert_contains "leftover-apt term pkill called" "$(cat "$PKILL_LOG")" "-TERM -x apt-get|dpkg"
if grep -q -- "-KILL" "$PKILL_LOG"; then
  echo "FAIL: leftover-apt term path unexpectedly sent SIGKILL" >&2
  fail=$((fail + 1))
else
  pass=$((pass + 1))
fi

# 10b. Child ignores SIGTERM: lock stays held until SIGKILL escalation clears it.
echo "ignore-term" > "$PKILL_MODE"
touch "$LOCK_STATE"
: > "$COUNT_LOCK"
: > "$PGREP_LOG"
: > "$PKILL_LOG"
rc=0
out="$(PATH="$LOCK_BIN:$PATH" PLAYWRIGHT_BIN="$FAKE_TIMEOUT_ONCE" PLAYWRIGHT_KILL_AFTER=1s PLAYWRIGHT_LOCK_WAIT_SECS=1 "$TARGET" --max-attempts 2 --attempt-timeout 1 --backoff 0 -- install-deps chromium 2>&1)" || rc=$?
assert_eq "leftover-apt kill exit code" "$rc" "0"
assert_eq "leftover-apt kill attempt count" "$(wc -l < "$COUNT_LOCK" | tr -d ' ')" "2"
assert_eq "leftover-apt kill lock cleared" "$([ -f "$LOCK_STATE" ] && echo held || echo cleared)" "cleared"
assert_eq "leftover-apt kill pgrep exact match" "$(sort -u "$PGREP_LOG")" "-x apt-get|dpkg"
assert_contains "leftover-apt kill pkill TERM called" "$(cat "$PKILL_LOG")" "-TERM -x apt-get|dpkg"
assert_contains "leftover-apt kill pkill KILL called" "$(cat "$PKILL_LOG")" "-KILL -x apt-get|dpkg"

echo "test-playwright-install: ${pass} passed, ${fail} failed"
exit "$fail"
