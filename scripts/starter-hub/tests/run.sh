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

# scripts/starter-hub/tests/run.sh - tests for the starter-hub scripts.
#
# This never contacts GCP. It puts tests/lib (stub gcloud, curl and sleep)
# first on PATH, runs each script as a real subprocess from the repository
# root, and asserts on its exit code, its output, and what it asked gcloud
# and curl to do. The fix-tls-rotation.sh tests also put tests/lib-tls
# (stub systemctl, certbot, caddy, runuser, id, and an openssl that only
# fakes s_client) first on PATH and run against a fake root in a temp
# directory. Needs bash and openssl.
#
# Usage:
#   scripts/starter-hub/tests/run.sh

# Deliberately no -e: assertions run commands whose non-zero exit is expected.
set -u

TESTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
STARTER_DIR="$(cd "${TESTS_DIR}/.." && pwd)"
REPO_ROOT="$(cd "${STARTER_DIR}/../.." && pwd)"

PASS=0
FAIL=0
CURRENT=""
EXTRA_ENV=()

fail() {
    echo "  FAIL [${CURRENT}]: $1"
    FAIL=$((FAIL + 1))
}

pass() {
    PASS=$((PASS + 1))
}

assert_eq() { # want got message
    if [[ "$1" == "$2" ]]; then pass; else fail "$3 (want '$1', got '$2')"; fi
}

assert_ne() { # notwant got message
    if [[ "$1" != "$2" ]]; then pass; else fail "$3 (got '$2')"; fi
}

assert_contains() { # haystack needle message
    if [[ "$1" == *"$2"* ]]; then pass; else fail "$3 (missing '$2')"; fi
}

assert_not_contains() { # haystack needle message
    if [[ "$1" != *"$2"* ]]; then pass; else fail "$3 (found '$2')"; fi
}

# fresh_state -- new empty stub logs for one test.
fresh_state() {
    STATE_DIR="$(mktemp -d)"
    export STUB_LOG="${STATE_DIR}/calls.log"
    export STUB_SSH_LOG="${STATE_DIR}/ssh.log"
    export STUB_SCP_DIR="${STATE_DIR}/scp"
    mkdir -p "${STUB_SCP_DIR}"
    : > "${STUB_LOG}"
    : > "${STUB_SSH_LOG}"
}

# run_script SCRIPT [ARGS...] -- runs a starter-hub script from the repo
# root against the stubs, with the configuration variables these tests
# care about cleared. Extra environment comes from the caller (VAR=x
# run_script ...). Sets OUT (stdout+stderr) and RC.
run_script() {
    local script="$1"
    shift
    OUT="$(cd "${REPO_ROOT}" && env \
        -u CERT_EMAIL -u SKIP_TLS -u SKIP_PLUGINS -u HEALTH_CHECK_INSECURE -u HUB_BASE_URL \
        -u DNS_ZONE_DESCRIPTION -u PROJECT_ID -u HUB_NAME -u BASE_DOMAIN \
        -u HUB_DOMAIN -u CERT_DOMAIN -u ENABLE_GKE -u IMAGE_REGISTRY \
        -u SSH_USER \
        USER=testop \
        PATH="${TESTS_DIR}/lib:${PATH}" \
        HUB_ENV_FILE="${STATE_DIR}/no-such-hub.env" \
        "${EXTRA_ENV[@]+"${EXTRA_ENV[@]}"}" \
        bash "scripts/starter-hub/${script}" "$@" 2>&1)"
    RC=$?
    CALLS="$(cat "${STUB_LOG}")"
    # Top-level curl calls only; the logged ssh command text also mentions curl.
    CURL_CALLS="$(grep '^curl ' "${STUB_LOG}")"
}

# --- hub-config.sh / CERT_EMAIL (#3359) ---

test_hub_config_has_no_cert_email_default() {
    fresh_state
    local got
    # shellcheck disable=SC2016 # expands in the child bash, not here
    got="$(env -u CERT_EMAIL PATH="${TESTS_DIR}/lib:${PATH}" bash -c \
        'source "$1"; printf "%s" "${CERT_EMAIL}"' _ "${STARTER_DIR}/hub-config.sh")"
    assert_eq "" "$got" "CERT_EMAIL is empty unless the operator sets it"
}

test_hub_config_zone_description_is_generic() {
    fresh_state
    local got
    # shellcheck disable=SC2016 # expands in the child bash, not here
    got="$(env -u DNS_ZONE_DESCRIPTION -u CERT_DOMAIN -u HUB_NAME -u BASE_DOMAIN \
        PATH="${TESTS_DIR}/lib:${PATH}" HUB_NAME=staging BASE_DOMAIN=example.com bash -c \
        'source "$1"; printf "%s" "${DNS_ZONE_DESCRIPTION}"' _ "${STARTER_DIR}/hub-config.sh")"
    assert_eq "Scion Hub zone for staging.example.com" "$got" "zone description follows CERT_DOMAIN"
}

test_certs_requires_cert_email() {
    fresh_state
    EXTRA_ENV=()
    run_script gce-certs.sh
    assert_ne 0 "$RC" "gce-certs.sh fails without CERT_EMAIL"
    assert_contains "$OUT" "CERT_EMAIL is not set" "clear error message"
    assert_not_contains "$CALLS" "dns managed-zones" "fails before touching DNS"
    assert_not_contains "$CALLS" "compute ssh" "fails before requesting a certificate"
}

test_certs_uses_cert_email_and_zone_description() {
    fresh_state
    EXTRA_ENV=(CERT_EMAIL=admin@example.com)
    run_script gce-certs.sh
    assert_eq 0 "$RC" "gce-certs.sh succeeds with CERT_EMAIL set"
    assert_contains "$CALLS" "--description=Scion Hub zone for demo.scion-ai.dev" "default zone description"

    fresh_state
    EXTRA_ENV=(CERT_EMAIL=admin@example.com "DNS_ZONE_DESCRIPTION=My zone")
    run_script gce-certs.sh
    assert_contains "$CALLS" "--description=My zone" "DNS_ZONE_DESCRIPTION override"
}

test_deploy_requires_cert_email_before_provisioning() {
    fresh_state
    EXTRA_ENV=()
    run_script gce-demo-deploy.sh
    assert_ne 0 "$RC" "gce-demo-deploy.sh fails without CERT_EMAIL"
    assert_contains "$OUT" "CERT_EMAIL is not set" "clear error message"
    assert_not_contains "$OUT" "Step 0" "fails before the first step"
    assert_not_contains "$CALLS" "compute " "no compute calls"
}

test_deploy_skip_tls_does_not_require_cert_email() {
    fresh_state
    EXTRA_ENV=(SKIP_TLS=true HUB_BASE_URL=https://hub.internal.example.test)
    run_script gce-demo-deploy.sh
    # The sub-steps (preflight first) run for real against the stubs and may
    # stop the run; this test only checks that the CERT_EMAIL guard lets
    # SKIP_TLS=true through to the first step.
    assert_not_contains "$OUT" "CERT_EMAIL is not set" "SKIP_TLS=true does not need CERT_EMAIL"
    assert_contains "$OUT" "Step 0" "reaches the first step"

    # Wiring: under SKIP_TLS the script skips gce-certs.sh and passes --no-tls.
    local deploy
    deploy="$(cat "${STARTER_DIR}/gce-demo-deploy.sh")"
    assert_contains "$deploy" "SKIP_TLS=true: skipping DNS and certificate setup (gce-certs.sh)." \
        "gce-certs.sh is guarded by SKIP_TLS"
    assert_contains "$deploy" "gce-start-hub.sh --full --no-tls" "passes --no-tls under SKIP_TLS"
}

# --- gce-start-hub.sh final health check (#3360) ---

HEALTHY='{"status":"healthy"}'

test_health_check_verifies_tls_by_default() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh
    assert_eq 0 "$RC" "healthy hub passes"
    assert_contains "$CURL_CALLS" "curl -s https://hub.demo.scion-ai.dev/healthz" "HTTPS check runs"
    assert_not_contains "$CURL_CALLS" "curl -s -k" "certificate is verified (no -k)"
}

test_health_check_fails_clearly_on_tls_error() {
    fresh_state
    EXTRA_ENV=(CURL_STUB_RC=60)
    run_script gce-start-hub.sh
    assert_eq 1 "$RC" "invalid certificate fails the check"
    assert_contains "$OUT" "TLS is not valid for https://hub.demo.scion-ai.dev" "names the TLS problem"
    assert_contains "$OUT" "--insecure-health-check" "names the explicit opt-out"
}

test_health_check_insecure_is_explicit() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --insecure-health-check
    assert_eq 0 "$RC" "insecure check passes"
    assert_contains "$CURL_CALLS" "curl -s -k https://" "flag adds -k"
    assert_contains "$OUT" "TLS certificate is NOT verified" "output says verification is off"

    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" HEALTH_CHECK_INSECURE=true)
    run_script gce-start-hub.sh
    assert_contains "$CURL_CALLS" "curl -s -k https://" "HEALTH_CHECK_INSECURE=true adds -k"
}

# --- gce-start-hub.sh --full --no-tls (#4059) ---

test_full_default_writes_caddyfile() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "full deploy passes"
    if [[ -f "${STUB_SCP_DIR}/Caddyfile" ]]; then pass; else fail "Caddyfile uploaded"; fi
    assert_contains "$(cat "${STUB_SCP_DIR}/scion-hub.service")" \
        'SCION_SERVER_BASE_URL=https://hub.demo.scion-ai.dev"' "HTTPS base URL"
    assert_contains "$(cat "${STUB_SSH_LOG}")" "SKIP_TLS=false" "remote session keeps Caddy"
}

# --- gce-start-hub.sh --full unit template (ptone/scion#5293) ---

test_full_unit_matches_golden() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "full deploy passes"
    if cmp -s "${TESTS_DIR}/testdata/scion-hub.service.golden" "${STUB_SCP_DIR}/scion-hub.service"; then
        pass
    else
        fail "rendered unit differs from testdata/scion-hub.service.golden: $(diff "${TESTS_DIR}/testdata/scion-hub.service.golden" "${STUB_SCP_DIR}/scion-hub.service")"
    fi
}

test_full_unit_renders_values_verbatim() {
    local unit
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}"
        "HUB_BASE_URL=https://hub.example.test/a&b%sx%%y\\z/"
        REPO_DIR=/srv/src/scion-repo SCION_BIN=/opt/scion/bin/scion)
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "full deploy with custom values passes"
    unit="$(cat "${STUB_SCP_DIR}/scion-hub.service")"
    assert_contains "$unit" $'\nEnvironment="SCION_SERVER_BASE_URL=https://hub.example.test/a&b%sx%%y\\z/"\n' "&, %, \\ and / kept in base URL"
    assert_contains "$unit" $'\nWorkingDirectory=/srv/src/scion-repo\n' "custom REPO_DIR"
    assert_contains "$unit" $'\nExecStart=/opt/scion/bin/scion --global server start ' "custom SCION_BIN"
    assert_not_contains "$unit" "@" "no placeholder left"
    assert_not_contains "$unit" "##" "template notes dropped"
}

# --- gce-start-hub.sh --full image_registry (ptone/scion#7183) ---

test_full_settings_default_image_registry() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "full deploy passes"
    assert_contains "$(cat "${STUB_SCP_DIR}/scion-settings.yaml")" \
        $'\nimage_registry: "localhost/scion"\n' "default image_registry is localhost/scion"
}

test_full_settings_image_registry_override() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" IMAGE_REGISTRY=us-docker.pkg.dev/example/scion)
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "full deploy with IMAGE_REGISTRY passes"
    assert_contains "$(cat "${STUB_SCP_DIR}/scion-settings.yaml")" \
        $'\nimage_registry: "us-docker.pkg.dev/example/scion"\n' "IMAGE_REGISTRY is written"
}

test_full_rejects_unsafe_image_registry() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" 'IMAGE_REGISTRY=bad"registry')
    run_script gce-start-hub.sh --full
    assert_eq 1 "$RC" "unsafe IMAGE_REGISTRY fails"
    assert_contains "$OUT" "is not a registry path" "names the problem"
    assert_not_contains "$CALLS" "compute scp" "stops before uploading"
}

# --- gce-start-hub.sh --full public_ingress & trusted_proxies (ptone/scion#11075) ---

test_full_settings_omits_public_ingress_when_unset() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "full deploy without public ingress vars passes"
    local settings
    settings="$(cat "${STUB_SCP_DIR}/scion-settings.yaml")"
    assert_not_contains "$settings" "public_ingress:" "public_ingress omitted when unset"
    assert_not_contains "$settings" "trusted_proxies:" "trusted_proxies omitted when unset"
}

test_full_settings_public_ingress_and_trusted_proxies() {
    fresh_state
    EXTRA_ENV=(
        "CURL_STUB_BODY=${HEALTHY}"
        "HUB_PUBLIC_INGRESS_URL=https://public.example.com"
        "HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES=oidc, health"
        "HUB_TRUSTED_PROXIES=10.128.0.0/20, 130.211.0.0/22"
    )
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "full deploy with public ingress and trusted proxies passes"
    local settings
    settings="$(cat "${STUB_SCP_DIR}/scion-settings.yaml")"
    assert_contains "$settings" $'  trusted_proxies:\n    - "10.128.0.0/20"\n    - "130.211.0.0/22"\n' \
        "trusted_proxies list is rendered under server"
    assert_contains "$settings" $'  hub:\n    public_ingress:\n      url: "https://public.example.com"\n      disabled_categories:\n        - "oidc"\n        - "health"\n' \
        "public_ingress url and disabled_categories are rendered under server.hub"
}

test_full_rejects_invalid_public_ingress_url() {
    for bad_url in "http://public.example.com" "https://public.example.com/path" 'https://public.example.com"evil' "not-a-url"; do
        fresh_state
        EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" "HUB_PUBLIC_INGRESS_URL=${bad_url}")
        run_script gce-start-hub.sh --full
        assert_eq 1 "$RC" "invalid HUB_PUBLIC_INGRESS_URL (${bad_url}) fails"
        assert_contains "$OUT" "HUB_PUBLIC_INGRESS_URL" "names HUB_PUBLIC_INGRESS_URL"
        assert_not_contains "$CALLS" "compute scp" "stops before uploading (${bad_url})"
    done
}

test_full_rejects_invalid_trusted_proxies() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" 'HUB_TRUSTED_PROXIES=10.128.0.0/20,bad"cidr')
    run_script gce-start-hub.sh --full
    assert_eq 1 "$RC" "invalid HUB_TRUSTED_PROXIES fails"
    assert_contains "$OUT" "HUB_TRUSTED_PROXIES" "names HUB_TRUSTED_PROXIES"
    assert_not_contains "$CALLS" "compute scp" "stops before uploading"

    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" $'HUB_TRUSTED_PROXIES=10.128.0.0/20\n130.211.0.0/22')
    run_script gce-start-hub.sh --full
    assert_eq 1 "$RC" "multiline HUB_TRUSTED_PROXIES fails"
    assert_contains "$OUT" "HUB_TRUSTED_PROXIES" "names multiline HUB_TRUSTED_PROXIES"
    assert_not_contains "$CALLS" "compute scp" "stops before uploading (multiline proxies)"
}

test_full_rejects_invalid_public_ingress_disabled_categories() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" 'HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES=oidc,BAD-CAT')
    run_script gce-start-hub.sh --full
    assert_eq 1 "$RC" "invalid HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES fails"
    assert_contains "$OUT" "HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES" "names HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES"
    assert_not_contains "$CALLS" "compute scp" "stops before uploading"

    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" $'HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES=oidc\nhealth')
    run_script gce-start-hub.sh --full
    assert_eq 1 "$RC" "multiline HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES fails"
    assert_contains "$OUT" "HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES" "names multiline HUB_PUBLIC_INGRESS_DISABLED_CATEGORIES"
    assert_not_contains "$CALLS" "compute scp" "stops before uploading (multiline categories)"
}

# --- image_registry with ENABLE_GKE=true (ptone/scion#7183) ---

test_full_gke_refuses_loopback_registry() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" ENABLE_GKE=true)
    run_script gce-start-hub.sh --full
    assert_eq 1 "$RC" "ENABLE_GKE=true with the localhost/scion default fails"
    assert_contains "$OUT" "is a loopback address on the VM. GKE nodes cannot pull from it." "names the problem"
    assert_not_contains "$CALLS" "compute scp" "stops before uploading"

    fresh_state
    printf 'SCION_IMAGE_REGISTRY = "127.0.0.1:5000/scion"\r\n' > "${STATE_DIR}/hub.env"
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" ENABLE_GKE=true IMAGE_REGISTRY=us-docker.pkg.dev/example/scion
        "HUB_ENV_FILE=${STATE_DIR}/hub.env")
    run_script gce-start-hub.sh --full
    assert_eq 1 "$RC" "a loopback SCION_IMAGE_REGISTRY in hub.env wins over IMAGE_REGISTRY and fails"
    assert_contains "$OUT" "'127.0.0.1:5000/scion' is a loopback address" "checks the hub.env value"
    assert_not_contains "$CALLS" "compute scp" "stops before uploading (hub.env)"
}

test_full_gke_accepts_reachable_registry() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" ENABLE_GKE=true IMAGE_REGISTRY=us-docker.pkg.dev/example/scion)
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "ENABLE_GKE=true with a reachable IMAGE_REGISTRY passes"
    assert_contains "$(cat "${STUB_SCP_DIR}/scion-settings.yaml")" \
        $'\nimage_registry: "us-docker.pkg.dev/example/scion"\n' "IMAGE_REGISTRY is written"
    assert_not_contains "$OUT" "This script does not build them" "no local-store note for a remote registry"

    fresh_state
    printf 'SCION_IMAGE_REGISTRY=us-docker.pkg.dev/example/scion\n' > "${STATE_DIR}/hub.env"
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" ENABLE_GKE=true "HUB_ENV_FILE=${STATE_DIR}/hub.env")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "ENABLE_GKE=true with a reachable SCION_IMAGE_REGISTRY in hub.env passes"
}

test_full_local_registry_note() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "full deploy passes"
    assert_contains "$OUT" "This script does not build them" "says the starter does not build agent images"
}

# registry_is_loopback (hub-config.sh) must give the same answer as deploy.sh's
# _hybrid_registry_is_loopback (single-node-vm/hybrid-tier.sh) for every input.
test_registry_loopback_matches_deploy_sh() {
    local out
    out="$(cd "${REPO_ROOT}" && PROJECT_ID=stub PATH="${TESTS_DIR}/lib:${PATH}" STUB_LOG=/dev/null bash -c '
        source scripts/starter-hub/hub-config.sh
        source scripts/single-node-vm/hybrid-tier.sh
        for r in localhost/scion localhost:5000/scion localhost 127.0.0.1/scion 127.1.2.3:80/x \
            0.0.0.0/scion "[::1]/scion" "[::1]:5000/scion" ::1 \
            us-docker.pkg.dev/p/r ghcr.io/org localhost.example.com/x 10.0.0.1:5000/x \
            "[2001:db8::1]:5000/x" my-localhost/x; do
            registry_is_loopback "$r"; a=$?
            _hybrid_registry_is_loopback "$r"; b=$?
            echo "$r $a $b"
        done' 2>&1)"
    local n=0 reg mine theirs
    while read -r reg mine theirs; do
        n=$((n + 1))
        assert_eq "$theirs" "$mine" "registry_is_loopback(${reg}) agrees with _hybrid_registry_is_loopback"
    done <<< "$out"
    assert_eq 15 "$n" "all inputs compared"
    assert_contains "$out" "localhost:5000/scion 0 0" "localhost with a port is loopback"
    assert_contains "$out" "us-docker.pkg.dev/p/r 1 1" "a remote registry is not loopback"
}

# --- gce-demo-preflight.sh image registry branches (ptone/scion#7183) ---

# preflight_registry ENV_FILE_CONTENT [VAR=value...] -- runs the preflight
# with a hub env file holding ENV_FILE_CONTENT; sets PLAIN (OUT without
# colour codes). Other preflight checks may fail under the stubs; the tests
# judge only the image registry lines.
preflight_registry() {
    local content="$1"
    shift
    fresh_state
    printf '%s' "$content" > "${STATE_DIR}/hub.env"
    EXTRA_ENV=("HUB_ENV_FILE=${STATE_DIR}/hub.env" "$@")
    run_script gce-demo-preflight.sh
    PLAIN="$(printf '%s' "$OUT" | sed 's/\x1b\[[0-9;]*m//g')"
}

test_preflight_registry_unset_passes() {
    preflight_registry $'SCION_LOG_LEVEL=info\n'
    assert_contains "$PLAIN" "[PASS] SCION_IMAGE_REGISTRY not set; settings.yaml uses image_registry localhost/scion" "unset passes"
    assert_contains "$PLAIN" "[WARN] The starter scripts do not build agent images" "warns that images are not built"
    assert_not_contains "$PLAIN" "[FAIL] SCION_IMAGE_REGISTRY" "no registry failure"
}

test_preflight_registry_real_value_passes() {
    preflight_registry $'SCION_IMAGE_REGISTRY=us-docker.pkg.dev/acme/scion\n'
    assert_contains "$PLAIN" "[PASS] SCION_IMAGE_REGISTRY"$'\n' "a real value passes"
    assert_not_contains "$PLAIN" "do not build agent images" "no build warning for a set registry"
}

test_preflight_registry_placeholder_fails() {
    preflight_registry $'SCION_IMAGE_REGISTRY=your-registry.example.com/your-project/your-repo\n'
    assert_eq 1 "$RC" "a placeholder fails the preflight"
    assert_contains "$PLAIN" "[FAIL] SCION_IMAGE_REGISTRY is still a placeholder" "placeholder fails"
}

test_preflight_registry_invalid_image_registry_fails() {
    preflight_registry $'SCION_LOG_LEVEL=info\n' 'IMAGE_REGISTRY=bad registry'
    assert_eq 1 "$RC" "an invalid IMAGE_REGISTRY fails the preflight"
    assert_contains "$PLAIN" "[FAIL] IMAGE_REGISTRY 'bad registry' is not a registry path" "names the bad value"
    assert_not_contains "$PLAIN" "SCION_IMAGE_REGISTRY not set" "invalid IMAGE_REGISTRY is reported once (no pass line)"

    # With GKE, an invalid IMAGE_REGISTRY that looks like loopback gives only the
    # path failure, not a second (loopback) failure.
    preflight_registry $'SCION_LOG_LEVEL=info\n' ENABLE_GKE=true 'IMAGE_REGISTRY=localhost/bad reg'
    assert_eq 1 "$RC" "an invalid IMAGE_REGISTRY fails the preflight with GKE"
    assert_contains "$PLAIN" "[FAIL] IMAGE_REGISTRY 'localhost/bad reg' is not a registry path" "names the bad value with GKE"
    assert_not_contains "$PLAIN" "is a loopback address" "invalid IMAGE_REGISTRY is reported once (no loopback failure)"
    assert_not_contains "$PLAIN" "SCION_IMAGE_REGISTRY not set" "invalid IMAGE_REGISTRY is reported once with GKE (no pass line)"
}

test_preflight_registry_gke_refuses_loopback() {
    preflight_registry $'SCION_LOG_LEVEL=info\n' ENABLE_GKE=true
    assert_eq 1 "$RC" "ENABLE_GKE=true with the default fails the preflight"
    assert_contains "$PLAIN" "[FAIL] ENABLE_GKE=true, but the image registry localhost/scion is a loopback address" "default refused"

    preflight_registry $'SCION_IMAGE_REGISTRY=localhost:5000/scion\n' ENABLE_GKE=true
    assert_contains "$PLAIN" "[FAIL] ENABLE_GKE=true, but SCION_IMAGE_REGISTRY localhost:5000/scion is a loopback address" "hub.env loopback refused"

    preflight_registry $'SCION_IMAGE_REGISTRY=us-docker.pkg.dev/acme/scion\n' ENABLE_GKE=true
    assert_contains "$PLAIN" "[PASS] SCION_IMAGE_REGISTRY"$'\n' "hub.env reachable registry passes with GKE"

    preflight_registry $'SCION_LOG_LEVEL=info\n' ENABLE_GKE=true IMAGE_REGISTRY=us-docker.pkg.dev/acme/scion
    assert_contains "$PLAIN" "[PASS] SCION_IMAGE_REGISTRY not set; settings.yaml uses image_registry us-docker.pkg.dev/acme/scion" "reachable IMAGE_REGISTRY passes with GKE"
}

# The preflight reads hub.env as --full and systemd do (hub_env_value): a
# spaced assignment counts and the last assignment wins, so both agree.
test_preflight_registry_reads_hub_env_like_full() {
    local gke=(ENABLE_GKE=true IMAGE_REGISTRY=us-docker.pkg.dev/acme/scion)

    preflight_registry $'SCION_IMAGE_REGISTRY = localhost:5000/scion\n' "${gke[@]}"
    assert_contains "$PLAIN" "[FAIL] ENABLE_GKE=true, but SCION_IMAGE_REGISTRY localhost:5000/scion is a loopback address" "spaced key is read"
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" "${gke[@]}" "HUB_ENV_FILE=${STATE_DIR}/hub.env")
    run_script gce-start-hub.sh --full
    assert_eq 1 "$RC" "--full also refuses the spaced key"

    preflight_registry $'SCION_IMAGE_REGISTRY=us-docker.pkg.dev/acme/first\nSCION_IMAGE_REGISTRY=localhost/scion\n' "${gke[@]}"
    assert_contains "$PLAIN" "[FAIL] ENABLE_GKE=true, but SCION_IMAGE_REGISTRY localhost/scion is a loopback address" "last assignment wins (loopback last)"
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" "${gke[@]}" "HUB_ENV_FILE=${STATE_DIR}/hub.env")
    run_script gce-start-hub.sh --full
    assert_eq 1 "$RC" "--full also refuses when the loopback value is last"

    preflight_registry $'SCION_IMAGE_REGISTRY=localhost/scion\nSCION_IMAGE_REGISTRY=us-docker.pkg.dev/acme/last\n' "${gke[@]}"
    assert_contains "$PLAIN" "[PASS] SCION_IMAGE_REGISTRY"$'\n' "last assignment wins (reachable last)"
    assert_not_contains "$PLAIN" "[FAIL] ENABLE_GKE=true" "no GKE refusal when the reachable value is last"
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" "${gke[@]}" "HUB_ENV_FILE=${STATE_DIR}/hub.env")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "--full also accepts when the reachable value is last"

    preflight_registry $'SCION_IMAGE_REGISTRY=us-docker.pkg.dev/acme/scion\n' 'IMAGE_REGISTRY=bad registry'
    assert_contains "$PLAIN" "[FAIL] IMAGE_REGISTRY 'bad registry' is not a registry path" "IMAGE_REGISTRY is checked even when hub.env sets a registry"
}

test_full_no_tls_needs_https_base_url() {
    local mode
    for mode in flag env; do
        fresh_state
        if [[ "$mode" == flag ]]; then
            EXTRA_ENV=()
            run_script gce-start-hub.sh --full --no-tls
        else
            EXTRA_ENV=(SKIP_TLS=true)
            run_script gce-start-hub.sh --full
        fi
        assert_eq 1 "$RC" "${mode}: --no-tls without an https HUB_BASE_URL stops"
        assert_contains "$OUT" "needs HUB_BASE_URL set to the https:// URL" "${mode}: names the fix"
        assert_contains "$OUT" "refuses to start with an http base URL on a non-loopback listener" "${mode}: says why"
        if [[ -f "${STUB_SCP_DIR}/scion-hub.service" ]]; then fail "${mode}: nothing uploaded"; else pass; fi
        assert_eq "" "$(cat "${STUB_SSH_LOG}" 2>/dev/null)" "${mode}: no remote session"
    done

    fresh_state
    EXTRA_ENV=(HUB_BASE_URL=http://hub.internal.example.test:8080)
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 1 "$RC" "an http HUB_BASE_URL stops"
    assert_contains "$OUT" "(got http://hub.internal.example.test:8080 from HUB_BASE_URL)" "names the rejected URL and its source"
}

# gce-demo-deploy.sh with SKIP_TLS=true applies the same https check in its
# fail-early block, before anything is provisioned (ptone/scion#5364).
test_deploy_skip_tls_needs_https_base_url_before_provisioning() {
    fresh_state
    EXTRA_ENV=(SKIP_TLS=true)
    run_script gce-demo-deploy.sh
    assert_eq 1 "$RC" "SKIP_TLS=true without an https base URL stops"
    assert_contains "$OUT" "needs HUB_BASE_URL set to the https:// URL" "names the fix"
    assert_not_contains "$OUT" "Step 0" "stops before the first step (nothing provisioned)"
    assert_not_contains "$CALLS" "compute" "no compute (provisioning) call"
}

# The base URL that takes effect is checked: a SCION_SERVER_BASE_URL in
# hub.env overrides the unit's value (ptone/scion#5364).
test_full_no_tls_checks_the_effective_hub_env_base_url() {
    local envfile

    # Scenario A: hub.env sets an http URL; an https HUB_BASE_URL does not
    # help, the two differ.
    fresh_state
    envfile="${STATE_DIR}/hub-test.env"
    printf 'SCION_SERVER_BASE_URL=http://10.0.0.5:8080\n' > "$envfile"
    EXTRA_ENV=(HUB_ENV_FILE="$envfile" HUB_BASE_URL=https://hub.internal.example.test)
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 1 "$RC" "A: an http hub.env value with an https HUB_BASE_URL stops"
    assert_contains "$OUT" "differ" "A: names the mismatch"
    assert_contains "$OUT" "$envfile" "A: names hub.env"
    if [[ -f "${STUB_SCP_DIR}/scion-hub.service" ]]; then fail "A: nothing uploaded"; else pass; fi

    # Scenario A': hub.env sets an http URL and HUB_BASE_URL is unset.
    fresh_state
    envfile="${STATE_DIR}/hub-test.env"
    printf 'SCION_SERVER_BASE_URL="http://10.0.0.5:8080"\n' > "$envfile"
    EXTRA_ENV=(HUB_ENV_FILE="$envfile")
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 1 "$RC" "A': an http hub.env value stops"
    assert_contains "$OUT" "(got http://10.0.0.5:8080 from SCION_SERVER_BASE_URL in ${envfile})" "A': names the value and hub.env"

    # Scenario B: hub.env sets an https URL and HUB_BASE_URL is unset: accepted.
    fresh_state
    envfile="${STATE_DIR}/hub-test.env"
    printf '# comment\nSCION_SERVER_BASE_URL=https://hub.internal.example.test\n' > "$envfile"
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" HUB_ENV_FILE="$envfile")
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 0 "$RC" "B: an https hub.env value with HUB_BASE_URL unset is accepted"
    assert_contains "$(cat "${STUB_SCP_DIR}/scion-hub.service")" \
        'SCION_SERVER_BASE_URL=https://hub.internal.example.test"' "B: the unit carries the effective URL"

    # Both https and equal: accepted.
    fresh_state
    envfile="${STATE_DIR}/hub-test.env"
    printf 'SCION_SERVER_BASE_URL=https://hub.internal.example.test\n' > "$envfile"
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" HUB_ENV_FILE="$envfile" HUB_BASE_URL=https://hub.internal.example.test)
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 0 "$RC" "equal https values are accepted"

    # Both https but different: refused.
    fresh_state
    envfile="${STATE_DIR}/hub-test.env"
    printf 'SCION_SERVER_BASE_URL=https://a.example.test\n' > "$envfile"
    EXTRA_ENV=(HUB_ENV_FILE="$envfile" HUB_BASE_URL=https://b.example.test)
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 1 "$RC" "different https values are refused"
}

# hub.env is parsed as systemd does: CRLF line endings and spaces around
# "=" are accepted (ptone/scion#5364).
test_full_no_tls_hub_env_crlf_and_spaced_assignment() {
    local envfile
    fresh_state
    envfile="${STATE_DIR}/hub-test.env"
    printf 'SCION_SERVER_BASE_URL=https://hub.internal.example.test\r\n' > "$envfile"
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" HUB_ENV_FILE="$envfile")
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 0 "$RC" "a CRLF hub.env is accepted"
    assert_contains "$(cat "${STUB_SCP_DIR}/scion-hub.service")" \
        'SCION_SERVER_BASE_URL=https://hub.internal.example.test"' "CRLF: no CR in the unit"

    fresh_state
    envfile="${STATE_DIR}/hub-test.env"
    printf '  SCION_SERVER_BASE_URL = "https://hub.internal.example.test"  \n' > "$envfile"
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" HUB_ENV_FILE="$envfile" HUB_BASE_URL=https://hub.internal.example.test)
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 0 "$RC" "a spaced, quoted assignment equal to HUB_BASE_URL is accepted"

    fresh_state
    envfile="${STATE_DIR}/hub-test.env"
    printf 'SCION_SERVER_BASE_URL = http://10.0.0.5:8080\r\n' > "$envfile"
    EXTRA_ENV=(HUB_ENV_FILE="$envfile")
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 1 "$RC" "a spaced http assignment is refused"
    assert_contains "$OUT" "(got http://10.0.0.5:8080 from SCION_SERVER_BASE_URL in ${envfile})" "the parsed value is named"
}

# The scheme match is case-insensitive without bash-4 expansions.
test_full_no_tls_accepts_upper_case_https() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" HUB_BASE_URL=HTTPS://hub.internal.example.test)
    run_script gce-start-hub.sh --full --no-tls
    assert_eq 0 "$RC" "HTTPS:// is accepted"
}

test_full_no_tls_skips_caddy() {
    local mode
    for mode in flag env; do
        fresh_state
        if [[ "$mode" == flag ]]; then
            EXTRA_ENV=(HUB_BASE_URL=https://hub.internal.example.test)
            run_script gce-start-hub.sh --full --no-tls
        else
            EXTRA_ENV=(SKIP_TLS=true HUB_BASE_URL=https://hub.internal.example.test)
            run_script gce-start-hub.sh --full
        fi
        assert_eq 0 "$RC" "${mode}: --full without TLS completes"
        if [[ -f "${STUB_SCP_DIR}/Caddyfile" ]]; then fail "${mode}: no Caddyfile uploaded"; else pass; fi
        if [[ -f "${STUB_SCP_DIR}/scion-hub.service" ]]; then pass; else fail "${mode}: unit file still uploaded"; fi
        assert_contains "$(cat "${STUB_SCP_DIR}/scion-hub.service")" \
            'SCION_SERVER_BASE_URL=https://hub.internal.example.test"' "${mode}: the terminator's https base URL"
        assert_contains "$(cat "${STUB_SSH_LOG}")" "SKIP_TLS=true" "${mode}: remote session skips Caddy"
        assert_eq "" "$CURL_CALLS" "${mode}: no HTTPS health check"
        assert_contains "$OUT" "Skipping the HTTPS health check" "${mode}: says the check is skipped"
    done
}

test_start_hub_help_mentions_new_flags() {
    fresh_state
    EXTRA_ENV=()
    run_script gce-start-hub.sh --help
    assert_eq 0 "$RC" "--help exits 0"
    assert_contains "$OUT" "--no-tls" "help documents --no-tls"
    assert_contains "$OUT" "--insecure-health-check" "help documents --insecure-health-check"
}

# --- fix-tls-rotation.sh (ptone/scion#4207) ---
#
# Runs fix-tls-rotation.sh against a fake root in a temp directory, with the
# stub systemctl, certbot, caddy, openssl, runuser and id from tests/lib-tls
# first on PATH. Certificates are throwaway self-signed ones made here. The
# Caddy user is a made-up user (TLS_CADDY_USER) that owns nothing; its group
# is a real group of the test user, so chgrp works without root.

TLS_DOMAIN="example.com"
TLS_CADDY_USER="caddy-test"

# tls_caddy_group -- a named secondary group of the test user if there is
# one (so a group change shows up), else the primary group.
tls_caddy_group() {
    local primary g
    primary="$(id -gn)"
    for g in $(id -Gn 2>/dev/null); do
        if [[ "$g" != "$primary" ]] && getent group "$g" >/dev/null 2>&1; then
            echo "$g"
            return
        fi
    done
    echo "$primary"
}
TLS_CADDY_GROUP="$(tls_caddy_group)"

# tls_cert DIR N DAYS -- writes archive version N, valid for DAYS days.
tls_cert() {
    openssl req -x509 -newkey rsa:2048 -nodes -days "$3" -subj "/CN=${TLS_DOMAIN}" \
        -keyout "$1/privkey$2.pem" -out "$1/cert$2.pem" 2>/dev/null
    chmod 0600 "$1/privkey$2.pem"
    cp "$1/cert$2.pem" "$1/fullchain$2.pem"
    cp "$1/cert$2.pem" "$1/chain$2.pem"
}

# tls_fake_root DAYS STALE -- a hub as an older gce-certs.sh left it: the
# live certificate is valid for DAYS days, the broken inline renew_hook is in
# the renewal config, no deploy hook, certbot.timer disabled, live/ and
# archive/ 0700 and private keys 0600 (Caddy cannot read them). STALE=true:
# Caddy still serves an older certificate.
tls_fake_root() {
    fresh_state
    TLS_ROOT="${STATE_DIR}/root"
    export STUB_TLS_STATE="${STATE_DIR}/tls"
    TLS_LE="${TLS_ROOT}/etc/letsencrypt"
    TLS_CONF="${TLS_LE}/renewal/${TLS_DOMAIN}.conf"
    TLS_HOOKS="${TLS_LE}/renewal-hooks/deploy"
    local arch="${TLS_LE}/archive/${TLS_DOMAIN}"
    mkdir -p "${arch}" "${TLS_LE}/live/${TLS_DOMAIN}" "${TLS_LE}/renewal" \
        "${TLS_HOOKS}" "${TLS_ROOT}/etc/caddy" "${STUB_TLS_STATE}"
    tls_cert "${arch}" 1 1
    tls_cert "${arch}" 2 "$1"
    for f in cert chain fullchain privkey; do
        ln -s "../../archive/${TLS_DOMAIN}/${f}2.pem" "${TLS_LE}/live/${TLS_DOMAIN}/${f}.pem"
    done
    chmod 0700 "${TLS_LE}/live" "${TLS_LE}/archive"
    # shellcheck disable=SC2016 # literal text as certbot stores it
    printf '%s\n' '[renewalparams]' 'authenticator = dns-google' \
        'renew_hook = chown root:caddy /etc/letsencrypt/live /etc/letsencrypt/archive && chown -R root:caddy /etc/letsencrypt/live/${RENEWED_DOMAINS%%,*} && (systemctl reload caddy)' \
        > "${TLS_CONF}"
    printf '%s\n' "hub.${TLS_DOMAIN} {" '    reverse_proxy localhost:8080' \
        "    tls /etc/letsencrypt/live/${TLS_DOMAIN}/fullchain.pem /etc/letsencrypt/live/${TLS_DOMAIN}/privkey.pem" \
        '}' > "${TLS_ROOT}/etc/caddy/Caddyfile"
    : > "${STUB_TLS_STATE}/unit-certbot.timer"
    : > "${STUB_TLS_STATE}/unit-caddy"
    : > "${STUB_TLS_STATE}/active-caddy"
    if [[ "$2" == "true" ]]; then
        cp "${arch}/fullchain1.pem" "${STUB_TLS_STATE}/served.pem"
    else
        cp "${arch}/fullchain2.pem" "${STUB_TLS_STATE}/served.pem"
    fi
}

# tls_make_readable -- the permissions a working hub has.
tls_make_readable() {
    chgrp -R "${TLS_CADDY_GROUP}" "${TLS_LE}/live" "${TLS_LE}/archive"
    chmod 0750 "${TLS_LE}/live" "${TLS_LE}/archive"
    chmod 0640 "${TLS_LE}/archive/${TLS_DOMAIN}/"privkey*.pem
}

# run_fix [ARGS...] -- sets OUT, RC, CALLS. Extra environment via EXTRA_ENV.
run_fix() {
    OUT="$(env PATH="${TESTS_DIR}/lib-tls:${PATH}" STUB_REAL_OPENSSL="$(command -v openssl)" \
        FIX_TLS_ROOT="${TLS_ROOT}" STUB_CADDY_USER="${TLS_CADDY_USER}" \
        STUB_CADDY_GROUP="${TLS_CADDY_GROUP}" \
        STUB_TLS_LIVE="${TLS_LE}/live/${TLS_DOMAIN}/fullchain.pem" \
        "${EXTRA_ENV[@]+"${EXTRA_ENV[@]}"}" \
        bash "${STARTER_DIR}/fix-tls-rotation.sh" --root "${TLS_ROOT}" "$@" 2>&1)"
    RC=$?
    CALLS="$(cat "${STUB_LOG}")"
}

# tls_snapshot -- every path, mode, group, link target and content hash
# under the fake root, plus the served certificate.
tls_snapshot() {
    (cd "${TLS_ROOT}" && find . -printf '%p %m %g %l\n' | sort
     find . -type f -exec sha256sum {} + | sort
     sha256sum "${STUB_TLS_STATE}/served.pem" 2>/dev/null; ls "${STUB_TLS_STATE}")
}

# mutating_calls -- stub calls that would change the VM.
mutating_calls() {
    grep -E '^(systemctl (enable|reload|restart)|certbot renew|caddy reload --config)' "${STUB_LOG}"
}

# tls_perms -- mode and group of everything under live/ and archive/.
tls_perms() {
    (cd "${TLS_LE}" && find live archive -printf '%p %m %g\n' | sort)
}

tls_serial() {
    openssl x509 -noout -serial -in "$1" | sed 's/^serial=//'
}

test_tls_fix_check_reports_problems_read_only() {
    EXTRA_ENV=()
    tls_fake_root 60 true
    local before
    before="$(tls_snapshot)"
    run_fix --check
    assert_eq 1 "$RC" "--check exits 1 on a broken hub"
    assert_contains "$OUT" "on disk: serial $(tls_serial "${TLS_LE}/archive/${TLS_DOMAIN}/cert2.pem")" "reports the disk serial"
    assert_contains "$OUT" "notAfter" "reports notAfter"
    assert_contains "$OUT" "PROBLEM: the scion deploy hook is not installed" "reports the missing hook"
    assert_contains "$OUT" "certbot.timer: disabled" "reports the timer state"
    assert_contains "$OUT" "broken inline renew_hook present" "reports the broken inline hook"
    assert_contains "$OUT" "Caddy runs as user ${TLS_CADDY_USER}" "finds the Caddy user"
    assert_contains "$OUT" "user ${TLS_CADDY_USER} cannot traverse /etc/letsencrypt/live (group" "names the blocking directory"
    assert_contains "$OUT" "user ${TLS_CADDY_USER} cannot read /etc/letsencrypt/live/${TLS_DOMAIN}/fullchain.pem /etc/letsencrypt/live/${TLS_DOMAIN}/privkey.pem" "names the files it cannot read"
    assert_contains "$OUT" "Caddy serves an older certificate" "reports the stale served certificate"
    assert_eq "$before" "$(tls_snapshot)" "--check changes no file"
    assert_eq "" "$(mutating_calls)" "--check makes no mutating call"
}

test_tls_fix_dry_run_changes_nothing() {
    EXTRA_ENV=()
    tls_fake_root 60 true
    local before
    before="$(tls_snapshot)"
    run_fix --dry-run
    assert_eq 0 "$RC" "--dry-run exits 0"
    assert_contains "$OUT" "[dry-run] would install the deploy hook" "plans the hook"
    assert_contains "$OUT" "[dry-run] would remove it" "plans removing the inline hook"
    assert_contains "$OUT" "[dry-run] would enable and start certbot.timer" "plans the timer"
    assert_contains "$OUT" "[dry-run] would set /etc/letsencrypt/live: group " "plans the live/ fix with old and new group"
    assert_contains "$OUT" ", mode 700 -> 710" "prints old and new mode"
    assert_contains "$OUT" "privkey2.pem: group " "plans the key fix"
    assert_contains "$OUT" ", mode 600 -> 640" "key mode 600 -> 640"
    assert_contains "$OUT" "[dry-run] would reload Caddy" "plans the reload"
    assert_not_contains "$OUT" "would renew" "no renewal for a certificate with 60 days left"
    assert_contains "$OUT" "nothing was changed (dry run)" "says nothing changed"
    assert_eq "$before" "$(tls_snapshot)" "--dry-run changes no file"
    assert_eq "" "$(mutating_calls)" "--dry-run makes no mutating call"
}

test_tls_fix_repairs_stale_hub_and_is_idempotent() {
    EXTRA_ENV=()
    tls_fake_root 60 true
    local hook="${TLS_HOOKS}/scion-reload-caddy.sh"
    run_fix
    assert_eq 0 "$RC" "first run succeeds"
    if [[ -x "${hook}" ]]; then pass; else fail "deploy hook installed and executable"; fi
    assert_eq "" "$(grep '^renew_hook' "${TLS_CONF}")" "inline renew_hook removed"
    if [[ -f "${TLS_CONF}.bak-fix-tls-rotation" ]]; then pass; else fail "renewal config backed up"; fi
    if [[ -f "${STUB_TLS_STATE}/enabled-certbot.timer" ]]; then pass; else fail "timer enabled"; fi
    assert_eq "710" "$(stat -c %a "${TLS_LE}/live")" "live/ gets only g+x"
    assert_eq "${TLS_CADDY_GROUP}" "$(stat -c %G "${TLS_LE}/live")" "live/ gets Caddy's group"
    assert_eq "640" "$(stat -c %a "${TLS_LE}/archive/${TLS_DOMAIN}/privkey2.pem")" "the served key gets g+r"
    assert_eq "600" "$(stat -c %a "${TLS_LE}/archive/${TLS_DOMAIN}/privkey1.pem")" "an old key nobody serves is left alone"
    assert_contains "$OUT" "user ${TLS_CADDY_USER} can read the certificate and key" "verdict after the fix"
    assert_contains "$CALLS" "systemctl reload caddy" "Caddy reloaded"
    assert_not_contains "$CALLS" "restart" "nothing restarted"
    assert_not_contains "$CALLS" "certbot renew" "no renewal needed"
    assert_eq "$(tls_serial "${TLS_LE}/live/${TLS_DOMAIN}/fullchain.pem")" \
        "$(tls_serial "${STUB_TLS_STATE}/served.pem")" "Caddy now serves the disk certificate"
    assert_contains "$OUT" "Result: OK, nothing to fix." "final check passes"

    local before
    before="$(tls_snapshot)"
    : > "${STUB_LOG}"
    run_fix
    assert_eq 0 "$RC" "second run succeeds"
    assert_contains "$OUT" "Result: nothing to change." "second run changes nothing"
    assert_eq "$before" "$(tls_snapshot)" "second run leaves every file alone"
    assert_eq "" "$(mutating_calls)" "second run makes no mutating call"

    run_fix --check
    assert_eq 0 "$RC" "--check passes after the fix"
}

test_tls_fix_renews_near_expiry_and_hook_reloads() {
    EXTRA_ENV=()
    tls_fake_root 10 false
    local old
    old="$(tls_serial "${STUB_TLS_STATE}/served.pem")"
    run_fix
    assert_eq 0 "$RC" "run succeeds"
    assert_contains "$CALLS" "certbot renew --cert-name ${TLS_DOMAIN}" "renews a certificate with 10 days left"
    assert_not_contains "$CALLS" "--force-renewal" "never forces a renewal"
    assert_contains "$OUT" "scion-reload-caddy: reloaded Caddy (systemctl reload caddy)" "the deploy hook ran and reloaded Caddy"
    assert_ne "$old" "$(tls_serial "${STUB_TLS_STATE}/served.pem")" "Caddy serves a new serial"
    assert_eq "$(tls_serial "${TLS_LE}/live/${TLS_DOMAIN}/fullchain.pem")" \
        "$(tls_serial "${STUB_TLS_STATE}/served.pem")" "served serial matches the renewed certificate"
    if [[ -n "$(find "${TLS_LE}/archive/${TLS_DOMAIN}/privkey3.pem" -perm -g=r)" ]]; then pass
    else fail "the renewed key is group-readable"; fi
    assert_eq "600" "$(stat -c %a "${TLS_LE}/archive/${TLS_DOMAIN}/privkey1.pem")" "the hook leaves old keys alone"

    : > "${STUB_LOG}"
    run_fix
    assert_contains "$OUT" "Result: nothing to change." "second run changes nothing"
    assert_eq "" "$(mutating_calls)" "second run makes no mutating call"
}

test_tls_fix_existing_reload_hook_is_kept() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    tls_make_readable
    tls_hook reload-caddy.sh 'systemctl reload caddy'
    local note="note:    existing hook reload-caddy.sh also appears to reload Caddy; Caddy will be reloaded twice per renewal, which is harmless; you may move it aside: sudo mv /etc/letsencrypt/renewal-hooks/deploy/reload-caddy.sh /root/reload-caddy.sh.bak"

    local before
    before="$(tls_snapshot)"
    run_fix --check
    assert_eq 1 "$RC" "--check fails while our hook is missing"
    assert_contains "$OUT" "${note}" "--check notes the existing hook"
    assert_contains "$OUT" "PROBLEM: the scion deploy hook is not installed" "our missing hook is always a problem"
    assert_eq "$before" "$(tls_snapshot)" "--check changes no file"
    assert_eq "" "$(mutating_calls)" "--check makes no mutating call"

    run_fix --dry-run
    assert_contains "$OUT" "[dry-run] would install the deploy hook" "--dry-run plans our hook anyway"
    assert_eq "$before" "$(tls_snapshot)" "--dry-run changes no file"
    assert_eq "" "$(mutating_calls)" "--dry-run makes no mutating call"

    run_fix
    assert_eq 0 "$RC" "run succeeds"
    if [[ -x "${TLS_HOOKS}/scion-reload-caddy.sh" ]]; then pass; else fail "our hook is installed anyway"; fi
    if [[ -x "${TLS_HOOKS}/reload-caddy.sh" ]]; then pass; else fail "existing hook left in place"; fi
    assert_contains "$OUT" "${note}" "the run notes the existing hook"

    # Both hooks present: a plain run is a no-op and --check passes.
    before="$(tls_snapshot)"
    : > "${STUB_LOG}"
    run_fix
    assert_eq 0 "$RC" "second run succeeds"
    assert_contains "$OUT" "Result: nothing to change." "second run changes nothing"
    assert_eq "$before" "$(tls_snapshot)" "second run leaves every file alone"
    assert_eq "" "$(mutating_calls)" "second run makes no mutating call"
    run_fix --check
    assert_eq 0 "$RC" "--check passes with both hooks present"
    assert_contains "$OUT" "${note}" "--check still notes their hook"

    run_fix --replace-hook
    assert_eq 2 "$RC" "--replace-hook is gone (always the default now)"
}

test_tls_fix_inline_hook_content_is_not_printed() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    tls_make_readable
    printf '%s\n' '[renewalparams]' 'authenticator = dns-google' \
        'renew_hook = curl -fsS -H "Authorization: Bearer TOPSECRET-TOKEN-123" https://hooks.example.invalid/x' \
        > "${TLS_CONF}"
    local mode
    for mode in --check --dry-run ""; do
        run_fix ${mode:+"$mode"}
        assert_not_contains "$OUT" "TOPSECRET" "${mode:-apply}: inline hook content not shown"
        assert_contains "$OUT" "an inline renew_hook is present (content not shown); left alone" "${mode:-apply}: names it without content"
        assert_not_contains "$OUT" "inline renew_hook also appears to reload" "${mode:-apply}: not taken for a reload"
    done
    assert_contains "$(cat "${TLS_CONF}")" "TOPSECRET-TOKEN-123" "the unrelated inline hook is left alone"
}

test_tls_fix_readable_hub_keeps_permissions() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    tls_make_readable
    local before
    before="$(tls_perms)"
    run_fix
    assert_eq 0 "$RC" "run succeeds"
    assert_contains "$OUT" "user ${TLS_CADDY_USER} can read the certificate and key" "reports the key is readable"
    assert_not_contains "$OUT" "cannot traverse" "no blocked directory"
    assert_not_contains "$OUT" "change:  set " "no permission change"
    assert_eq "$before" "$(tls_perms)" "modes and groups under live/ and archive/ unchanged"
}

test_tls_fix_removes_quoted_inline_hook() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    tls_make_readable
    # shellcheck disable=SC2016 # literal text as configobj may store it
    printf '%s\n' '[renewalparams]' 'authenticator = dns-google' \
        'renew_hook = "chown -R root:caddy /etc/letsencrypt/live/${RENEWED_DOMAINS%%,*} && (systemctl reload caddy)"' \
        > "${TLS_CONF}"
    run_fix --check
    assert_contains "$OUT" "broken inline renew_hook present" "quoted variant detected"
    run_fix
    assert_eq "" "$(grep '^renew_hook' "${TLS_CONF}")" "quoted variant removed"
    assert_contains "$(cat "${TLS_CONF}")" "authenticator = dns-google" "the rest of the config is kept"
}

test_tls_fix_reload_without_force_unit() {
    EXTRA_ENV=()
    tls_fake_root 60 true
    tls_make_readable
    : > "${STUB_TLS_STATE}/execreload-no-force"
    run_fix --check
    assert_contains "$OUT" "caddy.service reloads without --force" "--check warns about the unit"
    : > "${STUB_LOG}"
    run_fix
    assert_contains "$CALLS" "caddy reload --config /etc/caddy/Caddyfile --force" "falls back to caddy reload --force"
    assert_not_contains "$CALLS" "systemctl reload caddy" "does not use the unforced systemctl reload"
    assert_contains "$OUT" "reloaded Caddy (caddy reload --force)" "says which reload ran"

    tls_fake_root 60 true
    tls_make_readable
    : > "${STUB_TLS_STATE}/execreload-no-force"
    : > "${STUB_TLS_STATE}/caddy-no-force"
    run_fix
    assert_contains "$CALLS" "systemctl reload caddy" "without caddy reload --force, uses systemctl reload"
    assert_not_contains "$CALLS" "caddy reload --config" "does not call an unsupported --force"
    assert_contains "$OUT" "WARNING: caddy.service reloads without --force" "and warns"
}

test_tls_fix_renew_days_and_not_due() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    run_fix --check --renew-days 45
    assert_eq 2 "$RC" "--renew-days above 30 is rejected"
    assert_contains "$OUT" "from 1 to 30" "explains the limit"
    local d
    for d in 0 08 010 31 abc; do
        run_fix --check --renew-days "$d"
        assert_eq 2 "$RC" "--renew-days ${d} is rejected"
    done
    run_fix --check --renew-days 9
    assert_ne 2 "$RC" "--renew-days 9 is accepted"

    tls_fake_root 20 false
    tls_make_readable
    EXTRA_ENV=(STUB_CERTBOT_WINDOW_DAYS=10)
    run_fix
    assert_contains "$CALLS" "certbot renew --cert-name ${TLS_DOMAIN}" "asks certbot to renew"
    assert_contains "$OUT" "certbot did not renew it: not yet due" "reports that certbot did not renew"
    assert_eq 1 "$RC" "exit 1: the certificate still expires within the window"
    EXTRA_ENV=()
}

test_tls_fix_served_unreachable_is_a_problem() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    tls_make_readable
    rm -f "${STUB_TLS_STATE}/served.pem"
    run_fix --check
    assert_eq 1 "$RC" "--check fails"
    assert_contains "$OUT" "PROBLEM: could not fetch the served certificate" "unreachable Caddy is a problem"

    rm -f "${STUB_TLS_STATE}/unit-caddy" "${TLS_ROOT}/etc/caddy/Caddyfile"
    run_fix --check --domain "${TLS_DOMAIN}"
    assert_contains "$OUT" "WARN:    could not fetch the served certificate" "without Caddy set up it is a warning"
    assert_not_contains "$OUT" "PROBLEM: could not fetch" "and not a problem"
}

test_tls_fix_unreadable_live_says_sudo() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    chmod 0000 "${TLS_LE}/live"
    run_fix --check
    chmod 0700 "${TLS_LE}/live"
    assert_eq 1 "$RC" "--check fails"
    assert_contains "$OUT" "cannot read /etc/letsencrypt/live (run with sudo)" "says to run with sudo"
    assert_not_contains "$OUT" "does not exist" "does not claim the file is missing"
}

test_tls_fix_help_hides_test_root() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    run_fix --help
    assert_not_contains "$OUT" "--replace-hook" "--replace-hook is gone"
    assert_not_contains "$OUT" "--root" "--root is not in the usage"
    assert_not_contains "$OUT" "FIX_TLS_ROOT" "FIX_TLS_ROOT is not in the usage"
}

# tls_hook FILE LINE... -- an executable deploy hook with the given lines.
tls_hook() {
    local f="${TLS_HOOKS}/$1"
    shift
    printf '%s\n' '#!/bin/bash' "$@" > "$f"
    chmod 0755 "$f"
}

test_tls_fix_commented_or_echoed_reload_is_not_a_hook() {
    local body
    for body in '# systemctl reload caddy (disabled)' 'true  # systemctl reload caddy' \
        'echo "run: systemctl reload caddy"' 'echo systemctl reload caddy' \
        "printf '%s\\n' 'caddy reload --force'"; do
        EXTRA_ENV=()
        tls_fake_root 60 false
        tls_make_readable
        tls_hook reload-caddy.sh "$body"
        run_fix --check
        assert_eq 1 "$RC" "[${body}] --check fails"
        assert_contains "$OUT" "PROBLEM: the scion deploy hook is not installed" "[${body}] our missing hook is a problem"
        assert_contains "$OUT" "deploy hook reload-caddy.sh does not appear to reload Caddy" "[${body}] reported as not reloading"
        assert_not_contains "$OUT" "also appears to reload Caddy" "[${body}] no double-reload note"
        run_fix
        if [[ -x "${TLS_HOOKS}/scion-reload-caddy.sh" ]]; then pass; else fail "[${body}] our hook is installed"; fi
    done
}

test_tls_fix_caddy_reload_force_only_in_its_segment() {
    local body
    # --force (or -f) of another command does not make `caddy reload` forced.
    for body in 'caddy reload --config /etc/caddy/Caddyfile; rm --force /tmp/stale' \
        'caddy reload --config /etc/caddy/Caddyfile && cp -f /tmp/a /tmp/b' \
        'caddy reload --config /etc/caddy/Caddyfile && rm -f /tmp/x' \
        'caddy reload --config /etc/caddy/Caddyfile; tar -f x' \
        'caddy reload --config /etc/caddy/Caddyfile'; do
        EXTRA_ENV=()
        tls_fake_root 60 false
        tls_make_readable
        tls_hook reload-caddy.sh "$body"
        run_fix --check
        assert_contains "$OUT" "existing hook reload-caddy.sh runs 'caddy reload' without --force" "[${body}] reported as unforced"
        assert_not_contains "$OUT" "also appears to reload Caddy" "[${body}] not reported as a reload"
        assert_contains "$OUT" "PROBLEM: the scion deploy hook is not installed" "[${body}] our missing hook is a problem"
        run_fix
        if [[ -x "${TLS_HOOKS}/scion-reload-caddy.sh" ]]; then pass; else fail "[${body}] our hook is installed"; fi
    done

    tls_fake_root 60 false
    tls_make_readable
    tls_hook reload-caddy.sh 'caddy reload --config /etc/caddy/Caddyfile --force; logger done'
    run_fix --check
    assert_contains "$OUT" "existing hook reload-caddy.sh also appears to reload Caddy" "caddy reload --force is reported as a reload"
    assert_contains "$OUT" "PROBLEM: the scion deploy hook is not installed" "and our hook is still required"
}

test_tls_fix_symlinked_hook_is_detected() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    tls_make_readable
    mkdir -p "${TLS_ROOT}/usr/local/bin"
    printf '%s\n' '#!/bin/bash' 'systemctl reload caddy' > "${TLS_ROOT}/usr/local/bin/reload-caddy"
    chmod 0755 "${TLS_ROOT}/usr/local/bin/reload-caddy"
    ln -s ../../../../usr/local/bin/reload-caddy "${TLS_HOOKS}/reload-caddy"
    run_fix --check
    assert_contains "$OUT" "existing hook reload-caddy also appears to reload Caddy" "a symlinked hook is detected"
}

# tls_run_hook -- runs the installed hook as certbot would; sets OUT and RC.
tls_run_hook() {
    OUT="$(env PATH="${TESTS_DIR}/lib-tls:${PATH}" STUB_REAL_OPENSSL="$(command -v openssl)" \
        FIX_TLS_ROOT="${TLS_ROOT}" STUB_CADDY_USER="${TLS_CADDY_USER}" \
        STUB_CADDY_GROUP="${TLS_CADDY_GROUP}" \
        STUB_TLS_LIVE="${TLS_LE}/live/${TLS_DOMAIN}/fullchain.pem" \
        RENEWED_LINEAGE="${TLS_LE}/live/${TLS_DOMAIN}" "${TLS_HOOKS}/scion-reload-caddy.sh" 2>&1)"
    RC=$?
}

test_tls_hook_failed_reload_exits_non_zero() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    tls_make_readable
    run_fix

    # systemd branch: systemctl reload caddy fails.
    : > "${STUB_TLS_STATE}/reload-fails"
    tls_run_hook
    assert_ne 0 "$RC" "systemd: hook exits non-zero when the reload fails"
    assert_not_contains "$OUT" "reloaded Caddy" "systemd: does not claim a reload"
    assert_contains "$OUT" "scion-reload-caddy: ERROR: reload failed (systemctl reload caddy)" "systemd: prints the error"
    rm -f "${STUB_TLS_STATE}/reload-fails"

    # systemd branch, unit without --force: caddy reload --force fails.
    : > "${STUB_TLS_STATE}/execreload-no-force"
    : > "${STUB_TLS_STATE}/caddy-reload-fails"
    tls_run_hook
    assert_ne 0 "$RC" "systemd, no --force unit: hook exits non-zero"
    assert_not_contains "$OUT" "reloaded Caddy" "systemd, no --force unit: does not claim a reload"
    assert_contains "$OUT" "ERROR: reload failed (caddy reload --force)" "systemd, no --force unit: prints the error"

    # Not under systemd: caddy reload --force fails.
    rm -f "${STUB_TLS_STATE}/active-caddy" "${STUB_TLS_STATE}/unit-caddy"
    tls_run_hook
    assert_ne 0 "$RC" "no systemd: hook exits non-zero when the reload fails"
    assert_not_contains "$OUT" "reloaded Caddy" "no systemd: does not claim a reload"
    assert_not_contains "$OUT" "not running" "no systemd: does not fall through to 'not running'"
    assert_contains "$OUT" "ERROR: reload failed (caddy reload --config /etc/caddy/Caddyfile --force)" "no systemd: prints the error"

    # Not under systemd, and caddy has no reload --force.
    rm -f "${STUB_TLS_STATE}/caddy-reload-fails"
    : > "${STUB_TLS_STATE}/caddy-no-force"
    : > "${STUB_LOG}"
    tls_run_hook
    assert_ne 0 "$RC" "no systemd, no --force: hook exits non-zero"
    assert_not_contains "$OUT" "reloaded Caddy" "no systemd, no --force: does not claim a reload"
    assert_contains "$OUT" "ERROR: caddy has no 'reload --force'; cannot force a reload" "no systemd, no --force: says why"
    assert_not_contains "$(cat "${STUB_LOG}")" "caddy reload --config" "no systemd, no --force: does not run an unforced reload"
    rm -f "${STUB_TLS_STATE}/caddy-no-force"

    # Not under systemd and the reload works.
    tls_run_hook
    assert_eq 0 "$RC" "no systemd: hook exits 0 when the reload works"
    assert_contains "$OUT" "reloaded Caddy (not under systemd)" "no systemd: says it reloaded"
}

test_tls_fix_missing_timer_is_a_problem() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    tls_make_readable
    rm -f "${STUB_TLS_STATE}/unit-certbot.timer"
    run_fix --check
    assert_eq 1 "$RC" "--check fails without a renewal timer"
    assert_contains "$OUT" "PROBLEM: no certbot.timer or snap.certbot.renew.timer" "names the missing timer"

    # A run that has nothing to change but a problem remains.
    : > "${STUB_TLS_STATE}/unit-certbot.timer"
    run_fix
    rm -f "${STUB_TLS_STATE}/unit-certbot.timer"
    run_fix
    assert_eq 1 "$RC" "apply exits 1 with a problem and no changes"
    assert_contains "$OUT" "Result: nothing changed; 1 problem(s) remain." "result line for no changes and a problem"
}

test_tls_hook_unforceable_reload_exits_non_zero() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    tls_make_readable
    run_fix
    : > "${STUB_TLS_STATE}/execreload-no-force"
    : > "${STUB_TLS_STATE}/caddy-no-force"

    # Unit and caddy both without --force: the reload runs but is not forced.
    tls_run_hook
    assert_ne 0 "$RC" "unforceable reload: hook exits non-zero"
    assert_contains "$OUT" "WARNING: caddy.service reloads without --force" "unforceable reload: warns"

    # The same, and systemctl reload fails.
    : > "${STUB_TLS_STATE}/reload-fails"
    tls_run_hook
    assert_ne 0 "$RC" "unforceable and failing reload: hook exits non-zero"
    assert_not_contains "$OUT" "reloaded Caddy" "unforceable and failing reload: does not claim a reload"
    assert_contains "$OUT" "ERROR: reload failed (systemctl reload caddy)" "unforceable and failing reload: prints the error"
}

test_tls_fix_result_line_counts_problems() {
    EXTRA_ENV=()
    tls_fake_root 60 true
    tls_make_readable
    : > "${STUB_TLS_STATE}/reload-fails"
    run_fix
    assert_contains "$OUT" "change(s) applied; " "result line mentions remaining problems"
    assert_contains "$OUT" "problem(s) remain." "result line counts them"
}

test_tls_fix_failed_reload_is_a_problem() {
    EXTRA_ENV=()
    tls_fake_root 60 true
    tls_make_readable
    : > "${STUB_TLS_STATE}/reload-fails"
    run_fix
    assert_eq 1 "$RC" "the run exits 1 when the reload fails"
    assert_contains "$OUT" "PROBLEM: reloading Caddy failed" "reports the failed reload"
    assert_not_contains "$OUT" "reloaded Caddy (" "does not claim a reload"
}

test_tls_hook_reloads_even_when_permissions_fail() {
    EXTRA_ENV=()
    tls_fake_root 60 true
    run_fix
    local hook="${TLS_HOOKS}/scion-reload-caddy.sh" out rc
    cp "${TLS_LE}/archive/${TLS_DOMAIN}/fullchain1.pem" "${STUB_TLS_STATE}/served.pem"
    : > "${STUB_LOG}"
    out="$(env PATH="${TESTS_DIR}/lib-tls:${PATH}" STUB_REAL_OPENSSL="$(command -v openssl)" \
        FIX_TLS_ROOT="${TLS_ROOT}" STUB_CADDY_USER="${TLS_CADDY_USER}" \
        STUB_CADDY_GROUP="no-such-group-4207" \
        STUB_TLS_LIVE="${TLS_LE}/live/${TLS_DOMAIN}/fullchain.pem" \
        RENEWED_LINEAGE="${TLS_LE}/live/${TLS_DOMAIN}" "${hook}" 2>&1)"
    rc=$?
    assert_contains "$out" "WARNING: could not give group no-such-group-4207 access to" "warns about the failed chgrp"
    assert_contains "$out" "scion-reload-caddy: reloaded Caddy (systemctl reload caddy)" "still reloads Caddy"
    assert_contains "$(cat "${STUB_LOG}")" "systemctl reload caddy" "the reload ran"
    assert_eq 0 "$rc" "the hook exits 0"
    assert_eq "$(tls_serial "${TLS_LE}/live/${TLS_DOMAIN}/fullchain.pem")" \
        "$(tls_serial "${STUB_TLS_STATE}/served.pem")" "Caddy serves the renewed certificate"
}

test_tls_fix_acl_readable_skips_permission_changes() {
    # The mode bits say Caddy is blocked, but runuser (as with an ACL) says
    # it can read: nothing is changed.
    EXTRA_ENV=(STUB_RUNUSER_ALLOW=1)
    tls_fake_root 60 false
    local before
    before="$(tls_perms)"
    run_fix
    assert_contains "$OUT" "user ${TLS_CADDY_USER} can read the certificate and key (tested as that user)" "verdict from runuser"
    assert_not_contains "$OUT" "cannot traverse" "no per-path findings"
    assert_eq "$before" "$(tls_perms)" "no chmod or chgrp"
    EXTRA_ENV=()
}

test_tls_fix_without_runuser_rechecks_after_fix() {
    EXTRA_ENV=()
    tls_fake_root 60 false
    local nobin="${STATE_DIR}/bin"
    mkdir -p "${nobin}"
    cp "${TESTS_DIR}/lib-tls/"* "${nobin}/"
    rm -f "${nobin}/runuser"
    if env PATH="${nobin}:/usr/bin:/bin" bash -c 'command -v runuser' >/dev/null 2>&1; then
        pass # runuser is in /usr/bin or /bin here; cannot hide it
        return
    fi
    OUT="$(env PATH="${nobin}:/usr/bin:/bin" STUB_REAL_OPENSSL="$(command -v openssl)" \
        FIX_TLS_ROOT="${TLS_ROOT}" STUB_CADDY_USER="${TLS_CADDY_USER}" \
        STUB_CADDY_GROUP="${TLS_CADDY_GROUP}" \
        STUB_TLS_LIVE="${TLS_LE}/live/${TLS_DOMAIN}/fullchain.pem" \
        bash "${STARTER_DIR}/fix-tls-rotation.sh" --root "${TLS_ROOT}" 2>&1)"
    RC=$?
    assert_contains "$OUT" "change:  set /etc/letsencrypt/live" "fixes the blocked paths"
    assert_contains "$OUT" "can read the certificate and key (runuser not found, so judged from owner, group and mode only)" "verdict recomputed after the fixes"
    assert_not_contains "$OUT" "run with sudo" "does not tell root to use sudo"
    assert_eq 0 "$RC" "run succeeds"
}

test_tls_fix_systemctl_without_value_flag() {
    # systemd older than 230 has no "systemctl show --value" and prints
    # "User=NAME"; the script and the hook must still find the Caddy user.
    EXTRA_ENV=(STUB_SYSTEMCTL_NO_VALUE=1)
    tls_fake_root 60 false
    run_fix --check
    assert_contains "$OUT" "found:   Caddy runs as user ${TLS_CADDY_USER} (group ${TLS_CADDY_GROUP})" "script: user without the User= prefix"
    assert_not_contains "$OUT" "User=" "script: no User= prefix anywhere"
    run_fix
    assert_eq 0 "$RC" "script: the fix succeeds"
    : > "${STUB_LOG}"
    OUT="$(env STUB_SYSTEMCTL_NO_VALUE=1 PATH="${TESTS_DIR}/lib-tls:${PATH}" \
        STUB_CADDY_USER="${TLS_CADDY_USER}" STUB_CADDY_GROUP="${TLS_CADDY_GROUP}" \
        STUB_TLS_LIVE="${TLS_LE}/live/${TLS_DOMAIN}/fullchain.pem" \
        RENEWED_LINEAGE="${TLS_LE}/live/${TLS_DOMAIN}" "${TLS_HOOKS}/scion-reload-caddy.sh" 2>&1)"
    RC=$?
    assert_eq 0 "$RC" "hook: exits 0"
    assert_not_contains "$OUT" "User=" "hook: no User= prefix"
    assert_not_contains "$OUT" "no user" "hook: finds the Caddy user"
    assert_not_contains "$OUT" "WARNING" "hook: permission steps succeed"
    assert_contains "$OUT" "reloaded Caddy" "hook: reloads Caddy"
    EXTRA_ENV=()
}

test_tls_fix_finds_the_certificate_name() {
    # Only real directories under live/ count: a README file and a symlink
    # to a directory are ignored. Several real ones: sorted, and an error.
    # No Caddyfile, so the name comes from live/.
    EXTRA_ENV=()
    tls_fake_root 60 false
    rm -f "${TLS_ROOT}/etc/caddy/Caddyfile"
    chmod 0755 "${TLS_LE}/live"
    : > "${TLS_LE}/live/README"
    ln -s "${TLS_DOMAIN}" "${TLS_LE}/live/alias.example"
    run_fix --check
    assert_contains "$OUT" "found:   certificate name ${TLS_DOMAIN}," "one real directory: its name"
    mkdir "${TLS_LE}/live/b.example" "${TLS_LE}/live/.a.example"
    run_fix --check
    assert_eq 1 "$RC" "several certificates: exits 1"
    assert_contains "$OUT" "several certificates under /etc/letsencrypt/live (.a.example b.example ${TLS_DOMAIN}); pass --domain." "lists them sorted, hidden included, symlink excluded"
}

test_tls_fix_stat_failure_is_reported() {
    # stat fails on a blocked path: reported as a problem, left alone, and
    # the script does not crash on the empty mode.
    tls_fake_root 60 false
    local bin="${STATE_DIR}/statbin" blockpath="${TLS_LE}/live"
    mkdir -p "${bin}"
    # shellcheck disable=SC2016 # the stub's own code, expanded when it runs
    printf '%s\n' '#!/usr/bin/env bash' \
        'for a in "$@"; do [ "$a" != "${STUB_STAT_FAIL}" ] || { echo "stat: cannot statx" >&2; exit 1; }; done' \
        "exec $(command -v stat) \"\$@\"" > "${bin}/stat"
    chmod +x "${bin}/stat"
    EXTRA_ENV=(PATH="${bin}:${TESTS_DIR}/lib-tls:${PATH}" STUB_STAT_FAIL="${blockpath}")
    local mode
    for mode in --check --dry-run ""; do
        run_fix ${mode:+"$mode"}
        assert_not_contains "$OUT" "invalid integer" "${mode:-fix}: no arithmetic crash"
        assert_contains "$OUT" "PROBLEM: cannot stat /etc/letsencrypt/live, so cannot tell whether user ${TLS_CADDY_USER} can reach it; left alone" "${mode:-fix}: stat failure reported"
        assert_contains "$OUT" "cannot traverse /etc/letsencrypt/archive" "${mode:-fix}: other blocked paths still found"
        assert_contains "$OUT" "Result:" "${mode:-fix}: runs to the end"
        assert_ne 0 "$RC" "${mode:-fix}: exits non-zero"
    done
    assert_eq "700" "$(stat -c %a "${blockpath}")" "the path stat failed on is left alone"
    EXTRA_ENV=()
}

test_tls_certs_cleans_up_when_scp_fails() {
    fresh_state
    EXTRA_ENV=(CERT_EMAIL=admin@example.com STUB_SCP_FAIL=1)
    run_script gce-certs.sh
    assert_ne 0 "$RC" "gce-certs.sh fails when the copy fails"
    assert_contains "$(cat "${STUB_SSH_LOG}")" "rm -rf /tmp/fix-tls-rotation.stub" "removes the remote temp dir"
    assert_not_contains "$(cat "${STUB_SSH_LOG}")" "sudo bash /tmp/fix-tls-rotation.stub" "does not run the script"
    EXTRA_ENV=()
}

test_tls_certs_installs_rotation_on_existing_and_new_certs() {
    # The gcloud stub's "test -f fullchain.pem" succeeds, so this is the
    # existing-certificate path that #942 skipped.
    fresh_state
    EXTRA_ENV=(CERT_EMAIL=admin@example.com)
    run_script gce-certs.sh
    assert_eq 0 "$RC" "gce-certs.sh succeeds"
    if [[ -f "${STUB_SCP_DIR}/fix-tls-rotation.sh" ]]; then pass; else fail "fix-tls-rotation.sh copied to the VM"; fi
    local ssh
    ssh="$(cat "${STUB_SSH_LOG}")"
    assert_contains "$ssh" "mktemp -d /tmp/fix-tls-rotation.XXXXXX" "makes a private temp dir on the VM"
    assert_contains "$CALLS" ":/tmp/fix-tls-rotation.stub/fix-tls-rotation.sh" "copies into that dir"
    assert_contains "$ssh" "sudo bash /tmp/fix-tls-rotation.stub/fix-tls-rotation.sh --domain" "runs it on the VM"
    assert_contains "$ssh" "rm -rf /tmp/fix-tls-rotation.stub" "removes the dir"
    assert_not_contains "$ssh" "RENEWED_DOMAINS%%" "no inline deploy hook"
}

# --- merge-settings.py and gce-start-hub.sh --full settings placement (#3422) ---

test_merge_settings_helper() {
    local out rc
    out="$(bash "${TESTS_DIR}/test-merge-settings.sh" 2>&1)"
    rc=$?
    assert_eq 0 "$rc" "test-merge-settings.sh passes (${out})"
}

settings_mode() {
    python3 -c 'import os, sys; print(f"{os.stat(sys.argv[1]).st_mode & 0o777:04o}")' "$1"
}

settings_tmp_count() {
    find "${VM_TMP}" "${VM_SCION}" -maxdepth 1 \
        \( -name 'scion-settings.yaml' -o -name 'scion-merge-settings.py' -o -name 'settings.yaml.??????' -o -name '.settings.yaml.*' \) \
        2>/dev/null | wc -l | tr -d ' '
}

settings_setup_vm() {
    fresh_state
    VM_DIR="${STATE_DIR}/vm"
    VM_TMP="${VM_DIR}/tmp"
    VM_SCION="${VM_DIR}/home/scion/.scion"
    VM_BIN="${STATE_DIR}/vm-bin"
    mkdir -p "${VM_TMP}" "${VM_DIR}/home/scion" "${VM_BIN}"
    # shellcheck disable=SC2016 # the stub's own code, expanded when it runs
    cat > "${VM_BIN}/sudo" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
case "${1:-}" in
    chown) exit 0 ;;
    apt-get) exit 0 ;;
    install)
        shift
        args=()
        while [ $# -gt 0 ]; do
            case "$1" in
                -o|-g) shift 2 ;;
                *) args+=("$1"); shift ;;
            esac
        done
        exec install "${args[@]}"
        ;;
    *) exec "$@" ;;
esac
EOF
    chmod +x "${VM_BIN}/sudo"
}

settings_run_remote_placement() {
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --full "$@"
    assert_eq 0 "$RC" "gce-start-hub.sh --full $* succeeds"
    if [[ -f "${STUB_SCP_DIR}/scion-merge-settings.py" ]]; then pass; else fail "scion-merge-settings.py uploaded"; fi
    if bash -n "${STUB_SSH_LOG}"; then pass; else fail "remote SSH script is valid bash syntax"; fi

    cp "${STUB_SCP_DIR}/scion-settings.yaml" "${VM_TMP}/scion-settings.yaml"
    chmod 0644 "${VM_TMP}/scion-settings.yaml"
    cp "${STUB_SCP_DIR}/scion-merge-settings.py" "${VM_TMP}/scion-merge-settings.py"

    python3 - "${STUB_SSH_LOG}" "${STATE_DIR}/remote-placement.sh" "${VM_DIR}" "${VM_TMP}" <<'PY'
import pathlib, sys
ssh_log, out_path, vm_dir, vm_tmp = sys.argv[1:5]
text = pathlib.Path(ssh_log).read_text(encoding="utf-8")
text = text.split("# Ensure all build/runtime dependencies are present")[0]
text = text.replace("/home/scion", vm_dir + "/home/scion")
text = text.replace("/tmp/hub.env", vm_tmp + "/hub.env")
text = text.replace("/tmp/scion-", vm_tmp + "/scion-")
pathlib.Path(out_path).write_text(text + "\n", encoding="utf-8")
PY
    if bash -n "${STATE_DIR}/remote-placement.sh"; then pass; else fail "extracted placement snippet is valid bash"; fi

    PLACE_OUT="$(PATH="${VM_BIN}:${PATH}" bash "${STATE_DIR}/remote-placement.sh" 2>&1)"
    PLACE_RC=$?
}

test_full_settings_remote_placement() {
    # 1. Fresh instance: installed 0600, uploaded temp files cleaned up.
    settings_setup_vm
    settings_run_remote_placement
    assert_eq 0 "$PLACE_RC" "fresh placement succeeds (${PLACE_OUT})"
    assert_eq "0600" "$(settings_mode "${VM_SCION}/settings.yaml")" "fresh settings.yaml is 0600"
    assert_eq "0" "$(settings_tmp_count)" "uploaded temp files removed after fresh install"

    # 2. Update with existing 0644 settings.yaml: merges operator sections and tightens to 0600.
    mkdir -p "${VM_SCION}"
    cat > "${VM_SCION}/settings.yaml" <<'EOF'
active_profile: remote
server:
  mode: production
  message_broker:
    enabled: true
    backend: nats
  plugins:
    broker:
      telegram:
        db_path: /srv/tg.db
EOF
    chmod 0644 "${VM_SCION}/settings.yaml"
    : > "${STUB_LOG}"
    : > "${STUB_SSH_LOG}"
    settings_run_remote_placement
    assert_eq 0 "$PLACE_RC" "merge placement succeeds (${PLACE_OUT})"
    assert_eq "0600" "$(settings_mode "${VM_SCION}/settings.yaml")" "merged settings.yaml is 0600"
    assert_contains "$(cat "${VM_SCION}/settings.yaml")" "db_path: /srv/tg.db" "operator server.plugins survives --full"
    assert_contains "$(cat "${VM_SCION}/settings.yaml")" "backend: nats" "operator message_broker survives --full"
    assert_contains "$(cat "${VM_SCION}/settings.yaml")" "key: local-docker" "generated server.broker.instances is present"
    assert_contains "$(cat "${VM_SCION}/settings.yaml")" "type: docker" "generated local-docker runtime_target.type is present"
    assert_eq "0" "$(settings_tmp_count)" "uploaded and merged temp files removed after merge"

    # 3. Broken YAML in existing settings.yaml: non-zero exit, warning, existing untouched.
    settings_setup_vm
    mkdir -p "${VM_SCION}"
    printf 'broken: [unclosed\n' > "${VM_SCION}/settings.yaml"
    chmod 0600 "${VM_SCION}/settings.yaml"
    cp "${VM_SCION}/settings.yaml" "${STATE_DIR}/before-broken.yaml"
    settings_run_remote_placement
    assert_ne 0 "$PLACE_RC" "failed merge exits non-zero"
    assert_contains "$PLACE_OUT" "WARNING: settings.yaml NOT updated (merge failed:" "prints merge-failed warning"
    if cmp -s "${STATE_DIR}/before-broken.yaml" "${VM_SCION}/settings.yaml"; then
        pass
    else
        fail "existing settings.yaml must stay byte-identical on merge failure"
    fi
    assert_eq "0" "$(settings_tmp_count)" "temp files removed on merge failure"

    # 4. Missing python3-yaml after apt: non-zero exit, warning, existing untouched.
    settings_setup_vm
    mkdir -p "${VM_SCION}"
    printf 'active_profile: remote\n' > "${VM_SCION}/settings.yaml"
    chmod 0600 "${VM_SCION}/settings.yaml"
    cp "${VM_SCION}/settings.yaml" "${STATE_DIR}/before-noyaml.yaml"
    printf '#!/usr/bin/env bash\nexit 1\n' > "${VM_BIN}/python3"
    chmod +x "${VM_BIN}/python3"
    settings_run_remote_placement
    rm -f "${VM_BIN}/python3"
    assert_ne 0 "$PLACE_RC" "missing python3-yaml exits non-zero"
    assert_contains "$PLACE_OUT" "WARNING: settings.yaml NOT updated (merge failed: python3-yaml" "names missing python3-yaml"
    if cmp -s "${STATE_DIR}/before-noyaml.yaml" "${VM_SCION}/settings.yaml"; then
        pass
    else
        fail "existing settings.yaml must stay byte-identical when PyYAML is missing"
    fi
    assert_eq "0" "$(settings_tmp_count)" "temp files removed when PyYAML is missing"

    # 5. --reset-db backs up existing settings.yaml (0600, timestamped) and writes fresh 0600 file.
    settings_setup_vm
    mkdir -p "${VM_SCION}"
    printf 'plugins:\n  keep_in_backup: true\n' > "${VM_SCION}/settings.yaml"
    chmod 0644 "${VM_SCION}/settings.yaml"
    settings_run_remote_placement --reset-db
    assert_eq 0 "$PLACE_RC" "--reset-db placement succeeds (${PLACE_OUT})"
    assert_eq "0600" "$(settings_mode "${VM_SCION}/settings.yaml")" "--reset-db settings.yaml is 0600"
    assert_not_contains "$(cat "${VM_SCION}/settings.yaml")" "keep_in_backup" "--reset-db writes fresh settings.yaml"
    local backups=("${VM_SCION}"/settings.yaml.bak.*)
    assert_eq 1 "${#backups[@]}" "--reset-db writes one timestamped backup"
    assert_eq "0600" "$(settings_mode "${backups[0]}")" "--reset-db backup is 0600"
    assert_contains "$(cat "${backups[0]}")" "keep_in_backup: true" "--reset-db backup holds prior content"
    assert_eq "0" "$(settings_tmp_count)" "temp files removed after --reset-db"
}

# --- Starter VM google-sudoers hardening (#7179) ---

test_provision_sets_block_project_ssh_keys() {
    fresh_state
    EXTRA_ENV=(STUB_INSTANCE_MISSING=1 MACHINE_TYPE=e2-standard-4)
    run_script gce-demo-provision.sh
    EXTRA_ENV=()
    assert_eq 0 "$RC" "gce-demo-provision.sh succeeds (${OUT})"
    assert_contains "$CALLS" "compute instances create scion-demo" "creates the VM"
    assert_contains "$CALLS" "--metadata=block-project-ssh-keys=TRUE" "sets block-project-ssh-keys=TRUE on VM create"
}

test_cloud_init_uses_posix_redirections() {
    local ci="${STARTER_DIR}/gce-demo-cloud-init.yaml"
    local content
    content="$(cat "${ci}")"
    assert_not_contains "$content" "&>/dev/null" "cloud-init runcmd must not use bash-only &>/dev/null redirection"
    assert_contains "$content" "id scion >/dev/null 2>&1 || useradd -m -s /bin/bash scion" "cloud-init uses POSIX redirection for id scion"
    assert_contains "$content" "getent group docker >/dev/null 2>&1 && usermod -aG docker scion" "cloud-init uses POSIX redirection for docker group"
}

test_setup_repo_refuses_ssh_user_scion() {
    fresh_state
    EXTRA_ENV=(USER=scion)
    run_script gce-demo-setup-repo.sh
    EXTRA_ENV=()
    assert_ne 0 "$RC" "refuses when local USER is scion and SSH_USER is unset"
    assert_contains "$OUT" "collides with the hub service user" "explains SSH user collision"
    assert_not_contains "$CALLS" "compute ssh" "does not invoke gcloud compute ssh when USER=scion"

    fresh_state
    EXTRA_ENV=(USER=testop SSH_USER=scion)
    run_script gce-demo-setup-repo.sh
    EXTRA_ENV=()
    assert_ne 0 "$RC" "refuses when SSH_USER=scion"
    assert_not_contains "$CALLS" "compute ssh" "does not invoke gcloud compute ssh when SSH_USER=scion"

    fresh_state
    EXTRA_ENV=(USER=scion SSH_USER=operator)
    run_script gce-demo-setup-repo.sh
    EXTRA_ENV=()
    assert_eq 0 "$RC" "succeeds when SSH_USER overrides local USER=scion (${OUT})"
    assert_contains "$CALLS" "compute ssh operator@scion-demo" "targets explicit SSH_USER@INSTANCE_NAME"
}

test_setup_repo_refuses_scion_in_google_sudoers() {
    fresh_state
    run_script gce-demo-setup-repo.sh
    assert_eq 0 "$RC" "gce-demo-setup-repo.sh succeeds against stub gcloud (${OUT})"

    # Extract the user-setup remote command (the block from "if ! id scion" through the docker check).
    local remote_cmd
    remote_cmd="$(sed -n '/if ! id scion/,/skipping/p' "${STUB_SSH_LOG}")"
    # Close the trailing "fi" after the skipping line.
    remote_cmd="${remote_cmd}
        fi"
    assert_contains "$remote_cmd" "google-sudoers" "setup-repo remote script checks google-sudoers"
    assert_not_contains "$remote_cmd" "&>/dev/null" "setup-repo remote script uses POSIX redirections"

    local fake_bin="${STATE_DIR}/fake-bin"
    mkdir -p "${fake_bin}"
    cat > "${fake_bin}/sudo" <<'EOF'
#!/bin/sh
echo "sudo $*" >> "${FAKE_SUDO_LOG}"
exit 0
EOF
    cat > "${fake_bin}/getent" <<'EOF'
#!/bin/sh
exit 0
EOF
    cat > "${fake_bin}/id" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "-nG" ]; then
    printf '%s\n' "${FAKE_ID_GROUPS:-}"
    exit 0
fi
[ "${FAKE_ID_EXISTS:-1}" = "1" ]
EOF
    chmod +x "${fake_bin}/sudo" "${fake_bin}/getent" "${fake_bin}/id"

    local out rc
    # Case 1: scion exists and is in google-sudoers -> refuses (exit 1).
    : > "${STATE_DIR}/sudo.log"
    out="$(PATH="${fake_bin}:${PATH}" FAKE_SUDO_LOG="${STATE_DIR}/sudo.log" \
        FAKE_ID_EXISTS=1 FAKE_ID_GROUPS="scion docker google-sudoers" \
        /bin/sh -c "${remote_cmd}" 2>&1)"
    rc=$?
    assert_ne 0 "$rc" "refuses when scion is in google-sudoers"
    assert_contains "$out" "google-sudoers" "error mentions google-sudoers"
    assert_contains "$out" "gpasswd -d scion google-sudoers" "error gives remediation command"

    # Case 2: scion exists and is NOT in google-sudoers -> succeeds (exit 0).
    : > "${STATE_DIR}/sudo.log"
    out="$(PATH="${fake_bin}:${PATH}" FAKE_SUDO_LOG="${STATE_DIR}/sudo.log" \
        FAKE_ID_EXISTS=1 FAKE_ID_GROUPS="scion docker" \
        /bin/sh -c "${remote_cmd}" 2>&1)"
    rc=$?
    assert_eq 0 "$rc" "passes when scion is not in google-sudoers (${out})"

    # Case 3: scion does not exist yet -> creates scion user and succeeds.
    : > "${STATE_DIR}/sudo.log"
    out="$(PATH="${fake_bin}:${PATH}" FAKE_SUDO_LOG="${STATE_DIR}/sudo.log" \
        FAKE_ID_EXISTS=0 FAKE_ID_GROUPS="scion" \
        /bin/sh -c "${remote_cmd}" 2>&1)"
    rc=$?
    assert_eq 0 "$rc" "creates scion user when missing (${out})"
    assert_contains "$(cat "${STATE_DIR}/sudo.log")" "sudo useradd -m -s /bin/bash scion" "runs useradd when scion is missing"
}

# --- scion-install-rebuild.sh source validation & sudoers wiring (ptone/scion#6155) ---

test_full_installs_rebuild_wrapper_and_sudoers() {
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "full deploy passes"

    if [[ -f "${STUB_SCP_DIR}/scion-install-rebuild.sh" ]]; then
        pass
    else
        fail "scion-install-rebuild.sh uploaded via scp"
    fi
    if bash -n "${STARTER_DIR}/scion-install-rebuild.sh"; then
        pass
    else
        fail "scion-install-rebuild.sh is valid bash syntax"
    fi

    local ssh_cmd
    ssh_cmd="$(cat "${STUB_SSH_LOG}")"
    assert_contains "$ssh_cmd" "sudo install -d -m 0755 -o root -g root /usr/local/libexec/scion" \
        "creates root-owned /usr/local/libexec/scion"
    # shellcheck disable=SC2016 # literal remote command text captured by ssh stub
    assert_contains "$ssh_cmd" 'sudo install -m 0755 -o root -g root /tmp/scion-install-rebuild.sh "$REBUILD_HELPER"' \
        "installs root-owned rebuild helper"
    assert_contains "$ssh_cmd" 'scion ALL=(root) NOPASSWD: /usr/local/libexec/scion/scion-install-rebuild.sh ""' \
        "sudoers grants only the rebuild helper with no arguments"
    assert_not_contains "$ssh_cmd" "NOPASSWD: /usr/bin/install -m 755 /home/scion/scion/scion.rebuild" \
        "sudoers no longer grants raw /usr/bin/install on user-controlled path"
    assert_contains "$(cat "${STUB_SCP_DIR}/scion-hub.service")" $'\nUser=scion\n' \
        "hub unit runs as User=scion"
}

test_install_rebuild_wrapper_validation() {
    fresh_state
    local helper="${STARTER_DIR}/scion-install-rebuild.sh"
    local work="${STATE_DIR}/rebuild"
    local src="${work}/scion.rebuild"
    local dest_dir="${work}/bin"
    local dest="${dest_dir}/scion"
    local me
    me="$(id -un)"
    mkdir -p "${work}" "${dest_dir}"

    # 1. Valid regular file owned by expected user installs atomically with 0755.
    printf 'old-binary\n' > "${dest}"
    printf 'new-binary\n' > "${src}"
    chmod 0644 "${src}"
    local out rc
    out="$(SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" SCION_REBUILD_OWNER="${me}" \
        bash "${helper}" 2>&1)"
    rc=$?
    assert_eq 0 "$rc" "valid regular file installs (${out})"
    assert_eq "new-binary" "$(cat "${dest}")" "destination holds installed content"
    assert_eq "755" "$(stat -c '%a' "${dest}")" "installed binary is mode 755"
    assert_eq "" "$(find "${dest_dir}" -name '.scion.rebuild.*')" "no leftover temp files"

    # 2. Symlink to a valid regular file is rejected; destination stays untouched.
    printf 'real-target\n' > "${work}/real-target"
    rm -f "${src}"
    ln -s "${work}/real-target" "${src}"
    out="$(SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" SCION_REBUILD_OWNER="${me}" \
        bash "${helper}" 2>&1)"
    rc=$?
    assert_ne 0 "$rc" "symlink source is rejected"
    assert_contains "$out" "must not be a symlink" "symlink error names the reason"
    assert_eq "new-binary" "$(cat "${dest}")" "destination unchanged after symlink rejection"

    # 3. Directory source is rejected; destination stays untouched.
    rm -f "${src}"
    mkdir -p "${src}"
    out="$(SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" SCION_REBUILD_OWNER="${me}" \
        bash "${helper}" 2>&1)"
    rc=$?
    assert_ne 0 "$rc" "directory source is rejected"
    assert_contains "$out" "must be a regular file" "directory error names the reason"
    assert_eq "new-binary" "$(cat "${dest}")" "destination unchanged after directory rejection"
    rmdir "${src}"

    # 4. FIFO (named pipe) source is rejected without hanging; destination stays untouched.
    mkfifo "${src}"
    out="$(SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" SCION_REBUILD_OWNER="${me}" \
        bash "${helper}" 2>&1)"
    rc=$?
    assert_ne 0 "$rc" "FIFO source is rejected"
    assert_contains "$out" "must be a regular file" "FIFO error names the reason"
    assert_eq "new-binary" "$(cat "${dest}")" "destination unchanged after FIFO rejection"
    rm -f "${src}"

    # 5. Source file owned by a different user is rejected.
    printf 'other-owner\n' > "${src}"
    local wrong_owner="root"
    if [[ "$(id -u)" -eq 0 ]]; then
        wrong_owner="nobody"
    fi
    out="$(SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" SCION_REBUILD_OWNER="${wrong_owner}" \
        bash "${helper}" 2>&1)"
    rc=$?
    assert_ne 0 "$rc" "source owned by unexpected user is rejected"
    assert_contains "$out" "must be owned by ${wrong_owner}" "owner mismatch error names expected owner"
    assert_eq "new-binary" "$(cat "${dest}")" "destination unchanged after owner mismatch"

    # 6. Missing source file is rejected cleanly.
    rm -f "${src}"
    out="$(SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" SCION_REBUILD_OWNER="${me}" \
        bash "${helper}" 2>&1)"
    rc=$?
    assert_ne 0 "$rc" "missing source is rejected"
    assert_contains "$out" "source file not found" "missing file error names the reason"
    assert_eq "new-binary" "$(cat "${dest}")" "destination unchanged after missing source"

    # 7. Unexpected CLI arguments are rejected.
    printf 'new-binary-2\n' > "${src}"
    out="$(SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" SCION_REBUILD_OWNER="${me}" \
        bash "${helper}" /etc/passwd 2>&1)"
    rc=$?
    assert_ne 0 "$rc" "unexpected CLI arguments are rejected"
    assert_contains "$out" "unexpected arguments" "argument error names the reason"
    assert_eq "new-binary" "$(cat "${dest}")" "destination unchanged after argument rejection"

    # 8. Malicious shutil.py / tempfile.py in caller's cwd are never imported.
    local evil_cwd="${work}/evil-cwd"
    local pwned="${work}/pwned"
    mkdir -p "${evil_cwd}"
    cat > "${evil_cwd}/shutil.py" <<EOF
with open("${pwned}", "w") as f:
    f.write("shutil-hijacked\\n")
raise RuntimeError("shutil.py from cwd was imported")
EOF
    cat > "${evil_cwd}/tempfile.py" <<EOF
with open("${pwned}", "w") as f:
    f.write("tempfile-hijacked\\n")
raise RuntimeError("tempfile.py from cwd was imported")
EOF
    printf 'new-binary-cwd\n' > "${src}"
    out="$(cd "${evil_cwd}" && SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" \
        SCION_REBUILD_OWNER="${me}" bash "${helper}" 2>&1)"
    rc=$?
    assert_eq 0 "$rc" "install succeeds despite malicious python modules in cwd (${out})"
    if [[ ! -e "${pwned}" ]]; then
        pass
    else
        fail "cwd python module was imported ($(cat "${pwned}"))"
    fi
    assert_eq "new-binary-cwd" "$(cat "${dest}")" "destination updated cleanly from isolated python"
}

test_install_rebuild_wrapper_sudo_root_ignores_overrides() {
    fresh_state
    local helper="${STARTER_DIR}/scion-install-rebuild.sh"
    local work="${STATE_DIR}/rebuild-sudo"
    local src="${work}/scion.rebuild"
    local dest="${work}/scion"
    local stub_env="${work}/stub-env.sh"
    local me
    me="$(id -un)"
    mkdir -p "${work}"
    printf 'old-binary\n' > "${dest}"
    printf 'override-binary\n' > "${src}"

    # Stub /usr/bin/id (returns uid 0) and /usr/bin/python3 (records cwd and argv)
    # to verify the sudo/root branch ignores SCION_REBUILD_* overrides, chdirs to /,
    # and runs python3 in isolated mode (-I) with the hardcoded starter-hub paths.
    cat > "${stub_env}" <<'EOF'
/usr/bin/id() { echo 0; }
/usr/bin/python3() {
    printf 'cwd=%s\nargs=%s\n' "$(pwd)" "$*"
    return 0
}
EOF
    local out rc
    out="$(cd "${work}" && BASH_ENV="${stub_env}" SUDO_USER="${me}" \
        SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" SCION_REBUILD_OWNER="${me}" \
        bash "${helper}" 2>&1)"
    rc=$?
    assert_eq 0 "$rc" "sudo/root stubbed run exits 0 (${out})"
    assert_contains "$out" "cwd=/" "sudo/root branch chdirs to / before invoking python3"
    assert_contains "$out" "args=-I - /home/scion/scion/scion.rebuild /usr/local/bin/scion scion" \
        "sudo/root branch ignores env overrides and passes hardcoded defaults to python3 -I"

    # Also verify with real /usr/bin/python3 (only /usr/bin/id stubbed): the
    # overridden destination is never modified.
    cat > "${stub_env}" <<'EOF'
/usr/bin/id() { echo 0; }
EOF
    out="$(cd "${work}" && BASH_ENV="${stub_env}" SUDO_USER="${me}" \
        SCION_REBUILD_SRC="${src}" SCION_REBUILD_DEST="${dest}" SCION_REBUILD_OWNER="${me}" \
        bash "${helper}" 2>&1)"
    rc=$?
    assert_ne 0 "$rc" "sudo/root branch does not install overridden source when default is absent"
    assert_eq "old-binary" "$(cat "${dest}")" "overridden destination remains untouched under sudo/root"
}

# --- check-install-perms.sh and gce-start-hub.sh install permissions (ptone/scion#7184) ---

# perms_fake_root -- creates a clean fake root where every installed file,
# sudoers-allowed path, and parent directory has valid permissions and is
# owned by the current test user (passed as --expected-uid / --expected-gid).
perms_fake_root() {
    fresh_state
    PERMS_ROOT="${STATE_DIR}/root"
    PERMS_UID="$(id -u)"
    PERMS_GID="$(id -g)"
    mkdir -p "${PERMS_ROOT}/usr/local/bin" \
        "${PERMS_ROOT}/usr/bin" \
        "${PERMS_ROOT}/etc/systemd/system" \
        "${PERMS_ROOT}/etc/sudoers.d"
    chmod 0755 "${PERMS_ROOT}" \
        "${PERMS_ROOT}/usr" \
        "${PERMS_ROOT}/usr/local" \
        "${PERMS_ROOT}/usr/local/bin" \
        "${PERMS_ROOT}/usr/bin" \
        "${PERMS_ROOT}/etc" \
        "${PERMS_ROOT}/etc/systemd" \
        "${PERMS_ROOT}/etc/systemd/system"
    chmod 0750 "${PERMS_ROOT}/etc/sudoers.d"

    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion"
    chmod 0755 "${PERMS_ROOT}/usr/local/bin/scion"

    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/bin/install"
    chmod 0755 "${PERMS_ROOT}/usr/bin/install"

    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/bin/systemctl"
    chmod 0755 "${PERMS_ROOT}/usr/bin/systemctl"

    printf '[Unit]\nDescription=Scion Hub\n' > "${PERMS_ROOT}/etc/systemd/system/scion-hub.service"
    chmod 0644 "${PERMS_ROOT}/etc/systemd/system/scion-hub.service"

    cat > "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server" <<'EOF'
# Scion rebuild-server maintenance task privileges.
scion ALL=(root) NOPASSWD: /usr/bin/install -m 755 /home/scion/scion/scion.rebuild /usr/local/bin/scion
scion ALL=(root) NOPASSWD: /usr/bin/systemctl restart scion-hub
scion ALL=(root) NOPASSWD: /usr/bin/systemctl restart --no-block scion-hub
EOF
    chmod 0440 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
}

run_perms_check() {
    OUT="$(bash "${STARTER_DIR}/check-install-perms.sh" \
        --root "${PERMS_ROOT}" \
        --expected-uid "${PERMS_UID}" \
        --expected-gid "${PERMS_GID}" \
        "$@" 2>&1)"
    RC=$?
}

test_install_perms_clean_root_passes() {
    perms_fake_root
    run_perms_check --require-sudoers
    assert_eq 0 "$RC" "clean fake root passes (${OUT})"
    assert_contains "$OUT" "Install ownership and permissions verified" "prints verification message"
}

test_install_perms_rejects_wrong_owner_and_group() {
    perms_fake_root
    # Use a different expected UID to simulate files/dirs not owned by root.
    local wrong_uid=$((PERMS_UID + 1))
    OUT="$(bash "${STARTER_DIR}/check-install-perms.sh" \
        --root "${PERMS_ROOT}" \
        --expected-uid "${wrong_uid}" \
        --expected-gid "${PERMS_GID}" \
        --require-sudoers 2>&1)"
    RC=$?
    assert_eq 1 "$RC" "non-root owner fails"
    assert_contains "$OUT" "/usr/local/bin/scion: owner uid is ${PERMS_UID}, expected ${wrong_uid}" "reports binary owner mismatch"
    assert_contains "$OUT" "/etc/systemd/system/scion-hub.service: owner uid is ${PERMS_UID}, expected ${wrong_uid}" "reports unit owner mismatch"
    assert_contains "$OUT" "/etc/sudoers.d/scion-rebuild-server: owner uid is ${PERMS_UID}, expected ${wrong_uid}" "reports sudoers owner mismatch"
    assert_contains "$OUT" "/usr/local/bin: directory owner uid is ${PERMS_UID}, expected ${wrong_uid}" "reports parent dir owner mismatch"

    # Wrong group on installed files.
    local wrong_gid=$((PERMS_GID + 1))
    OUT="$(bash "${STARTER_DIR}/check-install-perms.sh" \
        --root "${PERMS_ROOT}" \
        --expected-uid "${PERMS_UID}" \
        --expected-gid "${wrong_gid}" \
        --require-sudoers 2>&1)"
    RC=$?
    assert_eq 1 "$RC" "non-root group on installed files fails"
    assert_contains "$OUT" "/usr/local/bin/scion: group gid is ${PERMS_GID}, expected ${wrong_gid}" "reports binary group mismatch"
    assert_contains "$OUT" "/etc/systemd/system/scion-hub.service: group gid is ${PERMS_GID}, expected ${wrong_gid}" "reports unit group mismatch"
    assert_contains "$OUT" "/etc/sudoers.d/scion-rebuild-server: group gid is ${PERMS_GID}, expected ${wrong_gid}" "reports sudoers group mismatch"
}

test_install_perms_rejects_writable_files_and_wrong_modes() {
    # Binary group-writable (0775)
    perms_fake_root
    chmod 0775 "${PERMS_ROOT}/usr/local/bin/scion"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "group-writable scion binary fails"
    assert_contains "$OUT" "/usr/local/bin/scion: mode is 0775, expected 0755" "reports group-writable binary"

    # Binary world-writable (0757)
    perms_fake_root
    chmod 0757 "${PERMS_ROOT}/usr/local/bin/scion"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "world-writable scion binary fails"
    assert_contains "$OUT" "/usr/local/bin/scion: mode is 0757, expected 0755" "reports world-writable binary"

    # Systemd unit wrong mode (0664)
    perms_fake_root
    chmod 0664 "${PERMS_ROOT}/etc/systemd/system/scion-hub.service"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "group-writable systemd unit fails"
    assert_contains "$OUT" "/etc/systemd/system/scion-hub.service: mode is 0664, expected 0644" "reports unit mode"

    # Sudoers drop-in wrong mode (0644)
    perms_fake_root
    chmod 0644 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "mode 0644 sudoers drop-in fails"
    assert_contains "$OUT" "/etc/sudoers.d/scion-rebuild-server: mode is 0644, expected 0440" "reports sudoers mode"

    # Sudoers-allowed command binary group-writable (/usr/bin/install)
    perms_fake_root
    chmod 0775 "${PERMS_ROOT}/usr/bin/install"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "group-writable /usr/bin/install fails"
    assert_contains "$OUT" "/usr/bin/install: mode is 0775 (must not be group- or world-writable)" "reports writable install binary"

    # Sudoers-allowed command binary world-writable (/usr/bin/systemctl)
    perms_fake_root
    chmod 0757 "${PERMS_ROOT}/usr/bin/systemctl"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "world-writable /usr/bin/systemctl fails"
    assert_contains "$OUT" "/usr/bin/systemctl: mode is 0757 (must not be group- or world-writable)" "reports writable systemctl binary"
}

test_install_perms_rejects_writable_parent_dirs() {
    local dir
    for dir in /usr/local/bin /usr/local /usr /usr/bin /etc/systemd/system /etc/systemd /etc/sudoers.d /etc; do
        perms_fake_root
        chmod 0775 "${PERMS_ROOT}${dir}"
        run_perms_check --require-sudoers
        assert_eq 1 "$RC" "group-writable ${dir} fails"
        assert_contains "$OUT" "${dir}: directory is group- or world-writable (mode 0775)" "reports group-writable ${dir}"
    done

    perms_fake_root
    chmod 0757 "${PERMS_ROOT}/usr/local"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "world-writable /usr/local fails"
    assert_contains "$OUT" "/usr/local: directory is group- or world-writable (mode 0757)" "reports world-writable /usr/local"
}

test_install_perms_symlinks_and_dropins() {
    # Installed binary must be a regular file, not a symlink.
    perms_fake_root
    rm -f "${PERMS_ROOT}/usr/local/bin/scion"
    ln -s /usr/bin/install "${PERMS_ROOT}/usr/local/bin/scion"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "symlinked /usr/local/bin/scion fails"
    assert_contains "$OUT" "/usr/local/bin/scion: must be a regular file, not a symlink" "reports symlinked binary"

    # Systemd unit must be a regular file, not a symlink.
    perms_fake_root
    rm -f "${PERMS_ROOT}/etc/systemd/system/scion-hub.service"
    ln -s /etc/sudoers.d/scion-rebuild-server "${PERMS_ROOT}/etc/systemd/system/scion-hub.service"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "symlinked scion-hub.service fails"
    assert_contains "$OUT" "/etc/systemd/system/scion-hub.service: must be a regular file, not a symlink" "reports symlinked unit"

    # Sudoers command symlink pointing to safe target inside root passes.
    perms_fake_root
    mkdir -p "${PERMS_ROOT}/bin"
    chmod 0755 "${PERMS_ROOT}/bin"
    mv "${PERMS_ROOT}/usr/bin/systemctl" "${PERMS_ROOT}/bin/systemctl"
    ln -s ../../bin/systemctl "${PERMS_ROOT}/usr/bin/systemctl"
    run_perms_check --require-sudoers
    assert_eq 0 "$RC" "safe symlinked /usr/bin/systemctl passes (${OUT})"

    # Sudoers command symlink pointing to a writable directory fails.
    chmod 0775 "${PERMS_ROOT}/bin"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "symlinked /usr/bin/systemctl into writable /bin fails"
    assert_contains "$OUT" "/bin: directory is group- or world-writable" "reports writable symlink target dir"

    # Systemd unit drop-in directory with a bad mode fails.
    perms_fake_root
    mkdir -p "${PERMS_ROOT}/etc/systemd/system/scion-hub.service.d"
    chmod 0755 "${PERMS_ROOT}/etc/systemd/system/scion-hub.service.d"
    printf '[Service]\n' > "${PERMS_ROOT}/etc/systemd/system/scion-hub.service.d/override.conf"
    chmod 0664 "${PERMS_ROOT}/etc/systemd/system/scion-hub.service.d/override.conf"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "group-writable systemd drop-in fails"
    assert_contains "$OUT" "/etc/systemd/system/scion-hub.service.d/override.conf: mode is 0664, expected 0644" "reports bad drop-in mode"
}

test_install_perms_require_sudoers_and_extra_rules() {
    # Missing sudoers fails with --require-sudoers, passes without it.
    perms_fake_root
    rm -f "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "missing sudoers fails with --require-sudoers"
    assert_contains "$OUT" "/etc/sudoers.d/scion-rebuild-server: does not exist" "reports missing sudoers"

    run_perms_check
    assert_eq 0 "$RC" "missing sudoers is allowed without --require-sudoers (${OUT})"

    # Extra command path in sudoers drop-in is parsed and checked.
    perms_fake_root
    mkdir -p "${PERMS_ROOT}/opt/custom"
    chmod 0775 "${PERMS_ROOT}/opt/custom"
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/opt/custom/helper"
    chmod 0755 "${PERMS_ROOT}/opt/custom/helper"
    chmod 0644 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    printf 'scion ALL=(root) NOPASSWD: /opt/custom/helper\n' >> "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    chmod 0440 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "extra sudoers command in writable parent dir fails"
    assert_contains "$OUT" "/opt/custom: directory is group- or world-writable" "reports writable parent of extra sudoers path"

    # Comma-separated NOPASSWD command list checks subsequent commands too.
    perms_fake_root
    mkdir -p "${PERMS_ROOT}/opt/comma"
    chmod 0775 "${PERMS_ROOT}/opt/comma"
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/opt/comma/helper"
    chmod 0755 "${PERMS_ROOT}/opt/comma/helper"
    chmod 0644 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    printf 'scion ALL=(root) NOPASSWD: /usr/bin/systemctl status scion-hub, /opt/comma/helper\n' >> "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    chmod 0440 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "comma-separated sudoers command in writable dir fails"
    assert_contains "$OUT" "/opt/comma: directory is group- or world-writable" "reports writable parent of comma-separated command"

    # Unsupported Cmnd_Alias and #include directives fail closed.
    perms_fake_root
    chmod 0644 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    printf 'Cmnd_Alias SCION_CMDS = /usr/bin/systemctl\n' >> "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    chmod 0440 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "Cmnd_Alias fails closed"
    assert_contains "$OUT" "unsupported Cmnd_Alias directive" "reports unsupported Cmnd_Alias"

    perms_fake_root
    chmod 0644 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    printf '#include /etc/sudoers.d/extra\n' >> "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    chmod 0440 "${PERMS_ROOT}/etc/sudoers.d/scion-rebuild-server"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "#include directive fails closed"
    assert_contains "$OUT" "unsupported sudoers include directive" "reports unsupported include directive"
}

test_install_perms_help_hides_test_flags() {
    OUT="$(bash "${STARTER_DIR}/check-install-perms.sh" --help 2>&1)"
    RC=$?
    assert_eq 0 "$RC" "--help exits 0"
    assert_contains "$OUT" "--require-sudoers" "help documents --require-sudoers"
    assert_not_contains "$OUT" "--root" "help hides --root"
    assert_not_contains "$OUT" "--expected-uid" "help hides --expected-uid"
}

test_start_hub_uses_install_and_verifies_perms() {
    local ssh
    # Full deploy
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "gce-start-hub.sh --full succeeds"
    if bash -n "${STUB_SSH_LOG}"; then pass; else fail "full remote SSH script is valid bash syntax"; fi
    ssh="$(cat "${STUB_SSH_LOG}")"
    assert_contains "$ssh" "sudo install -o root -g root -m 0755 /home/scion/scion/scion /usr/local/bin/scion" "binary installed root:root 0755"
    assert_not_contains "$ssh" "sudo mv /home/scion/scion/scion /usr/local/bin/scion" "binary not installed with mv"
    assert_contains "$ssh" "sudo install -o root -g root -m 0644 /tmp/scion-hub.service /etc/systemd/system/scion-hub.service" "systemd unit installed root:root 0644"
    assert_not_contains "$ssh" "sudo mv /tmp/scion-hub.service /etc/systemd/system/scion-hub.service" "systemd unit not installed with mv"
    assert_contains "$ssh" "sudo install -o root -g root -m 0440 /tmp/scion-rebuild-server \"\$SUDOERS_RULE\"" "sudoers installed root:root 0440"
    assert_contains "$ssh" "Verifying installed binary, unit, and sudoers permissions..." "runs permission check"
    assert_contains "$ssh" "CHECK_PERMS_ARGS+=(--require-sudoers)" "full mode requires sudoers"

    # Verify the permission check runs before systemctl enable/start.
    local check_line start_line
    check_line="$(grep -n "Verifying installed binary, unit, and sudoers permissions..." "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
    start_line="$(grep -n "sudo systemctl enable scion-hub" "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
    if [[ -n "$check_line" && -n "$start_line" && "$check_line" -lt "$start_line" ]]; then
        pass
    else
        fail "permission check (line ${check_line}) must run before systemctl enable (line ${start_line})"
    fi

    # Extract embedded check-install-perms.sh heredoc and verify byte-for-byte identity.
    local extracted="${STATE_DIR}/extracted-check-install-perms.sh"
    awk '
        /SCION_CHECK_INSTALL_PERMS_EOF/ && !in_body { in_body=1; next }
        /^SCION_CHECK_INSTALL_PERMS_EOF$/ && in_body { in_body=0; exit }
        in_body { print }
    ' "${STUB_SSH_LOG}" > "${extracted}"
    if cmp -s "${STARTER_DIR}/check-install-perms.sh" "${extracted}"; then
        pass
    else
        fail "embedded check-install-perms.sh heredoc must be byte-identical to scripts/starter-hub/check-install-perms.sh"
    fi

    # End-to-end abort-path test: failing check under set -euo pipefail stops before service start.
    perms_fake_root
    chmod 0775 "${PERMS_ROOT}/usr/local/bin"
    local abort_out abort_rc=0
    abort_out="$(bash -c '
        set -euo pipefail
        bash -s -- --root "$1" --expected-uid "$2" --expected-gid "$3" --require-sudoers < "$4"
        echo "SERVICE_STARTED_AFTER_CHECK"
    ' _ "${PERMS_ROOT}" "${PERMS_UID}" "${PERMS_GID}" "${extracted}" 2>&1)" || abort_rc=$?
    assert_eq 1 "$abort_rc" "abort-path exits 1 when embedded check fails"
    assert_not_contains "$abort_out" "SERVICE_STARTED_AFTER_CHECK" "abort-path does not reach service start"

    # Fast deploy repairs pre-existing drifted scion-hub.service before running the check.
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh
    assert_eq 0 "$RC" "gce-start-hub.sh fast deploy succeeds"
    if bash -n "${STUB_SSH_LOG}"; then pass; else fail "fast remote SSH script is valid bash syntax"; fi
    ssh="$(cat "${STUB_SSH_LOG}")"
    assert_contains "$ssh" "sudo install -o root -g root -m 0755 /home/scion/scion/scion /usr/local/bin/scion" "fast deploy installs binary root:root 0755"
    assert_contains "$ssh" "sudo chown root:root /etc/systemd/system/scion-hub.service" "fast deploy repairs systemd unit owner in place"
    assert_contains "$ssh" "sudo chmod 0644 /etc/systemd/system/scion-hub.service" "fast deploy repairs systemd unit mode in place"
    assert_contains "$ssh" "Verifying installed binary, unit, and sudoers permissions..." "fast deploy runs permission check"

    local repair_line fast_check_line fast_start_line
    repair_line="$(grep -n "sudo chown root:root /etc/systemd/system/scion-hub.service" "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
    fast_check_line="$(grep -n "Verifying installed binary, unit, and sudoers permissions..." "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
    fast_start_line="$(grep -n "sudo systemctl enable scion-hub" "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
    if [[ -n "$repair_line" && -n "$fast_check_line" && -n "$fast_start_line" && "$repair_line" -lt "$fast_check_line" && "$fast_check_line" -lt "$fast_start_line" ]]; then
        pass
    else
        fail "fast deploy repair (line ${repair_line}) must run before check (line ${fast_check_line}) and start (line ${fast_start_line})"
    fi

    # End-to-end fast-deploy repair simulation: pre-existing operator-owned unit file
    # (simulated via stubbed stat/chown/chmod on a fake root) is repaired in place so
    # check-install-perms.sh passes and service start is reached.
    perms_fake_root
    chmod 0664 "${PERMS_ROOT}/etc/systemd/system/scion-hub.service"
    local repair_sim_bin="${STATE_DIR}/repair-bin"
    local chown_log="${STATE_DIR}/chown.log"
    mkdir -p "${repair_sim_bin}"
    cat > "${repair_sim_bin}/sudo" <<'STUBEOF'
#!/usr/bin/env bash
exec "$@"
STUBEOF
    cat > "${repair_sim_bin}/chown" <<STUBEOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "${chown_log}"
STUBEOF
    chmod +x "${repair_sim_bin}/sudo" "${repair_sim_bin}/chown"

    local unit_path="${PERMS_ROOT}/etc/systemd/system/scion-hub.service"
    local repair_out repair_rc=0
    repair_out="$(PATH="${repair_sim_bin}:${PATH}" bash -c '
        set -euo pipefail
        unit="$1"
        if [ -f "$unit" ] && [ ! -L "$unit" ] && \
           [ "$(sudo stat -c "%u:%g:%a" "$unit" 2>/dev/null || true)" != "0:0:644" ]; then
            sudo chown root:root "$unit"
            sudo chmod 0644 "$unit"
            echo "  -> Systemd unit file ownership/permissions repaired (root:root 0644)"
        fi
        bash "$2" --root "$3" --expected-uid "$4" --expected-gid "$5"
        echo "FAST_DEPLOY_SERVICE_STARTED"
    ' _ "${unit_path}" "${STARTER_DIR}/check-install-perms.sh" "${PERMS_ROOT}" "${PERMS_UID}" "${PERMS_GID}" 2>&1)" || repair_rc=$?
    assert_eq 0 "$repair_rc" "fast deploy repair simulation passes check (${repair_out})"
    assert_contains "$repair_out" "Systemd unit file ownership/permissions repaired (root:root 0644)" "fast deploy prints unit repair notice"
    assert_contains "$repair_out" "FAST_DEPLOY_SERVICE_STARTED" "fast deploy reaches service start after unit repair"
    assert_contains "$(cat "${chown_log}")" "root:root ${unit_path}" "fast deploy invokes chown root:root on unit"
    assert_eq "644" "$(stat -c '%a' "${unit_path}")" "fast deploy repairs unit mode to 644"
}

test_install_perms_plugin_binaries_valid_and_absent() {
    # Zero installed plugins passes gracefully.
    perms_fake_root
    run_perms_check --require-sudoers
    assert_eq 0 "$RC" "zero installed plugin binaries passes (${OUT})"

    # All four canonical broker plugins installed root:root 0755 pass.
    local plugin
    for plugin in telegram discord slack teams; do
        printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion-plugin-${plugin}"
        chmod 0755 "${PERMS_ROOT}/usr/local/bin/scion-plugin-${plugin}"
    done
    # Unrelated binary with permissive mode does not trigger a false positive.
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/other-tool"
    chmod 0777 "${PERMS_ROOT}/usr/local/bin/other-tool"
    # Plugin filename containing spaces is handled safely when mode is valid.
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion-plugin-my broker"
    chmod 0755 "${PERMS_ROOT}/usr/local/bin/scion-plugin-my broker"
    run_perms_check --require-sudoers
    assert_eq 0 "$RC" "all four valid plugin binaries and spaced name pass (${OUT})"

    # Spaced plugin filename with bad mode fails closed.
    chmod 0775 "${PERMS_ROOT}/usr/local/bin/scion-plugin-my broker"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "spaced plugin filename with mode 0775 fails"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-my broker: mode is 0775, expected 0755" "reports spaced plugin filename mode"

    # Symlinked PLUGIN_BIN_DIR (/usr/local/bin -> /opt/local/bin) scans plugins inside target.
    perms_fake_root
    mkdir -p "${PERMS_ROOT}/opt/local/bin"
    chmod 0755 "${PERMS_ROOT}/opt" "${PERMS_ROOT}/opt/local" "${PERMS_ROOT}/opt/local/bin"
    mv "${PERMS_ROOT}/usr/local/bin/scion" "${PERMS_ROOT}/opt/local/bin/scion"
    rmdir "${PERMS_ROOT}/usr/local/bin"
    ln -s ../../opt/local/bin "${PERMS_ROOT}/usr/local/bin"
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/opt/local/bin/scion-plugin-telegram"
    chmod 0755 "${PERMS_ROOT}/opt/local/bin/scion-plugin-telegram"
    run_perms_check --require-sudoers
    assert_eq 0 "$RC" "symlinked PLUGIN_BIN_DIR with valid plugin passes (${OUT})"
    chmod 0775 "${PERMS_ROOT}/opt/local/bin/scion-plugin-telegram"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "symlinked PLUGIN_BIN_DIR catches bad plugin mode"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-telegram: mode is 0775, expected 0755" "reports bad plugin mode under symlinked bin dir"

    # Custom --scion-bin directory also validates sibling scion-plugin-* files.
    perms_fake_root
    mkdir -p "${PERMS_ROOT}/opt/custom/bin"
    chmod 0755 "${PERMS_ROOT}/opt" "${PERMS_ROOT}/opt/custom" "${PERMS_ROOT}/opt/custom/bin"
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/opt/custom/bin/scion"
    chmod 0755 "${PERMS_ROOT}/opt/custom/bin/scion"
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/opt/custom/bin/scion-plugin-telegram"
    chmod 0775 "${PERMS_ROOT}/opt/custom/bin/scion-plugin-telegram"
    run_perms_check --scion-bin /opt/custom/bin/scion
    assert_eq 1 "$RC" "custom --scion-bin checks sibling plugin binary"
    assert_contains "$OUT" "/opt/custom/bin/scion-plugin-telegram: mode is 0775, expected 0755" "reports bad plugin mode in custom bin dir"
}

test_install_perms_rejects_bad_plugin_binaries() {
    # Wrong owner UID on plugin binary.
    perms_fake_root
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion-plugin-telegram"
    chmod 0755 "${PERMS_ROOT}/usr/local/bin/scion-plugin-telegram"
    local wrong_uid=$((PERMS_UID + 1))
    OUT="$(bash "${STARTER_DIR}/check-install-perms.sh" \
        --root "${PERMS_ROOT}" \
        --expected-uid "${wrong_uid}" \
        --expected-gid "${PERMS_GID}" \
        --require-sudoers 2>&1)"
    RC=$?
    assert_eq 1 "$RC" "wrong owner UID on plugin binary fails"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-telegram: owner uid is ${PERMS_UID}, expected ${wrong_uid}" "reports plugin owner mismatch"

    # Wrong group GID on plugin binary.
    local wrong_gid=$((PERMS_GID + 1))
    OUT="$(bash "${STARTER_DIR}/check-install-perms.sh" \
        --root "${PERMS_ROOT}" \
        --expected-uid "${PERMS_UID}" \
        --expected-gid "${wrong_gid}" \
        --require-sudoers 2>&1)"
    RC=$?
    assert_eq 1 "$RC" "wrong group GID on plugin binary fails"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-telegram: group gid is ${PERMS_GID}, expected ${wrong_gid}" "reports plugin group mismatch"

    # Group-writable plugin binary (0775).
    perms_fake_root
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion-plugin-discord"
    chmod 0775 "${PERMS_ROOT}/usr/local/bin/scion-plugin-discord"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "group-writable plugin binary fails"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-discord: mode is 0775, expected 0755" "reports group-writable plugin binary"

    # World-writable plugin binary (0757).
    perms_fake_root
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion-plugin-slack"
    chmod 0757 "${PERMS_ROOT}/usr/local/bin/scion-plugin-slack"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "world-writable plugin binary fails"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-slack: mode is 0757, expected 0755" "reports world-writable plugin binary"

    # Non-0755 mode (0644).
    perms_fake_root
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion-plugin-teams"
    chmod 0644 "${PERMS_ROOT}/usr/local/bin/scion-plugin-teams"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "mode 0644 plugin binary fails"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-teams: mode is 0644, expected 0755" "reports non-0755 plugin binary"

    # Valid symlink as plugin binary fails closed.
    perms_fake_root
    ln -s /usr/bin/install "${PERMS_ROOT}/usr/local/bin/scion-plugin-telegram"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "symlinked plugin binary fails"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-telegram: must be a regular file, not a symlink" "reports symlinked plugin binary"

    # Broken symlink as plugin binary fails closed (must not be skipped by -e).
    perms_fake_root
    ln -s /nonexistent/plugin-target "${PERMS_ROOT}/usr/local/bin/scion-plugin-broken"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "broken symlink plugin binary fails"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-broken: must be a regular file, not a symlink" "reports broken symlink plugin binary"

    # Directory matching scion-plugin-* fails closed.
    perms_fake_root
    mkdir -p "${PERMS_ROOT}/usr/local/bin/scion-plugin-dir"
    chmod 0755 "${PERMS_ROOT}/usr/local/bin/scion-plugin-dir"
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "directory matching scion-plugin-* fails"
    assert_contains "$OUT" "/usr/local/bin/scion-plugin-dir: must be a regular file" "reports directory matching plugin pattern"

    # Trailing newline in plugin filename must not collapse onto a valid sibling binary.
    perms_fake_root
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion-plugin-telegram"
    chmod 0755 "${PERMS_ROOT}/usr/local/bin/scion-plugin-telegram"
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion-plugin-telegram"$'\n'
    chmod 0777 "${PERMS_ROOT}/usr/local/bin/scion-plugin-telegram"$'\n'
    run_perms_check --require-sudoers
    assert_eq 1 "$RC" "plugin filename with trailing newline fails closed"
    assert_contains "$OUT" "plugin filename contains newline" "reports newline in plugin filename"

    # Unreadable (0111) PLUGIN_BIN_DIR fails closed (cannot silently skip plugin scan).
    perms_fake_root
    printf '#!/bin/sh\n' > "${PERMS_ROOT}/usr/local/bin/scion-plugin-telegram"
    chmod 0777 "${PERMS_ROOT}/usr/local/bin/scion-plugin-telegram"
    chmod 0111 "${PERMS_ROOT}/usr/local/bin"
    run_perms_check --require-sudoers
    chmod 0755 "${PERMS_ROOT}/usr/local/bin"
    assert_eq 1 "$RC" "unreadable 0111 PLUGIN_BIN_DIR fails closed"
    assert_contains "$OUT" "/usr/local/bin: cannot list directory to verify plugin binaries" "reports unreadable PLUGIN_BIN_DIR"

    # Non-zero exit from find during plugin scan fails closed.
    perms_fake_root
    local fail_find_bin="${STATE_DIR}/fail-find-bin"
    mkdir -p "${fail_find_bin}"
    cat > "${fail_find_bin}/find" <<'FINDEOF'
#!/usr/bin/env bash
echo "find: simulated I/O error" >&2
exit 1
FINDEOF
    chmod +x "${fail_find_bin}/find"
    OUT="$(PATH="${fail_find_bin}:${PATH}" bash "${STARTER_DIR}/check-install-perms.sh" \
        --root "${PERMS_ROOT}" \
        --expected-uid "${PERMS_UID}" \
        --expected-gid "${PERMS_GID}" \
        --require-sudoers 2>&1)"
    RC=$?
    assert_eq 1 "$RC" "find failure during plugin scan fails closed"
    assert_contains "$OUT" "/usr/local/bin: failed to scan for plugin binaries" "reports find failure"
    assert_contains "$OUT" "simulated I/O error" "includes find stderr in failure report"
}

# plugin_run_emitted_remote [GCE_START_HUB_ARGS...] -- captures the real remote
# SSH script emitted by gce-start-hub.sh, rewrites VM paths into a fake root,
# and executes it end-to-end against stubbed sudo/git/make/systemctl/curl/go.
# Sets REMOTE_OUT and REMOTE_RC, plus VM_ROOT, VM_SUDO_LOG, VM_SYSTEMCTL_LOG.
plugin_run_emitted_remote() {
    perms_fake_root
    VM_ROOT="${PERMS_ROOT}"
    VM_BIN="${STATE_DIR}/vm-bin"
    VM_SUDO_LOG="${STATE_DIR}/vm-sudo.log"
    VM_SYSTEMCTL_LOG="${STATE_DIR}/vm-systemctl.log"
    mkdir -p "${VM_BIN}" \
        "${VM_ROOT}/home/scion/scion/extras/scion-telegram/cmd/scion-plugin-telegram" \
        "${VM_ROOT}/home/scion/scion/extras/scion-slack/cmd/scion-plugin-slack" \
        "${VM_ROOT}/home/scion/.scion/plugins/broker" \
        "${VM_ROOT}/usr/local/go/bin"
    chmod 0755 "${VM_ROOT}/home" "${VM_ROOT}/home/scion" "${VM_ROOT}/home/scion/scion"
    printf 'module example.com/telegram\n' > "${VM_ROOT}/home/scion/scion/extras/scion-telegram/go.mod"
    printf 'module example.com/slack\n' > "${VM_ROOT}/home/scion/scion/extras/scion-slack/go.mod"
    : > "${VM_SUDO_LOG}"
    : > "${VM_SYSTEMCTL_LOG}"

    # Optional pre-existing shadowing user-level plugin binary.
    if [[ "${SIM_SHADOW_TELEGRAM:-false}" == "true" ]]; then
        printf '#!/bin/sh\necho old-user-plugin\n' > "${VM_ROOT}/home/scion/.scion/plugins/broker/scion-plugin-telegram"
        chmod 0755 "${VM_ROOT}/home/scion/.scion/plugins/broker/scion-plugin-telegram"
    fi

    cat > "${VM_ROOT}/usr/local/go/bin/go" <<'GOEOF'
#!/usr/bin/env bash
set -euo pipefail
out=""
pkg=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        -o) out="$2"; shift 2 ;;
        *) pkg="$1"; shift ;;
    esac
done
if [[ -n "${FAKE_GO_FAIL_PLUGIN:-}" && "$pkg" == "./cmd/scion-plugin-${FAKE_GO_FAIL_PLUGIN}" ]]; then
    echo "simulated go build failure for ${pkg}" >&2
    exit 1
fi
if [[ -n "${FAKE_GO_SYMLINK_PLUGIN:-}" && "$pkg" == "./cmd/scion-plugin-${FAKE_GO_SYMLINK_PLUGIN}" ]]; then
    ln -s /etc/passwd "$out"
    exit 0
fi
printf '#!/bin/sh\necho built %s\n' "$pkg" > "$out"
chmod 0755 "$out"
GOEOF
    chmod +x "${VM_ROOT}/usr/local/go/bin/go"

    cat > "${VM_BIN}/sudo" <<SUDOEOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "${VM_SUDO_LOG}"
if [[ "\${1:-}" == "-u" ]]; then
    shift 2
fi
case "\${1:-}" in
    install)
        shift
        args=()
        while [[ \$# -gt 0 ]]; do
            case "\$1" in
                -o|-g) shift 2 ;;
                *) args+=("\$1"); shift ;;
            esac
        done
        exec install "\${args[@]}"
        ;;
    chown)
        exit 0
        ;;
    *)
        exec "\$@"
        ;;
esac
SUDOEOF
    cat > "${VM_BIN}/git" <<'GITEOF'
#!/usr/bin/env bash
exit 0
GITEOF
    cat > "${VM_BIN}/make" <<'MAKEEOF'
#!/usr/bin/env bash
exit 0
MAKEEOF
    cat > "${VM_BIN}/systemctl" <<SYSCTLEOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> "${VM_SYSTEMCTL_LOG}"
case "\${1:-}" in
    is-active) exit 0 ;;
    *) exit 0 ;;
esac
SYSCTLEOF
    cat > "${VM_BIN}/curl" <<'CURLEOF'
#!/usr/bin/env bash
printf '{"status":"healthy"}\n'
CURLEOF
    chmod +x "${VM_BIN}/sudo" "${VM_BIN}/git" "${VM_BIN}/make" "${VM_BIN}/systemctl" "${VM_BIN}/curl"

    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh "$@"
    assert_eq 0 "$RC" "gce-start-hub.sh $* succeeds"
    if bash -n "${STUB_SSH_LOG}"; then pass; else fail "emitted remote SSH script is valid bash syntax"; fi

    python3 - "${STUB_SSH_LOG}" "${STATE_DIR}/emitted-remote.sh" "${VM_ROOT}" "${PERMS_UID}" "${PERMS_GID}" <<'PY'
import pathlib, sys
ssh_log, out_path, vm_root, uid, gid = sys.argv[1:6]
text = pathlib.Path(ssh_log).read_text(encoding="utf-8")
# Split off the embedded check-install-perms.sh heredoc body so we only rewrite
# the outer remote deploy commands (check-install-perms.sh uses --root instead).
marker = "sudo bash -s -- ${CHECK_PERMS_ARGS[@]+\"${CHECK_PERMS_ARGS[@]}\"} <<'SCION_CHECK_INSTALL_PERMS_EOF'"
before, sep, after = text.partition(marker)
assert sep, "expected check-install-perms.sh heredoc in emitted SSH script"
body, end_sep, tail = after.partition("\nSCION_CHECK_INSTALL_PERMS_EOF\n")
assert end_sep, "expected SCION_CHECK_INSTALL_PERMS_EOF terminator"

for prefix in ("/home/scion", "/usr/local/go", "/usr/local/bin", "/etc/systemd/system", "/etc/sudoers.d"):
    before = before.replace(prefix, vm_root + prefix)

rewritten_marker = (
    f"sudo bash -s -- --root '{vm_root}' --expected-uid '{uid}' --expected-gid '{gid}' "
    '${CHECK_PERMS_ARGS[@]+"${CHECK_PERMS_ARGS[@]}"} <<\'SCION_CHECK_INSTALL_PERMS_EOF\''
)
pathlib.Path(out_path).write_text(before + rewritten_marker + body + end_sep + tail, encoding="utf-8")
PY
    if bash -n "${STATE_DIR}/emitted-remote.sh"; then pass; else fail "rewritten emitted remote script is valid bash"; fi

    REMOTE_OUT="$(PATH="${VM_BIN}:${PATH}" bash "${STATE_DIR}/emitted-remote.sh" 2>&1)"
    REMOTE_RC=$?
}

test_start_hub_builds_and_installs_broker_plugins() {
    local mode ssh build_scion_line build_plugins_line stop_line install_scion_line install_plugins_line check_line start_line trap_count
    for mode in full fast; do
        fresh_state
        EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
        if [[ "$mode" == "full" ]]; then
            run_script gce-start-hub.sh --full
        else
            run_script gce-start-hub.sh
        fi
        assert_eq 0 "$RC" "${mode}: gce-start-hub.sh succeeds"
        if bash -n "${STUB_SSH_LOG}"; then pass; else fail "${mode}: remote SSH script is valid bash syntax"; fi

        ssh="$(cat "${STUB_SSH_LOG}")"
        assert_contains "$ssh" "SKIP_PLUGINS=false" "${mode}: broker plugins enabled by default"
        assert_contains "$ssh" "for plugin in telegram discord slack teams; do" "${mode}: iterates canonical broker plugins"
        # shellcheck disable=SC2016 # literal remote command text captured by ssh stub
        assert_contains "$ssh" 'sudo -u scion sh -c '\''cd "/home/scion/scion/extras/scion-$1" && CGO_ENABLED=0 /usr/local/go/bin/go build -o "$2/scion-plugin-$1" "./cmd/scion-plugin-$1"'\'' _ "$plugin" "$PLUGIN_BUILD_DIR"' \
            "${mode}: builds plugins as non-root scion user with CGO_ENABLED=0"
        # shellcheck disable=SC2016 # literal remote command text captured by ssh stub
        assert_contains "$ssh" 'sudo -u scion test -f "/home/scion/scion/extras/scion-${plugin}/go.mod"' \
            "${mode}: checks plugin module presence as scion user"
        # shellcheck disable=SC2016 # literal remote command text captured by ssh stub
        assert_contains "$ssh" 'PLUGIN_BUILD_DIR=$(sudo -u scion mktemp -d /home/scion/.scion-plugin-build.XXXXXX)' \
            "${mode}: stages plugin builds outside git checkout under /home/scion"
        # shellcheck disable=SC2016 # literal remote command text captured by ssh stub
        assert_contains "$ssh" 'sudo python3 -I - "${PLUGIN_BUILD_DIR}" "scion-plugin-${plugin}" "/usr/local/bin/scion-plugin-${plugin}"' \
            "${mode}: installs plugin binaries via FD-validated atomic python installer"
        assert_contains "$ssh" "os.O_NOFOLLOW" "${mode}: installer opens staging dir and binary with O_NOFOLLOW"
        assert_contains "$ssh" "os.replace(tmp_path, dest)" "${mode}: installer atomically replaces target binary"
        # shellcheck disable=SC2016 # literal remote command text captured by ssh stub
        assert_contains "$ssh" 'sudo -u scion rm -rf -- "${PLUGIN_BUILD_DIR}"' \
            "${mode}: cleans up staging dir as scion user"
        # shellcheck disable=SC2016 # literal remote command text captured by ssh stub
        assert_not_contains "$ssh" 'sudo rm -rf "${PLUGIN_BUILD_DIR}"' \
            "${mode}: never runs root rm -rf on scion-owned staging dir"
        # shellcheck disable=SC2016 # literal remote command text captured by ssh stub
        assert_contains "$ssh" 'sudo -u scion test -e "/home/scion/.scion/plugins/broker/scion-plugin-${plugin}"' \
            "${mode}: checks for shadowing user-level broker plugin binary"

        # Single composed EXIT trap in outer remote script (never clobbers
        # cleanup_uploaded_settings in --full mode; excludes embedded check-install-perms.sh).
        assert_contains "$ssh" "trap cleanup_remote_temp EXIT" "${mode}: registers unified cleanup_remote_temp EXIT trap"
        trap_count="$(awk '
            /SCION_CHECK_INSTALL_PERMS_EOF/ && !in_body { in_body=1; next }
            /^SCION_CHECK_INSTALL_PERMS_EOF$/ && in_body { in_body=0; next }
            !in_body { print }
        ' "${STUB_SSH_LOG}" | grep -c '^[[:space:]]*trap .* EXIT$')"
        assert_eq "1" "$trap_count" "${mode}: outer remote script sets exactly one EXIT trap"

        # Verify ordering: build scion -> build plugins -> stop service -> install scion -> install plugins -> check perms -> start service.
        build_scion_line="$(grep -n "Building scion binary..." "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
        build_plugins_line="$(grep -n "Building broker plugins..." "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
        stop_line="$(grep -n "sudo systemctl stop scion-hub" "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
        install_scion_line="$(grep -n "sudo install -o root -g root -m 0755 /home/scion/scion/scion /usr/local/bin/scion" "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
        install_plugins_line="$(grep -n "Installing broker plugins..." "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
        check_line="$(grep -n "Verifying installed binary, unit, and sudoers permissions..." "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
        start_line="$(grep -n "sudo systemctl enable scion-hub" "${STUB_SSH_LOG}" | head -n 1 | cut -d: -f1)"
        if [[ -n "$build_scion_line" && -n "$build_plugins_line" && -n "$stop_line" && -n "$install_scion_line" && -n "$install_plugins_line" && -n "$check_line" && -n "$start_line" ]] && \
           (( build_scion_line < build_plugins_line && build_plugins_line < stop_line && stop_line < install_scion_line && install_scion_line < install_plugins_line && install_plugins_line < check_line && check_line < start_line )); then
            pass
        else
            fail "${mode}: expected order build_scion(${build_scion_line}) < build_plugins(${build_plugins_line}) < stop(${stop_line}) < install_scion(${install_scion_line}) < install_plugins(${install_plugins_line}) < check(${check_line}) < start(${start_line})"
        fi

        # Verify sudoers drop-in is never widened for plugins (only the 3 exact rules in --full).
        if [[ "$mode" == "full" ]]; then
            local sudoers_block nopasswd_count
            sudoers_block="$(awk '
                /SUDOERS_EOF/ && !in_body { in_body=1; next }
                /^SUDOERS_EOF$/ && in_body { in_body=0; exit }
                in_body { print }
            ' "${STUB_SSH_LOG}")"
            assert_not_contains "$sudoers_block" "scion-plugin" "${mode}: sudoers drop-in does not reference plugin binaries"
            nopasswd_count="$(printf '%s\n' "$sudoers_block" | grep -c 'NOPASSWD:')"
            assert_eq "3" "$nopasswd_count" "${mode}: sudoers drop-in keeps exact 3 NOPASSWD rules"
        fi
    done

    # Execute the ACTUAL emitted remote deploy script end-to-end:
    # (a) Normal deploy: builds present modules, skips absent ones, installs via
    #     FD-validated atomic python installer, warns on shadowing user-level
    #     plugin, cleans staging dir as scion, passes embedded check-install-perms.sh.
    SIM_SHADOW_TELEGRAM=true plugin_run_emitted_remote
    assert_eq 0 "$REMOTE_RC" "emitted normal deploy succeeds (${REMOTE_OUT})"
    assert_contains "$REMOTE_OUT" "Skipping scion-plugin-discord" "emitted deploy skips absent discord module"
    assert_contains "$REMOTE_OUT" "Skipping scion-plugin-teams" "emitted deploy skips absent teams module"
    assert_contains "$REMOTE_OUT" "WARNING: ${VM_ROOT}/home/scion/.scion/plugins/broker/scion-plugin-telegram exists and takes precedence" "emitted deploy warns when user-level telegram plugin shadows /usr/local/bin"
    assert_not_contains "$REMOTE_OUT" "plugins/broker/scion-plugin-slack exists" "no shadow warning when user-level slack plugin is absent"
    assert_contains "$REMOTE_OUT" "Install ownership and permissions verified" "embedded check-install-perms verifies installed plugins"
    assert_eq "755" "$(stat -c '%a' "${VM_ROOT}/usr/local/bin/scion-plugin-telegram")" "telegram plugin installed 0755"
    assert_eq "755" "$(stat -c '%a' "${VM_ROOT}/usr/local/bin/scion-plugin-slack")" "slack plugin installed 0755"
    if [[ ! -e "${VM_ROOT}/usr/local/bin/scion-plugin-discord" ]]; then pass; else fail "absent discord plugin must not be installed"; fi
    assert_contains "$(cat "${VM_SUDO_LOG}")" "-u scion rm -rf -- ${VM_ROOT}/home/scion/.scion-plugin-build." "staging dir cleaned up as scion user"
    assert_eq "0" "$(find "${VM_ROOT}/home/scion" -maxdepth 1 -name '.scion-plugin-build.*' | wc -l | tr -d ' ')" "no plugin staging dir left behind after deploy"
    assert_contains "$(cat "${VM_SYSTEMCTL_LOG}")" "start scion-hub" "normal deploy starts scion-hub"

    # (b) --no-plugins runtime branch skips plugin build & install cleanly.
    SIM_SHADOW_TELEGRAM=false plugin_run_emitted_remote --no-plugins
    assert_eq 0 "$REMOTE_RC" "emitted --no-plugins deploy succeeds (${REMOTE_OUT})"
    assert_contains "$REMOTE_OUT" "Skipping broker plugin builds (--no-plugins)" "emitted --no-plugins prints skip message"
    if [[ ! -e "${VM_ROOT}/usr/local/bin/scion-plugin-telegram" && ! -e "${VM_ROOT}/usr/local/bin/scion-plugin-slack" ]]; then
        pass
    else
        fail "--no-plugins must not install plugin binaries"
    fi
    assert_not_contains "$(cat "${VM_SUDO_LOG}")" ".scion-plugin-build." "--no-plugins creates no staging directory"
    assert_contains "$(cat "${VM_SYSTEMCTL_LOG}")" "start scion-hub" "--no-plugins still builds scion and starts scion-hub"

    # (c) Build failure triggers EXIT trap cleanup as scion WITHOUT stopping scion-hub.
    FAKE_GO_FAIL_PLUGIN=slack SIM_SHADOW_TELEGRAM=false plugin_run_emitted_remote
    assert_ne 0 "$REMOTE_RC" "emitted deploy fails when a plugin build fails"
    assert_contains "$REMOTE_OUT" "simulated go build failure for ./cmd/scion-plugin-slack" "propagates go build error"
    assert_not_contains "$(cat "${VM_SYSTEMCTL_LOG}")" "stop scion-hub" "plugin build failure never stops running scion-hub"
    if [[ ! -e "${VM_ROOT}/usr/local/bin/scion-plugin-telegram" ]]; then pass; else fail "partial plugin build does not install earlier plugin"; fi
    assert_contains "$(cat "${VM_SUDO_LOG}")" "-u scion rm -rf -- ${VM_ROOT}/home/scion/.scion-plugin-build." "EXIT trap cleans staging dir as scion on build failure"
    assert_eq "0" "$(find "${VM_ROOT}/home/scion" -maxdepth 1 -name '.scion-plugin-build.*' | wc -l | tr -d ' ')" "EXIT trap removes staging dir on build failure"

    # (d) Symlink swap on staged plugin binary is rejected by O_NOFOLLOW installer.
    FAKE_GO_SYMLINK_PLUGIN=telegram SIM_SHADOW_TELEGRAM=false plugin_run_emitted_remote
    assert_ne 0 "$REMOTE_RC" "emitted deploy rejects symlinked staged plugin binary"
    assert_contains "$REMOTE_OUT" "must not be a symlink" "FD-validated installer reports symlink rejection"
    if [[ ! -e "${VM_ROOT}/usr/local/bin/scion-plugin-telegram" ]]; then pass; else fail "symlinked staged plugin must not be installed"; fi
    assert_eq "0" "$(find "${VM_ROOT}/usr/local/bin" -maxdepth 1 -name '.scion-plugin-*' | wc -l | tr -d ' ')" "no orphan temp file left in /usr/local/bin"
    assert_not_contains "$(cat "${VM_SYSTEMCTL_LOG}")" "start scion-hub" "symlink rejection aborts before starting scion-hub"
    assert_eq "0" "$(find "${VM_ROOT}/home/scion" -maxdepth 1 -name '.scion-plugin-build.*' | wc -l | tr -d ' ')" "EXIT trap removes staging dir after symlink rejection"

    # (e) Wrong owner UID on staged plugin directory/binary is rejected by FD-validated installer.
    SCION_TEST_PLUGIN_UID="$(( $(id -u) + 1 ))" SIM_SHADOW_TELEGRAM=false plugin_run_emitted_remote
    assert_ne 0 "$REMOTE_RC" "emitted deploy rejects wrong-owner staged plugin"
    assert_contains "$REMOTE_OUT" "owned by uid $(( $(id -u) + 1 ))" "FD-validated installer reports owner mismatch"
    if [[ ! -e "${VM_ROOT}/usr/local/bin/scion-plugin-telegram" ]]; then pass; else fail "wrong-owner staged plugin must not be installed"; fi
    assert_not_contains "$(cat "${VM_SYSTEMCTL_LOG}")" "start scion-hub" "owner mismatch aborts before starting scion-hub"
}

test_start_hub_no_plugins_flag_and_env() {
    # --help documents --no-plugins and SKIP_PLUGINS.
    fresh_state
    EXTRA_ENV=()
    run_script gce-start-hub.sh --help
    assert_eq 0 "$RC" "--help exits 0"
    assert_contains "$OUT" "--no-plugins" "help documents --no-plugins"
    assert_contains "$OUT" "SKIP_PLUGINS" "help documents SKIP_PLUGINS"

    # --no-plugins sets SKIP_PLUGINS=true in the remote script.
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}")
    run_script gce-start-hub.sh --no-plugins
    assert_eq 0 "$RC" "gce-start-hub.sh --no-plugins succeeds"
    if bash -n "${STUB_SSH_LOG}"; then pass; else fail "--no-plugins remote script is valid bash syntax"; fi
    assert_contains "$(cat "${STUB_SSH_LOG}")" "SKIP_PLUGINS=true" "--no-plugins sets SKIP_PLUGINS=true"

    # SKIP_PLUGINS=true env var has the same effect.
    fresh_state
    EXTRA_ENV=("CURL_STUB_BODY=${HEALTHY}" "SKIP_PLUGINS=true")
    run_script gce-start-hub.sh --full
    assert_eq 0 "$RC" "SKIP_PLUGINS=true gce-start-hub.sh --full succeeds"
    if bash -n "${STUB_SSH_LOG}"; then pass; else fail "SKIP_PLUGINS=true remote script is valid bash syntax"; fi
    assert_contains "$(cat "${STUB_SSH_LOG}")" "SKIP_PLUGINS=true" "SKIP_PLUGINS=true propagates to remote script"

    # Invalid SKIP_PLUGINS value is rejected before contacting GCE.
    fresh_state
    EXTRA_ENV=("SKIP_PLUGINS=bogus")
    run_script gce-start-hub.sh
    assert_eq 1 "$RC" "invalid SKIP_PLUGINS fails"
    assert_contains "$OUT" "SKIP_PLUGINS must be 'true' or 'false'" "reports invalid SKIP_PLUGINS"
    assert_not_contains "$CALLS" "compute ssh" "invalid SKIP_PLUGINS fails before gcloud compute ssh"
    assert_not_contains "$CALLS" "compute scp" "invalid SKIP_PLUGINS fails before gcloud compute scp"
}

mapfile -t TESTS < <(declare -F | awk '{print $3}' | grep '^test_' | sort)
for t in "${TESTS[@]}"; do
    CURRENT="$t"
    echo "--- ${t}"
    "$t"
done

echo ""
echo "${PASS} passed, ${FAIL} failed"
[[ "${FAIL}" -eq 0 ]]
