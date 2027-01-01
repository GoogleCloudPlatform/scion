# scripts/single-node-vm/tests/test_delete_proxy_package_and_yes.sh —
# `deploy.sh --delete` deletes the Cloud Run IAP proxy image package in
# Artifact Registry (cloud-run-source-deploy/scion-hub-<name>-iap-proxy),
# handles absent or failed package deletes cleanly, and supports `--yes`
# (`-y`) to skip the confirmation prompt without reading stdin
# (ptone/scion#13318).
#
# This file has no shebang -- it is always `source`d, never executed --
# so shellcheck needs an explicit shell directive to know its dialect.
# shellcheck shell=bash

DEPLOY_SH="${TIER_DIR}/deploy.sh"
HUB="arhub"
INSTANCE_NAME="scion-hub-${HUB}"
PROXY_SERVICE="${INSTANCE_NAME}-iap-proxy"
AR_REPO="cloud-run-source-deploy"

ar_config_json() {
  local hub="$1"
  cat <<EOF
{
  "hub_name": "${hub}",
  "project_id": "example-project",
  "region": "us-central1",
  "machine_size": "small",
  "disk_size_gb": 200,
  "chat_plugins": [],
  "container_images": {"source": "build", "registry": "", "force_rebuild": false},
  "admin_email": "admin@example.com",
  "update_policy": "notify",
  "release_channel": "nightly"
}
EOF
}

run_ar_delete() {
  local config_json="$1"
  shift
  local config_file
  config_file="$(mktemp)"
  printf '%s' "$config_json" > "$config_file"
  DEPLOY_LOG="$(bash "$DEPLOY_SH" --delete "$@" --config "$config_file" < /dev/null 2>&1)"
  DEPLOY_RC=$?
  rm -f "$config_file"
}

# run_ar_delete_on_pty CONFIG_JSON INPUT_TEXT EXTRA_ARGS... — runs
# `deploy.sh --delete` attached to a real PTY (so `[ -t 0 ]` is true,
# exercising the interactive confirmation prompt). When INPUT_TEXT is
# non-empty, it is written once the prompt appears; when INPUT_TEXT is
# empty, nothing is ever written to the PTY master, so any attempt by
# deploy.sh to read stdin times out and fails the test.
run_ar_delete_on_pty() {
  local config_json="$1" input_text="$2"
  shift 2
  local config_file
  config_file="$(mktemp)"
  printf '%s' "$config_json" > "$config_file"
  DEPLOY_LOG="$("$PYTHON" - "$DEPLOY_SH" "$config_file" "$input_text" "$@" <<'PY'
import os, pty, select, subprocess, sys, time

deploy_sh, config_file, input_text = sys.argv[1], sys.argv[2], sys.argv[3]
extra_args = sys.argv[4:]
master, slave = pty.openpty()
proc = subprocess.Popen(
    ["bash", deploy_sh, "--delete", "--config", config_file, *extra_args],
    stdin=slave,
    stdout=slave,
    stderr=slave,
    close_fds=True,
)
os.close(slave)

buf = bytearray()
sent = False
deadline = time.monotonic() + 15.0
while True:
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        proc.kill()
        proc.wait()
        os.close(master)
        sys.stdout.write(buf.decode("utf-8", errors="replace"))
        sys.stdout.write("\nPTY_TIMEOUT: deploy.sh blocked waiting for stdin\n")
        sys.exit(124)
    r, _, _ = select.select([master], [], [], min(0.1, remaining))
    if r:
        try:
            chunk = os.read(master, 4096)
        except OSError:
            chunk = b""
        if chunk:
            buf.extend(chunk)
            if input_text and not sent and b"Continue? [y/N]:" in buf:
                os.write(master, input_text.encode("utf-8"))
                sent = True
        elif proc.poll() is not None:
            break
    elif proc.poll() is not None:
        break

os.close(master)
sys.stdout.write(buf.decode("utf-8", errors="replace"))
sys.exit(proc.returncode)
PY
)"
  DEPLOY_RC=$?
  rm -f "$config_file"
}

test_delete_ar_package_removes_proxy_package_only() {
  fresh_gcloud_state
  seed_ar_package "$PROXY_SERVICE" "$AR_REPO" "us-central1"
  seed_ar_package "scion-hub-other-iap-proxy" "$AR_REPO" "us-central1"

  run_ar_delete "$(ar_config_json "$HUB")"
  assert_eq "0" "$DEPLOY_RC" "teardown with AR package present must exit 0"

  local log
  log="$(gcloud_log)"
  assert_eq "1" "$(printf '%s\n' "$log" | grep -c "^artifacts packages delete ${PROXY_SERVICE} --repository=${AR_REPO} --location=us-central1 --project=example-project --quiet$" || true)" \
    "teardown must delete the exact proxy image package in cloud-run-source-deploy"
  assert_eq "0" "$(printf '%s\n' "$log" | grep -c "^artifacts repositories delete " || true)" \
    "teardown must never delete the shared Artifact Registry repository itself"
  assert_false "$([[ -f "${GCLOUD_STUB_STATE_DIR}/ar-packages/us-central1__${AR_REPO}__${PROXY_SERVICE}.exists" ]] && echo true)" \
    "the hub's proxy image package must be removed"
  assert_true "$([[ -f "${GCLOUD_STUB_STATE_DIR}/ar-packages/us-central1__${AR_REPO}__scion-hub-other-iap-proxy.exists" ]] && echo true)" \
    "a sibling hub's proxy image package in the same repository must be untouched"

  assert_contains "$DEPLOY_LOG" "  Artifact Registry: ${AR_REPO}/${PROXY_SERVICE} (location: us-central1)" \
    "the teardown plan must list the Artifact Registry package"
  assert_contains "$DEPLOY_LOG" "  Deleted: ${AR_REPO}/${PROXY_SERVICE}" \
    "teardown must log deletion of the AR package"
  assert_contains "$DEPLOY_LOG" "  Deleted AR package:         ${AR_REPO}/${PROXY_SERVICE}" \
    "the summary must report the AR package as Deleted"
}

test_delete_ar_package_idempotent_when_absent() {
  fresh_gcloud_state
  run_ar_delete "$(ar_config_json "$HUB")"
  assert_eq "0" "$DEPLOY_RC" "teardown with AR package already absent must exit 0"

  assert_eq "1" "$(gcloud_log | grep -c "^artifacts packages delete ${PROXY_SERVICE} " || true)" \
    "teardown must still attempt the package delete"
  assert_contains "$DEPLOY_LOG" "Artifact Registry package ${AR_REPO}/${PROXY_SERVICE} not found or already deleted." \
    "an absent package must be reported as not found"
  assert_not_contains "$DEPLOY_LOG" "Artifact Registry package ${AR_REPO}/${PROXY_SERVICE} could not be deleted" \
    "an absent package must not be reported as a delete failure"
  assert_contains "$DEPLOY_LOG" "  Not found AR package:       ${AR_REPO}/${PROXY_SERVICE}" \
    "the summary must report an absent package as Not found"
}

test_delete_ar_package_failure_reported_as_kept() {
  fresh_gcloud_state
  seed_ar_package "$PROXY_SERVICE" "$AR_REPO" "us-central1"
  set_ar_package_delete_error "$PROXY_SERVICE" \
    "ERROR: (gcloud.artifacts.packages.delete) PERMISSION_DENIED: Permission 'artifactregistry.packages.delete' denied" \
    "$AR_REPO" "us-central1"

  run_ar_delete "$(ar_config_json "$HUB")"
  assert_eq "0" "$DEPLOY_RC" "a failed base-resource package delete must warn and continue"
  assert_contains "$DEPLOY_LOG" "Artifact Registry package ${AR_REPO}/${PROXY_SERVICE} could not be deleted: ERROR: (gcloud.artifacts.packages.delete) PERMISSION_DENIED" \
    "a failed package delete must report gcloud's error"
  assert_not_contains "$DEPLOY_LOG" "Artifact Registry package ${AR_REPO}/${PROXY_SERVICE} not found or already deleted" \
    "a permission error must not be misreported as not found"
  assert_contains "$DEPLOY_LOG" "  Kept AR package:            ${AR_REPO}/${PROXY_SERVICE}" \
    "the summary must report the failed package as Kept"
  assert_true "$([[ -f "${GCLOUD_STUB_STATE_DIR}/ar-packages/us-central1__${AR_REPO}__${PROXY_SERVICE}.exists" ]] && echo true)" \
    "the package fixture must remain on failure"
}

test_delete_without_yes_prompts_on_tty_and_aborts() {
  fresh_gcloud_state
  seed_ar_package "$PROXY_SERVICE" "$AR_REPO" "us-central1"

  run_ar_delete_on_pty "$(ar_config_json "$HUB")" $'n\n'
  assert_eq "0" "$DEPLOY_RC" "aborting at the confirmation prompt must exit 0"
  assert_contains "$DEPLOY_LOG" "Continue? [y/N]:" \
    "--delete without --yes on a TTY must prompt for confirmation"
  assert_contains "$DEPLOY_LOG" "Aborted." \
    "answering 'n' must abort teardown"

  local log
  log="$(gcloud_log)"
  assert_eq "0" "$(printf '%s\n' "$log" | grep -c "^run services delete " || true)" \
    "aborting must not delete the Cloud Run service"
  assert_eq "0" "$(printf '%s\n' "$log" | grep -c "^artifacts packages delete " || true)" \
    "aborting must not delete the Artifact Registry package"
  assert_eq "0" "$(printf '%s\n' "$log" | grep -c "^compute instances delete " || true)" \
    "aborting must not delete the GCE VM"
  assert_true "$([[ -f "${GCLOUD_STUB_STATE_DIR}/ar-packages/us-central1__${AR_REPO}__${PROXY_SERVICE}.exists" ]] && echo true)" \
    "the AR package must still exist after abort"
}

test_delete_with_yes_skips_prompt_and_never_reads_stdin() {
  fresh_gcloud_state
  seed_ar_package "$PROXY_SERVICE" "$AR_REPO" "us-central1"

  run_ar_delete_on_pty "$(ar_config_json "$HUB")" "" --yes
  assert_eq "0" "$DEPLOY_RC" "--delete --yes on a TTY must complete without reading stdin"
  assert_not_contains "$DEPLOY_LOG" "PTY_TIMEOUT" \
    "--delete --yes must never block waiting on stdin"
  assert_not_contains "$DEPLOY_LOG" "Continue? [y/N]:" \
    "--delete --yes must skip the confirmation prompt"
  assert_contains "$DEPLOY_LOG" "Skipping teardown confirmation (--yes)." \
    "--delete --yes must report skipping confirmation"

  local yes_deletes
  yes_deletes="$(gcloud_log | grep ' delete ')"
  assert_contains "$yes_deletes" "run services delete ${PROXY_SERVICE} " \
    "--delete --yes must delete the Cloud Run service"
  assert_contains "$yes_deletes" "artifacts packages delete ${PROXY_SERVICE} --repository=${AR_REPO} --location=us-central1 --project=example-project --quiet" \
    "--delete --yes must delete the AR package"
  assert_contains "$yes_deletes" "compute instances delete ${INSTANCE_NAME} " \
    "--delete --yes must delete the GCE VM"

  # Verify -y alias works identically and that --yes does not change what is deleted.
  fresh_gcloud_state
  seed_ar_package "$PROXY_SERVICE" "$AR_REPO" "us-central1"
  run_ar_delete_on_pty "$(ar_config_json "$HUB")" "" -y
  assert_eq "0" "$DEPLOY_RC" "--delete -y on a TTY must complete without reading stdin"
  assert_eq "$yes_deletes" "$(gcloud_log | grep ' delete ')" \
    "-y must issue the exact same delete calls as --yes"

  fresh_gcloud_state
  seed_ar_package "$PROXY_SERVICE" "$AR_REPO" "us-central1"
  run_ar_delete_on_pty "$(ar_config_json "$HUB")" $'y\n'
  assert_eq "0" "$DEPLOY_RC" "--delete with interactive 'y' must exit 0"
  assert_eq "$yes_deletes" "$(gcloud_log | grep ' delete ')" \
    "--yes must not change which resources are deleted compared to interactive confirmation"
}

test_deploy_help_documents_yes_flag() {
  local out rc
  out="$(bash "$DEPLOY_SH" --help 2>&1)"; rc=$?
  assert_eq "0" "$rc" "--help must exit 0"
  assert_contains "$out" "--delete [--config CONFIG_FILE] [--yes]" \
    "--help usage must document --delete with --yes"
  assert_contains "$out" "--yes, -y" \
    "--help options must document --yes, -y"
}
