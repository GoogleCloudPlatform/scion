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

# scripts/starter-hub/gce-start-hub.sh - Build and start Scion Hub on GCE with Caddy Reverse Proxy
#
# Usage: scripts/starter-hub/gce-start-hub.sh [--full] [--no-tls] [--no-plugins]
#            [--reset-db] [--branch <branch>] [--insecure-health-check]
#
#   Default (fast): pull → build (web, scion, broker plugins) → restart → health check
#   --full:         Also uploads config files, installs Caddy, updates systemd/Caddy.
#                   The settings.yaml it writes sets image_registry to
#                   IMAGE_REGISTRY (default localhost/scion, see hub-config.sh);
#                   SCION_IMAGE_REGISTRY in hub.env takes precedence. This
#                   script does not build agent images (see hub-config.sh).
#                   With ENABLE_GKE=true a loopback registry is refused.
#   --no-tls:       Skip the Caddy/TLS step, for a hub behind an upstream TLS
#                   terminator (env: SKIP_TLS=true). The base URL that takes
#                   effect (SCION_SERVER_BASE_URL in hub.env if it sets one,
#                   which must then agree with HUB_BASE_URL if that is set,
#                   else HUB_BASE_URL) must be that terminator's https:// URL;
#                   the script stops before doing anything otherwise, because
#                   the hub refuses to start
#                   with an http base URL on a non-loopback listener (OAuth
#                   callbacks and session cookies would cross the network
#                   unencrypted). No Caddyfile is written, Caddy is not
#                   installed or restarted, and the HTTPS health check is
#                   skipped; the on-VM check still runs. gce-certs.sh is not
#                   run in this mode, so nothing creates a DNS record for the
#                   terminator's name.
#   --no-plugins:   Skip building and installing broker plugin binaries
#                   (env: SKIP_PLUGINS=true).
#   --reset-db:     Deletes the hub database before starting (works in both modes)
#   --branch <b>:   Checkout and build from a specific branch (default: current branch)
#   --insecure-health-check:
#                   Do not verify the TLS certificate in the final HTTPS health
#                   check (env: HEALTH_CHECK_INSECURE=true). Only for a
#                   self-signed or test certificate. By default the check
#                   verifies the certificate and fails if it is not valid.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hub-config.sh
source "${SCRIPT_DIR}/hub-config.sh"

DOMAIN="${HUB_DOMAIN}"
RESET_DB=false
FULL_DEPLOY=false
BRANCH=""
SKIP_PLUGINS="${SKIP_PLUGINS:-false}"
HEALTH_CHECK_INSECURE="${HEALTH_CHECK_INSECURE:-false}"
USAGE="Usage: $0 [--full] [--no-tls] [--no-plugins] [--reset-db] [--branch <branch>] [--insecure-health-check]"

# --- Timing & Reporting Helpers ---

STEP_NUM=0
TOTAL_STEPS=0
STEP_START=0
declare -a STEP_NAMES=()
declare -a STEP_TIMES=()

step() {
    local now=$SECONDS
    # Record elapsed time for the previous step
    if (( STEP_NUM > 0 )); then
        STEP_TIMES+=( $(( now - STEP_START )) )
    fi
    STEP_NUM=$(( STEP_NUM + 1 ))
    STEP_START=$now
    STEP_NAMES+=( "$1" )
    echo ""
    echo "==> [${STEP_NUM}/${TOTAL_STEPS}] $1"
}

substep() {
    echo "  -> $1"
}

print_summary() {
    local now=$SECONDS
    # Capture final step time
    if (( STEP_NUM > 0 )); then
        STEP_TIMES+=( $(( now - STEP_START )) )
    fi
    local total=$SECONDS
    echo ""
    echo "=== Deploy completed in ${total}s ==="
    for i in "${!STEP_NAMES[@]}"; do
        printf "  %-34s %3ss\n" "${STEP_NAMES[$i]}" "${STEP_TIMES[$i]}"
    done
}

# --- Argument Parsing ---

while [[ $# -gt 0 ]]; do
    case $1 in
        --reset-db)
            RESET_DB=true
            shift
            ;;
        --full)
            FULL_DEPLOY=true
            shift
            ;;
        --no-tls)
            SKIP_TLS=true
            shift
            ;;
        --no-plugins)
            SKIP_PLUGINS=true
            shift
            ;;
        --insecure-health-check)
            HEALTH_CHECK_INSECURE=true
            shift
            ;;
        --branch)
            BRANCH="$2"
            shift 2
            ;;
        -h|--help)
            sed -n '/^# Usage:/,/^$/p' "$0" | sed 's/^# \{0,1\}//'
            exit 0
            ;;
        *)
            echo "Unknown option: $1"
            echo "$USAGE"
            exit 1
            ;;
    esac
done

if [[ "${SKIP_PLUGINS}" != "true" && "${SKIP_PLUGINS}" != "false" ]]; then
    echo "Error: SKIP_PLUGINS must be 'true' or 'false' (got '${SKIP_PLUGINS}')." >&2
    exit 1
fi

# Public base URL (SCION_SERVER_BASE_URL in the unit): the OAuth redirect
# base and the URL dispatched to agents.
if [[ "${SKIP_TLS}" == "true" ]]; then
    # Without Caddy the hub needs the https:// URL of an upstream TLS
    # terminator; checks the value that takes effect (hub.env included).
    require_no_tls_https_base_url
else
    HUB_BASE_URL="${HUB_BASE_URL:-https://${HUB_DOMAIN}}"
fi

if [[ -z "$PROJECT_ID" ]]; then
    echo "Error: PROJECT_ID is not set and could not be determined from gcloud config."
    exit 1
fi

require_non_service_ssh_user

# IMAGE_REGISTRY (hub-config.sh) is written into settings.yaml (--full) as a
# quoted YAML string, so it must be a plain registry path. With ENABLE_GKE=true
# the registry that takes effect must not be a loopback address.
TRUSTED_PROXIES_LIST=()
PUBLIC_INGRESS_DISABLED_LIST=()
if $FULL_DEPLOY; then
    if ! registry_is_valid "${IMAGE_REGISTRY}"; then
        echo "Error: IMAGE_REGISTRY '${IMAGE_REGISTRY}' is not a registry path (for example localhost/scion or us-docker.pkg.dev/<project>/<repo>)." >&2
        exit 1
    fi
    require_gke_reachable_registry

    if [[ -n "${HUB_PUBLIC_INGRESS_URL}" ]]; then
        if ! public_ingress_url_is_valid "${HUB_PUBLIC_INGRESS_URL}"; then
            echo "Error: HUB_PUBLIC_INGRESS_URL '${HUB_PUBLIC_INGRESS_URL}' must be an origin-only https:// URL (e.g., https://public.example.com) with no path, query, or whitespace." >&2
            exit 1
        fi
    fi

    if [[ -n "${HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES}" ]]; then
        if [[ "${HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES}" == *$'\n'* || "${HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES}" == *$'\r'* ]]; then
            echo "Error: HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES must be a single comma-separated line (newlines are not allowed)." >&2
            exit 1
        fi
        IFS=',' read -r -a _raw_cats <<< "${HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES}"
        for _cat in "${_raw_cats[@]}"; do
            _cat="${_cat#"${_cat%%[![:space:]]*}"}"
            _cat="${_cat%"${_cat##*[![:space:]]}"}"
            [[ -z "${_cat}" ]] && continue
            if ! public_ingress_category_is_valid "${_cat}"; then
                echo "Error: HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES contains invalid category '${_cat}' (expected lowercase identifier such as 'oidc')." >&2
                exit 1
            fi
            PUBLIC_INGRESS_DISABLED_LIST+=("${_cat}")
        done
    fi

    if [[ -n "${HUB_TRUSTED_PROXIES}" ]]; then
        if [[ "${HUB_TRUSTED_PROXIES}" == *$'\n'* || "${HUB_TRUSTED_PROXIES}" == *$'\r'* ]]; then
            echo "Error: HUB_TRUSTED_PROXIES must be a single comma-separated line (newlines are not allowed)." >&2
            exit 1
        fi
        IFS=',' read -r -a _raw_proxies <<< "${HUB_TRUSTED_PROXIES}"
        for _proxy in "${_raw_proxies[@]}"; do
            _proxy="${_proxy#"${_proxy%%[![:space:]]*}"}"
            _proxy="${_proxy%"${_proxy##*[![:space:]]}"}"
            [[ -z "${_proxy}" ]] && continue
            if ! trusted_proxy_entry_is_valid "${_proxy}"; then
                echo "Error: HUB_TRUSTED_PROXIES contains invalid entry '${_proxy}' (expected IP or CIDR such as '10.128.0.0/20')." >&2
                exit 1
            fi
            TRUSTED_PROXIES_LIST+=("${_proxy}")
        done
    fi
fi

# Compute total steps based on mode
if $FULL_DEPLOY; then
    TOTAL_STEPS=3  # upload, remote-session, remote-health
    echo "=== Full Deploy: Scion Hub on ${INSTANCE_NAME} ==="
else
    TOTAL_STEPS=2  # remote-session, remote-health
    echo "=== Fast Deploy: Scion Hub on ${INSTANCE_NAME} ==="
fi

# --- Step: Upload config files (full mode only) ---

if $FULL_DEPLOY; then
    step "Uploading config files..."

    # Prepare all temp files locally
    UPLOAD_DIR=$(mktemp -d)
    trap '[ -n "${UPLOAD_DIR:-}" ] && rm -rf "$UPLOAD_DIR"' EXIT

    # hub.env
    HAS_HUB_ENV=false
    if [ -f "${HUB_ENV_FILE}" ]; then
        cp "${HUB_ENV_FILE}" "$UPLOAD_DIR/hub.env"
        HAS_HUB_ENV=true
        substep "Prepared hub.env"
    fi

    # settings.yaml
    if [[ "${ENABLE_GKE}" == "true" ]]; then
        BROKER_INSTANCES_YAML=$'  broker:\n    instances:\n      - key: gke\n        name: GKE\n        runtime_target:\n          type: kubernetes\n          gke: true\n'
    else
        BROKER_INSTANCES_YAML=$'  broker:\n    instances:\n      - key: local-docker\n        name: Local Docker\n        runtime_target:\n          type: docker\n'
    fi
    SERVER_EXTRA_YAML=""
    if (( ${#TRUSTED_PROXIES_LIST[@]} > 0 )); then
        SERVER_EXTRA_YAML+=$'  trusted_proxies:\n'
        for _proxy in "${TRUSTED_PROXIES_LIST[@]}"; do
            SERVER_EXTRA_YAML+="    - \"${_proxy}\""$'\n'
        done
    fi
    if [[ -n "${HUB_PUBLIC_INGRESS_URL}" ]] || (( ${#PUBLIC_INGRESS_DISABLED_LIST[@]} > 0 )); then
        SERVER_EXTRA_YAML+=$'  hub:\n'
        SERVER_EXTRA_YAML+=$'    public_ingress:\n'
        if [[ -n "${HUB_PUBLIC_INGRESS_URL}" ]]; then
            SERVER_EXTRA_YAML+="      url: \"${HUB_PUBLIC_INGRESS_URL}\""$'\n'
        fi
        if (( ${#PUBLIC_INGRESS_DISABLED_LIST[@]} > 0 )); then
            SERVER_EXTRA_YAML+=$'      disabled_categories:\n'
            for _cat in "${PUBLIC_INGRESS_DISABLED_LIST[@]}"; do
                SERVER_EXTRA_YAML+="        - \"${_cat}\""$'\n'
            done
        fi
    fi

    cat <<SETTINGS_EOF > "$UPLOAD_DIR/scion-settings.yaml"
schema_version: "1"
# Registry the runtime broker pulls agent images from; the Hub does not start
# its broker without one. SCION_IMAGE_REGISTRY in hub.env takes precedence.
image_registry: "${IMAGE_REGISTRY}"
server:
  mode: production
${BROKER_INSTANCES_YAML}${SERVER_EXTRA_YAML}telemetry:
  enabled: true
  cloud:
    enabled: true
    provider: "gcp"
    # Project the hub queries for the metrics dashboard
    gcp_project_id: "${PROJECT_ID}"
    endpoint: "cloudtrace.googleapis.com:443"
    protocol: "grpc"
    batch:
      max_size: 256
      timeout: "5s"
  local:
    enabled: true
  filter:
    events:
      exclude:
        - "agent.user.prompt"
    attributes:
      redact:
        - "prompt"
        - "user.email"
        - "tool_output"
        - "tool_input"
      hash:
        - "session_id"
SETTINGS_EOF
    substep "Prepared settings.yaml"
    if registry_is_loopback "$(effective_image_registry)"; then
        substep "Note: agent images come from $(effective_image_registry) on the VM. This script does not build them; see image-build/README.md, or set SCION_IMAGE_REGISTRY in hub.env."
    fi

    # Merge helper, run right before the file is installed. Uploaded next to
    # the other config files and lands in /tmp on the instance.
    cp "${SCRIPT_DIR}/merge-settings.py" "$UPLOAD_DIR/scion-merge-settings.py"

    # Root-owned helper that validates and installs /home/scion/scion/scion.rebuild.
    cp "${SCRIPT_DIR}/scion-install-rebuild.sh" "$UPLOAD_DIR/scion-install-rebuild.sh"

    # systemd service file, rendered from scion-hub.service.tmpl. Rebuild
    # from git compares the installed unit against that template, so the
    # unit text lives only there. Lines starting with ## are template notes.
    # The runtime broker is always enabled for combo hub-broker mode; the
    # runtime (docker vs kubernetes) is controlled by settings.yaml.
    # Replacements are quoted so "&" in a value stays literal under bash
    # 5.2 patsub_replacement; keep this unquoted-assignment form.
    UNIT_TEXT="$(grep -v '^##' "${SCRIPT_DIR}/scion-hub.service.tmpl")"
    UNIT_TEXT=${UNIT_TEXT//@REPO_DIR@/"${REPO_DIR}"}
    UNIT_TEXT=${UNIT_TEXT//@SCION_BIN@/"${SCION_BIN}"}
    UNIT_TEXT=${UNIT_TEXT//@HUB_BASE_URL@/"${HUB_BASE_URL}"}
    printf '%s\n' "${UNIT_TEXT}" > "$UPLOAD_DIR/scion-hub.service"
    substep "Prepared systemd unit file"

    # Caddyfile
    if [[ "${SKIP_TLS}" == "true" ]]; then
        substep "Skipping Caddyfile (--no-tls)"
    else
        cat <<EOF > "$UPLOAD_DIR/Caddyfile"
${HUB_DOMAIN} {
    # In combined mode, Hub API and Web UI are served on a single port
    reverse_proxy localhost:8080
    tls /etc/letsencrypt/live/${CERT_DOMAIN}/fullchain.pem /etc/letsencrypt/live/${CERT_DOMAIN}/privkey.pem
}
EOF
        substep "Prepared Caddyfile"
    fi

    # Upload all config files to /tmp/ on the instance; they are placed into
    # their final locations at the start of the main remote SSH session.
    substep "Uploading files to instance..."
    gcloud compute scp "$UPLOAD_DIR"/* "${SSH_TARGET}:/tmp/" --zone="${ZONE}"

    substep "Files uploaded to instance"
fi

# --- Remote: Pull, Build, Restart, Health Check (single SSH session) ---

# Build the conditional full-deploy remote commands
FULL_REMOTE_COMMANDS=""
if $FULL_DEPLOY; then
    # Place uploaded config files (hub.env + settings.yaml) at the start of the remote session
    # to avoid a separate SSH call just for file placement.
    PLACE_HUB_ENV=""
    if $HAS_HUB_ENV; then
        PLACE_HUB_ENV='
        sudo mv /tmp/hub.env /home/scion/.scion/hub.env
        sudo chown scion:scion /home/scion/.scion/hub.env
        sudo chmod 600 /home/scion/.scion/hub.env
        echo "  -> Installed hub.env"'
    fi

    # shellcheck disable=SC2016 # remote script: $vars must expand on the remote host, not locally
    FULL_REMOTE_COMMANDS='
    # Place uploaded config files
    echo ""
    echo "==> Placing config files..."
    cleanup_uploaded_settings() {
        sudo rm -f /tmp/scion-settings.yaml /tmp/scion-merge-settings.py
        if [ -n "${MERGED_SETTINGS:-}" ]; then
            sudo rm -f "$MERGED_SETTINGS"
        fi
    }
    sudo mkdir -p /home/scion/.scion
    sudo chown scion:scion /home/scion/.scion
    '"${PLACE_HUB_ENV}"'
    # The settings.yaml generated above only holds the keys this script manages.
    # Installing it over an existing file silently drops everything else, so on
    # an update merge into the existing file and keep sections we do not own
    # (broker plugin config, message_broker, ...). --reset-db and fresh
    # instances start from the generated file (with a 0600 backup on --reset-db).
    SETTINGS_PATH=/home/scion/.scion/settings.yaml
    if [ "$RESET_DB" != "true" ] && sudo test -s "$SETTINGS_PATH"; then
        if ! sudo python3 -c "import yaml" >/dev/null 2>&1; then
            echo "  -> Installing python3-yaml for the settings merge..."
            sudo apt-get update -qq || true
            sudo apt-get install -y -qq python3-yaml || true
        fi
        if ! sudo python3 -c "import yaml" >/dev/null 2>&1; then
            cleanup_uploaded_settings
            echo "  -> WARNING: settings.yaml NOT updated (merge failed: python3-yaml is not installed and could not be installed); fix and re-run" >&2
            exit 1
        fi
        MERGED_SETTINGS=$(sudo mktemp "${SETTINGS_PATH}.XXXXXX")
        if MERGE_OUT=$(sudo python3 /tmp/scion-merge-settings.py "$SETTINGS_PATH" /tmp/scion-settings.yaml "$MERGED_SETTINGS" 2>&1); then
            if [ -n "$MERGE_OUT" ]; then
                echo "  -> $MERGE_OUT"
            fi
            sudo chmod 0600 "$MERGED_SETTINGS"
            sudo chown scion:scion "$MERGED_SETTINGS"
            sudo mv -f "$MERGED_SETTINGS" "$SETTINGS_PATH"
            MERGED_SETTINGS=""
            echo "  -> Merged and installed settings.yaml"
        else
            cleanup_uploaded_settings
            MERGED_SETTINGS=""
            echo "  -> WARNING: settings.yaml NOT updated (merge failed: ${MERGE_OUT:-unknown error}); fix and re-run" >&2
            exit 1
        fi
    else
        if [ "$RESET_DB" = "true" ] && sudo test -s "$SETTINGS_PATH"; then
            BACKUP_PATH="${SETTINGS_PATH}.bak.$(date +%s)"
            sudo install -m 0600 -o scion -g scion "$SETTINGS_PATH" "$BACKUP_PATH"
            echo "  -> Backed up existing settings.yaml to ${BACKUP_PATH} (--reset-db)"
        fi
        sudo install -m 0600 -o scion -g scion /tmp/scion-settings.yaml "$SETTINGS_PATH"
        echo "  -> Installed settings.yaml"
    fi
    cleanup_uploaded_settings

    # Ensure all build/runtime dependencies are present (cloud-init may have failed or not finished)
    NEED_APT_UPDATE=false
    for cmd in make curl git node certbot; do
        if ! command -v "$cmd" &>/dev/null; then
            NEED_APT_UPDATE=true
            break
        fi
    done
    if $NEED_APT_UPDATE; then
        echo "  -> Installing missing dependencies..."
        sudo apt-get update
    fi
    if ! command -v make &>/dev/null; then
        sudo apt-get install -y make build-essential
    fi
    if ! command -v node &>/dev/null; then
        echo "  -> Installing Node.js..."
        curl -fsSL https://deb.nodesource.com/setup_20.x | sudo bash -
        sudo apt-get install -y nodejs
    fi
    if [ ! -d /usr/local/go ]; then
        echo "  -> Installing Go..."
        curl -L https://go.dev/dl/go1.26.11.linux-amd64.tar.gz -o /tmp/go.tar.gz
        sudo tar -C /usr/local -xzf /tmp/go.tar.gz
        sudo ln -sf /usr/local/go/bin/go /usr/bin/go
        sudo ln -sf /usr/local/go/bin/gofmt /usr/bin/gofmt
    fi
    if ! command -v certbot &>/dev/null; then
        echo "  -> Installing certbot..."
        sudo apt-get install -y certbot python3-certbot-dns-google
    fi
    if ! command -v docker &>/dev/null; then
        echo "  -> Installing Docker..."
        sudo mkdir -p /etc/apt/keyrings
        if [ ! -f /etc/apt/keyrings/docker.gpg ]; then
            curl -fsSL https://download.docker.com/linux/ubuntu/gpg | sudo gpg --dearmor -o /etc/apt/keyrings/docker.gpg
        fi
        if [ ! -f /etc/apt/sources.list.d/docker.list ]; then
            echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu $(lsb_release -cs) stable" | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null
        fi
        sudo apt-get update
        sudo apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin
        sudo systemctl enable docker
        sudo systemctl start docker
        # Add scion user to docker group
        if id scion &>/dev/null; then
            sudo usermod -aG docker scion
        fi
    fi

    # Install Caddy if missing (skipped with --no-tls)
    if [ "$SKIP_TLS" = "true" ]; then
        echo "  -> Skipping Caddy install (--no-tls)"
    elif ! command -v caddy &>/dev/null; then
        echo "  -> Installing Caddy..."
        sudo apt-get install -y apt-transport-https curl
        if [ ! -f /usr/share/keyrings/caddy-stable-archive-keyring.gpg ]; then
            curl -1sLf "https://dl.cloudsmith.io/public/caddy/stable/gpg.key" | sudo gpg --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
        fi
        if [ ! -f /etc/apt/sources.list.d/caddy-stable.list ]; then
            curl -1sLf "https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt" | sudo tee /etc/apt/sources.list.d/caddy-stable.list
        fi
        sudo apt-get update
        sudo apt-get install -y caddy
    else
        echo "  -> Caddy already installed"
    fi
'
fi

FULL_POST_INSTALL_COMMANDS=""
if $FULL_DEPLOY; then
    # shellcheck disable=SC2016 # remote script: $vars must expand on the remote host, not locally
    FULL_POST_INSTALL_COMMANDS='
    # Update systemd unit file if changed (or if ownership/mode drifted from root:root 0644)
    echo ""
    echo "==> Installing infrastructure config..."
    if ! diff -q /tmp/scion-hub.service /etc/systemd/system/scion-hub.service >/dev/null 2>&1; then
        sudo install -o root -g root -m 0644 /tmp/scion-hub.service /etc/systemd/system/scion-hub.service
        rm -f /tmp/scion-hub.service
        echo "  -> Systemd unit file updated, reloading daemon..."
        sudo systemctl daemon-reload
    elif [ "$(sudo stat -c "%u:%g:%a" /etc/systemd/system/scion-hub.service 2>/dev/null || true)" != "0:0:644" ]; then
        sudo install -o root -g root -m 0644 /tmp/scion-hub.service /etc/systemd/system/scion-hub.service
        rm -f /tmp/scion-hub.service
        echo "  -> Systemd unit file ownership/permissions repaired (root:root 0644)"
    else
        rm -f /tmp/scion-hub.service
        echo "  -> Systemd unit file unchanged"
    fi

    # Install the root-owned rebuild helper and sudoers rules for the
    # "Rebuild Server from Git" and binary update maintenance tasks.
    # Invariant: scion-hub.service runs as User=scion and must never run as root.
    # The scion service user needs elevated privileges for two operations:
    #   1. Installing the rebuilt binary into /usr/local/bin/scion via a
    #      root-owned helper that validates the source is a regular, non-symlink
    #      file owned by scion before copying it
    #   2. Restarting the scion-hub systemd service
    # Each rule is scoped to the exact command used by the executor.
    REBUILD_HELPER="/usr/local/libexec/scion/scion-install-rebuild.sh"
    sudo install -d -m 0755 -o root -g root /usr/local/libexec/scion
    if ! diff -q /tmp/scion-install-rebuild.sh "$REBUILD_HELPER" >/dev/null 2>&1; then
        sudo install -m 0755 -o root -g root /tmp/scion-install-rebuild.sh "$REBUILD_HELPER"
        echo "  -> Rebuild install helper installed at ${REBUILD_HELPER}"
    else
        echo "  -> Rebuild install helper unchanged"
    fi
    sudo rm -f /tmp/scion-install-rebuild.sh

    SUDOERS_RULE="/etc/sudoers.d/scion-rebuild-server"
    cat > /tmp/scion-rebuild-server <<SUDOERS_EOF
# Scion rebuild-server maintenance task privileges.
scion ALL=(root) NOPASSWD: /usr/local/libexec/scion/scion-install-rebuild.sh ""
scion ALL=(root) NOPASSWD: /usr/bin/systemctl restart scion-hub
scion ALL=(root) NOPASSWD: /usr/bin/systemctl restart --no-block scion-hub
SUDOERS_EOF
    if ! sudo diff -q /tmp/scion-rebuild-server "$SUDOERS_RULE" >/dev/null 2>&1; then
        sudo install -o root -g root -m 0440 /tmp/scion-rebuild-server "$SUDOERS_RULE"
        rm -f /tmp/scion-rebuild-server
        echo "  -> Sudoers rules installed (scion user can install binary and restart service)"
    elif [ "$(sudo stat -c "%u:%g:%a" "$SUDOERS_RULE" 2>/dev/null || true)" != "0:0:440" ]; then
        sudo install -o root -g root -m 0440 /tmp/scion-rebuild-server "$SUDOERS_RULE"
        rm -f /tmp/scion-rebuild-server
        echo "  -> Sudoers rules ownership/permissions repaired (root:root 0440)"
    else
        rm -f /tmp/scion-rebuild-server
        echo "  -> Sudoers rules unchanged"
    fi

    # Clean up legacy polkit rule if present (replaced by sudoers above).
    # Polkit 0.105 (common on Ubuntu) does not support JavaScript rules, so the
    # old .rules file was silently ignored.
    if [ -f /etc/polkit-1/rules.d/50-scion-hub-restart.rules ]; then
        sudo rm -f /etc/polkit-1/rules.d/50-scion-hub-restart.rules
        echo "  -> Removed legacy polkit rule (now using sudoers)"
    fi

    # Fix certificate permissions for Caddy (only if certs exist)
    if [ "$SKIP_TLS" = "true" ]; then
        echo "  -> Skipping certificate and Caddyfile setup (--no-tls)"
    elif [ -d /etc/letsencrypt/live ]; then
        echo "  -> Fixing certificate permissions..."
        sudo chown -R root:caddy /etc/letsencrypt/live
        sudo chown -R root:caddy /etc/letsencrypt/archive
        sudo chmod -R g+rX /etc/letsencrypt/live
        sudo chmod -R g+rX /etc/letsencrypt/archive
    else
        echo "  -> No certificates found at /etc/letsencrypt/live, skipping permission fix"
        echo "     Run gce-certs.sh first to obtain certificates"
    fi

    # Update Caddyfile if changed (skipped with --no-tls)
    if [ "$SKIP_TLS" = "true" ]; then
        :
    elif ! diff -q /tmp/Caddyfile /etc/caddy/Caddyfile >/dev/null 2>&1; then
        sudo mv /tmp/Caddyfile /etc/caddy/Caddyfile
        sudo chown caddy:caddy /etc/caddy/Caddyfile
        sudo chmod 644 /etc/caddy/Caddyfile
        echo "  -> Caddyfile updated, restarting Caddy..."
        sudo systemctl restart caddy
    else
        echo "  -> Caddyfile unchanged"
    fi

    # Install kubectl if missing (only needed with GKE)
    if [ "$ENABLE_GKE" = "true" ] && ! command -v kubectl &>/dev/null; then
        echo "  -> Installing kubectl..."
        sudo apt-get update && sudo apt-get install -y kubectl || sudo snap install kubectl --classic || echo "  -> Failed to install kubectl automatically"
    fi
'
fi

step "Remote: pull, build, restart..."

CHECK_PERMS_SCRIPT="$(cat "${SCRIPT_DIR}/check-install-perms.sh")"

# shellcheck disable=SC2016 # remote script: $vars must expand on the remote host, not locally
gcloud compute ssh "${SSH_TARGET}" --zone="${ZONE}" --command '
    set -euo pipefail
    RESET_DB='"${RESET_DB}"'
    FULL_DEPLOY='"${FULL_DEPLOY}"'
    ENABLE_GKE='"${ENABLE_GKE}"'
    SKIP_TLS='"${SKIP_TLS}"'
    SKIP_PLUGINS='"${SKIP_PLUGINS}"'
    REMOTE_START=$SECONDS

    MERGED_SETTINGS=""
    PLUGIN_BUILD_DIR=""
    cleanup_remote_temp() {
        if declare -F cleanup_uploaded_settings >/dev/null 2>&1; then
            cleanup_uploaded_settings
        fi
        if [ -n "${PLUGIN_BUILD_DIR:-}" ]; then
            sudo -u scion rm -rf -- "${PLUGIN_BUILD_DIR}"
            PLUGIN_BUILD_DIR=""
        fi
    }
    trap cleanup_remote_temp EXIT

    '"${FULL_REMOTE_COMMANDS}"'

    # Pull
    BRANCH='"${BRANCH}"'
    echo ""
    if [[ -n "$BRANCH" ]]; then
        echo "==> Fetching and checking out branch ${BRANCH}..."
    else
        echo "==> Pulling latest code..."
    fi
    PULL_START=$SECONDS
    sudo -u scion sh -c "cd /home/scion/scion && git fetch origin"
    if [[ -n "$BRANCH" ]]; then
        sudo -u scion sh -c "cd /home/scion/scion && git checkout ${BRANCH} && git pull origin ${BRANCH}"
    else
        sudo -u scion sh -c "cd /home/scion/scion && git pull"
    fi
    echo "  -> Pull took $(( SECONDS - PULL_START ))s"

    # Build web assets
    echo ""
    echo "==> Building web assets..."
    WEB_START=$SECONDS
    sudo -u scion sh -c "cd /home/scion/scion && make web"
    echo "  -> Web build took $(( SECONDS - WEB_START ))s"

    # Build binary
    echo ""
    echo "==> Building scion binary..."
    BUILD_START=$SECONDS
    sudo -u scion sh -c "cd /home/scion/scion && /usr/local/go/bin/go build -o scion ./cmd/scion"
    echo "  -> Binary build took $(( SECONDS - BUILD_START ))s"

    # Build canonical broker plugins as non-root scion user (matching build-release.yml)
    BUILT_PLUGINS=()
    if [ "$SKIP_PLUGINS" = "true" ]; then
        echo ""
        echo "==> Skipping broker plugin builds (--no-plugins)"
    else
        echo ""
        echo "==> Building broker plugins..."
        PLUGINS_START=$SECONDS
        PLUGIN_BUILD_DIR=$(sudo -u scion mktemp -d /home/scion/.scion-plugin-build.XXXXXX)
        for plugin in telegram discord slack teams; do
            if ! sudo -u scion test -f "/home/scion/scion/extras/scion-${plugin}/go.mod" || \
               ! sudo -u scion test -d "/home/scion/scion/extras/scion-${plugin}/cmd/scion-plugin-${plugin}"; then
                echo "  -> Skipping scion-plugin-${plugin} (module not present in checkout)"
                continue
            fi
            PLUGIN_START=$SECONDS
            echo "  -> Building scion-plugin-${plugin}..."
            sudo -u scion sh -c '\''cd "/home/scion/scion/extras/scion-$1" && CGO_ENABLED=0 /usr/local/go/bin/go build -o "$2/scion-plugin-$1" "./cmd/scion-plugin-$1"'\'' _ "$plugin" "$PLUGIN_BUILD_DIR"
            BUILT_PLUGINS+=("$plugin")
            echo "     built scion-plugin-${plugin} ($(( SECONDS - PLUGIN_START ))s)"
        done
        echo "  -> Broker plugin builds took $(( SECONDS - PLUGINS_START ))s (${#BUILT_PLUGINS[@]} built)"
    fi

    # Configure GKE credentials if full deploy with GKE enabled
    if [ "$FULL_DEPLOY" = "true" ] && [ "$ENABLE_GKE" = "true" ]; then
        echo ""
        echo "==> Configuring GKE credentials..."
        sudo -u scion sh -c "gcloud container clusters get-credentials '"${CLUSTER_NAME}"' --region '"${REGION}"' --project '"${PROJECT_ID}"' || true"
    fi

    # Stop existing service
    if systemctl is-active --quiet scion-hub; then
        sudo systemctl stop scion-hub
        echo "  -> Service stopped"
    else
        echo "  -> Service was not running"
    fi

    # Reset database if requested
    if [ "$RESET_DB" = "true" ]; then
        echo "  -> Resetting hub database..."
        sudo rm -f /home/scion/.scion/hub.db
        echo "  -> Database deleted"
    fi

    # Install binary as root:root 0755 (not writable by the scion service user)
    echo "  -> Installing binary..."
    sudo install -o root -g root -m 0755 /home/scion/scion/scion /usr/local/bin/scion
    sudo rm -f /home/scion/scion/scion

    # Install broker plugins atomically as root:root 0755 (not writable by the
    # scion service user). Opens both the staging directory and staged binary
    # with O_NOFOLLOW and verifies ownership and regular-file type on the open
    # file descriptors before streaming to a root-owned temp file in
    # /usr/local/bin and replacing atomically (TOCTOU-safe).
    if (( ${#BUILT_PLUGINS[@]} > 0 )); then
        echo "  -> Installing broker plugins..."
        for plugin in "${BUILT_PLUGINS[@]}"; do
            sudo python3 -I - "${PLUGIN_BUILD_DIR}" "scion-plugin-${plugin}" "/usr/local/bin/scion-plugin-${plugin}" <<'\''SCION_INSTALL_PLUGIN_PY_EOF'\''
import errno
import os
import pwd
import shutil
import stat
import sys
import tempfile

stage_dir, bin_name, dest = sys.argv[1:4]


def die(msg: str) -> None:
    print(f"Error: {msg}", file=sys.stderr)
    sys.exit(1)


if os.geteuid() == 0:
    try:
        expected_uid = pwd.getpwnam("scion").pw_uid
    except KeyError:
        die("unknown user: scion")
else:
    expected_uid = int(os.environ.get("SCION_TEST_PLUGIN_UID", str(os.geteuid())))

dir_fd = -1
src_fd = -1
dest_dir_fd = -1
tmp_path = None
try:
    dir_fd = os.open(stage_dir, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    dir_st = os.fstat(dir_fd)
    if not stat.S_ISDIR(dir_st.st_mode) or dir_st.st_uid != expected_uid:
        die(f"staging directory {stage_dir} must be a directory owned by uid {expected_uid}")

    src_fd = os.open(bin_name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=dir_fd)
    st = os.fstat(src_fd)
    if not stat.S_ISREG(st.st_mode):
        die(f"staged plugin binary {stage_dir}/{bin_name} must be a regular file")
    if st.st_uid != expected_uid:
        die(f"staged plugin binary {stage_dir}/{bin_name} must be owned by uid {expected_uid}, got {st.st_uid}")

    dest_dir = os.path.dirname(dest) or "/"
    with os.fdopen(src_fd, "rb") as src_file:
        src_fd = -1
        with tempfile.NamedTemporaryFile(
            dir=dest_dir, prefix=f".{bin_name}.", delete=False
        ) as tmp_file:
            tmp_path = tmp_file.name
            shutil.copyfileobj(src_file, tmp_file)
            tmp_file.flush()
            os.fsync(tmp_file.fileno())
            if os.geteuid() == 0:
                os.fchown(tmp_file.fileno(), 0, 0)
            os.fchmod(tmp_file.fileno(), 0o755)
    os.replace(tmp_path, dest)
    tmp_path = None
    dest_dir_fd = os.open(dest_dir, os.O_RDONLY | os.O_DIRECTORY)
    os.fsync(dest_dir_fd)
except OSError as exc:
    if exc.errno == errno.ELOOP:
        die(f"staged plugin path must not be a symlink: {stage_dir}/{bin_name}")
    die(f"failed to install {stage_dir}/{bin_name} to {dest}: {exc}")
finally:
    if dest_dir_fd >= 0:
        os.close(dest_dir_fd)
    if src_fd >= 0:
        os.close(src_fd)
    if dir_fd >= 0:
        os.close(dir_fd)
    if tmp_path is not None:
        try:
            os.unlink(tmp_path)
        except OSError:
            pass
SCION_INSTALL_PLUGIN_PY_EOF
            echo "     installed /usr/local/bin/scion-plugin-${plugin}"
            if sudo -u scion test -e "/home/scion/.scion/plugins/broker/scion-plugin-${plugin}" || \
               sudo -u scion test -L "/home/scion/.scion/plugins/broker/scion-plugin-${plugin}"; then
                echo "  -> WARNING: /home/scion/.scion/plugins/broker/scion-plugin-${plugin} exists and takes precedence over /usr/local/bin/scion-plugin-${plugin}; remove or update it to use the newly deployed binary."
            fi
        done
    fi
    if [ -n "${PLUGIN_BUILD_DIR:-}" ]; then
        sudo -u scion rm -rf -- "${PLUGIN_BUILD_DIR}"
        PLUGIN_BUILD_DIR=""
    fi

    '"${FULL_POST_INSTALL_COMMANDS}"'

    # Repair drifted ownership/mode on the systemd unit file on every run
    # (existing VMs provisioned before install -o root -g root may still have
    # an operator-owned scion-hub.service left by the old sudo mv). Do not
    # follow symlinks here; let check-install-perms.sh reject a symlinked unit.
    if [ -f /etc/systemd/system/scion-hub.service ] && [ ! -L /etc/systemd/system/scion-hub.service ] && \
       [ "$(sudo stat -c "%u:%g:%a" /etc/systemd/system/scion-hub.service 2>/dev/null || true)" != "0:0:644" ]; then
        sudo chown root:root /etc/systemd/system/scion-hub.service
        sudo chmod 0644 /etc/systemd/system/scion-hub.service
        echo "  -> Systemd unit file ownership/permissions repaired (root:root 0644)"
    fi

    # Verify installed binary, systemd unit, sudoers drop-in, and every command
    # and destination path in the sudoers rules (plus all parent directories)
    # before starting the service. Refuses to continue on any failure.
    echo ""
    echo "==> Verifying installed binary, unit, and sudoers permissions..."
    CHECK_PERMS_ARGS=()
    if [ "$FULL_DEPLOY" = "true" ]; then
        CHECK_PERMS_ARGS+=(--require-sudoers)
    fi
    sudo bash -s -- ${CHECK_PERMS_ARGS[@]+"${CHECK_PERMS_ARGS[@]}"} <<'\''SCION_CHECK_INSTALL_PERMS_EOF'\''
'"${CHECK_PERMS_SCRIPT}"'
SCION_CHECK_INSTALL_PERMS_EOF

    # Start service
    echo ""
    echo "==> Starting scion-hub service..."
    sudo systemctl enable scion-hub
    sudo systemctl start scion-hub

    # Wait for service to be active
    for i in {1..10}; do
        if systemctl is-active --quiet scion-hub; then
            echo "  -> Service is active"
            break
        fi
        echo "  -> Waiting for service... (${i}/10)"
        sleep 2
    done

    if ! systemctl is-active --quiet scion-hub; then
        echo "Error: Service failed to start."
        sudo journalctl -u scion-hub -n 20
        exit 1
    fi

    # Local health check. Match the top-level status only (the body starts
    # with it; nested hub/broker objects carry their own). Prefer healthy
    # while waiting; a server still "degraded" at the end is up with a
    # non-critical problem (e.g. colocated_broker), so warn and continue.
    # "unhealthy" (a critical check such as the database failed) fails.
    echo ""
    echo "==> Local health check..."
    for i in {1..10}; do
        HEALTH_RESP=$(curl -s http://localhost:8080/healthz || true)
        if echo "$HEALTH_RESP" | grep -q "^{\"status\":\"healthy\""; then
            echo "  -> Local health check passed: $HEALTH_RESP"
            break
        fi
        if [ "$i" -eq 10 ]; then
            if echo "$HEALTH_RESP" | grep -q "^{\"status\":\"degraded\""; then
                echo "  -> WARNING: hub is up but DEGRADED; non-healthy checks are in the response below. See: sudo journalctl -u scion-hub"
                echo "     $HEALTH_RESP"
                break
            fi
            echo "Error: Local health check failed. Last response: ${HEALTH_RESP:-<none>}"
            exit 1
        fi
        echo "  -> Waiting for health check... (${i}/10)"
        sleep 2
    done

    echo ""
    echo "  -> Remote session took $(( SECONDS - REMOTE_START ))s"
'

# --- Step: Remote Health Check ---

step "Remote health check..."
if [[ "${SKIP_TLS}" == "true" ]]; then
    echo "  -> Skipping the HTTPS health check (--no-tls); the on-VM health check above passed."
    echo ""
    print_summary
    exit 0
fi
echo "  -> Checking https://${DOMAIN}/healthz..."
# The check verifies the TLS certificate unless --insecure-health-check
# (HEALTH_CHECK_INSECURE=true) is given.
CURL_TLS_ARGS=()
if [[ "${HEALTH_CHECK_INSECURE}" == "true" ]]; then
    CURL_TLS_ARGS=(-k)
    echo "  -> WARNING: --insecure-health-check: the TLS certificate is NOT verified."
    echo "     A passing check does not show that the certificate is valid."
fi
# Same severity rules as the local check: prefer healthy while waiting,
# accept a still-degraded hub at the end with a visible warning, fail on
# unhealthy or no answer. Match the top-level status only.
REMOTE_HEALTH=""
CURL_RC=0
for i in {1..12}; do
    CURL_RC=0
    # Runs on the operator workstation; macOS bash 3.2 errors on an empty "${arr[@]}" under set -u, hence the ${arr[@]+...} form.
    REMOTE_HEALTH=$(curl -s ${CURL_TLS_ARGS[@]+"${CURL_TLS_ARGS[@]}"} "https://${DOMAIN}/healthz") || CURL_RC=$?
    if echo "$REMOTE_HEALTH" | grep -q '^{"status":"healthy"'; then
        echo "  -> Hub is healthy!"
        echo "$REMOTE_HEALTH"
        echo ""
        print_summary
        exit 0
    fi
    echo "  -> Still waiting... ($i/12)"
    sleep 5
done

if echo "$REMOTE_HEALTH" | grep -q '^{"status":"degraded"'; then
    echo ""
    echo "WARNING: Hub is up but DEGRADED after 60 seconds. Non-healthy checks:"
    echo "$REMOTE_HEALTH"
    echo "  -> Investigate with: gcloud compute ssh \"${INSTANCE_NAME}\" --zone=\"${ZONE}\" --command \"sudo journalctl -u scion-hub -n 50\""
    echo ""
    print_summary
    exit 0
fi

echo "Error: Remote health check failed after 60 seconds. Last response: ${REMOTE_HEALTH:-<none>}"
# curl exit codes for TLS failures: 35 handshake, 51/60 certificate
# verification, 58/59 client certificate or cipher, 77 CA bundle.
case "${CURL_RC}" in
    35|51|58|59|60|77)
        echo "  -> TLS is not valid for https://${DOMAIN} (curl exit code ${CURL_RC})."
        echo "     Check that gce-certs.sh obtained a certificate for ${CERT_DOMAIN} and that Caddy serves it."
        echo "     For a self-signed or test certificate only, rerun with --insecure-health-check."
        ;;
esac
exit 1
