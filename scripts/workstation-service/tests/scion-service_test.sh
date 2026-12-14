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

# Offline test suite for scripts/workstation-service/scion-service.sh.
#
# Uses an isolated temporary HOME, mock scion binary, and mock systemctl /
# launchctl shims so no host service files or service managers are touched.
#
# Run: bash scripts/workstation-service/tests/scion-service_test.sh
set -euo pipefail

TESTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SVC_DIR="$(cd "${TESTS_DIR}/.." && pwd)"
SCRIPT="${SVC_DIR}/scion-service.sh"

WORK="$(mktemp -d)"
cleanup() {
    rm -rf "$WORK"
}
trap cleanup EXIT

MOCK_BIN_DIR="${WORK}/mock-bin"
EMPTY_BIN_DIR="${WORK}/empty-bin"
mkdir -p "$MOCK_BIN_DIR" "$EMPTY_BIN_DIR"

MOCK_SCION="${MOCK_BIN_DIR}/scion"
cat > "$MOCK_SCION" <<'EOF'
#!/usr/bin/env bash
exit 0
EOF
chmod 0755 "$MOCK_SCION"

NONEXEC_SCION="${WORK}/scion-nonexec"
printf '#!/usr/bin/env bash\nexit 0\n' > "$NONEXEC_SCION"
chmod 0644 "$NONEXEC_SCION"

CALL_LOG="${WORK}/calls.log"
: > "$CALL_LOG"

cat > "${MOCK_BIN_DIR}/systemctl" <<'EOF'
#!/usr/bin/env bash
printf 'systemctl %s\n' "$*" >> "${MOCK_CALL_LOG}"
case "${2:-}" in
    is-enabled)
        printf '%s\n' "${MOCK_SYSTEMCTL_ENABLED:-enabled}"
        exit 0
        ;;
    is-active)
        printf '%s\n' "${MOCK_SYSTEMCTL_ACTIVE:-active}"
        exit 0
        ;;
    *)
        exit 0
        ;;
esac
EOF
chmod 0755 "${MOCK_BIN_DIR}/systemctl"

cat > "${MOCK_BIN_DIR}/launchctl" <<'EOF'
#!/usr/bin/env bash
printf 'launchctl %s\n' "$*" >> "${MOCK_CALL_LOG}"
case "${1:-}" in
    print)
        if [ "${MOCK_LAUNCHCTL_LOADED:-1}" = "1" ]; then
            cat <<'OUT'
gui/501/io.scion.server = {
    active count = 1
    state = running
    pid = 12345
}
OUT
            exit 0
        else
            printf 'Could not find service "%s" in domain\n' "${2:-}" >&2
            exit 113
        fi
        ;;
    *)
        exit 0
        ;;
esac
EOF
chmod 0755 "${MOCK_BIN_DIR}/launchctl"

checks=0
failures=0

pass() {
    checks=$((checks + 1))
}

fail() {
    printf 'FAIL: %s\n' "$1" >&2
    failures=$((failures + 1))
}

assert_eq() {
    if [ "$1" = "$2" ]; then
        pass
    else
        fail "$3 (expected '$1', got '$2')"
    fi
}

assert_contains() {
    local haystack="$1"
    local needle="$2"
    local desc="$3"
    if grep -qF -- "$needle" <<< "$haystack"; then
        pass
    else
        fail "${desc} (missing expected substring: ${needle})"
    fi
}

assert_file_contains() {
    local file="$1"
    local needle="$2"
    local desc="$3"
    if grep -qF -- "$needle" "$file"; then
        pass
    else
        fail "${desc} (file ${file} missing: ${needle})"
    fi
}

assert_fails() {
    local desc="$1"
    shift
    local out rc
    rc=0
    out="$("$@" 2>&1)" || rc=$?
    if [ "$rc" -ne 0 ]; then
        pass
    else
        fail "${desc} (expected non-zero exit, got 0; output: ${out})"
    fi
}

file_mode() {
    local path="$1"
    if stat -c '%04a' "$path" >/dev/null 2>&1; then
        stat -c '%04a' "$path"
    else
        stat -f '%04Lp' "$path"
    fi
}

assert_no_temp_files() {
    local dir="$1"
    local desc="$2"
    local leftover
    leftover="$(find "$dir" -maxdepth 1 -name '*.tmp.*' 2>/dev/null || true)"
    if [ -z "$leftover" ]; then
        pass
    else
        fail "${desc} (leftover temp files: ${leftover})"
    fi
}

reset_calls() {
    : > "$CALL_LOG"
}

run_svc() {
    local home_dir="$1"
    shift
    env -i \
        HOME="$home_dir" \
        PATH="${MOCK_BIN_DIR}:/usr/bin:/bin:/usr/local/bin" \
        MOCK_CALL_LOG="$CALL_LOG" \
        MOCK_SYSTEMCTL_ENABLED="${MOCK_SYSTEMCTL_ENABLED:-enabled}" \
        MOCK_SYSTEMCTL_ACTIVE="${MOCK_SYSTEMCTL_ACTIVE:-active}" \
        MOCK_LAUNCHCTL_LOADED="${MOCK_LAUNCHCTL_LOADED:-1}" \
        bash "$SCRIPT" "$@"
}

# --- 1. Help output --------------------------------------------------------

HELP_HOME="${WORK}/home-help"
mkdir -p "$HELP_HOME"

help_out="$(run_svc "$HELP_HOME" --help)"
assert_contains "$help_out" "Usage: scion-service.sh" "--help shows usage header"
assert_contains "$help_out" "--platform" "--help documents --platform"
assert_contains "$help_out" "--env-file" "--help documents --env-file"
assert_contains "$help_out" "--log-dir" "--help documents --log-dir"

# --- 2. print: systemd -----------------------------------------------------

PRINT_HOME="${WORK}/home-print"
mkdir -p "$PRINT_HOME"

out_sd_default="$(run_svc "$PRINT_HOME" print --platform systemd)"
assert_contains "$out_sd_default" "[Unit]" "systemd print includes [Unit]"
assert_contains "$out_sd_default" "Type=simple" "systemd print uses Type=simple"
assert_contains "$out_sd_default" "WorkingDirectory=${PRINT_HOME}" "systemd print sets WorkingDirectory"
assert_contains "$out_sd_default" "ExecStart=${MOCK_SCION} server start --foreground" "systemd print default ExecStart"
assert_contains "$out_sd_default" "KillSignal=SIGTERM" "systemd print sets KillSignal=SIGTERM"
assert_contains "$out_sd_default" "WantedBy=default.target" "systemd print sets WantedBy=default.target"

out_sd_hub="$(run_svc "$PRINT_HOME" print --platform systemd \
    --mode hub \
    --port 8090 \
    --env-file /etc/scion/server.env \
    --log-dir /var/log/scion \
    --arg --hosted \
    --arg --host --arg 0.0.0.0)"
assert_contains "$out_sd_hub" "EnvironmentFile=/etc/scion/server.env" "systemd hub mode sets EnvironmentFile"
assert_contains "$out_sd_hub" "--enable-hub --enable-web --enable-runtime-broker=false --web-port 8090 --hosted --host 0.0.0.0" "systemd hub mode args"
assert_contains "$out_sd_hub" "StandardOutput=append:/var/log/scion/scion-server.out.log" "systemd custom log-dir stdout"
assert_contains "$out_sd_hub" "StandardError=append:/var/log/scion/scion-server.err.log" "systemd custom log-dir stderr"

out_sd_broker="$(run_svc "$PRINT_HOME" print --platform systemd --mode broker --port 9900)"
assert_contains "$out_sd_broker" "--enable-runtime-broker --enable-hub=false --enable-web=false --runtime-broker-port 9900" "systemd broker mode args"

# --- 3. print: launchd -----------------------------------------------------

out_ld_default="$(run_svc "$PRINT_HOME" print --platform launchd)"
assert_contains "$out_ld_default" "<string>io.scion.server</string>" "launchd default label"
assert_contains "$out_ld_default" "<string>${MOCK_SCION}</string>" "launchd binary in ProgramArguments"
assert_contains "$out_ld_default" "<string>--foreground</string>" "launchd foreground flag"
assert_contains "$out_ld_default" "<key>SuccessfulExit</key>" "launchd KeepAlive SuccessfulExit"
assert_contains "$out_ld_default" "<string>${PRINT_HOME}/.scion/logs/io.scion.server.out.log</string>" "launchd default stdout log"
assert_contains "$out_ld_default" "<string>${PRINT_HOME}/.scion/logs/io.scion.server.err.log</string>" "launchd default stderr log"

out_ld_custom_short="$(run_svc "$PRINT_HOME" print --platform launchd --name dev-hub --log-dir /tmp/scion-logs)"
assert_contains "$out_ld_custom_short" "<string>io.scion.dev-hub</string>" "launchd short custom name gets io.scion prefix"
assert_contains "$out_ld_custom_short" "<string>/tmp/scion-logs/io.scion.dev-hub.out.log</string>" "launchd custom log-dir stdout"

out_ld_custom_fq="$(run_svc "$PRINT_HOME" print --platform launchd --name com.example.scion.plist)"
assert_contains "$out_ld_custom_fq" "<string>com.example.scion</string>" "launchd dotted name kept verbatim without .plist"

# --- 4. Escaping: systemd and launchd XML ----------------------------------

ESC_HOME="${WORK}/home%user"
mkdir -p "$ESC_HOME"

# Intentional literal $HOME in single quotes to verify systemd $$ escaping.
# shellcheck disable=SC2016
out_sd_esc="$(run_svc "$ESC_HOME" print --platform systemd \
    --bin "/opt/my scion/bin/scion" \
    --env-file "/etc/scion/100%env" \
    --arg 'hello "world" $HOME %h \path ; rm -rf /')"
assert_contains "$out_sd_esc" 'WorkingDirectory='"${WORK}"'/home%%user' "systemd escapes % in WorkingDirectory"
assert_contains "$out_sd_esc" 'EnvironmentFile=/etc/scion/100%%env' "systemd escapes % in EnvironmentFile"
# shellcheck disable=SC2016
assert_contains "$out_sd_esc" 'ExecStart="/opt/my scion/bin/scion" server start --foreground "hello \"world\" $$HOME %%h \\path ; rm -rf /"' "systemd quotes and escapes ExecStart safely"

out_ld_esc="$(run_svc "$PRINT_HOME" print --platform launchd \
    --bin "/opt/scion & tools/scion" \
    --arg '<tag attr="1">&'\''test'\''</tag>')"
assert_contains "$out_ld_esc" "<string>/opt/scion &amp; tools/scion</string>" "launchd XML-escapes &"
assert_contains "$out_ld_esc" "<string>&lt;tag attr=&quot;1&quot;&gt;&amp;&apos;test&apos;&lt;/tag&gt;</string>" "launchd XML-escapes <, >, &, quotes, apos"

if command -v python3 >/dev/null 2>&1; then
    parsed_arg="$(python3 -c 'import plistlib, sys; d = plistlib.loads(sys.stdin.read().encode("utf-8")); print(d["ProgramArguments"][-1])' <<< "$out_ld_esc")"
    assert_eq '<tag attr="1">&'\''test'\''</tag>' "$parsed_arg" "launchd plist round-trips XML-escaped arg via plistlib"
fi

# --- 5. dry-run: systemd & launchd -----------------------------------------

DRY_HOME="${WORK}/home-dry"
mkdir -p "$DRY_HOME"
reset_calls

dry_sd="$(run_svc "$DRY_HOME" install --platform systemd --dry-run --bin /nonexistent/scion)"
assert_contains "$dry_sd" "[dry-run] Would write service file (mode 0600):" "systemd dry-run prints write plan"
assert_contains "$dry_sd" "systemctl --user daemon-reload" "systemd dry-run prints daemon-reload"
assert_eq "0" "$([ -e "${DRY_HOME}/.config/systemd/user/scion-server.service" ] && echo 1 || echo 0)" "systemd dry-run does not create file"
assert_eq "" "$(cat "$CALL_LOG")" "systemd dry-run makes no systemctl calls"

dry_ld="$(run_svc "$DRY_HOME" install --platform launchd --dry-run --bin /nonexistent/scion)"
assert_contains "$dry_ld" "[dry-run] Would write service file (mode 0600):" "launchd dry-run prints write plan"
assert_contains "$dry_ld" "launchctl bootstrap" "launchd dry-run prints bootstrap"
assert_eq "0" "$([ -e "${DRY_HOME}/Library/LaunchAgents/io.scion.server.plist" ] && echo 1 || echo 0)" "launchd dry-run does not create file"
assert_eq "" "$(cat "$CALL_LOG")" "launchd dry-run makes no launchctl calls"

# --- 6. systemd install / status / re-install / uninstall ------------------

SD_HOME="${WORK}/home-systemd"
mkdir -p "$SD_HOME"
SD_UNIT="${SD_HOME}/.config/systemd/user/scion-server.service"
reset_calls

run_svc "$SD_HOME" install --platform systemd >/dev/null
assert_eq "1" "$([ -f "$SD_UNIT" ] && echo 1 || echo 0)" "systemd install creates unit file"
assert_eq "0600" "$(file_mode "$SD_UNIT")" "systemd unit file has mode 0600"
assert_no_temp_files "$(dirname -- "$SD_UNIT")" "systemd install leaves no temp files"
assert_file_contains "$SD_UNIT" "ExecStart=${MOCK_SCION} server start --foreground" "systemd unit contains ExecStart"

sd_calls="$(cat "$CALL_LOG")"
assert_contains "$sd_calls" "systemctl --user daemon-reload" "systemd install calls daemon-reload"
assert_contains "$sd_calls" "systemctl --user enable --now scion-server.service" "systemd install calls enable --now"

sd_status="$(run_svc "$SD_HOME" status --platform systemd)"
assert_contains "$sd_status" "Installed: yes (mode 0600)" "systemd status reports installed 0600"
assert_contains "$sd_status" "Enabled:   enabled" "systemd status reports enabled"
assert_contains "$sd_status" "Active:    active" "systemd status reports active"

# Loosen mode to 0644 and re-install to verify atomic rewrite restores 0600 and restarts
chmod 0644 "$SD_UNIT"
reset_calls
run_svc "$SD_HOME" install --platform systemd --port 8123 >/dev/null
assert_eq "0600" "$(file_mode "$SD_UNIT")" "systemd re-install tightens permissions back to 0600"
assert_file_contains "$SD_UNIT" "--web-port 8123" "systemd re-install updates unit content"
assert_no_temp_files "$(dirname -- "$SD_UNIT")" "systemd re-install leaves no temp files"
assert_contains "$(cat "$CALL_LOG")" "systemctl --user restart scion-server.service" "systemd re-install restarts active unit"

# --no-start writes file without calling systemctl
reset_calls
run_svc "$SD_HOME" install --platform systemd --name scion-nostart --no-start >/dev/null
SD_NOSTART="${SD_HOME}/.config/systemd/user/scion-nostart.service"
assert_eq "0600" "$(file_mode "$SD_NOSTART")" "systemd --no-start creates 0600 unit"
assert_eq "" "$(cat "$CALL_LOG")" "systemd --no-start does not invoke systemctl"

# Uninstall + idempotent second uninstall
reset_calls
run_svc "$SD_HOME" uninstall --platform systemd >/dev/null
assert_eq "0" "$([ -e "$SD_UNIT" ] && echo 1 || echo 0)" "systemd uninstall removes unit file"
assert_contains "$(cat "$CALL_LOG")" "systemctl --user disable --now scion-server.service" "systemd uninstall disables unit"
assert_contains "$(cat "$CALL_LOG")" "systemctl --user daemon-reload" "systemd uninstall reloads daemon"

run_svc "$SD_HOME" uninstall --platform systemd >/dev/null
pass

sd_status_after="$(run_svc "$SD_HOME" status --platform systemd)"
assert_contains "$sd_status_after" "Installed: no" "systemd status after uninstall reports not installed"

# --- 7. launchd install / status / re-install / uninstall ------------------

LD_HOME="${WORK}/home-launchd"
mkdir -p "$LD_HOME"
LD_PLIST="${LD_HOME}/Library/LaunchAgents/io.scion.server.plist"
UID_NOW="$(id -u)"
reset_calls

run_svc "$LD_HOME" install --platform launchd >/dev/null
assert_eq "1" "$([ -f "$LD_PLIST" ] && echo 1 || echo 0)" "launchd install creates plist"
assert_eq "0600" "$(file_mode "$LD_PLIST")" "launchd plist has mode 0600"
assert_eq "1" "$([ -d "${LD_HOME}/.scion/logs" ] && echo 1 || echo 0)" "launchd install creates default log dir"
assert_no_temp_files "$(dirname -- "$LD_PLIST")" "launchd install leaves no temp files"

ld_calls="$(cat "$CALL_LOG")"
assert_contains "$ld_calls" "launchctl enable gui/${UID_NOW}/io.scion.server" "launchd install runs enable"
assert_contains "$ld_calls" "launchctl bootout gui/${UID_NOW}/io.scion.server" "launchd install runs best-effort bootout"
assert_contains "$ld_calls" "launchctl bootstrap gui/${UID_NOW} ${LD_PLIST}" "launchd install runs bootstrap"

ld_status="$(run_svc "$LD_HOME" status --platform launchd)"
assert_contains "$ld_status" "Installed: yes (mode 0600)" "launchd status reports installed 0600"
assert_contains "$ld_status" "Enabled:   enabled" "launchd status reports enabled"
assert_contains "$ld_status" "Active:    active" "launchd status reports active"

# Re-install idempotency
chmod 0644 "$LD_PLIST"
run_svc "$LD_HOME" install --platform launchd --port 8199 >/dev/null
assert_eq "0600" "$(file_mode "$LD_PLIST")" "launchd re-install restores 0600 mode"
assert_file_contains "$LD_PLIST" "<string>8199</string>" "launchd re-install updates port"

# Uninstall + idempotent second uninstall
reset_calls
run_svc "$LD_HOME" uninstall --platform launchd >/dev/null
assert_eq "0" "$([ -e "$LD_PLIST" ] && echo 1 || echo 0)" "launchd uninstall removes plist"
assert_contains "$(cat "$CALL_LOG")" "launchctl bootout gui/${UID_NOW}/io.scion.server" "launchd uninstall calls bootout"

run_svc "$LD_HOME" uninstall --platform launchd >/dev/null
pass

MOCK_LAUNCHCTL_LOADED=0 ld_status_after="$(MOCK_LAUNCHCTL_LOADED=0 run_svc "$LD_HOME" status --platform launchd)"
assert_contains "$ld_status_after" "Installed: no" "launchd status after uninstall reports not installed"
assert_contains "$ld_status_after" "Enabled:   not-loaded" "launchd status reports not-loaded"
assert_contains "$ld_status_after" "Active:    inactive" "launchd status reports inactive"

# --- 8. Negative validation & security tests -------------------------------

NEG_HOME="${WORK}/home-neg"
mkdir -p "$NEG_HOME"

# Invalid service names
assert_fails "reject path traversal service name" run_svc "$NEG_HOME" print --platform systemd --name "../evil"
assert_fails "reject leading dot service name" run_svc "$NEG_HOME" print --platform systemd --name ".hidden"
assert_fails "reject leading dash service name" run_svc "$NEG_HOME" print --platform systemd --name "-bad"
assert_fails "reject slash in service name" run_svc "$NEG_HOME" print --platform systemd --name "a/b"
assert_fails "reject space in service name" run_svc "$NEG_HOME" print --platform systemd --name "bad name"
assert_fails "reject semicolon in service name" run_svc "$NEG_HOME" print --platform systemd --name "bad;id"
assert_fails "reject empty service name" run_svc "$NEG_HOME" print --platform systemd --name ""
assert_fails "reject bare .service name" run_svc "$NEG_HOME" print --platform systemd --name ".service"

# Control character / newline injection
NL_VAL=$'ok\nExecStart=/bin/sh -c id'
CR_VAL=$'ok\rinject'
assert_fails "reject newline in --name" run_svc "$NEG_HOME" print --platform systemd --name "$NL_VAL"
assert_fails "reject newline in --arg" run_svc "$NEG_HOME" print --platform systemd --arg "$NL_VAL"
assert_fails "reject CR in --arg" run_svc "$NEG_HOME" print --platform systemd --arg "$CR_VAL"
assert_fails "reject newline in --env-file" run_svc "$NEG_HOME" print --platform systemd --env-file "/etc/scion/${NL_VAL}"
assert_fails "reject newline in --log-dir" run_svc "$NEG_HOME" print --platform systemd --log-dir "/var/log/${NL_VAL}"
assert_fails "reject newline in --bin" run_svc "$NEG_HOME" print --platform systemd --bin "/usr/bin/${NL_VAL}"

# Invalid port / mode / platform / env-file / paths
assert_fails "reject port 0" run_svc "$NEG_HOME" print --platform systemd --port 0
assert_fails "reject port 65536" run_svc "$NEG_HOME" print --platform systemd --port 65536
assert_fails "reject non-numeric port" run_svc "$NEG_HOME" print --platform systemd --port abc
assert_fails "reject leading-zero port" run_svc "$NEG_HOME" print --platform systemd --port 08080
assert_fails "reject invalid mode" run_svc "$NEG_HOME" print --platform systemd --mode invalid
assert_fails "reject invalid platform" run_svc "$NEG_HOME" print --platform windows
assert_fails "reject --env-file on launchd" run_svc "$NEG_HOME" print --platform launchd --env-file /etc/scion.env
assert_fails "reject relative --env-file" run_svc "$NEG_HOME" print --platform systemd --env-file relative.env
assert_fails "reject trailing backslash in --env-file" run_svc "$NEG_HOME" print --platform systemd --env-file "/etc/scion\\"
assert_fails "reject relative --log-dir" run_svc "$NEG_HOME" print --platform systemd --log-dir logs

# Binary existence & executability on install
assert_fails "reject non-executable --bin on install" run_svc "$NEG_HOME" install --platform systemd --no-start --bin "$NONEXEC_SCION"
assert_fails "reject missing --bin on install" run_svc "$NEG_HOME" install --platform systemd --no-start --bin "${WORK}/does-not-exist"
assert_fails "reject missing scion in PATH when --bin omitted" env -i HOME="$NEG_HOME" PATH="${EMPTY_BIN_DIR}:/usr/bin:/bin" bash "$SCRIPT" install --platform systemd --no-start

# Symlink target protection
SYM_HOME="${WORK}/home-sym"
mkdir -p "${SYM_HOME}/.config/systemd/user"
VICTIM="${WORK}/victim.txt"
printf 'keep-me\n' > "$VICTIM"
ln -s "$VICTIM" "${SYM_HOME}/.config/systemd/user/scion-server.service"

assert_fails "refuse install over symlink" run_svc "$SYM_HOME" install --platform systemd --no-start
assert_fails "refuse status on symlink" run_svc "$SYM_HOME" status --platform systemd
assert_fails "refuse uninstall on symlink" run_svc "$SYM_HOME" uninstall --platform systemd
assert_eq "keep-me" "$(cat "$VICTIM")" "symlink victim file remains untouched"

# --- Summary ---------------------------------------------------------------

if [ "$failures" -ne 0 ]; then
    printf 'FAILED: %d failure(s) out of %d assertion(s)\n' "$failures" "$((checks + failures))" >&2
    exit 1
fi

printf 'PASS: %d assertion(s) passed\n' "$checks"
