#!/usr/bin/env bash
# test_pane_liveness.sh — Unit tests for herdr-scion wrapper process tracking
# and stale-pane replacement after a herdr restart (ptone/scion#7636).
#
# Uses fake `herdr`, `scion`, and `fzf` binaries on PATH so no live herdr
# server or scion hub is required.

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

PASS=0
FAIL=0

TMP_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/herdr-scion-test.XXXXXX")"
BG_PIDS=()

# Stop a background wrapper and its child attach process (simulating PTY
# hangup / `herdr pane close` signalling the foreground process group).
stop_wrapper() {
  local wpid="$1"
  pkill -TERM -P "$wpid" 2>/dev/null || true
  kill -TERM "$wpid" 2>/dev/null || true
  wait "$wpid" 2>/dev/null || true
}

cleanup() {
  local pid pf
  for pid in ${BG_PIDS[@]+"${BG_PIDS[@]}"}; do
    pkill -TERM -P "$pid" 2>/dev/null || true
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  done
  # Stop any state bridge started by scion-discover.sh during tests.
  for pf in "$TMP_ROOT"/*/bridge.pid; do
    if [[ -f "$pf" ]]; then
      pid="$(cat "$pf" 2>/dev/null || true)"
      if [[ -n "$pid" ]]; then
        kill "$pid" 2>/dev/null || true
      fi
    fi
  done
  rm -rf "$TMP_ROOT"
}
trap cleanup EXIT

fail_test() {
  echo "FAIL: $1" >&2
  [[ -n "${2:-}" ]] && echo "  $2" >&2
  FAIL=$((FAIL + 1))
}

pass_test() {
  echo "PASS: $1"
  PASS=$((PASS + 1))
}

# Create an isolated test fixture directory with fake `herdr`, `scion`, and
# `fzf` binaries. Prints the fixture dir path.
new_fixture() {
  local name="$1"
  local dir="${TMP_ROOT}/${name}"
  mkdir -p "${dir}/bin" "${dir}/state" "${dir}/proj"

  # Fake scion CLI
  cat >"${dir}/bin/scion" <<'EOF'
#!/usr/bin/env bash
# Strip leading -g <arg>
while [[ $# -gt 0 ]]; do
  case "$1" in
    -g) shift 2 ;;
    *) break ;;
  esac
done
case "${1:-}" in
  use)
    cat <<JSON
{"effective":{"project":{"path":"${FAKE_PROJECT_PATH}","id":"proj-uuid-1","slug":"myproj","source":"directory"},"hub":{"endpoint":""}}}
JSON
    ;;
  list)
    cat <<'JSON'
[{"slug":"agent-a","name":"agent-a","phase":"running","activity":"working","template":"default"}]
JSON
    ;;
  template)
    cat <<'JSON'
{"local":{"global":[{"name":"default"}],"project":[]},"hub":{"global":[],"project":[],"user":[]}}
JSON
    ;;
  attach)
    # Stay alive until signalled (simulates an active attach session).
    sleep 30
    ;;
  *)
    exit 0
    ;;
esac
EOF
  chmod +x "${dir}/bin/scion"

  # Fake herdr CLI: records every call to $FAKE_HERDR_LOG in order.
  cat >"${dir}/bin/herdr" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${FAKE_HERDR_LOG}"
case "${1:-} ${2:-}" in
  "pane list")
    if [[ -n "${FAKE_PANES_JSON:-}" ]]; then
      printf '%s\n' "$FAKE_PANES_JSON"
    else
      printf '{"result":{"panes":[]}}\n'
    fi
    ;;
  "pane split")
    if [[ "${FAKE_SPLIT_FAIL:-0}" == "1" ]]; then
      echo "simulated split failure" >&2
      exit 1
    fi
    local_id="${FAKE_NEW_PANE_ID:-p-new-1}"
    printf '{"result":{"pane":{"pane_id":"%s"}}}\n' "$local_id"
    ;;
  "pane rename"|"pane run"|"pane close"|"pane report-agent"|"agent focus"|"notification show"|"plugin pane")
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
EOF
  chmod +x "${dir}/bin/herdr"

  # Fake fzf: non-interactively select the first line so pick/start tests run
  # deterministically whether or not real fzf is installed on the host.
  cat >"${dir}/bin/fzf" <<'EOF'
#!/usr/bin/env bash
head -n 1
EOF
  chmod +x "${dir}/bin/fzf"

  echo "$dir"
}

# Wait up to 3 seconds for a file to exist and be non-empty.
wait_for_file() {
  local f="$1" i=0
  while [[ $i -lt 30 ]]; do
    [[ -s "$f" ]] && return 0
    sleep 0.1
    i=$((i + 1))
  done
  return 1
}

# Start scion-attach-wrapper.sh in the background for fixture <dir> and <pane_id>.
# Sets WRAPPER_PID.
start_wrapper() {
  local dir="$1" pane_id="$2"
  env \
    "PATH=${dir}/bin:${PATH}" \
    "HERDR_BIN_PATH=${dir}/bin/herdr" \
    "HERDR_PLUGIN_STATE_DIR=${dir}/state" \
    "HERDR_PANE_ID=${pane_id}" \
    "FAKE_HERDR_LOG=${dir}/herdr.log" \
    "FAKE_PROJECT_PATH=${dir}/proj" \
    bash "${SCRIPT_DIR}/scion-attach-wrapper.sh" agent-a \
      --mode pin --project "${dir}/proj" --label myproj \
    </dev/null >/dev/null 2>&1 &
  WRAPPER_PID=$!
  BG_PIDS+=("$WRAPPER_PID")
}

# Run scion-discover.sh against fixture <dir> with optional extra env vars.
run_discover() {
  local dir="$1"; shift
  env \
    "PATH=${dir}/bin:${PATH}" \
    "HERDR_BIN_PATH=${dir}/bin/herdr" \
    "HERDR_PLUGIN_STATE_DIR=${dir}/state" \
    "HERDR_PLUGIN_CONTEXT_JSON={\"workspace_cwd\":\"${dir}/proj\"}" \
    "SCION_BRIDGE_PIDFILE=${dir}/bridge.pid" \
    "SCION_BRIDGE_INTERVAL=60" \
    "FAKE_HERDR_LOG=${dir}/herdr.log" \
    "FAKE_PROJECT_PATH=${dir}/proj" \
    "$@" \
    bash "${SCRIPT_DIR}/scion-discover.sh" >/dev/null 2>&1
}

# ---------------------------------------------------------------------------
# Test 1: attach wrapper records its PID and cleans up on exit
# ---------------------------------------------------------------------------
test_wrapper_records_and_cleans_pid() {
  local tname="wrapper records PID file and removes it on exit"
  local dir pidfile wpid recorded_pid
  dir="$(new_fixture "t1")"
  pidfile="${dir}/state/panes/p-wrap-1.pid"

  start_wrapper "$dir" "p-wrap-1"
  wpid="$WRAPPER_PID"

  if ! wait_for_file "$pidfile"; then
    stop_wrapper "$wpid"
    fail_test "$tname" "expected PID file ${pidfile} to be created"
    return
  fi

  recorded_pid="$(head -n 1 "$pidfile")"
  if [[ "$recorded_pid" != "$wpid" ]]; then
    stop_wrapper "$wpid"
    fail_test "$tname" "recorded PID '${recorded_pid}' != wrapper PID '${wpid}'"
    return
  fi

  stop_wrapper "$wpid"

  if [[ -e "$pidfile" ]]; then
    fail_test "$tname" "expected PID file ${pidfile} to be removed on exit"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 2: discover skips a pane whose attach wrapper is provably live
# ---------------------------------------------------------------------------
test_discover_skips_live_pane() {
  local tname="discover skips pane with live attach wrapper"
  local dir pidfile wpid
  dir="$(new_fixture "t2")"
  pidfile="${dir}/state/panes/p-live-1.pid"

  start_wrapper "$dir" "p-live-1"
  wpid="$WRAPPER_PID"

  if ! wait_for_file "$pidfile"; then
    stop_wrapper "$wpid"
    fail_test "$tname" "wrapper did not create PID file ${pidfile}"
    return
  fi

  : >"${dir}/herdr.log"
  run_discover "$dir" \
    'FAKE_PANES_JSON={"result":{"panes":[{"pane_id":"p-live-1","label":"scion:myproj/agent-a"}]}}'

  stop_wrapper "$wpid"

  if grep -qE '^pane (split|close|run)\b' "${dir}/herdr.log"; then
    fail_test "$tname" "expected no split/close/run for live pane, got: $(cat "${dir}/herdr.log")"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 3: discover replaces a stale pane (no PID file, e.g. after herdr restart)
#         by opening a new pane FIRST, then closing the old one, never typing
#         into the old pane.
# ---------------------------------------------------------------------------
test_discover_replaces_unattached_pane_no_pidfile() {
  local tname="discover replaces unattached pane (no PID file): open first, then close old"
  local dir log_content split_line run_line close_line
  dir="$(new_fixture "t3")"
  : >"${dir}/herdr.log"

  run_discover "$dir" \
    "FAKE_NEW_PANE_ID=p-new-3" \
    'FAKE_PANES_JSON={"result":{"panes":[{"pane_id":"p-stale-3","label":"scion:myproj/agent-a"}]}}'

  log_content="$(cat "${dir}/herdr.log")"

  # Must never type into the old pane.
  if grep -qE '^pane run p-stale-3\b' <<<"$log_content"; then
    fail_test "$tname" "plugin typed into existing pane p-stale-3: ${log_content}"
    return
  fi

  # Must open new pane, run wrapper in new pane, then close old pane.
  split_line="$(grep -n '^pane split ' <<<"$log_content" | head -n 1 | cut -d: -f1)"
  run_line="$(grep -n '^pane run p-new-3 ' <<<"$log_content" | head -n 1 | cut -d: -f1)"
  close_line="$(grep -n '^pane close p-stale-3$' <<<"$log_content" | head -n 1 | cut -d: -f1)"

  if [[ -z "$split_line" || -z "$run_line" || -z "$close_line" ]]; then
    fail_test "$tname" "expected split, run p-new-3, and close p-stale-3; log was: ${log_content}"
    return
  fi

  if ! (( split_line < run_line && run_line < close_line )); then
    fail_test "$tname" "expected split ($split_line) < run ($run_line) < close ($close_line)"
    return
  fi

  # Must pass HERDR_PLUGIN_STATE_DIR into the new pane's environment.
  if ! grep -q -- "--env HERDR_PLUGIN_STATE_DIR=${dir}/state" <<<"$log_content"; then
    fail_test "$tname" "expected pane split to pass --env HERDR_PLUGIN_STATE_DIR=${dir}/state; log: ${log_content}"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 4: discover replaces a pane whose recorded PID is dead
# ---------------------------------------------------------------------------
test_discover_replaces_dead_pid_pane() {
  local tname="discover replaces pane with dead PID file"
  local dir dead_pid
  dir="$(new_fixture "t4")"
  mkdir -p "${dir}/state/panes"
  # Spawn and immediately reap a subprocess to get a guaranteed-dead PID.
  bash -c 'exit 0' &
  dead_pid=$!
  wait "$dead_pid" 2>/dev/null || true
  printf '%s\n' "$dead_pid" >"${dir}/state/panes/p-dead-4.pid"

  : >"${dir}/herdr.log"
  run_discover "$dir" \
    "FAKE_NEW_PANE_ID=p-new-4" \
    'FAKE_PANES_JSON={"result":{"panes":[{"pane_id":"p-dead-4","label":"scion:myproj/agent-a"}]}}'

  if ! grep -q '^pane close p-dead-4$' "${dir}/herdr.log" || ! grep -q '^pane run p-new-4 ' "${dir}/herdr.log"; then
    fail_test "$tname" "expected replacement of p-dead-4; log: $(cat "${dir}/herdr.log")"
    return
  fi

  if [[ -e "${dir}/state/panes/p-dead-4.pid" ]]; then
    fail_test "$tname" "expected stale PID file for p-dead-4 to be cleaned up"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 5: discover replaces a pane whose recorded PID belongs to a non-wrapper
#         process (simulating OS PID reuse or a plain shell)
# ---------------------------------------------------------------------------
test_discover_replaces_non_wrapper_pid_pane() {
  local tname="discover replaces pane whose recorded PID is a non-wrapper process"
  local dir other_pid
  dir="$(new_fixture "t5")"
  mkdir -p "${dir}/state/panes"

  sleep 30 &
  other_pid=$!
  BG_PIDS+=("$other_pid")
  printf '%s\n' "$other_pid" >"${dir}/state/panes/p-reused-5.pid"

  : >"${dir}/herdr.log"
  run_discover "$dir" \
    "FAKE_NEW_PANE_ID=p-new-5" \
    'FAKE_PANES_JSON={"result":{"panes":[{"pane_id":"p-reused-5","label":"scion:myproj/agent-a"}]}}'

  kill "$other_pid" 2>/dev/null || true
  wait "$other_pid" 2>/dev/null || true

  if ! grep -q '^pane close p-reused-5$' "${dir}/herdr.log" || ! grep -q '^pane run p-new-5 ' "${dir}/herdr.log"; then
    fail_test "$tname" "expected replacement of p-reused-5; log: $(cat "${dir}/herdr.log")"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 6: discover does NOT close the old pane if opening the replacement fails
# ---------------------------------------------------------------------------
test_discover_keeps_old_pane_when_open_fails() {
  local tname="discover keeps old pane when opening replacement fails"
  local dir
  dir="$(new_fixture "t6")"
  : >"${dir}/herdr.log"

  run_discover "$dir" \
    "FAKE_SPLIT_FAIL=1" \
    'FAKE_PANES_JSON={"result":{"panes":[{"pane_id":"p-stale-6","label":"scion:myproj/agent-a"}]}}'

  if grep -q '^pane close ' "${dir}/herdr.log"; then
    fail_test "$tname" "should not close old pane when split failed; log: $(cat "${dir}/herdr.log")"
    return
  fi

  if ! grep -q '^pane split ' "${dir}/herdr.log"; then
    fail_test "$tname" "expected discover to attempt pane split; log: $(cat "${dir}/herdr.log")"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 7: scion-pick-agent.sh replaces a stale pane instead of focusing it,
#         and focuses a live pane when its wrapper is running
# ---------------------------------------------------------------------------
test_pick_agent_replaces_stale_and_focuses_live() {
  local tname="pick-agent replaces stale pane and focuses live pane"
  local dir pidfile wpid
  dir="$(new_fixture "t7")"

  # Subcase A: stale pane (no PID file) -> open new, close old, do not focus old.
  : >"${dir}/herdr.log"
  printf '1\n' | env \
    "PATH=${dir}/bin:${PATH}" \
    "HERDR_BIN_PATH=${dir}/bin/herdr" \
    "HERDR_PLUGIN_STATE_DIR=${dir}/state" \
    "HERDR_PLUGIN_CONTEXT_JSON={\"workspace_cwd\":\"${dir}/proj\"}" \
    "FAKE_HERDR_LOG=${dir}/herdr.log" \
    "FAKE_PROJECT_PATH=${dir}/proj" \
    "FAKE_NEW_PANE_ID=p-new-7" \
    'FAKE_PANES_JSON={"result":{"panes":[{"pane_id":"p-stale-7","label":"scion:myproj/agent-a"}]}}' \
    bash "${SCRIPT_DIR}/scion-pick-agent.sh" >/dev/null 2>&1

  if grep -q '^agent focus p-stale-7$' "${dir}/herdr.log"; then
    fail_test "$tname (stale)" "should not focus stale pane p-stale-7; log: $(cat "${dir}/herdr.log")"
    return
  fi
  if ! grep -q '^pane run p-new-7 ' "${dir}/herdr.log" || ! grep -q '^pane close p-stale-7$' "${dir}/herdr.log"; then
    fail_test "$tname (stale)" "expected new pane open + close p-stale-7; log: $(cat "${dir}/herdr.log")"
    return
  fi

  # Subcase B: live pane -> focus it, do not split or close.
  pidfile="${dir}/state/panes/p-live-7.pid"
  start_wrapper "$dir" "p-live-7"
  wpid="$WRAPPER_PID"

  if ! wait_for_file "$pidfile"; then
    stop_wrapper "$wpid"
    fail_test "$tname (live)" "wrapper did not create PID file"
    return
  fi

  : >"${dir}/herdr.log"
  printf '1\n' | env \
    "PATH=${dir}/bin:${PATH}" \
    "HERDR_BIN_PATH=${dir}/bin/herdr" \
    "HERDR_PLUGIN_STATE_DIR=${dir}/state" \
    "HERDR_PLUGIN_CONTEXT_JSON={\"workspace_cwd\":\"${dir}/proj\"}" \
    "FAKE_HERDR_LOG=${dir}/herdr.log" \
    "FAKE_PROJECT_PATH=${dir}/proj" \
    'FAKE_PANES_JSON={"result":{"panes":[{"pane_id":"p-live-7","label":"scion:myproj/agent-a"}]}}' \
    bash "${SCRIPT_DIR}/scion-pick-agent.sh" >/dev/null 2>&1

  stop_wrapper "$wpid"

  if ! grep -q '^agent focus p-live-7$' "${dir}/herdr.log"; then
    fail_test "$tname (live)" "expected agent focus p-live-7; log: $(cat "${dir}/herdr.log")"
    return
  fi
  if grep -qE '^pane (split|close|run)\b' "${dir}/herdr.log"; then
    fail_test "$tname (live)" "should not split/close/run for live pane; log: $(cat "${dir}/herdr.log")"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 8: scion-start-agent.sh replaces a stale pane instead of focusing it
# ---------------------------------------------------------------------------
test_start_agent_replaces_stale_pane() {
  local tname="start-agent replaces stale pane instead of focusing it"
  local dir
  dir="$(new_fixture "t8")"
  : >"${dir}/herdr.log"

  printf 'agent-a\n' | env \
    "PATH=${dir}/bin:${PATH}" \
    "HERDR_BIN_PATH=${dir}/bin/herdr" \
    "HERDR_PLUGIN_STATE_DIR=${dir}/state" \
    "HERDR_PLUGIN_CONTEXT_JSON={\"workspace_cwd\":\"${dir}/proj\"}" \
    "FAKE_HERDR_LOG=${dir}/herdr.log" \
    "FAKE_PROJECT_PATH=${dir}/proj" \
    "FAKE_NEW_PANE_ID=p-new-8" \
    'FAKE_PANES_JSON={"result":{"panes":[{"pane_id":"p-stale-8","label":"scion:myproj/agent-a"}]}}' \
    bash "${SCRIPT_DIR}/scion-start-agent.sh" >/dev/null 2>&1

  if grep -q '^agent focus p-stale-8$' "${dir}/herdr.log"; then
    fail_test "$tname" "should not focus stale pane p-stale-8; log: $(cat "${dir}/herdr.log")"
    return
  fi
  if ! grep -q '^pane run p-new-8 ' "${dir}/herdr.log" || ! grep -q '^pane close p-stale-8$' "${dir}/herdr.log"; then
    fail_test "$tname" "expected new pane open + close p-stale-8; log: $(cat "${dir}/herdr.log")"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 9: mismatched lstart (PID reused by another wrapper) is treated as stale
# ---------------------------------------------------------------------------
test_discover_replaces_mismatched_lstart_pane() {
  local tname="discover replaces pane when recorded lstart does not match live wrapper"
  local dir pidfile wpid
  dir="$(new_fixture "t9")"
  pidfile="${dir}/state/panes/p-live-9.pid"

  start_wrapper "$dir" "p-live-9"
  wpid="$WRAPPER_PID"

  if ! wait_for_file "$pidfile"; then
    stop_wrapper "$wpid"
    fail_test "$tname" "wrapper did not create PID file"
    return
  fi

  # Simulate another pane whose stale PID file happens to contain wpid but
  # with an earlier process start timestamp.
  printf '%s\n%s\n' "$wpid" "Thu Jan  1 00:00:00 1970" >"${dir}/state/panes/p-old-9.pid"

  : >"${dir}/herdr.log"
  run_discover "$dir" \
    "FAKE_NEW_PANE_ID=p-new-9" \
    'FAKE_PANES_JSON={"result":{"panes":[{"pane_id":"p-old-9","label":"scion:myproj/agent-a"}]}}'

  stop_wrapper "$wpid"

  if ! grep -q '^pane run p-new-9 ' "${dir}/herdr.log" || ! grep -q '^pane close p-old-9$' "${dir}/herdr.log"; then
    fail_test "$tname" "expected replacement of p-old-9 on lstart mismatch; log: $(cat "${dir}/herdr.log")"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 10: discover opens fresh pane when none exists (no pane close called)
# ---------------------------------------------------------------------------
test_discover_opens_fresh_pane_when_none_exists() {
  local tname="discover opens fresh pane when none exists without closing anything"
  local dir
  dir="$(new_fixture "t10")"
  : >"${dir}/herdr.log"

  run_discover "$dir" \
    "FAKE_NEW_PANE_ID=p-new-10" \
    'FAKE_PANES_JSON={"result":{"panes":[]}}'

  if ! grep -q '^pane run p-new-10 ' "${dir}/herdr.log"; then
    fail_test "$tname" "expected pane run p-new-10; log: $(cat "${dir}/herdr.log")"
    return
  fi
  if grep -q '^pane close ' "${dir}/herdr.log"; then
    fail_test "$tname" "should not close any pane when none existed; log: $(cat "${dir}/herdr.log")"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 11: unsafe pane IDs are rejected by pane_wrapper_is_live
# ---------------------------------------------------------------------------
test_unsafe_pane_id_rejected() {
  local tname="pane_wrapper_is_live rejects path-traversal pane IDs"
  local dir
  dir="$(new_fixture "t11")"

  if env "HERDR_PLUGIN_STATE_DIR=${dir}/state" bash -c "
    source '${SCRIPT_DIR}/scion-common.sh'
    pane_wrapper_is_live '../escape' || pane_wrapper_is_live 'a/b' || pane_wrapper_is_live '..'
  "; then
    fail_test "$tname" "expected unsafe pane IDs to return non-zero"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 12: pick-agent and start-agent open fresh panes when none exist
#          (no-stale-panes path under set -euo pipefail)
# ---------------------------------------------------------------------------
test_pick_and_start_open_fresh_pane_when_none_exists() {
  local tname="pick-agent and start-agent open fresh pane when none exists without closing anything"
  local dir
  dir="$(new_fixture "t12")"

  # Subcase A: scion-pick-agent.sh with no existing panes.
  : >"${dir}/herdr.log"
  if ! printf '1\n' | env \
    "PATH=${dir}/bin:${PATH}" \
    "HERDR_BIN_PATH=${dir}/bin/herdr" \
    "HERDR_PLUGIN_STATE_DIR=${dir}/state" \
    "HERDR_PLUGIN_CONTEXT_JSON={\"workspace_cwd\":\"${dir}/proj\"}" \
    "FAKE_HERDR_LOG=${dir}/herdr.log" \
    "FAKE_PROJECT_PATH=${dir}/proj" \
    "FAKE_NEW_PANE_ID=p-new-12a" \
    'FAKE_PANES_JSON={"result":{"panes":[]}}' \
    bash "${SCRIPT_DIR}/scion-pick-agent.sh" >/dev/null 2>&1; then
    fail_test "$tname (pick)" "scion-pick-agent.sh exited non-zero on fresh pane open"
    return
  fi

  if ! grep -q '^pane run p-new-12a ' "${dir}/herdr.log"; then
    fail_test "$tname (pick)" "expected pane run p-new-12a; log: $(cat "${dir}/herdr.log")"
    return
  fi
  if grep -q '^pane close ' "${dir}/herdr.log"; then
    fail_test "$tname (pick)" "should not close any pane when none existed; log: $(cat "${dir}/herdr.log")"
    return
  fi

  # Subcase B: scion-start-agent.sh with no existing panes.
  : >"${dir}/herdr.log"
  if ! printf 'agent-a\n' | env \
    "PATH=${dir}/bin:${PATH}" \
    "HERDR_BIN_PATH=${dir}/bin/herdr" \
    "HERDR_PLUGIN_STATE_DIR=${dir}/state" \
    "HERDR_PLUGIN_CONTEXT_JSON={\"workspace_cwd\":\"${dir}/proj\"}" \
    "FAKE_HERDR_LOG=${dir}/herdr.log" \
    "FAKE_PROJECT_PATH=${dir}/proj" \
    "FAKE_NEW_PANE_ID=p-new-12b" \
    'FAKE_PANES_JSON={"result":{"panes":[]}}' \
    bash "${SCRIPT_DIR}/scion-start-agent.sh" >/dev/null 2>&1; then
    fail_test "$tname (start)" "scion-start-agent.sh exited non-zero on fresh pane open"
    return
  fi

  if ! grep -q '^pane run p-new-12b ' "${dir}/herdr.log"; then
    fail_test "$tname (start)" "expected pane run p-new-12b; log: $(cat "${dir}/herdr.log")"
    return
  fi
  if grep -q '^pane close ' "${dir}/herdr.log"; then
    fail_test "$tname (start)" "should not close any pane when none existed; log: $(cat "${dir}/herdr.log")"
    return
  fi

  pass_test "$tname"
}

# ---------------------------------------------------------------------------
# Test 13: stale_ids loops use Bash 3.2-safe empty-array expansion under set -u
# ---------------------------------------------------------------------------
test_stale_ids_guarded_for_bash32() {
  local tname="stale_ids loops guard empty-array expansion for Bash 3.2 under set -u"
  local script
  for script in scion-discover.sh scion-pick-agent.sh scion-start-agent.sh; do
    if grep -qE 'for old_id in "\$\{stale_ids\[@\]\}"' "${SCRIPT_DIR}/${script}"; then
      fail_test "$tname" "${script} has unguarded \"\${stale_ids[@]}\" expansion (fails on Bash 3.2 with set -u)"
      return
    fi
    # shellcheck disable=SC2016
    if ! grep -qF 'for old_id in ${stale_ids[@]+"${stale_ids[@]}"}; do' "${SCRIPT_DIR}/${script}"; then
      fail_test "$tname" "${script} missing Bash 3.2-safe \${stale_ids[@]+\"\${stale_ids[@]}\"} loop"
      return
    fi
  done

  if ! bash -euo pipefail -c '
    f() {
      local -a stale_ids=()
      local old_id
      for old_id in ${stale_ids[@]+"${stale_ids[@]}"}; do
        return 1
      done
    }
    f
  '; then
    fail_test "$tname" "guarded empty-array expansion failed under set -euo pipefail"
    return
  fi

  pass_test "$tname"
}

main() {
  test_wrapper_records_and_cleans_pid
  test_discover_skips_live_pane
  test_discover_replaces_unattached_pane_no_pidfile
  test_discover_replaces_dead_pid_pane
  test_discover_replaces_non_wrapper_pid_pane
  test_discover_keeps_old_pane_when_open_fails
  test_pick_agent_replaces_stale_and_focuses_live
  test_start_agent_replaces_stale_pane
  test_discover_replaces_mismatched_lstart_pane
  test_discover_opens_fresh_pane_when_none_exists
  test_unsafe_pane_id_rejected
  test_pick_and_start_open_fresh_pane_when_none_exists
  test_stale_ids_guarded_for_bash32

  echo ""
  echo "Results: ${PASS} passed, ${FAIL} failed"
  [[ "$FAIL" -eq 0 ]]
}

main "$@"
