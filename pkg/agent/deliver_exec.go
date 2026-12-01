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
	V      int      `json:"v"`
	Verify []string `json:"verify"`
	Ready  []string `json:"ready"`
}

// deliverCapsStore caches per-container `sciontool deliver --capabilities`
// probe results so the broker probes at most once per container ID.
type deliverCapsStore struct {
	mu sync.Mutex
	m  map[string]bool
}

func (s *deliverCapsStore) get(containerID string) (bool, bool) {
	if containerID == "" {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[containerID]
	return v, ok
}

func (s *deliverCapsStore) set(containerID string, supported bool) {
	if containerID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[string]bool)
	}
	if len(s.m) >= maxDeliverCapsEntries {
		for k := range s.m {
			delete(s.m, k)
			break
		}
	}
	s.m[containerID] = supported
}

// deliverProbeResult distinguishes a container that supports `sciontool deliver`,
// one that definitively lacks it (older image), and a transient probe failure
// (e.g. timeout, transport error, or empty stdout) that must not be cached.
type deliverProbeResult int

const (
	deliverProbeUnsupported deliverProbeResult = iota
	deliverProbeSupported
	deliverProbeTransientError
)

// probeDeliverSubcommand reports whether containerID has the `sciontool deliver`
// subcommand, caching positive results and definitive unavailability (exit 127
// or cobra's `unknown command "deliver"`) per container ID. Transient probe
// failures (including empty exit-0 output, timeouts, or transport errors) are
// not cached.
func (m *AgentManager) probeDeliverSubcommand(ctx context.Context, containerID string) deliverProbeResult {
	if containerID == "" || m.Runtime == nil {
		return deliverProbeUnsupported
	}
	if supported, ok := m.deliverCaps.get(containerID); ok {
		if supported {
			return deliverProbeSupported
		}
		return deliverProbeUnsupported
	}
	res := m.runDeliverCapsProbeOnce(ctx, containerID)
	if res == deliverProbeTransientError && ctx.Err() == nil {
		// Retry once after a short backoff before surfacing a transient probe
		// failure (which holds verify=hook deliveries as not_ready).
		if deliverCapsRetryBackoff > 0 {
			t := time.NewTimer(deliverCapsRetryBackoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return deliverProbeTransientError
			case <-t.C:
			}
		}
		res = m.runDeliverCapsProbeOnce(ctx, containerID)
	}
	return res
}

func (m *AgentManager) runDeliverCapsProbeOnce(ctx context.Context, containerID string) deliverProbeResult {
	pctx, cancel := context.WithTimeout(ctx, deliverCapsProbeTimeout)
	defer cancel()
	out, err := m.execRunner(containerID).Run(pctx, []string{"sciontool", "deliver", "--capabilities"}, nil)
	if err != nil {
		if isDefinitiveDeliverUnavailable(out, err) {
			m.deliverCaps.set(containerID, false)
			return deliverProbeUnsupported
		}
		return deliverProbeTransientError
	}
	if strings.TrimSpace(out) == "" {
		return deliverProbeTransientError
	}
	supported := parseDeliverCapabilities(out)
	m.deliverCaps.set(containerID, supported)
	if supported {
		return deliverProbeSupported
	}
	return deliverProbeUnsupported
}

func isDefinitiveDeliverUnavailable(out string, err error) bool {
	combined := strings.ToLower(out + " " + err.Error())
	return strings.Contains(combined, `unknown command "deliver"`) ||
		strings.Contains(combined, "exit status 127") ||
		strings.Contains(combined, "executable file not found") ||
		strings.Contains(combined, "command not found")
}

func parseDeliverCapabilities(out string) bool {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var caps deliverCapsPayload
		if err := json.Unmarshal([]byte(line), &caps); err == nil && caps.V >= 1 {
			return true
		}
		break
	}
	return false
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
