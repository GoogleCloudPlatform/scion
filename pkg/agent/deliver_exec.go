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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// ErrHarnessNotReady is wrapped alongside ErrAwaitingSession when in-container
// verified delivery times out waiting for harness readiness (not_ready_timeout).
var ErrHarnessNotReady = errors.New("not_ready")

// HarnessNotReadyError reports that in-container readiness checks timed out
// before the harness became ready, optionally carrying structured diagnostics
// from the container (design §4.3, ptone/scion#11376). It unwraps to both
// ErrHarnessNotReady and ErrAwaitingSession so existing errors.Is checks hold.
type HarnessNotReadyError struct {
	Diag *tmuxdeliver.ReadyDiag
}

func (e *HarnessNotReadyError) Error() string {
	if e != nil && e.Diag != nil && e.Diag.Reason != "" {
		return fmt.Sprintf("harness not ready (%s): harness pane did not become ready", e.Diag.Reason)
	}
	return fmt.Sprintf("harness not ready (%s): harness pane did not become ready", ErrHarnessNotReady)
}

func (e *HarnessNotReadyError) Unwrap() []error {
	return []error{ErrHarnessNotReady, ErrAwaitingSession}
}

// ErrContainerNotRunning reports that message delivery failed provably before
// any paste occurred because the target container was stopped or absent
// (ptone/scion#9593). Never wrapped on post-paste / PartialDeliveryError or
// ambiguous post-start exec failures.
var ErrContainerNotRunning = errors.New("container is not running")

const (
	deliverCapsProbeTimeout = 5 * time.Second
	maxDeliverCapsEntries   = 1024

	// deliverDeadlineMargin is subtracted from a caller context's remaining
	// deadline when passing --deadline to `sciontool deliver` so the
	// in-container process gives up cleanly before the broker's exec client is
	// cancelled (preventing orphan late pastes).
	deliverDeadlineMargin   = 5 * time.Second
	deliverInterruptDefault = 20 * time.Second
)

var deliverCapsRetryBackoff = 100 * time.Millisecond

type deliverCapsPayload struct {
	V              int      `json:"v"`
	Verify         []string `json:"verify"`
	Ready          []string `json:"ready"`
	ResolvedVerify string   `json:"resolved_verify,omitempty"`
}

type deliverCapsEntry struct {
	supported      bool
	resolvedVerify string
}

// deliverCapsKey scopes cached `sciontool deliver --capabilities` results to a
// single container run so runtimes that reuse ContainerID across runs (e.g.
// Kubernetes pod names, Cloud Run sandboxes) never inherit an earlier run's
// capability or resolved_verify mode.
type deliverCapsKey struct {
	containerID string
	runID       string
	k8sUID      string
}

func deliverCapsKeyFor(target *api.AgentInfo) deliverCapsKey {
	if target == nil {
		return deliverCapsKey{}
	}
	return deliverCapsKey{
		containerID: target.ContainerID,
		runID:       target.RunID,
		k8sUID:      kubernetesUID(*target),
	}
}

// deliverCapsStore caches per-run `sciontool deliver --capabilities` probe
// results (including the container's resolved verify mode) so the broker
// probes at most once per (ContainerID, RunID, k8sUID) and makes all delivery
// decisions from the container-reported verify mode rather than broker-side
// harness lookup.
type deliverCapsStore struct {
	mu sync.Mutex
	m  map[deliverCapsKey]deliverCapsEntry
}

func (s *deliverCapsStore) get(key deliverCapsKey) (deliverCapsEntry, bool) {
	if key.containerID == "" {
		return deliverCapsEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	return v, ok
}

func (s *deliverCapsStore) set(key deliverCapsKey, entry deliverCapsEntry) {
	if key.containerID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[deliverCapsKey]deliverCapsEntry)
	}
	// Evict any earlier run's entry for the same containerID so pod-name reuse
	// does not accumulate stale entries.
	for k := range s.m {
		if k.containerID == key.containerID && k != key {
			delete(s.m, k)
		}
	}
	if len(s.m) >= maxDeliverCapsEntries {
		for k := range s.m {
			delete(s.m, k)
			break
		}
	}
	s.m[key] = entry
}

func (s *deliverCapsStore) delete(key deliverCapsKey) {
	if key.containerID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
}

// deliverProbeResult distinguishes a container that supports `sciontool deliver`,
// one that definitively lacks it (older image), an empty exit-0 stdout response
// (uncached, falls back to legacy), and a transient exec error (uncached, held
// as not_ready so a verify=hook container never receives a blind legacy paste).
type deliverProbeResult int

const (
	deliverProbeUnsupported deliverProbeResult = iota
	deliverProbeSupported
	deliverProbeTransientError
	deliverProbeEmptyOutput
)

// deliverProbeInfo carries the probe status and, when supported, the
// container's advertised resolved verify mode ("none", "hook", or "" for
// intermediate images that omit resolved_verify).
type deliverProbeInfo struct {
	status         deliverProbeResult
	resolvedVerify string
}

func (p deliverProbeInfo) isVerifyHook() bool {
	return p.resolvedVerify == state.DeliveryVerifyHook
}

// probeDeliverSubcommand reports whether target has the `sciontool deliver`
// subcommand and its resolved verify mode, caching positive results and
// definitive unavailability (exit 127 or cobra's `unknown command "deliver"`)
// per (ContainerID, RunID, k8sUID). Transient probe failures (timeouts,
// transport errors, or empty exit-0 output) are retried once and not cached.
func (m *AgentManager) probeDeliverSubcommand(ctx context.Context, target *api.AgentInfo) deliverProbeInfo {
	key := deliverCapsKeyFor(target)
	if key.containerID == "" || m.Runtime == nil {
		return deliverProbeInfo{status: deliverProbeUnsupported}
	}
	if entry, ok := m.deliverCaps.get(key); ok {
		if entry.supported {
			return deliverProbeInfo{status: deliverProbeSupported, resolvedVerify: entry.resolvedVerify}
		}
		return deliverProbeInfo{status: deliverProbeUnsupported}
	}
	res := m.runDeliverCapsProbeOnce(ctx, key)
	if (res.status == deliverProbeTransientError || res.status == deliverProbeEmptyOutput) && ctx.Err() == nil {
		// Retry once after a short backoff before surfacing a transient probe
		// failure (which holds delivery as not_ready).
		if deliverCapsRetryBackoff > 0 {
			t := time.NewTimer(deliverCapsRetryBackoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return deliverProbeInfo{status: deliverProbeTransientError}
			case <-t.C:
			}
		}
		res = m.runDeliverCapsProbeOnce(ctx, key)
	}
	return res
}

func (m *AgentManager) runDeliverCapsProbeOnce(ctx context.Context, key deliverCapsKey) deliverProbeInfo {
	pctx, cancel := context.WithTimeout(ctx, deliverCapsProbeTimeout)
	defer cancel()
	out, err := m.execRunner(key.containerID).Run(pctx, []string{"sciontool", "deliver", "--capabilities"}, nil)
	if err != nil {
		if isDefinitiveDeliverUnavailable(out, err) {
			m.deliverCaps.set(key, deliverCapsEntry{supported: false})
			return deliverProbeInfo{status: deliverProbeUnsupported}
		}
		return deliverProbeInfo{status: deliverProbeTransientError}
	}
	if strings.TrimSpace(out) == "" {
		return deliverProbeInfo{status: deliverProbeEmptyOutput}
	}
	caps, supported := parseDeliverCapabilities(out)
	entry := deliverCapsEntry{supported: supported, resolvedVerify: caps.ResolvedVerify}
	m.deliverCaps.set(key, entry)
	if supported {
		return deliverProbeInfo{status: deliverProbeSupported, resolvedVerify: caps.ResolvedVerify}
	}
	return deliverProbeInfo{status: deliverProbeUnsupported}
}

func isDefinitiveDeliverUnavailable(out string, err error) bool {
	combined := strings.ToLower(out + " " + err.Error())
	return strings.Contains(combined, `unknown command "deliver"`) ||
		strings.Contains(combined, "exit status 127") ||
		strings.Contains(combined, "executable file not found") ||
		strings.Contains(combined, "command not found")
}

func parseDeliverCapabilities(out string) (deliverCapsPayload, bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var caps deliverCapsPayload
		if err := json.Unmarshal([]byte(line), &caps); err == nil && caps.V >= 1 {
			return caps, true
		}
		break
	}
	return deliverCapsPayload{}, false
}

// computeDeliverExecDeadline derives an explicit --deadline for `sciontool
// deliver` on caller-bounded paths so the in-container wait gives up before the
// broker/caller context expires and leaves an orphan exec running. Returns 0 on
// unbounded non-interrupt (buffered) paths so sciontool auto-derives from spec.
func computeDeliverExecDeadline(ctx context.Context, isInterrupt bool) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			return 0
		}
		var budget time.Duration
		switch {
		case rem >= 2*deliverDeadlineMargin:
			budget = rem - deliverDeadlineMargin
		case rem > 200*time.Millisecond:
			budget = rem * 3 / 4
		default:
			budget = rem / 2
		}
		if budget < 50*time.Millisecond {
			budget = 50 * time.Millisecond
		}
		return budget.Truncate(time.Millisecond)
	}
	if isInterrupt {
		return deliverInterruptDefault
	}
	return 0
}

// deliverExecStatus classifies the outcome of a `sciontool deliver` exec call.
type deliverExecStatus int

const (
	deliverExecOK deliverExecStatus = iota
	deliverExecFailed
	deliverExecUnavailable
	deliverExecPreStart
)

func isRunningAgentInfo(a api.AgentInfo) bool {
	if strings.EqualFold(a.Phase, string(state.PhaseRunning)) {
		return true
	}
	status := strings.ToLower(strings.TrimSpace(a.ContainerStatus))
	return status == "running" ||
		strings.HasPrefix(status, "up ") ||
		status == "up" ||
		status == "condition_succeeded"
}

// checkContainerRunningBeforeExec verifies via a bounded Runtime.List call
// BEFORE execRunner.Run is invoked that containerID is still running. If the
// container is absent or not running (e.g. exited, stopped, restarting,
// pending, succeeded), it returns a non-nil error so deliverViaSciontool skips
// execRunner.Run and reports deliverExecPreStart (provably pre-start). If
// Runtime.List fails with a non-not-found error while ctx is still live, it
// returns nil so delivery proceeds fail-closed (any subsequent exec failure
// stays unconfirmed rather than falsely holding not_ready).
func (m *AgentManager) checkContainerRunningBeforeExec(ctx context.Context, containerID string) error {
	if containerID == "" || m.Runtime == nil {
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, deliverCapsProbeTimeout)
	defer cancel()
	agents, err := m.Runtime.List(lctx, nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, runtime.ErrContainerNotFound) {
			return err
		}
		return nil
	}
	for _, a := range agents {
		if a.ContainerID == containerID {
			if isRunningAgentInfo(a) {
				return nil
			}
			return fmt.Errorf("container %s is not running (status: %s): %w", containerID, a.ContainerStatus, ErrContainerNotRunning)
		}
	}
	return fmt.Errorf("container %s %w: %w", containerID, runtime.ErrContainerNotFound, ErrContainerNotRunning)
}

// deliverViaSciontool runs `sciontool deliver` inside containerID in a single
// exec, passing req.Text on stdin and parsing the single JSON Result line on
// stdout. The returned deliverExecStatus distinguishes:
//   - deliverExecOK: valid JSON Result parsed from stdout;
//   - deliverExecUnavailable: definitive absence of `sciontool deliver`
//     (unknown command / 127), so the caller can evict stale caps and re-probe;
//   - deliverExecPreStart: failure provably occurred before `execRunner.Run`
//     was invoked (ctx already done, or pre-run container-state check showed
//     the container is absent / not running / restarting);
//   - deliverExecFailed: any error once `execRunner.Run` has been called, or
//     unparseable stdout (never text-classified as pre-start).
func (m *AgentManager) deliverViaSciontool(ctx context.Context, containerID string, req tmuxdeliver.Request, messageIDs []string, noReadyWait bool, cancelStatusRelay bool) (tmuxdeliver.Result, deliverExecStatus, error) {
	argv := []string{"sciontool", "deliver"}
	if req.Op == tmuxdeliver.OpInterruptOnly {
		argv = append(argv, "--interrupt-only")
		for _, k := range req.InterruptKeys {
			if k != "" {
				argv = append(argv, "--interrupt-key", k)
			}
		}
		if cancelStatusRelay {
			argv = append(argv, "--cancel-status-relay")
		}
		if budget := computeDeliverExecDeadline(ctx, true); budget > 0 {
			argv = append(argv, "--deadline", budget.String())
		}
	} else {
		for _, id := range messageIDs {
			if id != "" {
				argv = append(argv, "--message-id", id)
			}
		}
		isInterrupt := req.Op == tmuxdeliver.OpInterruptPaste || req.Op == tmuxdeliver.OpInterruptSubmit
		if isInterrupt {
			argv = append(argv, "--interrupt")
			for _, k := range req.InterruptKeys {
				if k != "" {
					argv = append(argv, "--interrupt-key", k)
				}
			}
		}
		if noReadyWait {
			argv = append(argv, "--no-ready-wait")
		}
		if budget := computeDeliverExecDeadline(ctx, isInterrupt); budget > 0 {
			argv = append(argv, "--deadline", budget.String())
		}
	}

	if err := ctx.Err(); err != nil {
		slog.Warn("sciontool deliver skipped because context is already done",
			"container_id", containerID, "error", err)
		return tmuxdeliver.Result{}, deliverExecPreStart, err
	}

	if preErr := m.checkContainerRunningBeforeExec(ctx, containerID); preErr != nil {
		slog.Warn("sciontool deliver skipped because container is not running",
			"container_id", containerID, "error", preErr)
		return tmuxdeliver.Result{}, deliverExecPreStart, preErr
	}

	out, err := m.execRunner(containerID).Run(ctx, argv, strings.NewReader(req.Text))
	if err != nil {
		if isDefinitiveDeliverUnavailable(out, err) {
			slog.Warn("sciontool deliver exited non-zero",
				"container_id", containerID, "error", err)
			return tmuxdeliver.Result{}, deliverExecUnavailable, err
		}
		slog.Warn("sciontool deliver exited non-zero",
			"container_id", containerID, "error", err)
		return tmuxdeliver.Result{}, deliverExecFailed, err
	}
	res, ok := parseDeliverResult(out)
	if !ok {
		slog.Warn("sciontool deliver returned unparseable output",
			"container_id", containerID, "output", strings.TrimSpace(out))
		return tmuxdeliver.Result{}, deliverExecFailed, fmt.Errorf("invalid sciontool deliver output")
	}
	return res, deliverExecOK, nil
}

func parseDeliverResult(out string) (tmuxdeliver.Result, bool) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var res tmuxdeliver.Result
		if err := json.Unmarshal([]byte(line), &res); err == nil && res.V >= 1 && res.Outcome != "" {
			return res, true
		}
		break
	}
	return tmuxdeliver.Result{}, false
}
