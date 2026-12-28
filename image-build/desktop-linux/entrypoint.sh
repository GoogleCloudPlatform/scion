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

# Session entrypoint for the minimal desktop guest: headless sway plus wayvnc.
#
# wayvnc listens only on the guest loopback (127.0.0.1); the image EXPOSEs
# nothing and no port is ever published to the host. The broker reaches the
# listener from inside the guest. If wayvnc exits (for example when the broker
# replaces its consumer) it is restarted without touching the compositor, but
# only a bounded number of consecutive quick failures is tolerated: after
# WAYVNC_MAX_CONSECUTIVE_FAILURES runs that each lasted less than
# WAYVNC_HEALTHY_SECONDS the entrypoint stops sway and exits non-zero. A run of
# at least WAYVNC_HEALTHY_SECONDS resets the count. SIGTERM/SIGINT, during
# startup or steady state, stop wayvnc then sway and exit 0.

set -euo pipefail

: "${XDG_RUNTIME_DIR:=/run/user/$(id -u)}"
export XDG_RUNTIME_DIR
mkdir -p "$XDG_RUNTIME_DIR"
chmod 700 "$XDG_RUNTIME_DIR"

export WLR_BACKENDS=headless
export WLR_LIBINPUT_NO_DEVICES=1
export WLR_RENDERER=pixman
export WLR_HEADLESS_OUTPUTS=1

VNC_PORT="${SCION_DESKTOP_VNC_PORT:-5900}"
WAYLAND_DISPLAY_NAME="${WAYLAND_DISPLAY:-wayland-1}"
export WAYLAND_DISPLAY="$WAYLAND_DISPLAY_NAME"

WAYVNC_MAX_CONSECUTIVE_FAILURES="${WAYVNC_MAX_CONSECUTIVE_FAILURES:-5}"
WAYVNC_RETRY_DELAY="${WAYVNC_RETRY_DELAY:-0.5}"
WAYVNC_HEALTHY_SECONDS="${WAYVNC_HEALTHY_SECONDS:-10}"
# Number of 0.1s polls to wait for the Wayland socket (default 10s).
SWAY_STARTUP_TICKS="${SWAY_STARTUP_TICKS:-100}"

sway_pid=""
vnc_pid=""
stopping=0

# shellcheck disable=SC2317  # invoked via trap
stop() {
	stopping=1
	if [ -n "$vnc_pid" ]; then kill -TERM "$vnc_pid" 2>/dev/null || true; fi
	if [ -n "$sway_pid" ]; then kill -TERM "$sway_pid" 2>/dev/null || true; fi
}
trap stop TERM INT

sway --config /etc/scion-desktop/sway.conf &
sway_pid=$!

ready=0
for _ in $(seq 1 "$SWAY_STARTUP_TICKS"); do
	if [ "$stopping" -ne 0 ]; then break; fi
	if [ -S "$XDG_RUNTIME_DIR/$WAYLAND_DISPLAY" ]; then ready=1; break; fi
	kill -0 "$sway_pid" 2>/dev/null || { echo "sway exited during startup" >&2; exit 1; }
	sleep 0.1
done
if [ "$stopping" -ne 0 ]; then
	stop
	wait "$sway_pid" || true
	exit 0
fi
if [ "$ready" -ne 1 ]; then
	echo "sway Wayland socket $XDG_RUNTIME_DIR/$WAYLAND_DISPLAY did not appear" >&2
	stop
	wait "$sway_pid" || true
	exit 1
fi

failures=0
while [ "$stopping" -eq 0 ]; do
	started=$SECONDS
	wayvnc 127.0.0.1 "$VNC_PORT" &
	vnc_pid=$!
	# A signal between the fork and the assignment above missed vnc_pid.
	if [ "$stopping" -ne 0 ]; then kill -TERM "$vnc_pid" 2>/dev/null || true; fi
	wait "$vnc_pid" || true
	if [ "$stopping" -ne 0 ]; then
		# Signalled: stop() already sent TERM; reap wayvnc before sway.
		wait "$vnc_pid" || true
		vnc_pid=""
		break
	fi
	vnc_pid=""
	if ! kill -0 "$sway_pid" 2>/dev/null; then
		echo "sway exited" >&2
		exit 1
	fi
	if [ $((SECONDS - started)) -ge "$WAYVNC_HEALTHY_SECONDS" ]; then
		failures=0
	else
		failures=$((failures + 1))
	fi
	if [ "$failures" -ge "$WAYVNC_MAX_CONSECUTIVE_FAILURES" ]; then
		echo "wayvnc failed $failures consecutive times (each run < ${WAYVNC_HEALTHY_SECONDS}s); failing closed" >&2
		stop
		wait "$sway_pid" || true
		exit 1
	fi
	sleep "$WAYVNC_RETRY_DELAY"
done

stop
wait "$sway_pid" || true
exit 0
