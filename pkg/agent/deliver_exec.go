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
)

// ErrHarnessNotReady is wrapped alongside ErrAwaitingSession when in-container
// verified delivery times out waiting for harness readiness (not_ready_timeout).
var ErrHarnessNotReady = errors.New("not_ready")

const (
	deliverCapsProbeTimeout = 5 * time.Second
	maxDeliverCapsEntries   = 1024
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

// deliverCapsStore caches per-container `sciontool deliver --capabilities`
// probe results (including the container's resolved verify mode) so the broker
// probes at most once per container ID and makes all delivery decisions from
// the container-reported verify mode rather than broker-side harness lookup.
type deliverCapsStore struct {
	mu sync.Mutex
	m  map[string]deliverCapsEntry
}

func (s *deliverCapsStore) get(containerID string) (deliverCapsEntry, bool) {
	if containerID == "" {
		return deliverCapsEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[containerID]
	return v, ok
}

func (s *deliverCapsStore) set(containerID string, entry deliverCapsEntry) {
	if containerID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]deliverCapsEntry)
	}
	if len(s.m) >= maxDeliverCapsEntries {
		for k := range s.m {
			delete(s.m, k)
			break
		}
	}
	s.m[containerID] = entry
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

// probeDeliverSubcommand reports whether containerID has the `sciontool deliver`
// subcommand and its resolved verify mode, caching positive results and
// definitive unavailability (exit 127 or cobra's `unknown command "deliver"`)
// per container ID. Transient probe failures (timeouts, transport errors, or
// empty exit-0 output) are retried once and not cached.
func (m *AgentManager) probeDeliverSubcommand(ctx context.Context, containerID string) deliverProbeInfo {
	if containerID == "" || m.Runtime == nil {
		return deliverProbeInfo{status: deliverProbeUnsupported}
	}
	if entry, ok := m.deliverCaps.get(containerID); ok {
		if entry.supported {
			return deliverProbeInfo{status: deliverProbeSupported, resolvedVerify: entry.resolvedVerify}
		}
		return deliverProbeInfo{status: deliverProbeUnsupported}
	}
	res := m.runDeliverCapsProbeOnce(ctx, containerID)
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
		res = m.runDeliverCapsProbeOnce(ctx, containerID)
	}
	return res
}

func (m *AgentManager) runDeliverCapsProbeOnce(ctx context.Context, containerID string) deliverProbeInfo {
	pctx, cancel := context.WithTimeout(ctx, deliverCapsProbeTimeout)
	defer cancel()
	out, err := m.execRunner(containerID).Run(pctx, []string{"sciontool", "deliver", "--capabilities"}, nil)
	if err != nil {
		if isDefinitiveDeliverUnavailable(out, err) {
			m.deliverCaps.set(containerID, deliverCapsEntry{supported: false})
			return deliverProbeInfo{status: deliverProbeUnsupported}
		}
		return deliverProbeInfo{status: deliverProbeTransientError}
	}
	if strings.TrimSpace(out) == "" {
		return deliverProbeInfo{status: deliverProbeEmptyOutput}
	}
	caps, supported := parseDeliverCapabilities(out)
	entry := deliverCapsEntry{supported: supported, resolvedVerify: caps.ResolvedVerify}
	m.deliverCaps.set(containerID, entry)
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

// deliverViaSciontool runs `sciontool deliver` inside containerID in a single
// exec, passing req.Text on stdin and parsing the single JSON Result line on
// stdout. When ok is false, the invocation failed as a tool error (exit!=0 or
// unparseable output) and the caller should fall back to the legacy path.
func (m *AgentManager) deliverViaSciontool(ctx context.Context, containerID string, req tmuxdeliver.Request, messageIDs []string, noReadyWait bool) (tmuxdeliver.Result, bool, error) {
	argv := []string{"sciontool", "deliver"}
	for _, id := range messageIDs {
		if id != "" {
			argv = append(argv, "--message-id", id)
		}
	}
	if req.Op == tmuxdeliver.OpInterruptPaste || req.Op == tmuxdeliver.OpInterruptSubmit {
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

	out, err := m.execRunner(containerID).Run(ctx, argv, strings.NewReader(req.Text))
	if err != nil {
		slog.Warn("sciontool deliver exited non-zero",
			"container_id", containerID, "error", err)
		return tmuxdeliver.Result{}, false, err
	}
	res, ok := parseDeliverResult(out)
	if !ok {
		slog.Warn("sciontool deliver returned unparseable output",
			"container_id", containerID, "output", strings.TrimSpace(out))
		return tmuxdeliver.Result{}, false, fmt.Errorf("invalid sciontool deliver output")
	}
	return res, true, nil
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
