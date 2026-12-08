// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// Default harness-readiness wait timings. See waitHarnessReady. They apply
// when the init-run file has no line 2 (an image older than the ready
// spec); otherwise line 2's settle and deadline are used.
const (
	defaultReadyPollInterval  = 500 * time.Millisecond
	defaultReadyDeadline      = state.ReadyDeadline
	defaultReadySettle        = state.ReadySettleHook
	defaultReadySettleSession = state.ReadySettleSession
	readyProbeExecTimeout     = 5 * time.Second
)

// harnessReadyTimings holds the readiness wait timings. A zero field uses
// its default.
type harnessReadyTimings struct {
	// PollInterval is the delay between probes.
	PollInterval time.Duration
	// Deadline bounds the whole wait, measured from the start of the flush.
	Deadline time.Duration
	// Settle is slept once readiness first appears during the wait, giving
	// the harness's input a moment to mount after its hook fired.
	Settle time.Duration
	// SettleFallback is the minimum tmux session age that counts as ready
	// in settle mode, or when the image writes no init-run file.
	SettleFallback time.Duration
	// now returns the current time; nil uses time.Now. Tests set it.
	now func() time.Time
	// sleep waits for d or until ctx is cancelled; nil uses sleepCtx. Tests set it.
	sleep func(ctx context.Context, d time.Duration) bool
	// probeTimeoutCtx derives a per-probe context bounded by d; nil uses
	// context.WithTimeout. Tests set it so fake-clock tests create no real timers.
	probeTimeoutCtx func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
}

func (t harnessReadyTimings) withDefaults() harnessReadyTimings {
	if t.PollInterval <= 0 {
		t.PollInterval = defaultReadyPollInterval
	}
	if t.Deadline <= 0 {
		t.Deadline = defaultReadyDeadline
	}
	if t.Settle <= 0 {
		t.Settle = defaultReadySettle
	}
	if t.SettleFallback <= 0 {
		t.SettleFallback = defaultReadySettleSession
	}
	if t.now == nil {
		t.now = time.Now
	}
	if t.sleep == nil {
		t.sleep = sleepCtx
	}
	if t.probeTimeoutCtx == nil {
		t.probeTimeoutCtx = context.WithTimeout
	}
	return t
}

// readyModeNoInitRun labels a probe of an image that writes no init-run file
// (an older sciontool). It is handled like settle mode.
const readyModeNoInitRun = "no-init-run"

// readinessProbeArgv is the single command run per probe. It reports whether
// tmux session "scion" exists and when it was created, the container's
// current time (so every age uses one clock), the first line of each
// readiness file and the second line of the init-run file (the ready spec),
// size-capped, and the ready marker's mtime (stat -c %Y, which busybox and
// coreutils both support). The initrun line is unchanged from hosts that
// predate the ready spec, which read only it. Either file is read only when
// it is a regular file and not a symlink; see regularFileGuard. It always exits 0; missing
// pieces show up as empty values.
func readinessProbeArgv() []string {
	script := `if tmux has-session -t ` + tmuxdeliver.Session + ` 2>/dev/null; then ` +
		`echo "session=$(tmux display-message -p -t ` + tmuxdeliver.Session + `: '#{session_created}' 2>/dev/null)"; ` +
		`else echo "session="; fi; ` +
		`echo "now=$(date +%s)"; ` +
		`echo "initrun=$(` + regularFileGuard(state.HarnessInitRunFile) + ` && head -c 256 ` + state.HarnessInitRunFile + ` 2>/dev/null | head -n 1)"; ` +
		`echo "initspec=$(` + regularFileGuard(state.HarnessInitRunFile) + ` && head -c 256 ` + state.HarnessInitRunFile + ` 2>/dev/null | sed -n 2p)"; ` +
		`echo "ready=$(` + regularFileGuard(state.HarnessReadyFile) + ` && head -c 256 ` + state.HarnessReadyFile + ` 2>/dev/null | head -n 1)"; ` +
		`echo "readymtime=$(` + regularFileGuard(state.HarnessReadyFile) + ` && stat -c %Y ` + state.HarnessReadyFile + ` 2>/dev/null)"`
	return []string{"sh", "-c", script}
}

// regularFileGuard is a shell test that succeeds only when path is a regular
// file and not a symlink; anything else (missing, a symlink, a FIFO, a
// directory) is reported as an empty value, the same as a missing file.
func regularFileGuard(path string) string {
	return `[ -f ` + path + ` ] && [ ! -L ` + path + ` ]`
}

// readinessProbe is the parsed result of one probe.
type readinessProbe struct {
	// Ready reports whether the harness can take a pasted message.
	Ready bool
	// Mode is state.ReadyModeHook, state.ReadyModeSettle or
	// readyModeNoInitRun.
	Mode string
	// Nonce is the init-run nonce, empty without a valid init-run file.
	Nonce string
	// Reason says why the probe is not ready; empty when Ready.
	Reason string
	// MarkerFresh reports, in hook mode, that the ready marker was written
	// less than the settle period ago, so the harness may still be mounting
	// its input and delivery should settle first even on the first probe.
	MarkerFresh bool
	// Settle is the post-marker settle this probe used: line 2's for hook
	// mode when the init-run file has one, otherwise the caller's.
	Settle time.Duration
	// Deadline is line 2's hook-mode deadline; zero when the probe has no
	// line 2 or is not in hook mode, which keeps the caller's deadline.
	Deadline time.Duration
}

// parseReadinessProbe interprets readinessProbeArgv's output.
//
// Hook mode is ready when the tmux session exists and the ready marker holds
// the init-run nonce; a marker from an earlier run (another nonce) does not
// count, and there is no session-age fallback. Settle mode, or no valid
// init-run file (an older image), is ready when the session exists and is
// at least settleFallback old. In hook mode, MarkerFresh is set when the
// marker's mtime is less than settle before the container's current time.
//
// When the init-run file has a line 2 (the ready spec init wrote), its
// values replace the caller's: the settle is the session age in settle mode
// and the post-marker settle in hook mode, and the hook deadline is
// returned in Deadline. Without a line 2 (an older image) the caller's
// timings apply, as before.
func parseReadinessProbe(out string, settleFallback, settle time.Duration) readinessProbe {
	fields := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if key, val, ok := strings.Cut(strings.TrimRight(line, "\r"), "="); ok {
			if _, seen := fields[key]; !seen {
				fields[key] = val
			}
		}
	}

	res := readinessProbe{Mode: readyModeNoInitRun}
	if run, ok := state.ParseInitRunSpec(fields["initrun"] + "\n" + fields["initspec"]); ok {
		res.Mode, res.Nonce = run.Mode, run.Nonce
		if run.HasSpec {
			if run.Mode == state.ReadyModeHook {
				settle = run.Spec.Settle
				res.Deadline = run.Spec.Timeout
			} else {
				settleFallback = run.Spec.Settle
			}
		}
	}
	res.Settle = settle

	created, err := strconv.ParseInt(strings.TrimSpace(fields["session"]), 10, 64)
	if err != nil || created <= 0 {
		res.Reason = "tmux session not found"
		return res
	}

	if res.Mode == state.ReadyModeHook {
		marker, ok := state.ParseReadyMarker(fields["ready"])
		switch {
		case !ok:
			res.Reason = "ready marker missing"
		case marker != res.Nonce:
			res.Reason = "ready marker from another run"
		default:
			res.Ready = true
			now, nerr := strconv.ParseInt(strings.TrimSpace(fields["now"]), 10, 64)
			mtime, merr := strconv.ParseInt(strings.TrimSpace(fields["readymtime"]), 10, 64)
			if nerr == nil && merr == nil && time.Duration(now-mtime)*time.Second < settle {
				res.MarkerFresh = true
			}
		}
		return res
	}

	now, err := strconv.ParseInt(strings.TrimSpace(fields["now"]), 10, 64)
	if err != nil {
		res.Reason = "container time unavailable"
		return res
	}
	if age := time.Duration(now-created) * time.Second; age < settleFallback {
		res.Reason = fmt.Sprintf("session younger than %s", settleFallback)
		return res
	}
	res.Ready = true
	return res
}

// waitHarnessReady waits until the agent's harness is ready to read a pasted
// message, polling with one exec per probe (see parseReadinessProbe for what
// "ready" means per mode). It is MessageBuffer.waitReady for buffered
// flushes.
//
//   - It runs in the asynchronous buffered flush, after the runtime has
//     already answered the hub, so senders never block on it.
//   - Interrupts are delivered synchronously by Message and never wait.
//   - A message can therefore sit in memory for up to the deadline (90s by
//     default) before it is pasted; that window is covered by the hub
//     re-send tracked in ptone/scion#4487.
//   - A blocking wait option for senders is out of scope (ptone/scion#4485).
//   - An interrupt sent after a buffered message can be pasted before it,
//     overtaking it by up to the wait deadline.
//
// It waits once per flush, never per retry, and does not hold the injection
// lock. If readiness first appears during the wait, or the ready marker was
// written less than the settle period ago (even on the first probe), it
// sleeps the settle period before returning. If a probe fails and the
// container is gone (the exec reports it missing, or the runtime lookup
// shows no running container), it returns at once so delivery fails as it
// does today, instead of probing until the deadline. At the deadline it logs a
// warning and returns, and the message is pasted as before; that is not a
// delivery failure.
//
// The settle and deadline come from the init-run file's line 2 when the
// image writes one (see parseReadinessProbe), checked on every probe; the
// deadline is still measured from the start of the flush. Otherwise the
// manager's timings apply.
//
// Outcomes are remembered per init-run nonce (see readyMemoStore): once a
// hook-mode wait for nonce N reaches the deadline, later flushes paste as
// soon as a probe shows the same nonce still not ready, and the warning is
// logged once per nonce. Once N has been seen ready, a later wait does not
// settle unless the marker is fresh.
//
// It returns at once when ctx is cancelled (MessageBuffer.Close), so shutdown
// never waits. Any error resolving the target returns at once too: delivery
// then reports it as before.
//
// A target that delivers over conduit is not probed here (gap G7 of the
// v2.22 freeze): sciontool waits for readiness itself, and an exec
// fallback waits then (waitHarnessReadyNow).
func (m *AgentManager) waitHarnessReady(ctx context.Context, agentID, projectID string) {
	m.waitHarnessReadyFor(ctx, agentID, projectID, true)
}

// waitHarnessReadyNow is waitHarnessReady for a target that delivers over
// conduit too: the exec fallback of a conduit delivery.
func (m *AgentManager) waitHarnessReadyNow(ctx context.Context, agentID, projectID string) {
	m.waitHarnessReadyFor(ctx, agentID, projectID, false)
}

func (m *AgentManager) waitHarnessReadyFor(ctx context.Context, agentID, projectID string, skipConduit bool) {
	timings := m.readyTimings.withDefaults()
	start := timings.now()
	deadline := start.Add(timings.Deadline)

	target, matches, err := m.findMessageTargetCounted(ctx, agentID, projectID)
	if err != nil {
		return
	}
	// An owned manager never probes among several same-named agents of
	// different projects: return before any probe, and delivery then
	// refuses the name (deliverImmediate).
	if err := m.refuseAmbiguousOwnedTarget(agentID, projectID, matches); err != nil {
		slog.Debug("harness readiness not waited for: ambiguous target", "agent", agentID, "error", err)
		return
	}
	if skipConduit && m.usesConduitTransport(target) {
		return
	}
	// Only skip the broker-side pre-flush readiness wait (which runs outside
	// injectionLock) when the container advertises `sciontool deliver` with
	// resolved verify=hook. For verify=none (and older images), keep the
	// broker-side wait outside injectionLock so interrupts and Close flushes
	// never block behind a readiness wait.
	if probe := m.probeDeliverSubcommand(ctx, target); probe.status == deliverProbeSupported && probe.isVerifyHook() {
		return
	}

	probe := func() (readinessProbe, bool, error) {
		remainingBefore := deadline.Sub(timings.now())
		clipped := remainingBefore < readyProbeExecTimeout
		probeTimeout := remainingBefore
		if probeTimeout > readyProbeExecTimeout {
			probeTimeout = readyProbeExecTimeout
		}
		if probeTimeout <= 0 {
			probeTimeout = time.Millisecond
		}
		pctx, cancel := timings.probeTimeoutCtx(ctx, probeTimeout)
		defer cancel()
		out, err := m.Runtime.Exec(runtime.WithResolvedContainerID(pctx), target.ContainerID, readinessProbeArgv())
		if err != nil {
			cutByDeadline := clipped && ctx.Err() == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(pctx.Err(), context.DeadlineExceeded))
			return readinessProbe{Mode: readyModeNoInitRun, Reason: "probe failed: " + logging.SanitizeText(err.Error())}, cutByDeadline, err
		}
		return parseReadinessProbe(out, timings.SettleFallback, timings.Settle), false, nil
	}

	lastNonce := ""
	var memo readyMemo
	var lastCompleted readinessProbe
	completedProbes := 0
	for first := true; ; first = false {
		res, cutByDeadline, perr := probe()
		if perr == nil {
			completedProbes++
			lastCompleted = res
		}
		if res.Deadline > 0 {
			deadline = start.Add(res.Deadline)
		}
		if res.Nonce != "" {
			if res.Nonce != lastNonce {
				memo = m.readyMemos.get(target.ContainerID, res.Nonce)
			}
			lastNonce = res.Nonce
		}
		if res.Ready {
			if res.Nonce != "" {
				m.readyMemos.markReady(target.ContainerID, res.Nonce)
			}
			if !res.MarkerFresh && (first || memo.ready) {
				return
			}
			if !timings.sleep(ctx, res.Settle) {
				return
			}
			slog.Info("message delivery waited for harness readiness",
				"agent", agentID,
				"mode", res.Mode,
				"waited_ms", timings.now().Sub(start).Milliseconds(),
			)
			return
		}
		if ctx.Err() != nil {
			return
		}
		// memo is loaded when this wait first sees the nonce and is never
		// updated by this wait, so timedOut means an earlier flush for this
		// run reached the deadline (even when this wait's first probe
		// failed).
		if res.Mode == state.ReadyModeHook && memo.timedOut {
			slog.Debug("harness readiness: this run already reached the deadline; delivering without waiting",
				"agent", agentID, "reason", res.Reason)
			return
		}
		if perr != nil && m.readinessTargetGone(ctx, agentID, projectID, perr) {
			slog.Debug("harness readiness wait stopped: container gone", "agent", agentID, "error", perr)
			return
		}
		remaining := deadline.Sub(timings.now())
		if remaining <= 0 {
			report := res
			substituted := perr != nil && completedProbes > 0
			if substituted {
				report = lastCompleted
			}
			warn := true
			if report.Mode == state.ReadyModeHook && lastNonce != "" {
				warn = m.readyMemos.markTimedOut(target.ContainerID, lastNonce)
			}
			if warn {
				attrs := []any{
					"agent", agentID,
					"mode", report.Mode,
					"waited_ms", timings.now().Sub(start).Milliseconds(),
					"reason", report.Reason,
					"completed_probes", completedProbes,
				}
				if cutByDeadline {
					attrs = append(attrs, "final_probe_cut_by_deadline", true)
				}
				if substituted {
					attrs = append(attrs, "final_probe_error", logging.SanitizeText(perr.Error()))
				}
				slog.Warn("harness not ready by deadline; delivering message anyway", attrs...)
			}
			return
		}
		if !timings.sleep(ctx, min(timings.PollInterval, remaining)) {
			return
		}
	}
}

// maxReadyMemos bounds readyMemoStore.
const maxReadyMemos = 1024

// readyMemo is what is known about one init run (one nonce).
type readyMemo struct {
	containerID string
	// ready: the run has been seen ready.
	ready bool
	// timedOut: a hook-mode wait for the run reached the deadline.
	timedOut bool
}

// readyMemoStore remembers readiness outcomes per init-run nonce. A nonce is
// fresh for every `sciontool init` run, so a recreated container or a new
// run in the same container never inherits an outcome, even where the
// container ID repeats. Recording a new nonce for a container drops that
// container's older entries; the store is bounded by maxReadyMemos and
// cleared by AgentManager.Close. The zero value is ready to use.
type readyMemoStore struct {
	mu sync.Mutex
	m  map[string]readyMemo // keyed by nonce
}

func (s *readyMemoStore) get(containerID, nonce string) readyMemo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if memo, ok := s.m[nonce]; ok && memo.containerID == containerID {
		return memo
	}
	return readyMemo{}
}

// update applies fn to the entry for nonce, creating it (and evicting the
// container's older nonces, and if full one other entry) when new.
func (s *readyMemoStore) update(containerID, nonce string, fn func(*readyMemo)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]readyMemo)
	}
	memo, ok := s.m[nonce]
	if !ok || memo.containerID != containerID {
		for n, other := range s.m {
			if other.containerID == containerID {
				delete(s.m, n)
			}
		}
		if len(s.m) >= maxReadyMemos {
			for n := range s.m {
				delete(s.m, n)
				break
			}
		}
		memo = readyMemo{containerID: containerID}
	}
	fn(&memo)
	s.m[nonce] = memo
}

func (s *readyMemoStore) markReady(containerID, nonce string) {
	s.update(containerID, nonce, func(m *readyMemo) { m.ready = true })
}

// markTimedOut records a deadline for nonce and reports whether this is the
// first one recorded for it.
func (s *readyMemoStore) markTimedOut(containerID, nonce string) (first bool) {
	s.update(containerID, nonce, func(m *readyMemo) {
		first = !m.timedOut
		m.timedOut = true
	})
	return first
}

func (s *readyMemoStore) clear() {
	s.mu.Lock()
	s.m = nil
	s.mu.Unlock()
}

func (s *readyMemoStore) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// readinessTargetGone reports whether a failed probe means the agent's
// container is gone: the exec says the container does not exist, or the
// same lookup Message uses answers definitively that no running container
// matches. A lookup that itself fails is not taken as gone.
func (m *AgentManager) readinessTargetGone(ctx context.Context, agentID, projectID string, probeErr error) bool {
	if errors.Is(probeErr, runtime.ErrContainerNotFound) {
		return true
	}
	lctx, cancel := context.WithTimeout(ctx, readyProbeExecTimeout)
	defer cancel()
	return m.checkDeliveryTarget(lctx, agentID, projectID) != nil
}

// sleepCtx sleeps for d, returning false early if ctx is cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
