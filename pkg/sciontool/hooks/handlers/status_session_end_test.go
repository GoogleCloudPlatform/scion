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

package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/dialects"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordedHubStatus struct {
	Phase    string `json:"phase"`
	Activity string `json:"activity"`
	Status   string `json:"status"`
	Message  string `json:"message"`
}

func newSessionEndTestHarness(t *testing.T) (*StatusHandler, *HubHandler, string, func() []recordedHubStatus) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)

	var mu sync.Mutex
	var calls []recordedHubStatus
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload recordedHubStatus
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode hub payload: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		calls = append(calls, payload)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
	t.Setenv("SCION_AUTH_TOKEN", "test-token")
	t.Setenv("SCION_AGENT_ID", "test-agent-10502")

	statusPath := filepath.Join(home, "agent-info.json")
	sh := &StatusHandler{StatusPath: statusPath}
	hh := NewHubHandler()
	require.NotNil(t, hh)

	getCalls := func() []recordedHubStatus {
		mu.Lock()
		defer mu.Unlock()
		out := make([]recordedHubStatus, len(calls))
		copy(out, calls)
		return out
	}
	return sh, hh, statusPath, getCalls
}

func readRawAgentInfo(t *testing.T, statusPath string) map[string]interface{} {
	t.Helper()
	data, err := os.ReadFile(statusPath)
	require.NoError(t, err)
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &m))
	return m
}

func parseClaudeEvent(t *testing.T, raw map[string]interface{}) *hooks.Event {
	t.Helper()
	ev, err := dialects.NewClaudeDialect().Parse(raw)
	require.NoError(t, err)
	return ev
}

func dispatchBoth(t *testing.T, sh *StatusHandler, hh *HubHandler, ev *hooks.Event) {
	t.Helper()
	require.NoError(t, sh.Handle(ev))
	require.NoError(t, hh.Handle(ev))
}

func TestSessionEnd_AuxiliaryDuringStartupDoesNotStopAgent(t *testing.T) {
	for _, tc := range []struct {
		name           string
		initialTaskEnv string
		wantActivity   string
	}{
		{name: "with initial task", initialTaskEnv: "1", wantActivity: string(state.ActivityWorking)},
		{name: "promptless start", initialTaskEnv: "", wantActivity: string(state.ActivityInitializing)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envInitialTask, tc.initialTaskEnv)
			sh, hh, statusPath, getCalls := newSessionEndTestHarness(t)

			// 1. sciontool init starts the harness (running/initializing).
			require.NoError(t, sh.Handle(&hooks.Event{Name: hooks.EventPostStart}))

			// 2. Primary Claude Code session starts.
			dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
				"hook_event_name": "SessionStart",
				"session_id":      "sess-primary",
				"source":          "startup",
			}))

			// 3. Auxiliary Claude Code session starts and ends during startup.
			dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
				"hook_event_name": "SessionStart",
				"session_id":      "sess-aux",
				"source":          "startup",
			}))
			dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
				"hook_event_name": "SessionEnd",
				"session_id":      "sess-aux",
				"reason":          "other",
			}))

			info := readRawAgentInfo(t, statusPath)
			assert.Equal(t, string(state.PhaseRunning), info["phase"], "auxiliary SessionEnd must not mark agent stopped")
			assert.Equal(t, tc.wantActivity, info["activity"])
			assert.Equal(t, "sess-primary", info[primarySessionIDKey], "primary session_id must not be clobbered by auxiliary session")

			for _, call := range getCalls() {
				assert.NotEqual(t, string(state.PhaseStopped), call.Phase, "Hub must not receive PhaseStopped for auxiliary SessionEnd")
			}
		})
	}
}

func TestSessionEnd_PrimarySessionEndStillMarksStopped(t *testing.T) {
	t.Setenv(envInitialTask, "1")
	sh, hh, statusPath, getCalls := newSessionEndTestHarness(t)

	require.NoError(t, sh.Handle(&hooks.Event{Name: hooks.EventPostStart}))
	dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
		"hook_event_name": "SessionStart",
		"session_id":      "sess-primary",
		"source":          "startup",
	}))

	// Real primary SessionEnd must transition to stopped locally and on Hub.
	dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
		"hook_event_name": "SessionEnd",
		"session_id":      "sess-primary",
		"reason":          "prompt_input_exit",
	}))

	info := readRawAgentInfo(t, statusPath)
	assert.Equal(t, string(state.PhaseStopped), info["phase"])
	assert.Empty(t, info["activity"])
	assert.NotContains(t, info, primarySessionIDKey, "primarySessionId should be cleared on primary SessionEnd")

	calls := getCalls()
	require.NotEmpty(t, calls)
	last := calls[len(calls)-1]
	assert.Equal(t, string(state.PhaseStopped), last.Phase)
}

func TestSessionEnd_InPlaceRestartClearCompactDoesNotStopAndUpdatesPrimary(t *testing.T) {
	for _, reason := range []string{"clear", "compact", "reload"} {
		t.Run(reason, func(t *testing.T) {
			t.Setenv(envInitialTask, "1")
			sh, hh, statusPath, getCalls := newSessionEndTestHarness(t)

			require.NoError(t, sh.Handle(&hooks.Event{Name: hooks.EventPostStart}))
			dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
				"hook_event_name": "SessionStart",
				"session_id":      "sess-1",
				"source":          "startup",
			}))

			// In-place SessionEnd (clear/compact/reload) must not stop the agent.
			dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
				"hook_event_name": "SessionEnd",
				"session_id":      "sess-1",
				"reason":          reason,
			}))
			info := readRawAgentInfo(t, statusPath)
			assert.Equal(t, string(state.PhaseRunning), info["phase"])
			for _, call := range getCalls() {
				assert.NotEqual(t, string(state.PhaseStopped), call.Phase)
			}

			// Subsequent in-place SessionStart updates primarySessionId to sess-2.
			dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
				"hook_event_name": "SessionStart",
				"session_id":      "sess-2",
				"source":          reason,
			}))
			info = readRawAgentInfo(t, statusPath)
			assert.Equal(t, "sess-2", info[primarySessionIDKey])

			// A late SessionEnd for sess-1 is now non-primary and ignored.
			dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
				"hook_event_name": "SessionEnd",
				"session_id":      "sess-1",
				"reason":          "other",
			}))
			info = readRawAgentInfo(t, statusPath)
			assert.Equal(t, string(state.PhaseRunning), info["phase"])

			// Primary SessionEnd for sess-2 still stops the agent.
			dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
				"hook_event_name": "SessionEnd",
				"session_id":      "sess-2",
				"reason":          "prompt_input_exit",
			}))
			info = readRawAgentInfo(t, statusPath)
			assert.Equal(t, string(state.PhaseStopped), info["phase"])
			calls := getCalls()
			require.NotEmpty(t, calls)
			assert.Equal(t, string(state.PhaseStopped), calls[len(calls)-1].Phase)
		})
	}
}

func TestSessionEnd_SubagentSessionEndIgnored(t *testing.T) {
	t.Setenv(envInitialTask, "1")
	sh, hh, statusPath, getCalls := newSessionEndTestHarness(t)

	require.NoError(t, sh.Handle(&hooks.Event{Name: hooks.EventPostStart}))
	dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
		"hook_event_name": "SessionStart",
		"session_id":      "sess-primary",
		"source":          "startup",
	}))

	// Sub-agent SessionEnd carries parent session_id plus distinct agent_id.
	dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
		"hook_event_name": "SessionEnd",
		"session_id":      "sess-primary",
		"agent_id":        "subagent-1",
		"reason":          "other",
	}))

	info := readRawAgentInfo(t, statusPath)
	assert.Equal(t, string(state.PhaseRunning), info["phase"])
	for _, call := range getCalls() {
		assert.NotEqual(t, string(state.PhaseStopped), call.Phase)
	}
}

func TestSessionEnd_InitLifecycleWithoutSessionIDStillMarksStopped(t *testing.T) {
	t.Setenv(envInitialTask, "1")
	sh, hh, statusPath, getCalls := newSessionEndTestHarness(t)

	require.NoError(t, sh.Handle(&hooks.Event{Name: hooks.EventPostStart}))
	dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
		"hook_event_name": "SessionStart",
		"session_id":      "sess-primary",
		"source":          "startup",
	}))

	// sciontool init's RunSessionEnd has no dialect and no session_id.
	dispatchBoth(t, sh, hh, &hooks.Event{Name: hooks.EventSessionEnd})

	info := readRawAgentInfo(t, statusPath)
	assert.Equal(t, string(state.PhaseStopped), info["phase"])
	calls := getCalls()
	require.NotEmpty(t, calls)
	assert.Equal(t, string(state.PhaseStopped), calls[len(calls)-1].Phase)
}

func TestSessionEnd_PostStartClearsStalePrimarySessionID(t *testing.T) {
	t.Setenv(envInitialTask, "1")
	sh, hh, statusPath, getCalls := newSessionEndTestHarness(t)

	// Simulate a leftover agent-info.json from a prior container run.
	require.NoError(t, os.WriteFile(statusPath, []byte(`{"phase":"stopped","primarySessionId":"sess-old"}`), 0644))

	// New container run's PostStart must clear the stale primarySessionId.
	require.NoError(t, sh.Handle(&hooks.Event{Name: hooks.EventPostStart}))
	info := readRawAgentInfo(t, statusPath)
	assert.NotContains(t, info, primarySessionIDKey)

	dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
		"hook_event_name": "SessionStart",
		"session_id":      "sess-new",
		"source":          "resume",
	}))
	info = readRawAgentInfo(t, statusPath)
	assert.Equal(t, "sess-new", info[primarySessionIDKey])

	dispatchBoth(t, sh, hh, parseClaudeEvent(t, map[string]interface{}{
		"hook_event_name": "SessionEnd",
		"session_id":      "sess-new",
		"reason":          "logout",
	}))
	info = readRawAgentInfo(t, statusPath)
	assert.Equal(t, string(state.PhaseStopped), info["phase"])
	calls := getCalls()
	require.NotEmpty(t, calls)
	assert.Equal(t, string(state.PhaseStopped), calls[len(calls)-1].Phase)
}
