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

# hangwatch.sh runs a command under a diagnostic hang watchdog (ptone/scion#3183).
# It is diagnostic only: no retries, and on a normal pass or fail the script
# exits with the command's own exit code. If the command is still running at
# the deadline, it logs the test process tree, the full process tree and every
# pipe fd with its owning PID, sends SIGQUIT to Go test binaries (goroutine
# dumps), then to the whole tree, SIGKILLs what is left, and fails with exit 124.
#
# Usage:
#   hack/ci/hangwatch.sh [--deadline SECS] [--grace SECS] [--label LABEL] -- CMD [ARGS...]
#   hack/ci/hangwatch.sh --selftest
#
# Options:
#   --deadline SECS   Seconds before the watchdog triggers (default: 900)
#   --grace SECS      Seconds per escalation stage (QUIT binaries, QUIT tree) (default: 30)
#   --label LABEL     Label for GitHub Actions annotation titles (default: "Run Tests")
#   --selftest        Run self-tests exercising pass, fail, timeout, orphan-kill, and finished_late

set -euo pipefail

usage() {
	sed -n 's/^# \{0,1\}//; /^Usage:/,$p' "${BASH_SOURCE[0]}" | sed '/^set -euo/,$d' >&2
	exit 2
}

is_pos_int() {
	case "$1" in
	'' | *[!0-9]* | 0*) return 1 ;;
	esac
}

run_selftest() {
	local self="${BASH_SOURCE[0]}"
	local tmp fails=0 out rc
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' RETURN

	fail() {
		echo "FAIL: $*" >&2
		fails=$((fails + 1))
	}

	# 1. Normal pass preserves exit 0.
	if ! out=$("$self" --deadline 5 --grace 1 --label "Selftest" -- bash -c 'echo hello-ok' 2>&1); then
		fail "normal pass exited nonzero: $out"
	elif ! grep -q "hello-ok" <<<"$out"; then
		fail "normal pass missing stdout: $out"
	fi

	# 2. Normal failure preserves exact exit code.
	rc=0
	out=$("$self" --deadline 5 --grace 1 --label "Selftest" -- bash -c 'echo boom; exit 7' 2>&1) || rc=$?
	if [ "$rc" -ne 7 ]; then
		fail "normal fail: want exit 7, got $rc"
	fi

	# 3. Timeout kills hanging command, prints diagnostics banner + SIGQUIT/SIGKILL + exit 124.
	rc=0
	out=$("$self" --deadline 1 --grace 1 --label "Selftest Hang" -- bash -c 'trap "" QUIT; sleep 30' 2>&1) || rc=$?
	if [ "$rc" -ne 124 ]; then
		fail "timeout: want exit 124, got $rc (out: $out)"
	fi
	for needle in \
		"===== hangwatch:" \
		"----- hangwatch: test process tree" \
		"----- hangwatch: full process tree" \
		"----- hangwatch: pipe fds," \
		"----- hangwatch: SIGQUIT to Go test binaries" \
		"----- hangwatch: SIGQUIT to the whole test process tree" \
		"----- hangwatch: SIGKILL to what is left" \
		"::error title=Selftest Hang timed out::"; do
		if ! grep -qF -- "$needle" <<<"$out"; then
			fail "timeout output missing '$needle'"
		fi
	done

	# 4. finished_late: command (non-.test) exits on its own during the first grace window before being signalled.
	rc=0
	out=$("$self" --deadline 1 --grace 3 --label "Selftest Late" -- bash -c 'sleep 1.3; exit 3' 2>&1) || rc=$?
	if [ "$rc" -ne 3 ]; then
		fail "finished_late: want exit 3, got $rc (out: $out)"
	fi
	if ! grep -qF "::warning title=Selftest Late finished after the deadline::" <<<"$out"; then
		fail "finished_late missing warning: $out"
	fi

	# 5. Orphan left in test session is reported and killed without changing exit code.
	rc=0
	out=$("$self" --deadline 5 --grace 1 --label "Selftest Orphan" -- bash -c 'sleep 30 >/dev/null 2>&1 & exit 0' 2>&1) || rc=$?
	if [ "$rc" -ne 0 ]; then
		fail "orphan-in-session: want exit 0, got $rc"
	fi
	if ! grep -qF "::warning title=Selftest Orphan left orphans::" <<<"$out"; then
		fail "orphan-in-session missing orphan warning: $out"
	fi

	# 6. Escaped orphan (setsid child holding stdout pipe) is reported and killed without hanging.
	rc=0
	out=$("$self" --deadline 5 --grace 1 --label "Selftest Escaped" -- bash -c 'setsid sleep 30 </dev/null & exit 0' 2>&1) || rc=$?
	if [ "$rc" -ne 0 ]; then
		fail "escaped-orphan: want exit 0, got $rc (out: $out)"
	fi
	if ! grep -qF "::warning title=Selftest Escaped left orphans holding the step output::" <<<"$out"; then
		fail "escaped-orphan missing escaped-orphan warning: $out"
	fi

	# 7. Pipeline with 2>&1 | tee works without falsely killing tee.
	rc=0
	out=$(bash -o pipefail -c '"$1" --deadline 5 --grace 1 --label "Selftest Tee" -- bash -c "echo tee-ok" 2>&1 | tee "$2"' _ "$self" "$tmp/tee.log" 2>&1) || rc=$?
	if [ "$rc" -ne 0 ]; then
		fail "2>&1 | tee: want exit 0, got $rc (out: $out)"
	fi
	if grep -qF "left orphans" <<<"$out"; then
		fail "2>&1 | tee falsely reported orphans: $out"
	fi
	if ! grep -qF "tee-ok" "$tmp/tee.log"; then
		fail "2>&1 | tee missing log content"
	fi

	if [ "$fails" -ne 0 ]; then
		echo "hangwatch selftest: $fails failure(s)" >&2
		return 1
	fi
	echo "hangwatch selftest: ok"
}

deadline_secs=900
grace_secs=30
label="Run Tests"

while [ $# -gt 0 ]; do
	case "$1" in
	--selftest)
		run_selftest
		exit $?
		;;
	--deadline)
		[ $# -ge 2 ] || usage
		deadline_secs=$2
		shift 2
		;;
	--grace)
		[ $# -ge 2 ] || usage
		grace_secs=$2
		shift 2
		;;
	--label)
		[ $# -ge 2 ] || usage
		label=$2
		shift 2
		;;
	--)
		shift
		break
		;;
	-h | --help)
		usage
		;;
	*)
		usage
		;;
	esac
done

[ $# -gt 0 ] || usage
is_pos_int "$deadline_secs" || { echo "ERROR: --deadline must be a positive integer: $deadline_secs" >&2; exit 2; }
is_pos_int "$grace_secs" || { echo "ERROR: --grace must be a positive integer: $grace_secs" >&2; exit 2; }

test_cmd=("$@")
cmd_desc="${test_cmd[*]}"

# bash starts background jobs with SIGINT/SIGQUIT ignored, and that
# survives exec. Go test binaries get goroutine dumps on SIGQUIT
# regardless (the Go runtime reinstalls its SIGQUIT handler), but
# make/go keep an ignored SIGINT, so cancellation (INT) would not
# reach them, and non-Go children would ignore the stage-2 QUIT.
# env --default-signal (GNU coreutils >= 8.31) restores the defaults
# a foreground make had. Probe for it so that a coreutils without
# the flag (e.g. an older uutils) degrades instead of failing.
sigreset=(env "--default-signal=INT,QUIT")
if ! "${sigreset[@]}" true >/dev/null 2>&1; then
	echo "hangwatch: note: env --default-signal is unavailable; running ${cmd_desc} without it (cancel will forward TERM as well as INT)"
	sigreset=()
fi

# PIDs (other than this shell) that hold the write end of this
# step's output pipe on their stdout or stderr. This catches
# orphans that left the test session (setsid, daemonised) and would
# keep the step's output open after make exits. Only write ends
# count (fdinfo access mode O_WRONLY or O_RDWR), so a process that
# reads the pipe on fd 1 or 2 is never matched.
step_out=$(readlink "/proc/$$/fd/1" 2>/dev/null || true)
step_err=$(readlink "/proc/$$/fd/2" 2>/dev/null || true)
# No pipeline inside: its own subshells would hold stderr too.
pipe_holders() {
	local fd pid target key val flags self=$BASHPID
	for fd in /proc/[0-9]*/fd/1 /proc/[0-9]*/fd/2; do
		pid=${fd#/proc/}
		pid=${pid%%/*}
		if [ "$pid" = "$$" ] || [ "$pid" = "$self" ]; then continue; fi
		target=$(readlink "$fd" 2>/dev/null) || continue
		case "$target" in pipe:*) ;; *) continue ;; esac
		if [ "$target" != "$step_out" ] && [ "$target" != "$step_err" ]; then continue; fi
		flags=
		while read -r key val; do
			if [ "$key" = "flags:" ]; then
				flags=$val
				break
			fi
		done 2>/dev/null <"/proc/$pid/fdinfo/${fd##*/}" || true
		case "$flags" in '' | *[!0-7]*) continue ;; esac
		if [ $((8#$flags & 3)) -ne 0 ]; then echo "$pid"; fi
	done
}

# Snapshot processes that already hold our stdout/stderr pipes before the
# command starts (for example, the caller shell or a pipeline sibling). They
# pre-date the test run and must never be treated as escaped orphans.
initial_holders=" $(pipe_holders | tr '\n' ' ') "

# Kill processes outside the test session that still hold this
# step's output pipe; they would keep the step open after it exits.
# $1 completes the warning. Run on every exit path.
kill_escaped() {
	local leftovers holders escaped="" p
	leftovers=$(pgrep -s "$test_pid" 2>/dev/null || true)
	holders=$(pipe_holders || true)
	for p in $holders; do
		case " $escaped " in *" $p "*) continue ;; esac
		case "$initial_holders" in *" $p "*) continue ;; esac
		grep -qx "$p" <<<"$leftovers" || escaped+="$p "
	done
	if [ -n "$escaped" ]; then
		echo "::warning title=${label} left orphans holding the step output::Processes outside the test session still held this step's stdout/stderr $1: $escaped"
		# shellcheck disable=SC2086 # word-splitting the PID list is intended
		ps -o pid,ppid,pgid,sid,etime,args -p "$(echo $escaped | tr ' ' ',')" || true
		# shellcheck disable=SC2086
		kill -KILL $escaped 2>/dev/null || true
	fi
}

# Own session, so the whole test tree can be signalled as one unit.
# A background child of a non-interactive shell is not a process-
# group leader, so setsid execs in place: the PID is also the SID.
# As a background job its stdin is /dev/null (bash does this without
# job control); before the watchdog make inherited the runner's
# stdin. No test reads stdin, so this is deliberate and harmless.
setsid "${sigreset[@]}" "${test_cmd[@]}" &
test_pid=$!
# The deadline timer must never hold the step's output pipe open,
# which is the very failure it exists to diagnose, so it gets no
# stdout/stderr. It is killed as soon as the tests exit.
sleep "$deadline_secs" >/dev/null 2>&1 &
timer_pid=$!

# Signal everything in the test session (pgrep/pkill -s), matching
# how leftovers are found below.
forward() { pkill -"$1" -s "$test_pid" 2>/dev/null || true; }
trap 'forward TERM; kill "$timer_pid" 2>/dev/null || true; kill_escaped "when the step was cancelled (SIGTERM), and were killed"; exit 143' TERM
# Without env --default-signal, make and go ignore INT: send TERM too.
trap 'forward INT; [ "${#sigreset[@]}" -gt 0 ] || forward TERM; kill "$timer_pid" 2>/dev/null || true; kill_escaped "when the step was cancelled (SIGINT), and were killed"; exit 130' INT
trap 'kill "$timer_pid" 2>/dev/null || true' EXIT

# The tests have exited with rc. Anything still in their session, or
# anything still holding this step's output pipe, is an orphan;
# report it, kill it, and exit with rc unchanged.
finish() {
	local rc=$1 leftovers
	kill "$timer_pid" 2>/dev/null || true
	wait "$timer_pid" 2>/dev/null || true
	leftovers=$(pgrep -s "$test_pid" || true)
	if [ -n "$leftovers" ]; then
		echo "::warning title=${label} left orphans::Processes left behind by ${cmd_desc} were killed after it exited (exit code $rc is unchanged): $(echo "$leftovers" | tr '\n' ' ')"
		# shellcheck disable=SC2086 # word-splitting the PID list is intended
		ps -o pid,ppid,pgid,sid,etime,args -p "$(echo $leftovers | tr ' ' ',')" || true
		forward KILL
	fi
	kill_escaped "after ${cmd_desc} exited, and were killed (exit code $rc is unchanged)"
	exit "$rc"
}

# make exited on its own after the deadline, before the watchdog
# signalled it: not a hang, so its exit code stands.
finished_late() {
	local trc
	set +e
	wait "$test_pid" 2>/dev/null
	trc=$?
	set -e
	echo "::warning title=${label} finished after the deadline::${cmd_desc} ran past ${deadline_secs}s but exited on its own (exit $trc) before the watchdog signalled it; diagnostics are in the step log above (ptone/scion#3183)."
	finish "$trc"
}

# Send signal $1 to the test session (extra pkill args follow). A
# timeout is only recorded if make itself was still alive, so
# signalling orphans after make exited never turns its exit code
# into 124.
signalled=0
signal_tree() {
	local sig=$1 alive=0
	shift
	if kill -0 "$test_pid" 2>/dev/null; then alive=1; fi
	if pkill -"$sig" -s "$test_pid" "$@" && [ "$alive" -eq 1 ]; then signalled=1; fi
}

set +e
wait -n -p done_pid "$test_pid" "$timer_pid"
rc=$?
set -e

if [ "$done_pid" = "$test_pid" ]; then
	finish "$rc"
fi
# The timer fired. If make exited at the same instant, it was not
# a hang: report its own exit code.
if ! kill -0 "$test_pid" 2>/dev/null; then
	set +e
	wait "$test_pid"
	rc=$?
	set -e
	echo "hangwatch: ${cmd_desc} exited at the deadline on its own (exit $rc); not treated as a timeout"
	finish "$rc"
fi

echo "===== hangwatch: ${cmd_desc} still running after ${deadline_secs}s; collecting diagnostics ====="
echo "----- hangwatch: test process tree (session $test_pid) -----"
ps -s "$test_pid" --forest -o pid,ppid,pgid,sid,etime,stat,args || true
echo "----- hangwatch: full process tree (ps -ef --forest) -----"
ps -ef --forest || true
echo "----- hangwatch: pipe fds, grouped by pipe (pipe pid fd comm); this step's stdout is $step_out, stderr is $step_err -----"
pipes=$(
	self=$BASHPID
	for fd in /proc/[0-9]*/fd/*; do
		pid=${fd#/proc/}
		pid=${pid%%/*}
		[ "$pid" = "$self" ] && continue
		target=$(readlink "$fd" 2>/dev/null) || continue
		case "$target" in pipe:*) ;; *) continue ;; esac
		printf '%s pid=%s fd=%s %s\n' "$target" "$pid" "${fd##*/}" "$(cat "/proc/$pid/comm" 2>/dev/null)"
	done
) || true
printf '%s\n' "$pipes" | sort -V || true
echo "----- hangwatch: SIGQUIT to Go test binaries (goroutine dumps follow) -----"
pgrep -a -s "$test_pid" -f '\.test( |$)' || echo "(no Go test binaries running)"
signal_tree QUIT -f '\.test( |$)'
for _ in $(seq "$grace_secs"); do
	kill -0 "$test_pid" 2>/dev/null || break
	sleep 1
done
if kill -0 "$test_pid" 2>/dev/null; then
	echo "----- hangwatch: SIGQUIT to the whole test process tree -----"
	signal_tree QUIT
	for _ in $(seq "$grace_secs"); do
		pgrep -s "$test_pid" >/dev/null || break
		sleep 1
	done
fi
# make exited on its own during the grace period without being
# signalled: report its code, and finish() kills any orphans.
if [ "$signalled" -eq 0 ] && ! kill -0 "$test_pid" 2>/dev/null; then
	finished_late
fi
if pgrep -s "$test_pid" >/dev/null; then
	echo "----- hangwatch: SIGKILL to what is left -----"
	pgrep -a -s "$test_pid" || true
	signal_tree KILL
fi
if [ "$signalled" -eq 0 ]; then
	finished_late
fi
set +e
wait "$test_pid" 2>/dev/null
set -e
kill_escaped "after the watchdog killed ${cmd_desc}, and were killed"
echo "::error title=${label} timed out::${cmd_desc} was still running after ${deadline_secs}s (the deadline is ~3x the slowest successful Run Tests when it was sized) and was killed by the hang watchdog. Process tree, pipe holders and goroutine dumps are in the step log above. Not retried (ptone/scion#3183)."
exit 124
