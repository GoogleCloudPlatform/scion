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

# Manage a user-level background service for `scion server` on a workstation
# (Linux `systemd --user` or macOS `launchd` LaunchAgent).
#
# Written to be compatible with macOS system bash (3.2) and Linux bash (4/5+).
set -euo pipefail

SCRIPT_NAME="$(basename -- "$0")"

DEFAULT_SERVICE_NAME="scion-server"
DEFAULT_LAUNCHD_LABEL="io.scion.server"

# Parsed CLI options
COMMAND=""
OPT_PLATFORM="auto"
OPT_NAME="$DEFAULT_SERVICE_NAME"
OPT_BIN=""
OPT_MODE="full"
OPT_PORT=""
OPT_ENV_FILE=""
OPT_LOG_DIR=""
OPT_DRY_RUN=0
OPT_NO_START=0
EXTRA_ARGS=()

# Resolved runtime state
PLATFORM=""
SERVICE_ID=""
TARGET_PATH=""
BIN_PATH=""
LOG_DIR_RESOLVED=""
CMD_ARGV=()

# Track temporary file for cleanup on abnormal exit
TEMP_FILE=""

cleanup() {
    if [ -n "${TEMP_FILE:-}" ] && [ -e "$TEMP_FILE" ]; then
        rm -f -- "$TEMP_FILE"
    fi
}
trap cleanup EXIT

die() {
    printf '%s: error: %s\n' "$SCRIPT_NAME" "$*" >&2
    exit 1
}

warn() {
    printf '%s: warning: %s\n' "$SCRIPT_NAME" "$*" >&2
}

usage() {
    cat <<EOF
Usage: ${SCRIPT_NAME} <install|uninstall|status|print> [options]

Manage a user-level background service for 'scion server' on Linux (systemd --user)
or macOS (launchd LaunchAgent).

Commands:
  install     Write the service definition (mode 0600) and enable/start it
  uninstall   Stop, disable/unload, and remove the service definition
  status      Show installation state and service manager status
  print       Render the service definition to stdout without making changes

Options:
  --platform <auto|systemd|launchd>
              Target service manager (default: auto, detected from uname -s)
  --name <service-name>
              Service name (default: ${DEFAULT_SERVICE_NAME}).
              Allowed characters: [a-zA-Z0-9._-], no leading '.' or '-', no '..'.
              For launchd, '${DEFAULT_SERVICE_NAME}' maps to '${DEFAULT_LAUNCHD_LABEL}';
              custom names containing '.' are used as-is, others become 'io.scion.<name>'.
  --bin <path-to-scion>
              Path to the scion binary (default: resolved from PATH).
              Must be an executable file on 'install' unless --dry-run is set.
  --mode <full|hub|broker>
              Server components to run (default: full).
                full   - Workstation defaults (Hub + Runtime Broker + Web UI)
                hub    - Hub API + Web UI only (--enable-runtime-broker=false)
                broker - Runtime Broker only (--enable-hub=false --enable-web=false)
  --port <port>
              Override listener port (1-65535). Sets --web-port for full/hub modes,
              or --runtime-broker-port for broker mode.
  --env-file <path>
              Absolute path to an EnvironmentFile (systemd only).
  --log-dir <path>
              Absolute directory for stdout/stderr log files.
              Defaults to ~/.scion/logs on launchd, and journald on systemd.
  --arg <value>
              Additional argument forwarded to 'scion server start' (repeatable).
  --dry-run   Preview actions and rendered unit/plist without modifying disk
              or calling systemctl/launchctl.
  --no-start  Write the service file on 'install' without activating it.
  -h, --help  Show this help message and exit.

Examples:
  ${SCRIPT_NAME} install
  ${SCRIPT_NAME} install --mode hub --port 8090 --env-file "\$HOME/.config/scion/server.env"
  ${SCRIPT_NAME} print --platform launchd --bin /opt/homebrew/bin/scion
  ${SCRIPT_NAME} status
  ${SCRIPT_NAME} uninstall
EOF
}

# Return 0 if the input contains any ASCII control character (newline, CR, tab, etc.).
has_control_chars() {
    local LC_ALL=C
    case "$1" in
        *[[:cntrl:]]*) return 0 ;;
        *) return 1 ;;
    esac
}

validate_no_control_chars() {
    local label="$1"
    local val="$2"
    if has_control_chars "$val"; then
        die "${label} must not contain control characters or newlines"
    fi
}

validate_service_name() {
    local raw="$1"
    local platform="$2"
    validate_no_control_chars "service name" "$raw"

    local name="$raw"
    if [ "$platform" = "systemd" ]; then
        name="${name%.service}"
    elif [ "$platform" = "launchd" ]; then
        name="${name%.plist}"
    fi

    if [ -z "$name" ]; then
        die "service name must not be empty"
    fi

    local LC_ALL=C
    case "$name" in
        .*|-*|*..*|*[!a-zA-Z0-9._-]*)
            die "invalid service name '${raw}': must match ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ without '..'"
            ;;
    esac

    if [ "$platform" = "launchd" ]; then
        if [ "$name" = "$DEFAULT_SERVICE_NAME" ]; then
            printf '%s' "$DEFAULT_LAUNCHD_LABEL"
        else
            case "$name" in
                *.*) printf '%s' "$name" ;;
                *)   printf 'io.scion.%s' "$name" ;;
            esac
        fi
    else
        printf '%s' "$name"
    fi
}

validate_port() {
    local port="$1"
    validate_no_control_chars "port" "$port"
    local LC_ALL=C
    case "$port" in
        ""|0*|*[!0-9]*)
            die "invalid port '${port}': must be an integer between 1 and 65535"
            ;;
    esac
    if [ "${#port}" -gt 5 ] || [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
        die "invalid port '${port}': must be an integer between 1 and 65535"
    fi
}

validate_abs_path() {
    local label="$1"
    local val="$2"
    local for_systemd="${3:-0}"

    validate_no_control_chars "$label" "$val"
    if [ -z "$val" ]; then
        die "${label} must not be empty"
    fi

    local LC_ALL=C
    case "$val" in
        [[:space:]]*|*[[:space:]])
            die "${label} must not have leading or trailing whitespace"
            ;;
        /*) ;;
        *)
            die "${label} must be an absolute path: ${val}"
            ;;
    esac

    if [ "$for_systemd" -eq 1 ]; then
        case "$val" in
            *\\)
                die "${label} must not end with a trailing backslash in systemd units: ${val}"
                ;;
        esac
    fi
}

resolve_platform() {
    local raw="$1"
    validate_no_control_chars "platform" "$raw"
    case "$raw" in
        systemd|launchd)
            printf '%s' "$raw"
            ;;
        auto)
            local sys
            sys="$(uname -s 2>/dev/null || true)"
            case "$sys" in
                Linux)  printf 'systemd' ;;
                Darwin) printf 'launchd' ;;
                *)
                    die "unsupported host OS '${sys}'; use WSL2 on Windows, or pass --platform systemd|launchd with 'print'"
                    ;;
            esac
            ;;
        *)
            die "invalid --platform '${raw}': expected auto, systemd, or launchd"
            ;;
    esac
}

resolve_home() {
    if [ -z "${HOME:-}" ]; then
        die "HOME environment variable is not set"
    fi
    validate_abs_path "HOME" "$HOME" "$([ "$PLATFORM" = "systemd" ] && echo 1 || echo 0)"
}

resolve_target_path() {
    if [ "$PLATFORM" = "systemd" ]; then
        local cfg_base=""
        if [ -n "${XDG_CONFIG_HOME:-}" ]; then
            validate_no_control_chars "XDG_CONFIG_HOME" "$XDG_CONFIG_HOME"
            case "$XDG_CONFIG_HOME" in
                /*) cfg_base="${XDG_CONFIG_HOME%/}" ;;
            esac
        fi
        if [ -z "$cfg_base" ]; then
            cfg_base="${HOME%/}/.config"
        fi
        printf '%s/systemd/user/%s.service' "$cfg_base" "$SERVICE_ID"
    else
        printf '%s/Library/LaunchAgents/%s.plist' "${HOME%/}" "$SERVICE_ID"
    fi
}

resolve_bin() {
    local require_exec="$1"
    local raw="$OPT_BIN"

    if [ -z "$raw" ]; then
        raw="$(command -v scion 2>/dev/null || true)"
        if [ -z "$raw" ]; then
            die "scion binary not found in PATH; specify --bin <path-to-scion>"
        fi
    fi

    validate_no_control_chars "binary path" "$raw"

    local resolved="$raw"
    case "$resolved" in
        /*) ;;
        *)
            if [ -e "$resolved" ]; then
                local dir base
                dir="$(cd -- "$(dirname -- "$resolved")" && pwd)"
                base="$(basename -- "$resolved")"
                resolved="${dir%/}/${base}"
            else
                die "--bin path must be an absolute path (or an existing file): ${raw}"
            fi
            ;;
    esac

    if [ "$require_exec" -eq 1 ]; then
        if [ ! -f "$resolved" ] || [ ! -x "$resolved" ]; then
            die "scion binary does not exist or is not executable: ${resolved}"
        fi
    fi

    BIN_PATH="$resolved"
}

# Escape literal '%' as '%%' so systemd does not expand unit specifiers.
systemd_escape_specifiers() {
    local s="$1"
    local out=""
    local i len ch
    len="${#s}"
    for ((i = 0; i < len; i++)); do
        ch="${s:i:1}"
        if [ "$ch" = "%" ]; then
            out="${out}%%"
        else
            out="${out}${ch}"
        fi
    done
    printf '%s' "$out"
}

# Quote a single ExecStart= argument per systemd.syntax(7) and systemd.service(5).
systemd_quote_exec_arg() {
    local arg="$1"
    if [ -z "$arg" ]; then
        printf '""'
        return
    fi

    local needs_quote=0
    local i len ch
    len="${#arg}"
    for ((i = 0; i < len; i++)); do
        ch="${arg:i:1}"
        case "$ch" in
            " "|$'\t'|'"'|"'"|"\\"|'$'|'%'|';'|'#')
                needs_quote=1
                break
                ;;
        esac
    done

    if [ "$needs_quote" -eq 0 ]; then
        printf '%s' "$arg"
        return
    fi

    local out='"'
    for ((i = 0; i < len; i++)); do
        ch="${arg:i:1}"
        case "$ch" in
            "\\") out="${out}\\\\" ;;
            '"')  out="${out}\\\"" ;;
            '$')  out="${out}\$\$" ;;
            '%')  out="${out}%%" ;;
            *)    out="${out}${ch}" ;;
        esac
    done
    out="${out}\""
    printf '%s' "$out"
}

# Escape special XML characters for launchd plist <string> values.
xml_escape() {
    local s="$1"
    local out=""
    local i len ch
    len="${#s}"
    for ((i = 0; i < len; i++)); do
        ch="${s:i:1}"
        case "$ch" in
            '&') out="${out}&amp;" ;;
            '<') out="${out}&lt;" ;;
            '>') out="${out}&gt;" ;;
            '"') out="${out}&quot;" ;;
            "'") out="${out}&apos;" ;;
            *)   out="${out}${ch}" ;;
        esac
    done
    printf '%s' "$out"
}

build_cmd_argv() {
    CMD_ARGV=("$BIN_PATH" "server" "start" "--foreground")

    case "$OPT_MODE" in
        full)
            if [ -n "$OPT_PORT" ]; then
                CMD_ARGV+=("--web-port" "$OPT_PORT")
            fi
            ;;
        hub)
            CMD_ARGV+=("--enable-hub" "--enable-web" "--enable-runtime-broker=false")
            if [ -n "$OPT_PORT" ]; then
                CMD_ARGV+=("--web-port" "$OPT_PORT")
            fi
            ;;
        broker)
            CMD_ARGV+=("--enable-runtime-broker" "--enable-hub=false" "--enable-web=false")
            if [ -n "$OPT_PORT" ]; then
                CMD_ARGV+=("--runtime-broker-port" "$OPT_PORT")
            fi
            ;;
        *)
            die "invalid --mode '${OPT_MODE}': expected full, hub, or broker"
            ;;
    esac

    if [ "${#EXTRA_ARGS[@]}" -gt 0 ]; then
        local a
        for a in "${EXTRA_ARGS[@]}"; do
            validate_no_control_chars "--arg" "$a"
            CMD_ARGV+=("$a")
        done
    fi
}

render_systemd_unit() {
    local exec_line=""
    local arg quoted
    for arg in "${CMD_ARGV[@]}"; do
        quoted="$(systemd_quote_exec_arg "$arg")"
        if [ -z "$exec_line" ]; then
            exec_line="$quoted"
        else
            exec_line="${exec_line} ${quoted}"
        fi
    done

    local wd_esc
    wd_esc="$(systemd_escape_specifiers "$HOME")"

    printf '[Unit]\n'
    printf 'Description=Scion Workstation Server\n'
    printf 'After=network.target\n'
    printf '\n'
    printf '[Service]\n'
    printf 'Type=simple\n'
    printf 'WorkingDirectory=%s\n' "$wd_esc"
    if [ -n "$OPT_ENV_FILE" ]; then
        printf 'EnvironmentFile=%s\n' "$(systemd_escape_specifiers "$OPT_ENV_FILE")"
    fi
    printf 'ExecStart=%s\n' "$exec_line"
    if [ -n "$LOG_DIR_RESOLVED" ]; then
        local log_base
        log_base="${LOG_DIR_RESOLVED%/}/${SERVICE_ID}"
        printf 'StandardOutput=append:%s\n' "$(systemd_escape_specifiers "${log_base}.out.log")"
        printf 'StandardError=append:%s\n' "$(systemd_escape_specifiers "${log_base}.err.log")"
    fi
    printf 'Restart=on-failure\n'
    printf 'RestartSec=5\n'
    printf 'KillSignal=SIGTERM\n'
    printf 'TimeoutStopSec=30\n'
    printf '\n'
    printf '[Install]\n'
    printf 'WantedBy=default.target\n'
}

render_launchd_plist() {
    local label_esc wd_esc log_out_esc log_err_esc
    label_esc="$(xml_escape "$SERVICE_ID")"
    wd_esc="$(xml_escape "$HOME")"
    log_out_esc="$(xml_escape "${LOG_DIR_RESOLVED%/}/${SERVICE_ID}.out.log")"
    log_err_esc="$(xml_escape "${LOG_DIR_RESOLVED%/}/${SERVICE_ID}.err.log")"

    printf '<?xml version="1.0" encoding="UTF-8"?>\n'
    printf '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">\n'
    printf '<plist version="1.0">\n'
    printf '<dict>\n'
    printf '    <key>Label</key>\n'
    printf '    <string>%s</string>\n' "$label_esc"
    printf '    <key>ProgramArguments</key>\n'
    printf '    <array>\n'
    local arg
    for arg in "${CMD_ARGV[@]}"; do
        printf '        <string>%s</string>\n' "$(xml_escape "$arg")"
    done
    printf '    </array>\n'
    printf '    <key>WorkingDirectory</key>\n'
    printf '    <string>%s</string>\n' "$wd_esc"
    printf '    <key>RunAtLoad</key>\n'
    printf '    <true/>\n'
    printf '    <key>KeepAlive</key>\n'
    printf '    <dict>\n'
    printf '        <key>SuccessfulExit</key>\n'
    printf '        <false/>\n'
    printf '    </dict>\n'
    printf '    <key>ThrottleInterval</key>\n'
    printf '    <integer>5</integer>\n'
    printf '    <key>StandardOutPath</key>\n'
    printf '    <string>%s</string>\n' "$log_out_esc"
    printf '    <key>StandardErrorPath</key>\n'
    printf '    <string>%s</string>\n' "$log_err_esc"
    printf '</dict>\n'
    printf '</plist>\n'
}

render_service() {
    if [ "$PLATFORM" = "systemd" ]; then
        render_systemd_unit
    else
        render_launchd_plist
    fi
}

check_target_not_symlink_or_dir() {
    local path="$1"
    if [ -L "$path" ]; then
        die "refusing to operate on symlink: ${path}"
    fi
    if [ -d "$path" ]; then
        die "refusing to operate on directory: ${path}"
    fi
}

write_file_atomic_0600() {
    local target_path="$1"
    local content="$2"
    local target_dir base_name tmp_file

    target_dir="$(dirname -- "$target_path")"
    base_name="$(basename -- "$target_path")"

    (
        umask 077
        mkdir -p -- "$target_dir"
    )

    tmp_file="$(umask 077 && mktemp "${target_dir}/.${base_name}.tmp.XXXXXX")"
    TEMP_FILE="$tmp_file"
    chmod 0600 -- "$tmp_file"
    printf '%s\n' "$content" > "$tmp_file"
    mv -f -- "$tmp_file" "$target_path"
    TEMP_FILE=""
}

get_file_mode() {
    local path="$1"
    local mode=""
    if mode="$(stat -c '%04a' "$path" 2>/dev/null)"; then
        printf '%s' "$mode"
    elif mode="$(stat -f '%04Lp' "$path" 2>/dev/null)"; then
        printf '%s' "$mode"
    else
        printf 'unknown'
    fi
}

prepare_render_inputs() {
    local require_exec_bin="$1"

    resolve_bin "$require_exec_bin"

    if [ -n "$OPT_PORT" ]; then
        validate_port "$OPT_PORT"
    fi

    if [ -n "$OPT_ENV_FILE" ]; then
        if [ "$PLATFORM" = "launchd" ]; then
            die "--env-file is only supported on systemd (launchd does not support EnvironmentFile)"
        fi
        validate_abs_path "--env-file" "$OPT_ENV_FILE" 1
    fi

    if [ -n "$OPT_LOG_DIR" ]; then
        validate_abs_path "--log-dir" "$OPT_LOG_DIR" "$([ "$PLATFORM" = "systemd" ] && echo 1 || echo 0)"
        LOG_DIR_RESOLVED="$OPT_LOG_DIR"
    elif [ "$PLATFORM" = "launchd" ]; then
        LOG_DIR_RESOLVED="${HOME%/}/.scion/logs"
    else
        LOG_DIR_RESOLVED=""
    fi

    build_cmd_argv
}

cmd_print() {
    prepare_render_inputs 0
    render_service
}

cmd_install() {
    local require_exec=1
    if [ "$OPT_DRY_RUN" -eq 1 ]; then
        require_exec=0
    fi
    prepare_render_inputs "$require_exec"

    local rendered
    rendered="$(render_service)"

    if [ "$OPT_DRY_RUN" -eq 1 ]; then
        printf '[dry-run] Would write service file (mode 0600): %s\n' "$TARGET_PATH"
        if [ -n "$LOG_DIR_RESOLVED" ]; then
            printf '[dry-run] Would ensure log directory exists: %s\n' "$LOG_DIR_RESOLVED"
        fi
        if [ "$OPT_NO_START" -eq 0 ]; then
            if [ "$PLATFORM" = "systemd" ]; then
                printf '[dry-run] Would run: systemctl --user daemon-reload\n'
                printf '[dry-run] Would run: systemctl --user enable --now %s.service\n' "$SERVICE_ID"
            else
                local uid domain
                uid="$(id -u)"
                domain="gui/${uid}"
                printf '[dry-run] Would run: launchctl enable %s/%s\n' "$domain" "$SERVICE_ID"
                printf '[dry-run] Would run: launchctl bootout %s/%s (best-effort)\n' "$domain" "$SERVICE_ID"
                printf '[dry-run] Would run: launchctl bootstrap %s %s\n' "$domain" "$TARGET_PATH"
            fi
        fi
        printf -- '--- rendered service definition ---\n'
        printf '%s\n' "$rendered"
        return 0
    fi

    check_target_not_symlink_or_dir "$TARGET_PATH"

    if [ "$OPT_NO_START" -eq 0 ]; then
        if [ "$PLATFORM" = "systemd" ]; then
            command -v systemctl >/dev/null 2>&1 || die "systemctl not found in PATH (use --no-start to write the unit without activating)"
        else
            command -v launchctl >/dev/null 2>&1 || die "launchctl not found in PATH (use --no-start to write the plist without activating)"
        fi
    fi

    local existed=0
    if [ -e "$TARGET_PATH" ]; then
        existed=1
    fi

    if [ -n "$LOG_DIR_RESOLVED" ]; then
        (
            umask 077
            mkdir -p -- "$LOG_DIR_RESOLVED"
        )
    fi

    write_file_atomic_0600 "$TARGET_PATH" "$rendered"
    if [ "$existed" -eq 1 ]; then
        printf 'Updated %s service file: %s (mode 0600)\n' "$PLATFORM" "$TARGET_PATH"
    else
        printf 'Installed %s service file: %s (mode 0600)\n' "$PLATFORM" "$TARGET_PATH"
    fi

    if [ "$OPT_NO_START" -eq 1 ]; then
        printf '\nService was not started (--no-start). Activate manually with:\n'
        if [ "$PLATFORM" = "systemd" ]; then
            printf '  systemctl --user daemon-reload\n'
            printf '  systemctl --user enable --now %s.service\n' "$SERVICE_ID"
        else
            local uid
            uid="$(id -u)"
            printf '  launchctl bootstrap gui/%s %s\n' "$uid" "$TARGET_PATH"
        fi
        return 0
    fi

    if [ "$PLATFORM" = "systemd" ]; then
        local unit_file="${SERVICE_ID}.service"
        systemctl --user daemon-reload
        systemctl --user enable --now "$unit_file"
        if [ "$existed" -eq 1 ]; then
            systemctl --user restart "$unit_file"
        fi
        printf 'Enabled and started %s\n' "$unit_file"
        printf 'Logs: journalctl --user -u %s -f\n' "$unit_file"
    else
        local uid domain service_target attempt booted
        uid="$(id -u)"
        domain="gui/${uid}"
        service_target="${domain}/${SERVICE_ID}"

        launchctl enable "$service_target" >/dev/null 2>&1 || true
        launchctl bootout "$service_target" >/dev/null 2>&1 || true

        booted=0
        for attempt in 1 2 3; do
            if launchctl bootstrap "$domain" "$TARGET_PATH"; then
                booted=1
                break
            fi
            if [ "$attempt" -lt 3 ]; then
                sleep 1
            fi
        done
        if [ "$booted" -ne 1 ]; then
            die "launchctl bootstrap ${domain} ${TARGET_PATH} failed"
        fi
        printf 'Loaded and started %s (%s)\n' "$SERVICE_ID" "$domain"
        printf 'Logs: %s/%s.out.log\n' "${LOG_DIR_RESOLVED%/}" "$SERVICE_ID"
    fi
}

cmd_uninstall() {
    check_target_not_symlink_or_dir "$TARGET_PATH"

    if [ ! -e "$TARGET_PATH" ]; then
        printf 'Service file is not installed: %s\n' "$TARGET_PATH"
        return 0
    fi

    if [ "$OPT_DRY_RUN" -eq 1 ]; then
        if [ "$PLATFORM" = "systemd" ]; then
            printf '[dry-run] Would run: systemctl --user disable --now %s.service\n' "$SERVICE_ID"
            printf '[dry-run] Would remove: %s\n' "$TARGET_PATH"
            printf '[dry-run] Would run: systemctl --user daemon-reload\n'
        else
            local uid
            uid="$(id -u)"
            printf '[dry-run] Would run: launchctl bootout gui/%s/%s\n' "$uid" "$SERVICE_ID"
            printf '[dry-run] Would remove: %s\n' "$TARGET_PATH"
        fi
        return 0
    fi

    if [ "$PLATFORM" = "systemd" ]; then
        local unit_file="${SERVICE_ID}.service"
        if command -v systemctl >/dev/null 2>&1; then
            if ! systemctl --user disable --now "$unit_file" >/dev/null 2>&1; then
                warn "systemctl --user disable --now ${unit_file} returned non-zero (continuing removal)"
            fi
        else
            warn "systemctl not found in PATH; removing unit file only"
        fi
        rm -f -- "$TARGET_PATH"
        if command -v systemctl >/dev/null 2>&1; then
            systemctl --user daemon-reload >/dev/null 2>&1 || warn "systemctl --user daemon-reload failed"
        fi
    else
        local uid service_target rc
        uid="$(id -u)"
        service_target="gui/${uid}/${SERVICE_ID}"
        if command -v launchctl >/dev/null 2>&1; then
            rc=0
            launchctl bootout "$service_target" >/dev/null 2>&1 || rc=$?
            if [ "$rc" -ne 0 ] && [ "$rc" -ne 3 ] && [ "$rc" -ne 113 ]; then
                warn "launchctl bootout ${service_target} exited ${rc} (continuing removal)"
            fi
        else
            warn "launchctl not found in PATH; removing plist file only"
        fi
        rm -f -- "$TARGET_PATH"
    fi

    printf 'Removed %s service file: %s\n' "$PLATFORM" "$TARGET_PATH"
}

cmd_status() {
    check_target_not_symlink_or_dir "$TARGET_PATH"

    local display_name installed_str enabled_state active_state
    if [ "$PLATFORM" = "systemd" ]; then
        display_name="${SERVICE_ID}.service"
    else
        display_name="$SERVICE_ID"
    fi

    if [ -f "$TARGET_PATH" ]; then
        installed_str="yes (mode $(get_file_mode "$TARGET_PATH"))"
    else
        installed_str="no"
    fi

    enabled_state="unknown"
    active_state="unknown"

    if [ "$PLATFORM" = "systemd" ]; then
        if command -v systemctl >/dev/null 2>&1; then
            local en_raw act_raw en_out act_out
            en_raw="$(systemctl --user is-enabled "$display_name" 2>/dev/null || true)"
            act_raw="$(systemctl --user is-active "$display_name" 2>/dev/null || true)"
            en_out="${en_raw%%$'\n'*}"
            act_out="${act_raw%%$'\n'*}"
            if [ -n "$en_out" ]; then
                enabled_state="$en_out"
            else
                enabled_state="unavailable"
            fi
            if [ -n "$act_out" ]; then
                active_state="$act_out"
            else
                active_state="unavailable"
            fi
        else
            enabled_state="unavailable (systemctl not found)"
            active_state="unavailable (systemctl not found)"
        fi
    else
        if command -v launchctl >/dev/null 2>&1; then
            local uid service_target out rc
            uid="$(id -u)"
            service_target="gui/${uid}/${SERVICE_ID}"
            rc=0
            out="$(launchctl print "$service_target" 2>&1)" || rc=$?
            if [ "$rc" -eq 0 ]; then
                enabled_state="enabled"
                local state_line
                state_line="$(grep -m 1 -E '^[[:space:]]*state =' <<< "$out" || true)"
                case "$state_line" in
                    *"= running"*)     active_state="active" ;;
                    *"= waiting"*)     active_state="loaded" ;;
                    *"= not running"*) active_state="inactive" ;;
                    *)                 active_state="loaded" ;;
                esac
            elif [ "$rc" -eq 3 ] || [ "$rc" -eq 113 ]; then
                enabled_state="not-loaded"
                active_state="inactive"
            else
                case "$out" in
                    *"Could not find service"*|*"No such process"*)
                        enabled_state="not-loaded"
                        active_state="inactive"
                        ;;
                    *)
                        enabled_state="unavailable"
                        active_state="unavailable"
                        ;;
                esac
            fi
        else
            enabled_state="unavailable (launchctl not found)"
            active_state="unavailable (launchctl not found)"
        fi
    fi

    printf 'Platform:  %s\n' "$PLATFORM"
    printf 'Name:      %s\n' "$display_name"
    printf 'Path:      %s\n' "$TARGET_PATH"
    printf 'Installed: %s\n' "$installed_str"
    printf 'Enabled:   %s\n' "$enabled_state"
    printf 'Active:    %s\n' "$active_state"
}

parse_args() {
    if [ "$#" -eq 0 ]; then
        usage >&2
        exit 1
    fi

    while [ "$#" -gt 0 ]; do
        case "$1" in
            -h|--help)
                usage
                exit 0
                ;;
            install|uninstall|status|print)
                if [ -n "$COMMAND" ]; then
                    die "unexpected extra command '$1' (already saw '${COMMAND}')"
                fi
                COMMAND="$1"
                shift
                ;;
            --platform)
                [ "$#" -ge 2 ] || die "--platform requires a value"
                OPT_PLATFORM="$2"
                shift 2
                ;;
            --platform=*)
                OPT_PLATFORM="${1#*=}"
                shift
                ;;
            --name)
                [ "$#" -ge 2 ] || die "--name requires a value"
                OPT_NAME="$2"
                shift 2
                ;;
            --name=*)
                OPT_NAME="${1#*=}"
                shift
                ;;
            --bin)
                [ "$#" -ge 2 ] || die "--bin requires a value"
                OPT_BIN="$2"
                shift 2
                ;;
            --bin=*)
                OPT_BIN="${1#*=}"
                shift
                ;;
            --mode)
                [ "$#" -ge 2 ] || die "--mode requires a value"
                OPT_MODE="$2"
                shift 2
                ;;
            --mode=*)
                OPT_MODE="${1#*=}"
                shift
                ;;
            --port)
                [ "$#" -ge 2 ] || die "--port requires a value"
                OPT_PORT="$2"
                shift 2
                ;;
            --port=*)
                OPT_PORT="${1#*=}"
                shift
                ;;
            --env-file)
                [ "$#" -ge 2 ] || die "--env-file requires a value"
                OPT_ENV_FILE="$2"
                shift 2
                ;;
            --env-file=*)
                OPT_ENV_FILE="${1#*=}"
                shift
                ;;
            --log-dir)
                [ "$#" -ge 2 ] || die "--log-dir requires a value"
                OPT_LOG_DIR="$2"
                shift 2
                ;;
            --log-dir=*)
                OPT_LOG_DIR="${1#*=}"
                shift
                ;;
            --arg)
                [ "$#" -ge 2 ] || die "--arg requires a value"
                EXTRA_ARGS+=("$2")
                shift 2
                ;;
            --arg=*)
                EXTRA_ARGS+=("${1#*=}")
                shift
                ;;
            --dry-run)
                OPT_DRY_RUN=1
                shift
                ;;
            --no-start)
                OPT_NO_START=1
                shift
                ;;
            *)
                die "unknown argument: $1 (run '${SCRIPT_NAME} --help' for usage)"
                ;;
        esac
    done

    if [ -z "$COMMAND" ]; then
        die "missing command: expected install, uninstall, status, or print (run '${SCRIPT_NAME} --help' for usage)"
    fi
}

main() {
    parse_args "$@"

    PLATFORM="$(resolve_platform "$OPT_PLATFORM")"
    resolve_home
    SERVICE_ID="$(validate_service_name "$OPT_NAME" "$PLATFORM")"
    TARGET_PATH="$(resolve_target_path)"

    case "$COMMAND" in
        print)     cmd_print ;;
        install)   cmd_install ;;
        uninstall) cmd_uninstall ;;
        status)    cmd_status ;;
        *)         die "unknown command: ${COMMAND}" ;;
    esac
}

main "$@"
