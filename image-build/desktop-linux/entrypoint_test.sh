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

# Docker-free, deterministic test of entrypoint.sh using fake sway/wayvnc
# shims on PATH. Run: image-build/desktop-linux/entrypoint_test.sh

set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
entry="$here/entrypoint.sh"
root="$(mktemp -d)"
trap 'rm -rf "$root"' EXIT
fail=0

mkdir -p "$root/bin"
# Fake sway: records pid/termination; optionally creates the Wayland socket.
cat >"$root/bin/sway" <<'SHIM'
#!/usr/bin/env bash
echo $$ >"$T_DIR/sway.pid"
if [ -n "${FAKE_SWAY_SOCKET:-}" ]; then
	exec python3 -c '
import os, signal, socket, sys
d = os.environ["T_DIR"]
def term(*_):
    open(d + "/sway.term", "w").close()
    sys.exit(0)
signal.signal(signal.SIGTERM, term)
s = socket.socket(socket.AF_UNIX)
s.bind(os.environ["XDG_RUNTIME_DIR"] + "/" + os.environ["WAYLAND_DISPLAY"])
signal.pause()
'
fi
trap 'touch "$T_DIR/sway.term"; exit 0' TERM
while :; do sleep 0.05; done
SHIM
# Fake wayvnc: fail exits 1 at once; flaky fails fast except every 3rd start,
# which stays up 1.5s; run stays up until TERM (after FAKE_WAYVNC_TERM_DELAY).
cat >"$root/bin/wayvnc" <<'SHIM'
#!/usr/bin/env bash
echo $$ >>"$T_DIR/wayvnc.pids"
echo start >>"$T_DIR/wayvnc.starts"
if [ "${FAKE_WAYVNC:-run}" = fail ]; then exit 1; fi
if [ "${FAKE_WAYVNC:-run}" = flaky ]; then
	n="$(wc -l <"$T_DIR/wayvnc.starts")"
	if [ $((n % 3)) -ne 0 ]; then exit 1; fi
	sleep 1.5
	exit 1
fi
trap 'sleep "${FAKE_WAYVNC_TERM_DELAY:-0}"; touch "$T_DIR/wayvnc.term"; exit 0' TERM
while :; do sleep 0.05; done
SHIM
chmod +x "$root/bin/sway" "$root/bin/wayvnc"

ok() { echo "PASS: $1"; }
bad() { echo "FAIL: $1"; fail=1; }

alive() { [ -s "$1" ] && while read -r p; do kill -0 "$p" 2>/dev/null && return 0; done <"$1"; return 1; }

# run_case NAME -> sets T_DIR, starts entrypoint in background with shims.
start_case() {
	T_DIR="$root/$1"
	mkdir -p "$T_DIR/run"
	chmod 700 "$T_DIR/run"
	export T_DIR
	# Job control gives the child default signal dispositions; non-interactive
	# shells start background jobs with SIGINT ignored, which cannot be trapped.
	set -m
	PATH="$root/bin:$PATH" XDG_RUNTIME_DIR="$T_DIR/run" WAYLAND_DISPLAY=wayland-test \
		"$entry" >"$T_DIR/out" 2>&1 &
	ep=$!
	set +m
}

nstarts() { if [ -f "$T_DIR/wayvnc.starts" ]; then wc -l <"$T_DIR/wayvnc.starts"; else echo 0; fi; }

# wait_for FILE: poll up to 5s.
wait_for() {
	for _ in $(seq 1 100); do [ -e "$1" ] && return 0; sleep 0.05; done
	return 1
}

# wait_exit PID TIMEOUT_TICKS: sets rc; returns 1 on timeout.
wait_exit() {
	for _ in $(seq 1 "$2"); do
		if ! kill -0 "$1" 2>/dev/null; then wait "$1"; rc=$?; return 0; fi
		sleep 0.05
	done
	kill -KILL "$1" 2>/dev/null
	wait "$1" 2>/dev/null
	return 1
}

no_leaks() {
	! alive "$T_DIR/wayvnc.pids" && { [ ! -s "$T_DIR/sway.pid" ] || ! kill -0 "$(cat "$T_DIR/sway.pid")" 2>/dev/null; }
}

# (a) Missing Wayland socket fails closed.
export SWAY_STARTUP_TICKS=5 WAYVNC_RETRY_DELAY=0.05
start_case a
if wait_exit "$ep" 100 && [ "$rc" -ne 0 ] && [ -e "$T_DIR/sway.term" ] && no_leaks \
	&& grep -q "did not appear" "$T_DIR/out"; then
	ok "missing wayland socket fails closed and stops sway (rc=$rc)"
else bad "missing wayland socket (rc=${rc:-timeout})"; fi

# (b) Persistent wayvnc failure is bounded and stops sway.
export FAKE_SWAY_SOCKET=1 FAKE_WAYVNC=fail WAYVNC_MAX_CONSECUTIVE_FAILURES=3 WAYVNC_HEALTHY_SECONDS=30 SWAY_STARTUP_TICKS=100
start_case b
if wait_exit "$ep" 200 && [ "$rc" -ne 0 ] && [ -e "$T_DIR/sway.term" ] && no_leaks \
	&& [ "$(wc -l <"$T_DIR/wayvnc.starts")" -eq 3 ] && grep -q "failing closed" "$T_DIR/out"; then
	ok "persistent wayvnc failure stops after 3 attempts, terminates sway (rc=$rc)"
else bad "bounded wayvnc failure (rc=${rc:-timeout}, starts=$(wc -l <"$T_DIR/wayvnc.starts" 2>/dev/null))"; fi

# (b2) With HEALTHY_SECONDS=0 every run counts as healthy, so it never gives up.
export WAYVNC_HEALTHY_SECONDS=0
start_case b2
sleep 1
if kill -0 "$ep" 2>/dev/null && [ "$(wc -l <"$T_DIR/wayvnc.starts")" -gt 3 ]; then
	ok "HEALTHY_SECONDS=0 never trips the failure limit"
else bad "healthy reset"; fi
kill -TERM "$ep" 2>/dev/null; wait_exit "$ep" 100 || true
export WAYVNC_HEALTHY_SECONDS=30

# (b3) Flaky wayvnc: two quick failures then a healthy-length run, repeatedly.
# The healthy run must reset the count (max 3), so it survives many starts.
export FAKE_WAYVNC=flaky WAYVNC_MAX_CONSECUTIVE_FAILURES=3 WAYVNC_HEALTHY_SECONDS=1
start_case b3
for _ in $(seq 1 300); do
	[ "$(nstarts)" -ge 8 ] && break
	kill -0 "$ep" 2>/dev/null || break
	sleep 0.05
done
if kill -0 "$ep" 2>/dev/null && [ "$(nstarts)" -ge 8 ]; then
	ok "a healthy-length run resets the consecutive failure count (>6 starts, still alive)"
else bad "healthy reset with flaky wayvnc (starts=$(wc -l <"$T_DIR/wayvnc.starts" 2>/dev/null))"; fi
kill -TERM "$ep" 2>/dev/null; wait_exit "$ep" 200 || true
export WAYVNC_HEALTHY_SECONDS=30

# (c) SIGTERM during startup (socket never appears) exits 0 promptly.
unset FAKE_SWAY_SOCKET
export FAKE_WAYVNC=run SWAY_STARTUP_TICKS=600
start_case c
wait_for "$T_DIR/sway.pid"
sleep 0.3
kill -TERM "$ep"
if wait_exit "$ep" 60 && [ "$rc" -eq 0 ] && [ -e "$T_DIR/sway.term" ] && no_leaks; then
	ok "SIGTERM during startup exits 0 and terminates sway"
else bad "startup SIGTERM (rc=${rc:-timeout})"; fi

# (c2) SIGINT during startup likewise.
start_case c2
wait_for "$T_DIR/sway.pid"
sleep 0.3
kill -INT "$ep"
if wait_exit "$ep" 60 && [ "$rc" -eq 0 ] && [ -e "$T_DIR/sway.term" ] && no_leaks; then
	ok "SIGINT during startup exits 0 and terminates sway"
else bad "startup SIGINT (rc=${rc:-timeout})"; fi

# (d) SIGTERM / SIGINT in steady state terminates wayvnc and sway, exits 0.
# wayvnc takes 0.5s to exit on TERM, so sway is already gone when it is
# reaped: only the post-wait stopping check avoids a bogus "sway exited".
export FAKE_SWAY_SOCKET=1 FAKE_WAYVNC=run SWAY_STARTUP_TICKS=100 FAKE_WAYVNC_TERM_DELAY=0.5
for sig in TERM INT; do
	start_case "d$sig"
	wait_for "$T_DIR/wayvnc.pids"
	sleep 0.3
	kill -"$sig" "$ep"
	if wait_exit "$ep" 60 && [ "$rc" -eq 0 ] && [ -e "$T_DIR/wayvnc.term" ] \
		&& [ -e "$T_DIR/sway.term" ] && no_leaks && ! grep -q "sway exited" "$T_DIR/out"; then
		ok "SIG$sig in steady state exits 0 and terminates wayvnc and sway"
	else bad "steady-state SIG$sig (rc=${rc:-timeout})"; fi
done

exit "$fail"
