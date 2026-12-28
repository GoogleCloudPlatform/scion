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
# listener from inside the guest. If wayvnc exits (for example when the broker replaces its
# consumer) it is restarted without touching the compositor. SIGTERM/SIGINT
# stop wayvnc then sway and exit 0.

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
for _ in $(seq 1 100); do
	if [ -S "$XDG_RUNTIME_DIR/$WAYLAND_DISPLAY" ]; then ready=1; break; fi
	kill -0 "$sway_pid" 2>/dev/null || { echo "sway exited during startup" >&2; exit 1; }
	sleep 0.1
done
if [ "$ready" -ne 1 ]; then
	echo "sway Wayland socket $XDG_RUNTIME_DIR/$WAYLAND_DISPLAY did not appear" >&2
	stop
	wait "$sway_pid" || true
	exit 1
fi

while [ "$stopping" -eq 0 ]; do
	wayvnc 127.0.0.1 "$VNC_PORT" &
	vnc_pid=$!
	wait "$vnc_pid" || true
	vnc_pid=""
	if ! kill -0 "$sway_pid" 2>/dev/null; then
		echo "sway exited" >&2
		exit 1
	fi
	[ "$stopping" -eq 0 ] && sleep 0.5
done

wait "$sway_pid" || true
exit 0
