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

# Local --network=none guest proofs for the desktop-linux image, run against an
# image already present in the local Docker daemon. Shared by the pre-push
# validation and the cold-pull verification so both run the same checks.
#
# Usage: desktop-guest-suite.sh <image-ref> <report-dir> <run-id>
#
# Every container is isolated (no network, no capabilities, no host mounts).
# The RFB capture runs in a sidecar sharing only the guest's loopback network
# namespace, so no privileged host session or nsenter is needed. Containers are
# labelled and always removed on exit. Set RFB_SIDECAR_IMAGE to an image with
# python3 (default: the Cloud Build gcloud builder image). DESKTOP_SCRATCH
# names a daemon-visible scratch directory.

set -euo pipefail

img="${1:?usage: desktop-guest-suite.sh <image-ref> <report-dir> <run-id>}"
report="${2:?report dir}"
run_id="${3:?run id}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
sidecar="${RFB_SIDECAR_IMAGE:-gcr.io/cloud-builders/gcloud}"
label="scion-validate=${run_id}"
mkdir -p "$report"
# Bind mounts resolve on the Docker daemon host, so scratch must live in a
# directory the daemon can see (Cloud Build: /workspace).
scratch="${DESKTOP_SCRATCH:-${TMPDIR:-/tmp}}"
mkdir -p "$scratch"
shim="$(mktemp -d "$scratch/desktop-shim.XXXXXX")"
chmod 755 "$shim"

cleanup() {
  local ids
  ids="$(docker ps -aq --filter "label=$label" || true)"
  # shellcheck disable=SC2086
  [ -z "$ids" ] || docker rm -f $ids >/dev/null 2>&1 || true
  rm -rf -- "${shim:?}"
}
trap cleanup EXIT

printf '#!/bin/sh\nexit 1\n' > "$shim/wayvnc"
printf '#!/bin/sh\ntrap "exit 0" TERM\nwhile :; do sleep 0.1; done\n' > "$shim/sway-nosocket"
chmod 755 "$shim/wayvnc" "$shim/sway-nosocket"

# shellcheck disable=SC2054 # commas belong to the tmpfs option string
iso=(--network=none --cap-drop=ALL --security-opt=no-new-privileges --label "$label"
     --tmpfs /run/user/10001:uid=10001,gid=10001,mode=0700 --tmpfs /tmp)
results="$report/capture-proofs.md"
echo "### Local \`--network=none\` capture proofs of $img (not Conduit connectivity checks)" > "$results"
pass() { echo "- PASS: $1" | tee -a "$results"; }
die() { echo "- FAIL: $1" | tee -a "$results"; docker logs "${2:-sv-main}" 2>&1 | tail -50 || true; exit 1; }
wait_exit() { timeout "$2" docker wait "$1"; }
rfb() { # phase
  docker run --rm --network=container:sv-main --cap-drop=ALL --security-opt=no-new-privileges \
    --label "$label" -v "$here/desktop-rfb-capture.py:/rfb.py:ro" --entrypoint python3 "$sidecar" \
    -I /rfb.py "$mr" "$mg" "$mb" "$1"
}

# A. Real guest: non-root, loopback-only listener, rendered frame.
docker run -d --name sv-main "${iso[@]}" "$img" >/dev/null
ok=0
for _ in $(seq 1 100); do
  if docker exec sv-main sh -c 'grep -qi " 0100007F:170C .* 0A " /proc/net/tcp'; then ok=1; break; fi
  [ "$(docker inspect -f '{{.State.Running}}' sv-main)" = true ] || die "guest exited before wayvnc listened"
  sleep 0.2
done
[ "$ok" = 1 ] || die "wayvnc never listened on 127.0.0.1:5900"

uid="$(docker exec sv-main id -u)"
[ "$uid" = 10001 ] || die "guest main uid is $uid, want 10001"
pass "guest runs as non-root uid $uid"

listeners="$(docker exec sv-main sh -c 'cat /proc/net/tcp /proc/net/tcp6' | awk '$4=="0A"{print $2}' | sort -u)"
[ "$listeners" = "0100007F:170C" ] || die "listener set is not exactly 127.0.0.1:5900: $listeners"
pass "only listener is 127.0.0.1:5900 (no 0.0.0.0 or :: wildcard)"

# Unique harmless marker colour for this run.
n="$(printf '%s' "$run_id" | cksum | awk '{print $1}')"
mr=$(( (n % 200) + 30 )); mg=$(( ((n / 200) % 200) + 30 )); mb=$(( ((n / 40000) % 200) + 30 ))
rfb before | tee "$report/rfb-before.txt" || die "baseline RFB capture failed"
pass "baseline RFB framebuffer captured over guest loopback"
docker exec -d -e WAYLAND_DISPLAY=wayland-1 sv-main foot -e sh -c "printf '\\033[48;2;${mr};${mg};${mb}m%*s\\033[0m' 4000 ''; echo MARKER-${run_id}; sleep 600"
seen=0
for _ in $(seq 1 30); do
  if rfb after > "$report/rfb-after.txt" 2>&1; then seen=1; break; fi
  sleep 1
done
cat "$report/rfb-after.txt"
[ "$seen" = 1 ] || die "unique terminal marker never appeared in the RFB framebuffer"
pass "unique terminal marker (rgb $mr,$mg,$mb) absent before launch, rendered and read back through guest-loopback RFB"

# B. Steady-state SIGTERM.
start=$(date +%s)
docker kill -s TERM sv-main >/dev/null
rc="$(wait_exit sv-main 20)" || die "steady-state SIGTERM: container did not exit within 20s"
[ "$rc" = 0 ] || die "steady-state SIGTERM exit code $rc, want 0"
pass "steady-state SIGTERM exits 0 in $(( $(date +%s) - start ))s"
docker rm sv-main >/dev/null

# C. Persistent wayvnc failure: bounded, non-zero.
docker run -d --name sv-fail "${iso[@]}" -v "$shim:/shim:ro" \
  -e PATH=/shim:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  -e WAYVNC_MAX_CONSECUTIVE_FAILURES=3 -e WAYVNC_RETRY_DELAY=0.1 "$img" >/dev/null
rc="$(wait_exit sv-fail 60)" || die "wayvnc failure loop did not terminate within 60s" sv-fail
[ "$rc" != 0 ] || die "persistent wayvnc failure exited 0" sv-fail
docker logs sv-fail 2>&1 | grep -q "failing closed" || die "no fail-closed message" sv-fail
pass "persistent wayvnc failure exits non-zero ($rc) after bounded retries"
docker rm sv-fail >/dev/null

# D. SIGTERM during startup (Wayland socket never appears).
cp "$shim/sway-nosocket" "$shim/sway"
docker run -d --name sv-start "${iso[@]}" -v "$shim:/shim:ro" \
  -e PATH=/shim:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  -e SWAY_STARTUP_TICKS=600 "$img" >/dev/null
sleep 2
[ "$(docker inspect -f '{{.State.Running}}' sv-start)" = true ] || die "startup container exited early" sv-start
start=$(date +%s)
docker kill -s TERM sv-start >/dev/null
rc="$(wait_exit sv-start 20)" || die "startup SIGTERM: container did not exit within 20s" sv-start
[ "$rc" = 0 ] || die "startup SIGTERM exit code $rc, want 0" sv-start
pass "SIGTERM during startup exits 0 in $(( $(date +%s) - start ))s"
docker rm sv-start >/dev/null

# E. No leaked resources.
left="$(docker ps -aq --filter "label=$label")"
[ -z "$left" ] || die "leaked containers: $left"
pass "no leaked containers from this run"
