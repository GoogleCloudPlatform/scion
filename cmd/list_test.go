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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFormatLastActivity(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name     string
		status   string
		t        time.Time
		expected string
	}{
		{"activity with time", "thinking", now.Add(-30 * time.Second), "thinking, just now"},
		{"phase with time", "stopped", now.Add(-2 * time.Hour), "stopped, 2h ago"},
		{"empty status with time", "", now.Add(-5 * time.Minute), "5m ago"},
		{"WORKING status with time", "WORKING", now.Add(-5 * time.Minute), "5m ago"},
		{"working status with time", "working", now.Add(-5 * time.Minute), "5m ago"},
		{"clock skew: activity a few seconds ahead", "thinking", now.Add(5 * time.Second), "thinking, just now"},
		{"clock skew: activity minutes ahead", "", now.Add(5 * time.Minute), "just now"},
		{"activity with zero time", "running", time.Time{}, "running"},
		{"empty status with zero time", "", time.Time{}, "-"},
		{"initializing shown as starting", "initializing", now.Add(-30 * time.Second), "starting, just now"},
		{"initializing with zero time", "initializing", time.Time{}, "starting"},
		{"idle with time", "idle", now.Add(-2 * time.Hour), "idle, 2h ago"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := formatLastActivity(tt.status, tt.t)
			if result != tt.expected {
				t.Errorf("formatLastActivity(%q, ...) = %q, want %q", tt.status, result, tt.expected)
			}
		})
	}
}

// TestDisplayAgents_RowsAndMissingValues checks the table header and rows,
// including "-" for a missing harness config.
func TestDisplayAgents_RowsAndMissingValues(t *testing.T) {
	agents := []api.AgentInfo{
		{
			Name:            tid("agent-1"),
			Template:        "default",
			HarnessConfig:   "claude",
			Runtime:         "docker",
			Project:         "my-project",
			Phase:           "running",
			Activity:        "thinking",
			ContainerStatus: "Up 2 hours",
			LastSeen:        time.Now().Add(-30 * time.Second),
		},
		{
			Name:            "agent-2",
			Template:        "research",
			Runtime:         "docker",
			Project:         "my-project",
			Phase:           "stopped",
			ContainerStatus: "created",
			// No HarnessConfig, no LastSeen
		},
	}

	// Capture stdout
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	prevWide := listWide
	listWide = true
	t.Cleanup(func() { listWide = prevWide })

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	// Verify header contains all expected columns
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected at least 3 lines (header + 2 agents), got %d: %s", len(lines), output)
	}

	header := lines[0]
	for _, col := range []string{"NAME", "TEMPLATE", "HARNESS-CFG", "RUNTIME", "PROJECT", "PHASE", "CONTAINER", "LAST ACTIVITY"} {
		if !strings.Contains(header, col) {
			t.Errorf("header missing column %q: %s", col, header)
		}
	}

	// Verify first agent row has harness config value and phase column shows "running"
	if !strings.Contains(lines[1], "claude") {
		t.Errorf("agent-1 row should contain harness config 'claude': %s", lines[1])
	}
	if !strings.Contains(lines[1], "running") {
		t.Errorf("agent-1 row should contain phase 'running': %s", lines[1])
	}
	if !strings.Contains(lines[1], "thinking, just now") {
		t.Errorf("agent-1 row should contain 'thinking, just now': %s", lines[1])
	}

	// Verify second agent row shows "-" for missing harness config
	if !strings.Contains(lines[2], "-") {
		t.Errorf("agent-2 row should contain '-' for missing values: %s", lines[2])
	}
}

// TestDisplayAgents_BrokerColumn checks that the BROKER column shows the
// broker name.
func TestDisplayAgents_BrokerColumn(t *testing.T) {
	agents := []api.AgentInfo{
		{
			Name:              "hub-agent",
			Template:          "default",
			HarnessConfig:     "gemini",
			Runtime:           "docker",
			Project:           "hub-project",
			RuntimeBrokerName: "local-broker",
			Phase:             "running",
			ContainerStatus:   "Up 5 minutes",
			LastSeen:          time.Now().Add(-2 * time.Minute),
		},
	}

	prevWide := listWide
	listWide = true
	t.Cleanup(func() { listWide = prevWide })

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected at least 2 lines, got %d", len(lines))
	}

	header := lines[0]
	// The header has a BROKER column
	for _, col := range []string{"NAME", "TEMPLATE", "HARNESS-CFG", "RUNTIME", "PROJECT", "BROKER", "PHASE", "CONTAINER", "LAST ACTIVITY"} {
		if !strings.Contains(header, col) {
			t.Errorf("header missing column %q: %s", col, header)
		}
	}

	// Verify agent row shows phase "running" and activity is not mixed in
	if !strings.Contains(lines[1], "gemini") {
		t.Errorf("hub agent row should contain harness config 'gemini': %s", lines[1])
	}
	if !strings.Contains(lines[1], "local-broker") {
		t.Errorf("hub agent row should contain broker name: %s", lines[1])
	}
	if !strings.Contains(lines[1], "running") {
		t.Errorf("hub agent row should contain phase 'running': %s", lines[1])
	}
	// No activity set, so last activity should show just the timestamp
	if !strings.Contains(lines[1], "2m ago") {
		t.Errorf("hub agent row should contain '2m ago': %s", lines[1])
	}
}

func TestDisplayAgentsSortByTime(t *testing.T) {
	now := time.Now()
	agents := []api.AgentInfo{
		{
			Name:     "old-agent",
			Template: "default",
			Runtime:  "docker",
			Project:  "my-project",
			LastSeen: now.Add(-10 * time.Minute),
		},
		{
			Name:     "new-agent",
			Template: "default",
			Runtime:  "docker",
			Project:  "my-project",
			LastSeen: now.Add(-1 * time.Minute),
		},
		{
			Name:     "mid-agent",
			Template: "default",
			Runtime:  "docker",
			Project:  "my-project",
			LastSeen: now.Add(-5 * time.Minute),
		},
	}

	// Enable sort-by-time flag
	sortByTime = true
	defer func() { sortByTime = false }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 4 {
		t.Fatalf("expected 4 lines (header + 3 agents), got %d: %s", len(lines), output)
	}

	// Most recent first: new-agent, mid-agent, old-agent
	if !strings.Contains(lines[1], "new-agent") {
		t.Errorf("first agent should be 'new-agent' (most recent), got: %s", lines[1])
	}
	if !strings.Contains(lines[2], "mid-agent") {
		t.Errorf("second agent should be 'mid-agent', got: %s", lines[2])
	}
	if !strings.Contains(lines[3], "old-agent") {
		t.Errorf("third agent should be 'old-agent' (oldest), got: %s", lines[3])
	}
}

func TestDisplayAgentsEmpty(t *testing.T) {
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(nil, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	if !strings.Contains(output, "No active agents found in the current project.") {
		t.Errorf("expected empty project message, got: %s", output)
	}
}

func TestDisplayAgentsEmptyAll(t *testing.T) {
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(nil, true)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	if !strings.Contains(output, "No active agents found across any projects.") {
		t.Errorf("expected all-projects empty message, got: %s", output)
	}
}

func TestDisplayAgentsFriendlyTemplateName(t *testing.T) {
	agents := []api.AgentInfo{
		{
			Name:            "agent-cache-path",
			Template:        "/home/user/.scion/templates/cache/abc123/claude",
			Runtime:         "docker",
			Project:         "my-project",
			Phase:           "running",
			ContainerStatus: "Up 1 hour",
		},
		{
			Name:            "agent-simple",
			Template:        "gemini",
			Runtime:         "docker",
			Project:         "my-project",
			Phase:           "running",
			ContainerStatus: "Up 2 hours",
		},
	}

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected at least 3 lines, got %d: %s", len(lines), output)
	}

	// Cache path should be resolved to friendly name "claude"
	if strings.Contains(lines[1], "/home/user") {
		t.Errorf("agent row should NOT contain cache path, got: %s", lines[1])
	}
	if !strings.Contains(lines[1], "claude") {
		t.Errorf("agent row should contain friendly template name 'claude': %s", lines[1])
	}

	// Simple name should pass through unchanged
	if !strings.Contains(lines[2], "gemini") {
		t.Errorf("agent row should contain template name 'gemini': %s", lines[2])
	}
}

func TestHubAgentPhaseActivity_PrefersPhaseField(t *testing.T) {
	// When Phase is set, it should be used directly regardless of Status
	phase, activity := hubAgentPhaseActivity("running", "thinking", "")
	if phase != "running" {
		t.Errorf("phase = %q, want %q", phase, "running")
	}
	if activity != "thinking" {
		t.Errorf("activity = %q, want %q", activity, "thinking")
	}
}

func TestHubAgentPhaseActivity_FallsBackToStatus(t *testing.T) {
	// When Phase is empty, fall back to deriving from Status
	phase, activity := hubAgentPhaseActivity("", "", "waiting_for_input")
	if phase != "running" {
		t.Errorf("phase = %q, want %q (derived from status activity)", phase, "running")
	}
	if activity != "waiting_for_input" {
		t.Errorf("activity = %q, want %q", activity, "waiting_for_input")
	}
}

func TestHubAgentPhaseActivity_EmptyAll(t *testing.T) {
	// When all fields are empty, returns empty
	phase, activity := hubAgentPhaseActivity("", "", "")
	if phase != "" {
		t.Errorf("phase = %q, want empty", phase)
	}
	if activity != "" {
		t.Errorf("activity = %q, want empty", activity)
	}
}

func TestHubAgentToAgentInfo_PhaseFromPhaseField(t *testing.T) {
	// When the Hub returns phase and activity fields directly, use them
	a := hubclient.Agent{
		ID:              "agent-phase",
		Name:            "test-agent",
		Phase:           "running",
		Activity:        "thinking",
		ContainerStatus: "running",
	}
	info := hubAgentToAgentInfo(a)
	if info.Phase != "running" {
		t.Errorf("Phase = %q, want %q", info.Phase, "running")
	}
	if info.Activity != "thinking" {
		t.Errorf("Activity = %q, want %q", info.Activity, "thinking")
	}
}

func TestHubAgentToAgentInfo_PhaseFromStatusFallback(t *testing.T) {
	// When Phase is empty but Status has a value, derive from it
	a := hubclient.Agent{
		ID:     "agent-legacy",
		Name:   "test-agent",
		Status: "running",
	}
	info := hubAgentToAgentInfo(a)
	if info.Phase != "running" {
		t.Errorf("Phase = %q, want %q (derived from Status)", info.Phase, "running")
	}
}

func TestHubAgentToAgentInfo_HarnessConfigFromTopLevel(t *testing.T) {
	// When the Hub returns harnessConfig at the top level, use it directly
	a := hubclient.Agent{
		ID:            tid("agent-1"),
		Name:          "test-agent",
		HarnessConfig: "gemini",
	}
	info := hubAgentToAgentInfo(a)
	if info.HarnessConfig != "gemini" {
		t.Errorf("HarnessConfig = %q, want %q", info.HarnessConfig, "gemini")
	}
}

func TestHubAgentToAgentInfo_HarnessConfigFallbackToAppliedConfig(t *testing.T) {
	// When the Hub does NOT return harnessConfig at the top level (older Hub),
	// fall back to AppliedConfig.HarnessConfig
	a := hubclient.Agent{
		ID:   "agent-2",
		Name: "test-agent-2",
		AppliedConfig: &hubclient.AgentConfig{
			HarnessConfig: "claude",
		},
	}
	info := hubAgentToAgentInfo(a)
	if info.HarnessConfig != "claude" {
		t.Errorf("HarnessConfig = %q, want %q (should fall back to AppliedConfig.HarnessConfig)", info.HarnessConfig, "claude")
	}
}

func TestHubAgentToAgentInfo_ModelAndHubContentHashes(t *testing.T) {
	a := hubclient.Agent{
		ID:       "agent-3",
		Slug:     "worker-3",
		Name:     "worker-3",
		Template: "developer",
		AppliedConfig: &hubclient.AgentConfig{
			Model:             "claude-opus-4-6",
			TemplateHash:      "sha256:1111111111111111111111111111111111111111111111111111111111111111",
			HarnessConfigHash: "sha256:2222222222222222222222222222222222222222222222222222222222222222",
			HarnessConfig:     "claude",
		},
	}
	info := hubAgentToAgentInfo(a)
	assert.Equal(t, "claude-opus-4-6", info.Model)
	assert.Equal(t, "sha256:1111111111111111111111111111111111111111111111111111111111111111", info.TemplateContentHash)
	assert.Equal(t, "sha256:2222222222222222222222222222222222222222222222222222222222222222", info.HarnessConfigContentHash)
	// Broker cache-dir hash and local revision stay untouched.
	assert.Empty(t, info.TemplateHash)
	assert.Empty(t, info.HarnessConfigRevision)

	// Verify JSON serialization via displayAgents emits the exact keys.
	prev := outputFormat
	outputFormat = "json"
	t.Cleanup(func() { outputFormat = prev })

	var err error
	out := captureStdout(t, func() { err = displayAgents([]api.AgentInfo{info}, false) })
	require.NoError(t, err)

	var raw []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &raw), out)
	require.Len(t, raw, 1)
	assert.Equal(t, "claude-opus-4-6", raw[0]["model"])
	assert.Equal(t, "sha256:1111111111111111111111111111111111111111111111111111111111111111", raw[0]["templateContentHash"])
	assert.Equal(t, "sha256:2222222222222222222222222222222222222222222222222222222222222222", raw[0]["harnessConfigContentHash"])
	_, hasCacheHash := raw[0]["templateHash"]
	assert.False(t, hasCacheHash, "templateHash (broker cache key) must remain omitted when unset")
}

func TestHubAgentToAgentInfo_ProfileFromAppliedConfig(t *testing.T) {
	withProfile := hubAgentToAgentInfo(hubclient.Agent{
		ID:   "agent-profile-1",
		Slug: "legacy-worker",
		Name: "legacy-worker",
		AppliedConfig: &hubclient.AgentConfig{
			Profile: "legacy-k8s",
		},
	})
	assert.Equal(t, "legacy-k8s", withProfile.Profile)

	emptyProfile := hubAgentToAgentInfo(hubclient.Agent{
		ID:            "agent-profile-2",
		Slug:          "flat-worker",
		Name:          "flat-worker",
		AppliedConfig: &hubclient.AgentConfig{},
	})
	assert.Empty(t, emptyProfile.Profile)

	nilAppliedConfig := hubAgentToAgentInfo(hubclient.Agent{
		ID:   "agent-profile-3",
		Slug: "minimal-worker",
		Name: "minimal-worker",
	})
	assert.Empty(t, nilAppliedConfig.Profile)

	// Verify list JSON serialization via displayAgents emits "profile" when
	// populated and omits it when empty.
	prev := outputFormat
	outputFormat = "json"
	t.Cleanup(func() { outputFormat = prev })

	var err error
	out := captureStdout(t, func() {
		err = displayAgents([]api.AgentInfo{withProfile, emptyProfile, nilAppliedConfig}, false)
	})
	require.NoError(t, err)

	var raw []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &raw), out)
	require.Len(t, raw, 3)
	assert.Equal(t, "legacy-k8s", raw[0]["profile"])
	_, hasEmptyProfile := raw[1]["profile"]
	assert.False(t, hasEmptyProfile, "profile must be omitted in JSON when AppliedConfig.Profile is empty")
	_, hasNilProfile := raw[2]["profile"]
	assert.False(t, hasNilProfile, "profile must be omitted in JSON when AppliedConfig is nil")
}

func TestExitReasonPhaseLabel(t *testing.T) {
	assert.Equal(t, "halted (preempted)", exitReasonPhaseLabel("halted", "preempted"))
	assert.Equal(t, "halted (out of memory)", exitReasonPhaseLabel("halted", "oom_killed"))
	assert.Equal(t, "halted (unknown)", exitReasonPhaseLabel("halted", "evil\x1b[2J"), "only fixed labels are shown")
	assert.Equal(t, "halted (unknown)", exitReasonPhaseLabel("halted", ""))
	assert.Equal(t, "error (crashed)", exitReasonPhaseLabel("error", "crashed"))
	assert.Equal(t, "error (out of memory)", exitReasonPhaseLabel("error", "oom_killed"))
	assert.Equal(t, "error (unknown)", exitReasonPhaseLabel("error", "evil\x1b[2J"), "only fixed labels are shown")
	assert.Equal(t, "error", exitReasonPhaseLabel("error", ""), "an init failure records no exit reason")
	assert.Equal(t, "stopped", exitReasonPhaseLabel("stopped", "preempted"), "only halted and error show their reason")
}

func TestDisplayAgents_HubErrorShowsExitReason(t *testing.T) {
	prev := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prev })

	code := 1
	info := hubAgentToAgentInfo(hubclient.Agent{Slug: "crashed-agent", Phase: "error", ExitReason: "crashed", ExitCode: &code,
		Message: "Agent crashed with exit code 1: Error: invalid flag"})

	var err error
	out := captureStdout(t, func() { err = displayAgents([]api.AgentInfo{info}, false) })
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2, out)
	assert.Contains(t, lines[1], "error (crashed)")
}

func TestDisplayAgents_HubHaltedShowsReason(t *testing.T) {
	prev := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prev })

	code := 143
	info := hubAgentToAgentInfo(hubclient.Agent{Slug: "halted-agent", Phase: "halted", ExitReason: "preempted", ExitCode: &code})
	assert.Equal(t, "preempted", info.ExitReason)
	require.NotNil(t, info.ExitCode)
	assert.Equal(t, 143, *info.ExitCode)

	var err error
	out := captureStdout(t, func() { err = displayAgents([]api.AgentInfo{info}, false) })
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2, out)
	assert.Contains(t, lines[1], "halted (preempted)")
}

func TestSuspendedPhaseLabel(t *testing.T) {
	assert.Equal(t, "suspended (idle)", suspendedPhaseLabel("suspended", "idle"))
	assert.Equal(t, "suspended (stalled)", suspendedPhaseLabel("suspended", "stalled"))
	assert.Equal(t, "suspended (user)", suspendedPhaseLabel("suspended", "user"))
	assert.Equal(t, "suspended (self)", suspendedPhaseLabel("suspended", "self"))
	assert.Equal(t, "suspended · completed (idle)", suspendedPhaseLabel("suspended · completed", "idle"))
	assert.Equal(t, "suspended · completed (self)", suspendedPhaseLabel("suspended · completed", "self"))
	assert.Equal(t, "suspended · idle (idle)", suspendedPhaseLabel("suspended · idle", "idle"))
	assert.Equal(t, "suspended · completed (stalled)", suspendedPhaseLabel("suspended · completed", "stalled"))
	assert.Equal(t, "suspended · harness error (user)", suspendedPhaseLabel("suspended · harness error", "user"))
	assert.Equal(t, "suspended · completed", suspendedPhaseLabel("suspended · completed", ""), "retained activity with no reason")
	assert.Equal(t, "suspended · completed", suspendedPhaseLabel("suspended · completed", "evil\x1b[2J"), "retained activity ignores unknown reason")
	assert.Equal(t, "suspended", suspendedPhaseLabel("suspended", ""), "no reason recorded")
	assert.Equal(t, "suspended", suspendedPhaseLabel("suspended", "evil\x1b[2J"), "only known reasons are shown")
	assert.Equal(t, "running", suspendedPhaseLabel("running", "idle"), "only suspended shows its reason")
}

func TestDisplayAgents_HubSuspendedShowsReason(t *testing.T) {
	prev := outputFormat
	outputFormat = ""
	t.Cleanup(func() { outputFormat = prev })

	info := hubAgentToAgentInfo(hubclient.Agent{Slug: "idle-agent", Phase: "suspended", SuspendReason: "idle"})
	assert.Equal(t, "idle", info.SuspendReason)

	var err error
	out := captureStdout(t, func() { err = displayAgents([]api.AgentInfo{info}, false) })
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2, out)
	assert.Contains(t, lines[1], "suspended (idle)")
}

func TestHaltedPhaseDecisions(t *testing.T) {
	done, err := launchOutcome("a", &hubclient.Agent{Phase: "halted"}, "")
	assert.True(t, done)
	assert.Error(t, err, "a launch that ends halted failed")
}

func TestFilterRunningAgents(t *testing.T) {
	agents := []api.AgentInfo{
		{Name: "running-agent", Phase: "running"},
		{Name: "stopped-agent", Phase: "stopped"},
		{Name: "error-agent", Phase: "error"},
		{Name: "halted-agent", Phase: "halted"},
		{Name: "starting-agent", Phase: "starting"},
		{Name: "created-agent", Phase: "created"},
		{Name: "provisioning-agent", Phase: "provisioning"},
		{Name: "unknown-agent", Phase: "unknown"},
		{Name: "empty-phase-agent", Phase: ""},
	}

	filtered := filterRunningAgents(agents)

	// Should exclude stopped, error and halted, keep everything else
	expected := map[string]bool{
		"running-agent":      true,
		"starting-agent":     true,
		"created-agent":      true,
		"provisioning-agent": true,
		"unknown-agent":      true,
		"empty-phase-agent":  true,
	}

	if len(filtered) != len(expected) {
		t.Fatalf("expected %d agents, got %d", len(expected), len(filtered))
	}
	for _, a := range filtered {
		if !expected[a.Name] {
			t.Errorf("unexpected agent in filtered list: %s (phase=%s)", a.Name, a.Phase)
		}
	}
}

func TestDisplayAgentsRunningFlag(t *testing.T) {
	agents := []api.AgentInfo{
		{
			Name:            "active-agent",
			Template:        "default",
			Runtime:         "docker",
			Project:         "my-project",
			Phase:           "running",
			ContainerStatus: "Up 1 hour",
		},
		{
			Name:            "stopped-agent",
			Template:        "default",
			Runtime:         "docker",
			Project:         "my-project",
			Phase:           "stopped",
			ContainerStatus: "Exited",
		},
	}

	listRunning = true
	defer func() { listRunning = false }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	if !strings.Contains(output, "active-agent") {
		t.Errorf("output should contain running agent 'active-agent': %s", output)
	}
	if strings.Contains(output, "stopped-agent") {
		t.Errorf("output should NOT contain stopped agent 'stopped-agent': %s", output)
	}
}

// TestDisplayAgentsStartingPhase (ptone/scion#4756): an agent whose runtime
// reports Phase and ContainerStatus "starting" is shown as starting in the
// table (via hubAgentToAgentInfo), and --running keeps it.
func TestDisplayAgentsStartingPhase(t *testing.T) {
	hub := hubAgentToAgentInfo(hubclient.Agent{
		ID:              "agent-starting-hub",
		Name:            "starting-hub",
		Template:        "default",
		Phase:           "starting",
		ContainerStatus: "starting",
	})
	if hub.Phase != "starting" || hub.Activity != "" {
		t.Fatalf("hubAgentToAgentInfo phase/activity = %q/%q, want starting/empty", hub.Phase, hub.Activity)
	}
	// Fill the columns left of CONTAINER so the row splits into fields
	// that line up with the header.
	hub.Runtime = "cloudrun-sandbox"
	hub.Project = "my-project"
	hub.RuntimeBrokerName = "broker-1"

	listRunning = true
	defer func() { listRunning = false }()

	for _, tc := range []struct {
		name  string
		agent api.AgentInfo
	}{
		{name: "hub", agent: hub},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := os.Stdout
			r, w, _ := os.Pipe()
			os.Stdout = w

			prevWide := listWide
			listWide = true
			t.Cleanup(func() { listWide = prevWide })

			err := displayAgents([]api.AgentInfo{tc.agent}, false)
			_ = w.Close()
			os.Stdout = old
			if err != nil {
				t.Fatalf("displayAgents returned error: %v", err)
			}

			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r)
			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			if len(lines) != 2 {
				t.Fatalf("expected header + 1 agent row, got %d lines: %s", len(lines), buf.String())
			}
			header, row := strings.Fields(lines[0]), strings.Fields(lines[1])
			// col maps header words to row fields by position: every column
			// up to CONTAINER is one non-empty word; LAST ACTIVITY is
			// multi-word and must stay last.
			col := func(name string) string {
				for i, h := range header {
					if h == name && i < len(row) {
						return row[i]
					}
				}
				return ""
			}
			if row[0] != tc.agent.Name {
				t.Errorf("NAME = %q, want %q: %s", row[0], tc.agent.Name, lines[1])
			}
			if got := col("PHASE"); got != "starting" {
				t.Errorf("PHASE = %q, want starting: %s", got, lines[1])
			}
			if got := col("CONTAINER"); got != "starting" {
				t.Errorf("CONTAINER = %q, want starting: %s", got, lines[1])
			}
		})
	}
}

func TestHubAgentToAgentInfo_HarnessConfigTopLevelTakesPrecedence(t *testing.T) {
	// When both are set, top-level harnessConfig takes precedence
	a := hubclient.Agent{
		ID:            "agent-3",
		Name:          "test-agent-3",
		HarnessConfig: "gemini",
		AppliedConfig: &hubclient.AgentConfig{
			HarnessConfig: "claude",
		},
	}
	info := hubAgentToAgentInfo(a)
	if info.HarnessConfig != "gemini" {
		t.Errorf("HarnessConfig = %q, want %q (top-level should take precedence)", info.HarnessConfig, "gemini")
	}
}

func TestFilterAgentsByPhase(t *testing.T) {
	agents := []api.AgentInfo{
		{Name: "running-1", Phase: "running", Template: "default", Runtime: "docker", Project: "p"},
		{Name: "stopped-1", Phase: "stopped", Template: "default", Runtime: "docker", Project: "p"},
		{Name: "running-2", Phase: "running", Template: "claude", Runtime: "docker", Project: "p"},
		{Name: "error-1", Phase: "error", Template: "default", Runtime: "docker", Project: "p"},
	}

	filterPhase = "running"
	defer func() { filterPhase = "" }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	if !strings.Contains(output, "running-1") {
		t.Errorf("output should contain 'running-1': %s", output)
	}
	if !strings.Contains(output, "running-2") {
		t.Errorf("output should contain 'running-2': %s", output)
	}
	if strings.Contains(output, "stopped-1") {
		t.Errorf("output should NOT contain 'stopped-1': %s", output)
	}
	if strings.Contains(output, "error-1") {
		t.Errorf("output should NOT contain 'error-1': %s", output)
	}
}

func TestFilterAgentsByActivity(t *testing.T) {
	agents := []api.AgentInfo{
		{Name: "thinking-agent", Phase: "running", Activity: "thinking", Template: "default", Runtime: "docker", Project: "p"},
		{Name: "waiting-agent", Phase: "running", Activity: "waiting_for_input", Template: "default", Runtime: "docker", Project: "p"},
		{Name: "no-activity", Phase: "stopped", Template: "default", Runtime: "docker", Project: "p"},
	}

	filterActivity = "thinking"
	defer func() { filterActivity = "" }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	if !strings.Contains(output, "thinking-agent") {
		t.Errorf("output should contain 'thinking-agent': %s", output)
	}
	if strings.Contains(output, "waiting-agent") {
		t.Errorf("output should NOT contain 'waiting-agent': %s", output)
	}
	if strings.Contains(output, "no-activity") {
		t.Errorf("output should NOT contain 'no-activity': %s", output)
	}
}

// scion list shows an idle agent as idle and filters on --activity idle;
// a legacy status string "idle" maps to running/idle.
func TestDisplayAgents_Idle(t *testing.T) {
	phase, activity := hubAgentPhaseActivity("", "", "idle")
	if phase != "running" || activity != "idle" {
		t.Errorf("hubAgentPhaseActivity(status idle) = %q/%q, want running/idle", phase, activity)
	}

	agents := []api.AgentInfo{
		{Name: "idle-agent", Phase: "running", Activity: "idle", Template: "default", Runtime: "docker", Project: "p", LastActivityEvent: time.Now()},
		{Name: "blocked-agent", Phase: "running", Activity: "blocked", Template: "default", Runtime: "docker", Project: "p"},
	}
	filterActivity = "idle"
	defer func() { filterActivity = "" }()

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("failed to create pipe: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	err = displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old
	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()
	if !strings.Contains(output, "idle-agent") || !strings.Contains(output, "idle, just now") {
		t.Errorf("output should list idle-agent as idle: %s", output)
	}
	if strings.Contains(output, "blocked-agent") {
		t.Errorf("output should NOT contain 'blocked-agent': %s", output)
	}
}

func TestFilterAgentsByTemplate(t *testing.T) {
	agents := []api.AgentInfo{
		{Name: "claude-agent", Phase: "running", Template: "claude", Runtime: "docker", Project: "p"},
		{Name: "gemini-agent", Phase: "running", Template: "gemini", Runtime: "docker", Project: "p"},
	}

	filterTemplate = "claude"
	defer func() { filterTemplate = "" }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	if !strings.Contains(output, "claude-agent") {
		t.Errorf("output should contain 'claude-agent': %s", output)
	}
	if strings.Contains(output, "gemini-agent") {
		t.Errorf("output should NOT contain 'gemini-agent': %s", output)
	}
}

func TestFilterAgentsCombined(t *testing.T) {
	agents := []api.AgentInfo{
		{Name: "match", Phase: "running", Activity: "thinking", Template: "claude", Runtime: "docker", Project: "p"},
		{Name: "wrong-phase", Phase: "stopped", Activity: "thinking", Template: "claude", Runtime: "docker", Project: "p"},
		{Name: "wrong-activity", Phase: "running", Activity: "executing", Template: "claude", Runtime: "docker", Project: "p"},
		{Name: "wrong-template", Phase: "running", Activity: "thinking", Template: "gemini", Runtime: "docker", Project: "p"},
	}

	filterPhase = "running"
	filterActivity = "thinking"
	filterTemplate = "claude"
	defer func() { filterPhase = ""; filterActivity = ""; filterTemplate = "" }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines (header + 1 agent), got %d: %s", len(lines), output)
	}
	if !strings.Contains(lines[1], "match") {
		t.Errorf("only 'match' agent should appear: %s", lines[1])
	}
}

func TestSortAgentsByName(t *testing.T) {
	agents := []api.AgentInfo{
		{Name: "charlie", Template: "default", Runtime: "docker", Project: "p", Phase: "running"},
		{Name: "alice", Template: "default", Runtime: "docker", Project: "p", Phase: "running"},
		{Name: "bob", Template: "default", Runtime: "docker", Project: "p", Phase: "running"},
	}

	sortField = "name"
	defer func() { sortField = "" }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 4 {
		t.Fatalf("expected 4 lines, got %d: %s", len(lines), output)
	}
	if !strings.Contains(lines[1], "alice") {
		t.Errorf("first agent should be 'alice': %s", lines[1])
	}
	if !strings.Contains(lines[2], "bob") {
		t.Errorf("second agent should be 'bob': %s", lines[2])
	}
	if !strings.Contains(lines[3], "charlie") {
		t.Errorf("third agent should be 'charlie': %s", lines[3])
	}
}

func TestSortAgentsByCreated(t *testing.T) {
	now := time.Now()
	agents := []api.AgentInfo{
		{Name: "oldest", Template: "default", Runtime: "docker", Project: "p", Phase: "running", Created: now.Add(-3 * time.Hour)},
		{Name: "newest", Template: "default", Runtime: "docker", Project: "p", Phase: "running", Created: now.Add(-1 * time.Hour)},
		{Name: "middle", Template: "default", Runtime: "docker", Project: "p", Phase: "running", Created: now.Add(-2 * time.Hour)},
	}

	sortField = "created"
	defer func() { sortField = "" }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 4 {
		t.Fatalf("expected 4 lines, got %d: %s", len(lines), output)
	}
	// Timestamps default to descending (newest first)
	if !strings.Contains(lines[1], "newest") {
		t.Errorf("first agent should be 'newest': %s", lines[1])
	}
	if !strings.Contains(lines[2], "middle") {
		t.Errorf("second agent should be 'middle': %s", lines[2])
	}
	if !strings.Contains(lines[3], "oldest") {
		t.Errorf("third agent should be 'oldest': %s", lines[3])
	}
}

func TestSortAgentsReverse(t *testing.T) {
	now := time.Now()
	agents := []api.AgentInfo{
		{Name: "oldest", Template: "default", Runtime: "docker", Project: "p", Phase: "running", Created: now.Add(-3 * time.Hour)},
		{Name: "newest", Template: "default", Runtime: "docker", Project: "p", Phase: "running", Created: now.Add(-1 * time.Hour)},
		{Name: "middle", Template: "default", Runtime: "docker", Project: "p", Phase: "running", Created: now.Add(-2 * time.Hour)},
	}

	sortField = "created"
	sortReverse = true
	defer func() { sortField = ""; sortReverse = false }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 4 {
		t.Fatalf("expected 4 lines, got %d: %s", len(lines), output)
	}
	// --reverse on timestamp: ascending (oldest first)
	if !strings.Contains(lines[1], "oldest") {
		t.Errorf("first agent should be 'oldest': %s", lines[1])
	}
	if !strings.Contains(lines[2], "middle") {
		t.Errorf("second agent should be 'middle': %s", lines[2])
	}
	if !strings.Contains(lines[3], "newest") {
		t.Errorf("third agent should be 'newest': %s", lines[3])
	}
}

func TestDisplayAgentsFilteredEmpty(t *testing.T) {
	agents := []api.AgentInfo{
		{Name: "running-agent", Phase: "running", Template: "default", Runtime: "docker", Project: "p"},
	}

	filterPhase = "error"
	defer func() { filterPhase = "" }()

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)
	_ = w.Close()
	os.Stdout = old

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	output := buf.String()

	if !strings.Contains(output, "No active agents") {
		t.Errorf("expected empty message when filter matches nothing, got: %s", output)
	}
	if strings.Contains(output, "running-agent") {
		t.Errorf("output should NOT contain filtered-out agent: %s", output)
	}
}

func TestValidateListFlags(t *testing.T) {
	tests := []struct {
		name       string
		phase      string
		activity   string
		sort       string
		wantErr    bool
		errContain string
	}{
		{"valid phase", "running", "", "", false, ""},
		{"valid activity", "", "thinking", "", false, ""},
		{"valid sort", "", "", "name", false, ""},
		{"invalid phase", "bogus", "", "", true, "invalid phase"},
		{"invalid activity", "", "bogus", "", true, "invalid activity"},
		{"invalid sort", "", "", "bogus", true, "invalid sort field"},
		{"all empty", "", "", "", false, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filterPhase = tt.phase
			filterActivity = tt.activity
			sortField = tt.sort
			defer func() { filterPhase = ""; filterActivity = ""; sortField = "" }()

			err := validateListFlags()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.errContain) {
					t.Errorf("error %q should contain %q", err.Error(), tt.errContain)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateListFlagsNegativeCount(t *testing.T) {
	oldListCount := listCount
	listCount = -5
	defer func() { listCount = oldListCount }()

	err := validateListFlags()
	if err == nil {
		t.Fatal("expected error for negative --count, got nil")
	}
	if !strings.Contains(err.Error(), "non-negative") {
		t.Errorf("error %q should mention non-negative", err.Error())
	}
}

// TestListCmd_Args_RejectsPositionalArguments covers: `scion list
// --descendants foo` (space, not "=") must not silently drop "foo" as an
// ignored positional argument. Because
// --descendants has NoOptDefVal, the flag consumes no value without "=", so
// "foo" would otherwise parse as a positional arg that listCmd's RunE never
// reads — the command would then run with --descendants inferring the
// caller instead of naming "foo", a silent wrong answer rather than a
// visible error.
func TestListCmd_Args_RejectsPositionalArguments(t *testing.T) {
	require.NotNil(t, listCmd.Args, "listCmd must validate positional arguments")

	err := listCmd.Args(listCmd, []string{"foo"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--descendants=")

	assert.NoError(t, listCmd.Args(listCmd, nil), "no positional args must still be accepted")
	assert.NoError(t, listCmd.Args(listCmd, []string{}), "an empty args slice must still be accepted")
}

func TestListCountFlag(t *testing.T) {
	var receivedLimit string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedLimit = r.URL.Query().Get("limit")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"agents": [], "totalCount": 0}`))
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	if err != nil {
		t.Fatalf("hubclient.New failed: %v", err)
	}

	hubCtx := &HubContext{Client: client, Endpoint: server.URL}

	// Save and restore global flags
	oldListAll := listAll
	oldListCount := listCount
	oldOutputFormat := outputFormat
	listAll = true // avoid project ID lookup
	listCount = 10
	outputFormat = ""
	defer func() {
		listAll = oldListAll
		listCount = oldListCount
		outputFormat = oldOutputFormat
	}()

	// Capture stdout (displayAgents writes there)
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err = listAgentsViaHub(hubCtx)

	_ = w.Close()
	os.Stdout = oldStdout
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)

	if err != nil {
		t.Fatalf("listAgentsViaHub returned error: %v", err)
	}

	if receivedLimit != "10" {
		t.Errorf("expected limit=10 in API request, got limit=%q", receivedLimit)
	}
}

func TestListTruncationWarning(t *testing.T) {
	// Server returns 2 agents but totalCount=5, indicating truncation
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]interface{}{
			"agents": []map[string]interface{}{
				{"id": "a1", "name": "agent-1", "phase": "running"},
				{"id": "a2", "name": "agent-2", "phase": "running"},
			},
			"totalCount": 5,
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	if err != nil {
		t.Fatalf("hubclient.New failed: %v", err)
	}

	hubCtx := &HubContext{Client: client, Endpoint: server.URL}

	// Save and restore global flags
	oldListAll := listAll
	oldListCount := listCount
	oldOutputFormat := outputFormat
	listAll = true
	listCount = 0
	outputFormat = ""
	defer func() {
		listAll = oldListAll
		listCount = oldListCount
		outputFormat = oldOutputFormat
	}()

	// Capture stderr for the truncation warning
	oldStderr := os.Stderr
	stderrR, stderrW, _ := os.Pipe()
	os.Stderr = stderrW

	// Capture stdout (displayAgents writes table output there)
	oldStdout := os.Stdout
	stdoutR, stdoutW, _ := os.Pipe()
	os.Stdout = stdoutW

	err = listAgentsViaHub(hubCtx)

	_ = stderrW.Close()
	_ = stdoutW.Close()
	os.Stderr = oldStderr
	os.Stdout = oldStdout

	var stderrBuf bytes.Buffer
	_, _ = stderrBuf.ReadFrom(stderrR)
	// drain stdout
	var stdoutBuf bytes.Buffer
	_, _ = stdoutBuf.ReadFrom(stdoutR)

	if err != nil {
		t.Fatalf("listAgentsViaHub returned error: %v", err)
	}

	stderrOutput := stderrBuf.String()
	expectedWarning := fmt.Sprintf("Warning: showing %d of %d agents. Use --count %d to see all.", 2, 5, 5)
	if !strings.Contains(stderrOutput, expectedWarning) {
		t.Errorf("expected truncation warning %q in stderr, got: %q", expectedWarning, stderrOutput)
	}
}

func TestListJSONAlwaysBareArray(t *testing.T) {
	agents := []api.AgentInfo{
		{Name: "agent-1", Phase: "running", Template: "default", Runtime: "docker", Project: "p", ProjectID: "p-id", ProjectPath: "/p/path"},
		{Name: "agent-2", Phase: "running", Template: "default", Runtime: "docker", Project: "p", ProjectID: "p-id", ProjectPath: "/p/path"},
	}

	// Save and restore global flags
	oldOutputFormat := outputFormat
	outputFormat = "json"
	defer func() { outputFormat = oldOutputFormat }()

	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	err := displayAgents(agents, false)

	_ = w.Close()
	os.Stdout = oldStdout

	if err != nil {
		t.Fatalf("displayAgents returned error: %v", err)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)

	// JSON output must always be a bare array, never an envelope
	output := strings.TrimSpace(buf.String())
	if !strings.HasPrefix(output, "[") {
		t.Errorf("expected bare JSON array, got: %s", output)
	}

	var arr []api.AgentInfo
	if err := json.Unmarshal(buf.Bytes(), &arr); err != nil {
		t.Fatalf("failed to decode bare JSON array: %v\noutput: %s", err, buf.String())
	}
	if len(arr) != 2 {
		t.Errorf("expected 2 agents in array, got %d", len(arr))
	}

	// The output must carry the canonical project fields and must not carry
	// any legacy grove key.
	var raw []map[string]interface{}
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatalf("failed to decode raw JSON array: %v\noutput: %s", err, buf.String())
	}
	for i, entry := range raw {
		if entry["project"] != "p" {
			t.Errorf("entry %d: project = %v, want %q", i, entry["project"], "p")
		}
		if entry["projectId"] != "p-id" {
			t.Errorf("entry %d: projectId = %v, want %q", i, entry["projectId"], "p-id")
		}
		if entry["projectPath"] != "/p/path" {
			t.Errorf("entry %d: projectPath = %v, want %q", i, entry["projectPath"], "/p/path")
		}
		for _, legacyKey := range []string{"grove", "groveId", "grovePath"} {
			if _, ok := entry[legacyKey]; ok {
				t.Errorf("entry %d: legacy key %q present in JSON output, want absent: %v", i, legacyKey, entry[legacyKey])
			}
		}
	}
}

// ---------------------------------------------------------------------------
// ptone/scion#2146: --owner/--broker/--harness attribute filters and the
// --descendants/--ancestors relationship filters.
// ---------------------------------------------------------------------------

func TestListCmd_RelationshipFlagsNoOptDefVal(t *testing.T) {
	for _, name := range []string{"descendants", "ancestors", "lineage"} {
		f := listCmd.Flags().Lookup(name)
		require.NotNilf(t, f, "list command should have a --%s flag", name)
		assert.Equalf(t, scopeInferSentinel, f.NoOptDefVal,
			"--%s should have NoOptDefVal set to the sentinel so bare usage works", name)
	}
}

func TestListCmd_FlagUsagesClean(t *testing.T) {
	usages := listCmd.Flags().FlagUsages()
	assert.NotContains(t, usages, "\x00", "FlagUsages must not contain NUL bytes")
	assert.Contains(t, usages, `--descendants string[="<inferred>"]`)
	assert.Contains(t, usages, `--ancestors string[="<inferred>"]`)
	assert.Contains(t, usages, `--lineage string[="<inferred>"]`)
}

func TestListCmd_RelationshipFlagParsing_BareAndExplicit(t *testing.T) {
	for _, flagName := range []string{"descendants", "ancestors", "lineage"} {
		t.Run("bare --"+flagName, func(t *testing.T) {
			t.Setenv("SCION_CLI_MODE", "agent")
			t.Setenv("SCION_AGENT_ID", "agent-self-123")
			var val string
			c := &cobra.Command{Use: "test"}
			c.Flags().StringVar(&val, flagName, "", "")
			c.Flags().Lookup(flagName).NoOptDefVal = scopeInferSentinel
			require.NoError(t, c.ParseFlags([]string{"--" + flagName}))
			assert.Equal(t, scopeInferSentinel, val)

			agentRef, userID, err := resolveRelationshipReference(context.Background(), nil, val)
			require.NoError(t, err)
			assert.Equal(t, "agent-self-123", agentRef)
			assert.Empty(t, userID)
		})

		t.Run("explicit --"+flagName+"=value", func(t *testing.T) {
			var val string
			c := &cobra.Command{Use: "test"}
			c.Flags().StringVar(&val, flagName, "", "")
			c.Flags().Lookup(flagName).NoOptDefVal = scopeInferSentinel
			require.NoError(t, c.ParseFlags([]string{"--" + flagName + "=target-agent"}))
			assert.Equal(t, "target-agent", val)

			agentRef, userID, err := resolveRelationshipReference(context.Background(), nil, val)
			require.NoError(t, err)
			assert.Equal(t, "target-agent", agentRef)
			assert.Empty(t, userID)
		})
	}
}

func TestListCmd_RelationshipFlagsMutuallyExclusive(t *testing.T) {
	tests := [][2]string{
		{"descendants", "ancestors"},
		{"descendants", "lineage"},
		{"ancestors", "lineage"},
	}
	for _, pair := range tests {
		t.Run(pair[0]+"+"+pair[1], func(t *testing.T) {
			require.NoError(t, listCmd.Flags().Set(pair[0], "agent-a"))
			require.NoError(t, listCmd.Flags().Set(pair[1], "agent-b"))
			defer func() {
				for _, name := range []string{"descendants", "ancestors", "lineage"} {
					_ = listCmd.Flags().Set(name, "")
					listCmd.Flags().Lookup(name).Changed = false
				}
			}()

			err := listCmd.ValidateFlagGroups()
			require.Errorf(t, err, "--%s and --%s together must be rejected", pair[0], pair[1])
			assert.Contains(t, err.Error(), pair[0])
			assert.Contains(t, err.Error(), pair[1])
		})
	}
}

func TestResolveRelationshipReference(t *testing.T) {
	const meID = "99999999-9999-9999-9999-999999999999"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/me" {
			_ = json.NewEncoder(w).Encode(hubclient.User{ID: meID, Email: "me@example.com"})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	tests := []struct {
		name        string
		flagValue   string
		cliMode     string
		agentID     string
		wantAgentID string
		wantUserID  string
		wantErr     string
	}{
		{
			name:        "explicit value is always an agent reference, regardless of mode",
			flagValue:   "some-agent",
			cliMode:     "",
			wantAgentID: "some-agent",
		},
		{
			name:        "explicit value in agent mode is still an agent reference",
			flagValue:   "some-agent",
			cliMode:     "agent",
			agentID:     "self-id",
			wantAgentID: "some-agent",
		},
		{
			name:        "bare flag in agent mode resolves to the calling agent via SCION_AGENT_ID",
			flagValue:   scopeInferSentinel,
			cliMode:     "agent",
			agentID:     "agent-self-id",
			wantAgentID: "agent-self-id",
		},
		{
			name:      "bare flag in agent mode with no SCION_AGENT_ID errors",
			flagValue: scopeInferSentinel,
			cliMode:   "agent",
			agentID:   "",
			wantErr:   "SCION_AGENT_ID is not set",
		},
		{
			name:       "bare flag in human mode resolves to the calling user",
			flagValue:  scopeInferSentinel,
			cliMode:    "",
			wantUserID: meID,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SCION_CLI_MODE", tt.cliMode)
			t.Setenv("SCION_AGENT_ID", tt.agentID)

			agentRef, userID, err := resolveRelationshipReference(context.Background(), client, tt.flagValue)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantAgentID, agentRef)
			assert.Equal(t, tt.wantUserID, userID)
		})
	}
}

// TestResolveLineageRootID covers ptone/scion#2146: a length-1 Ancestry
// entry is not always a user. It can also be another AGENT's ID, if that
// agent's own Ancestry was itself empty when it created the reference (see
// resolveLineageRootID's doc for the three ways that happens). Only
// resolving what the entry actually names — through the same authorized-list
// mechanism as --descendants/--ancestors, never a bare per-ID fetch — can
// tell the two apart, so this test runs against a real stub Hub rather than
// a purely local table.
func TestResolveLineageRootID(t *testing.T) {
	const ancestryLessCreatorID = "11111111-1111-1111-1111-111111111111"
	// A queried ID that gets back an agent whose ID does NOT match (e.g. a
	// pre-#2146 Hub that ignores `id` and returns an arbitrary agent).
	const mismatchedIDEntry = "22222222-2222-2222-2222-222222222222"
	const unexpectedAgentID = "33333333-3333-3333-3333-333333333333"
	// A queried ID that gets back two elements both claiming that exact ID
	// — should never happen against a real Hub (IDs is a single-element
	// set), but the code must fail loud rather than guess.
	const duplicateMatchEntry = "44444444-4444-4444-4444-444444444444"

	var requestCount int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		if r.URL.Path != "/api/v1/agents" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ids := r.URL.Query()["id"]
		switch {
		case len(ids) == 1 && ids[0] == ancestryLessCreatorID:
			// ancestryLessCreatorID names a real, visible agent — the edge
			// case where a length-1 Ancestry entry is an AGENT, not a user,
			// because its own Ancestry was itself empty when it created the
			// reference below.
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents": []hubclient.Agent{{ID: ancestryLessCreatorID, Slug: "ancestry-less-creator"}},
			})
		case len(ids) == 1 && ids[0] == mismatchedIDEntry:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents": []hubclient.Agent{{ID: unexpectedAgentID, Slug: "unexpected-agent"}},
			})
		case len(ids) == 1 && ids[0] == duplicateMatchEntry:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents": []hubclient.Agent{
					{ID: duplicateMatchEntry, Slug: "dup-1"},
					{ID: duplicateMatchEntry, Slug: "dup-2"},
				},
			})
		default:
			// Any other queried ID (e.g. a plain user ID) names no agent.
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	agentSvc := client.Agents()

	tests := []struct {
		name        string
		id          string
		ancestry    []string
		want        string
		wantNoCalls bool // len 0 and len>=2 must make zero requests
	}{
		{
			name:        "no ancestry: self is root (covers a user reference, which has no Ancestry at all)",
			id:          "self-id",
			want:        "self-id",
			wantNoCalls: true,
		},
		{
			name:     "single ancestry entry naming a user (the common top-level-agent case): parent is a user, so self is root, not the user (ptone/scion#2146 --lineage option (i))",
			id:       "child-id",
			ancestry: []string{"a-user-id"},
			want:     "child-id",
		},
		{
			name:     "single ancestry entry naming an AGENT: root at that agent, not self",
			id:       "child-of-ancestry-less-creator",
			ancestry: []string{ancestryLessCreatorID},
			want:     ancestryLessCreatorID,
		},
		{
			name:        "multi-entry ancestry: the LAST entry is the direct parent, not the topmost ancestor — no lookup needed, since it's guaranteed to be an agent ID by construction",
			id:          "grandchild-id",
			ancestry:    []string{"user-id", "parent-id", "immediate-parent-id"},
			want:        "immediate-parent-id",
			wantNoCalls: true,
		},
		{
			// Guards the exact-ID-match hardening in isAncestryEntryAnAgent,
			// tested directly. Mutation-verified: replacing the ID-equality
			// check with `true` made this case return unexpectedAgentID
			// instead of self, failing.
			name:     "single ancestry entry whose lookup returns a DIFFERENT ID: must not trust it — root at self, not the mismatched agent",
			id:       "child-with-mismatched-lookup",
			ancestry: []string{mismatchedIDEntry},
			want:     "child-with-mismatched-lookup",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requestCount = 0
			got, err := resolveLineageRootID(context.Background(), agentSvc, tt.id, tt.ancestry)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			if tt.wantNoCalls {
				assert.Zero(t, requestCount, "this ancestry length must resolve locally, with no Hub call at all")
			} else {
				assert.Equal(t, 1, requestCount, "a length-1 ancestry must resolve via exactly one authorized-list call")
			}
		})
	}

	// Guards the >1-exact-match branch, tested directly: removing the
	// `found != nil` check makes this case fail. (It does not distinguish
	// the ID-equality mutant; the mismatched-ID case above does.)
	t.Run("single ancestry entry whose lookup returns TWO exact-ID matches: must fail loud, not guess", func(t *testing.T) {
		requestCount = 0
		_, err := resolveLineageRootID(context.Background(), agentSvc, "child-id", []string{duplicateMatchEntry})
		require.Error(t, err)
	})
}

// TestResolveLineageRootID_LookupError covers: a length-1 ancestry's
// authorized-list lookup can fail (a real HTTP/network error, not just a
// zero-result "not an agent" outcome), and that
// must propagate as a wrapped error, not silently root at self — rooting at
// self on an unknown outcome would be indistinguishable from a legitimate
// "it's a user" result, hiding a real failure from the caller.
func TestResolveLineageRootID_LookupError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	agentSvc := client.Agents()

	_, err = resolveLineageRootID(context.Background(), agentSvc, "child-id", []string{"some-ancestor-id"})
	require.Error(t, err)
}

func TestResolveOwnerID(t *testing.T) {
	const meID = "11111111-1111-1111-1111-111111111111"
	const directID = "22222222-2222-2222-2222-222222222222"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(hubclient.User{ID: meID, Email: "me@example.com"})
		case "/api/v1/users/" + directID:
			_ = json.NewEncoder(w).Encode(hubclient.User{ID: directID, Email: "direct@example.com"})
		case "/api/v1/users/by-name", "/api/v1/users/alice", "/api/v1/users/ambiguous", "/api/v1/users/nobody":
			// These are name/email lookups mis-tried as direct IDs — 404 so
			// resolveOwnerID falls back to the search branch below.
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		case "/api/v1/users":
			search := r.URL.Query().Get("search")
			var users []hubclient.User
			switch search {
			case "alice":
				users = []hubclient.User{{ID: "alice-id", Email: "alice@example.com", DisplayName: "Alice"}}
			case "ambiguous":
				users = []hubclient.User{
					{ID: "amb-1", Email: "a1@example.com", DisplayName: "ambiguous"},
					{ID: "amb-2", Email: "a2@example.com", DisplayName: "ambiguous"},
				}
			case "nobody":
				users = nil
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"users": users})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	t.Run("me resolves via auth/me", func(t *testing.T) {
		id, err := resolveOwnerID(context.Background(), client, "me")
		require.NoError(t, err)
		assert.Equal(t, meID, id)
	})

	t.Run("direct ID resolves via Users().Get", func(t *testing.T) {
		id, err := resolveOwnerID(context.Background(), client, directID)
		require.NoError(t, err)
		assert.Equal(t, directID, id)
	})

	t.Run("name/email falls back to search - single match", func(t *testing.T) {
		id, err := resolveOwnerID(context.Background(), client, "alice")
		require.NoError(t, err)
		assert.Equal(t, "alice-id", id)
	})

	t.Run("name/email matching multiple users errors", func(t *testing.T) {
		_, err := resolveOwnerID(context.Background(), client, "ambiguous")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "multiple users")
	})

	t.Run("no matching user errors", func(t *testing.T) {
		_, err := resolveOwnerID(context.Background(), client, "nobody")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no matching user")
	})
}

func TestResolveOwnerID_AgentModeForbidden(t *testing.T) {
	const meID = "11111111-1111-1111-1111-111111111111"
	const targetUserID = "22222222-2222-2222-2222-222222222222"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(hubclient.User{ID: meID, Email: "me@example.com"})
		case r.URL.Path == "/api/v1/users" || strings.HasPrefix(r.URL.Path, "/api/v1/users/"):
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]string{
					"code":    "forbidden",
					"message": "Forbidden",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	t.Run("agent mode passes UUID through on 403", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "agent")
		id, err := resolveOwnerID(context.Background(), client, targetUserID)
		require.NoError(t, err)
		assert.Equal(t, targetUserID, id)
	})

	t.Run("agent mode email returns actionable error on 403", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "agent")
		_, err := resolveOwnerID(context.Background(), client, "alice@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not available to agents")
		assert.Contains(t, err.Error(), "user ID")
		assert.Contains(t, err.Error(), "--owner me")
		assert.NotContains(t, strings.ToLower(err.Error()), "forbidden")
	})

	t.Run("agent mode display name returns actionable error on 403", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "agent")
		_, err := resolveOwnerID(context.Background(), client, "Alice")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not available to agents")
		assert.NotContains(t, strings.ToLower(err.Error()), "forbidden")
	})

	t.Run("agent mode me still resolves via auth/me", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "agent")
		id, err := resolveOwnerID(context.Background(), client, "me")
		require.NoError(t, err)
		assert.Equal(t, meID, id)
	})

	t.Run("human mode email keeps standard forbidden error", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "human")
		_, err := resolveOwnerID(context.Background(), client, "alice@example.com")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to resolve --owner")
		assert.NotContains(t, err.Error(), "not available to agents")
	})
}

func TestAddProjectBrokersJSON_AgentModeSkipsBrokerList(t *testing.T) {
	called := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called++
		if r.URL.Path == "/api/v1/runtime-brokers" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"brokers": []map[string]any{
					{"id": "b1", "name": "broker-1", "status": "online"},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	t.Run("agent mode skips broker list call", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "agent")
		called = 0
		res := map[string]interface{}{}
		addProjectBrokersJSON(context.Background(), client, "proj-1", res)
		assert.Equal(t, 0, called)
		assert.NotContains(t, res, "brokers")
		assert.NotContains(t, res, "brokersError")
	})

	t.Run("agent mode skips broker list call in printProjectBrokers", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "agent")
		called = 0
		printProjectBrokers(context.Background(), client, "proj-1")
		assert.Equal(t, 0, called)
	})

	t.Run("human mode populates brokers", func(t *testing.T) {
		t.Setenv("SCION_CLI_MODE", "human")
		called = 0
		res := map[string]interface{}{}
		addProjectBrokersJSON(context.Background(), client, "proj-1", res)
		assert.Equal(t, 1, called)
		assert.Contains(t, res, "brokers")
		assert.NotContains(t, res, "brokersError")
	})
}

func TestResolveReferenceAgent(t *testing.T) {
	const directID = "33333333-3333-3333-3333-333333333333"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/agents/"+directID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: directID, Slug: "direct-agent", Name: "direct-agent"})
		case strings.HasPrefix(r.URL.Path, "/api/v1/agents/") && r.URL.Path != "/api/v1/agents/":
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
		case r.URL.Path == "/api/v1/agents":
			agents := []hubclient.Agent{
				{ID: "by-slug-id", Slug: "worker", Name: "Worker Display Name"},
				{ID: "ambiguous-1", Slug: "dup-1", Name: "duplicate"},
				{ID: "ambiguous-2", Slug: "dup-2", Name: "duplicate"},
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": agents})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	agentSvc := client.Agents()

	t.Run("resolves directly by ID", func(t *testing.T) {
		a, err := resolveReferenceAgent(context.Background(), agentSvc, directID)
		require.NoError(t, err)
		assert.Equal(t, directID, a.ID)
	})

	t.Run("falls back to slug match", func(t *testing.T) {
		a, err := resolveReferenceAgent(context.Background(), agentSvc, "worker")
		require.NoError(t, err)
		assert.Equal(t, "by-slug-id", a.ID)
	})

	t.Run("falls back to name match", func(t *testing.T) {
		a, err := resolveReferenceAgent(context.Background(), agentSvc, "Worker Display Name")
		require.NoError(t, err)
		assert.Equal(t, "by-slug-id", a.ID)
	})

	t.Run("ambiguous name/slug errors", func(t *testing.T) {
		_, err := resolveReferenceAgent(context.Background(), agentSvc, "duplicate")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "multiple agents")
	})

	t.Run("no match errors", func(t *testing.T) {
		_, err := resolveReferenceAgent(context.Background(), agentSvc, "does-not-exist")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
}

// TestResolveReferenceAgent_FallsBackOn403 covers: many agent identities are
// denied a single-resource GET on any agent other than themselves with a
// plain 403 (verified against a real Hub in
// TestListAgents_ListEndpointResolvesPeerWhenGetIsForbidden,
// pkg/hub/rs2_r1_fixes_test.go), even though the identical agent is visible
// through the authorized list endpoint. Falling through only on 404 would
// make --descendants=<peer> fail outright for exactly the audience (agents
// naming a sibling) it is built for. This test proves the CLIENT-side
// fallback: given a GET that returns 403, resolution must still succeed via
// the list endpoint.
func TestResolveReferenceAgent_FallsBackOn403(t *testing.T) {
	const peerID = "66666666-6666-6666-6666-666666666666"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + peerID:
			// A single-resource GET on a peer is forbidden for this identity
			// (agent.read has no AgentScopes mapping — see
			// TestBypassAgents_LegitimateFlowsStillWork), even though the
			// agent genuinely exists and is listable.
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "forbidden"})
		case "/api/v1/agents":
			// The list endpoint, by contrast, is authorized and includes the
			// peer — whether narrowed by id[] or returned in a bare page.
			ids := r.URL.Query()["id"]
			if len(ids) > 0 {
				assert.Equal(t, []string{peerID}, ids)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents": []hubclient.Agent{{ID: peerID, Slug: "peer-agent", Name: "peer-agent"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	a, err := resolveReferenceAgent(context.Background(), client.Agents(), peerID)
	require.NoError(t, err, "a 403 on GET must fall through to list-based resolution, not fail outright")
	assert.Equal(t, peerID, a.ID)
}

// TestResolveReferenceAgent_UUIDNarrowsViaIDsFilter verifies that once GET
// fails (404 or 403), a UUID-shaped reference is resolved via the id[]
// filter — a single narrowing query — rather than paging through every
// agent to find a name/slug match that could never occur for a UUID input.
func TestResolveReferenceAgent_UUIDNarrowsViaIDsFilter(t *testing.T) {
	const refID = "77777777-7777-7777-7777-777777777777"
	var bareListCalled bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + refID:
			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/agents":
			ids := r.URL.Query()["id"]
			if len(ids) == 0 {
				bareListCalled = true
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
				return
			}
			assert.Equal(t, []string{refID}, ids)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents": []hubclient.Agent{{ID: refID, Slug: "ref-agent", Name: "ref-agent"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	a, err := resolveReferenceAgent(context.Background(), client.Agents(), refID)
	require.NoError(t, err)
	assert.Equal(t, refID, a.ID)
	assert.False(t, bareListCalled, "a UUID reference must resolve via id[], not a full-list page scan")
}

// TestResolveReferenceAgent_UUIDMismatchedIDNotFound covers, tested
// directly: a Hub that ignores the `id` query param (a pre-ptone/scion#2146
// Hub) and hands back an arbitrary agent must not be trusted — the response
// element's ID must actually equal ref.
// Mutation-verified: replacing `resp.Agents[i].ID == ref` with `true` makes
// this case pass instead of erroring (it would wrongly resolve to the
// mismatched agent), so it fails as intended against that mutant.
func TestResolveReferenceAgent_UUIDMismatchedIDNotFound(t *testing.T) {
	const ref = "77777777-7777-7777-7777-777777777777"
	const unexpectedAgentID = "88888888-8888-8888-8888-888888888888"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + ref:
			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/agents":
			assert.Equal(t, []string{ref}, r.URL.Query()["id"])
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents": []hubclient.Agent{{ID: unexpectedAgentID, Slug: "unexpected-agent"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	_, err = resolveReferenceAgent(context.Background(), client.Agents(), ref)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

// TestResolveReferenceAgent_UUIDDuplicateMatchErrors covers: two response
// elements both claiming ID == ref should never happen against a real Hub
// (IDs is a single-element set), but the function must fail loud rather
// than guess which one.
func TestResolveReferenceAgent_UUIDDuplicateMatchErrors(t *testing.T) {
	const ref = "99999999-9999-9999-9999-999999999999"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + ref:
			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/agents":
			assert.Equal(t, []string{ref}, r.URL.Query()["id"])
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents": []hubclient.Agent{
					{ID: ref, Slug: "dup-1"},
					{ID: ref, Slug: "dup-2"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	_, err = resolveReferenceAgent(context.Background(), client.Agents(), ref)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "more than one record")
}

// TestResolveReferenceAgent_PagesThroughNameMatches covers: a name/slug
// match must not be missed just because it falls on a later page of the
// authorized list.
func TestResolveReferenceAgent_PagesThroughNameMatches(t *testing.T) {
	const targetID = "88888888-8888-8888-8888-888888888888"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/target-name":
			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/agents":
			if r.URL.Query().Get("cursor") == "" {
				// First page: no match, but says there's more.
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"agents":     []hubclient.Agent{{ID: "other-1", Slug: "other-1", Name: "other-1"}},
					"nextCursor": "page-2",
				})
				return
			}
			// Second page: the actual match, no further cursor.
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents": []hubclient.Agent{{ID: targetID, Slug: "target-name", Name: "target-name"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)

	a, err := resolveReferenceAgent(context.Background(), client.Agents(), "target-name")
	require.NoError(t, err, "a match on the second page must not be missed")
	assert.Equal(t, targetID, a.ID)
}

// TestListAgentsViaHub_AttributeFilterQueryParams is an end-to-end wiring
// check: --owner/--broker/--harness resolve and land on the outgoing
// /api/v1/agents request as ownerId/runtimeBrokerId/harnessConfig, combined
// with the existing --phase/--label filters (all via AND, per ptone/scion#2146).
func TestListAgentsViaHub_AttributeFilterQueryParams(t *testing.T) {
	const ownerID = "44444444-4444-4444-4444-444444444444"
	const brokerID = "55555555-5555-5555-5555-555555555555"

	var gotQuery map[string][]string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/users/" + ownerID:
			_ = json.NewEncoder(w).Encode(hubclient.User{ID: ownerID})
		case "/api/v1/runtime-brokers/" + brokerID:
			_ = json.NewEncoder(w).Encode(hubclient.RuntimeBroker{ID: brokerID, Name: "broker-x"})
		case "/api/v1/agents":
			gotQuery = map[string][]string(r.URL.Query())
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL}

	oldListAll, oldOwner, oldBroker, oldHarness, oldPhase, oldOutputFormat :=
		listAll, filterOwner, filterBroker, filterHarness, filterPhase, outputFormat
	listAll = true // avoid project ID lookup
	filterOwner = ownerID
	filterBroker = brokerID
	filterHarness = "claude"
	filterPhase = "running"
	outputFormat = "json"
	defer func() {
		listAll, filterOwner, filterBroker, filterHarness, filterPhase, outputFormat =
			oldListAll, oldOwner, oldBroker, oldHarness, oldPhase, oldOutputFormat
	}()

	_ = captureStdout(t, func() {
		err = listAgentsViaHub(hubCtx)
	})

	require.NoError(t, err)
	require.NotNil(t, gotQuery, "the /api/v1/agents request should have been made")
	assert.Equal(t, ownerID, gotQuery["ownerId"][0])
	assert.Equal(t, brokerID, gotQuery["runtimeBrokerId"][0])
	assert.Equal(t, "claude", gotQuery["harnessConfig"][0])
	assert.Equal(t, "running", gotQuery["phase"][0])
}

// TestListAgentsViaHub_DescendantsFlag verifies --descendants=<agent> resolves
// the reference agent and sends its ID as ancestorId on the outgoing request.
func TestListAgentsViaHub_DescendantsFlag(t *testing.T) {
	const refID = "66666666-6666-6666-6666-666666666666"

	var gotAncestorID string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + refID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: refID, Slug: "ref-agent", Name: "ref-agent"})
		case "/api/v1/agents":
			gotAncestorID = r.URL.Query().Get("ancestorId")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL}

	oldListAll, oldDescendants, oldOutputFormat := listAll, filterDescendants, outputFormat
	listAll = true
	filterDescendants = refID
	outputFormat = "json"
	// Explicit, not ambient: the --all/agent-mode/relationship-flag guard
	// reads SCION_CLI_MODE, and this test only cares about
	// resolution mechanics, not mode. Do not rely on the ambient
	// environment defaulting to human mode — inside an agent container it
	// does not.
	t.Setenv("SCION_CLI_MODE", "human")
	defer func() {
		listAll, filterDescendants, outputFormat = oldListAll, oldDescendants, oldOutputFormat
	}()

	_ = captureStdout(t, func() {
		err = listAgentsViaHub(hubCtx)
	})

	require.NoError(t, err)
	assert.Equal(t, refID, gotAncestorID)
}

// TestListAgentsViaHub_AncestorsFlag verifies --ancestors=<agent> resolves the
// reference agent's Ancestry chain and sends it as the id[] relationship
// filter, and that an agent with an empty Ancestry short-circuits to zero
// results without sending an ambiguous empty id[] query.
func TestListAgentsViaHub_AncestorsFlag(t *testing.T) {
	const refID = "77777777-7777-7777-7777-777777777777"
	const emptyRefID = "88888888-8888-8888-8888-888888888888"

	var gotIDs []string
	var agentsCalled bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + refID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: refID, Slug: "ref-agent", Ancestry: []string{"anc-1", "anc-2"}})
		case "/api/v1/agents/" + emptyRefID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: emptyRefID, Slug: "empty-ref-agent"})
		case "/api/v1/agents":
			agentsCalled = true
			gotIDs = r.URL.Query()["id"]
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL}

	oldListAll, oldAncestors, oldOutputFormat := listAll, filterAncestors, outputFormat
	listAll = true
	outputFormat = "json"
	// See TestListAgentsViaHub_DescendantsFlag: explicit, not ambient.
	t.Setenv("SCION_CLI_MODE", "human")
	defer func() {
		listAll, filterAncestors, outputFormat = oldListAll, oldAncestors, oldOutputFormat
	}()

	t.Run("non-empty ancestry is sent as id[] filter", func(t *testing.T) {
		agentsCalled, gotIDs = false, nil
		filterAncestors = refID

		var err error
		_ = captureStdout(t, func() {
			err = listAgentsViaHub(hubCtx)
		})

		require.NoError(t, err)
		assert.True(t, agentsCalled)
		assert.ElementsMatch(t, []string{"anc-1", "anc-2"}, gotIDs)
	})

	t.Run("empty ancestry short-circuits without querying agents", func(t *testing.T) {
		agentsCalled, gotIDs = false, nil
		filterAncestors = emptyRefID

		var err error
		_ = captureStdout(t, func() {
			err = listAgentsViaHub(hubCtx)
		})

		require.NoError(t, err)
		assert.False(t, agentsCalled, "an empty ancestry must not fall through to an unrestricted /api/v1/agents query")
	})
}

// TestListAgentsViaHub_LineageFlag verifies --lineage=<agent> resolves the
// reference agent's direct parent (the last Ancestry entry) and sends it as
// lineageRootId — and that an ancestry-less reference uses itself as the
// root.
func TestListAgentsViaHub_LineageFlag(t *testing.T) {
	const refID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const refProjectID = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	const rootlessRefID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const topLevelRefID = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	const topLevelRefProjectID = "dddddddd-dddd-dddd-dddd-dddddddddddd"
	// A length-1 ancestry whose entry resolves to a visible agent, through
	// the full listAgentsViaHub path.
	const agentParentRefID = "ffffffff-ffff-ffff-ffff-ffffffffffff"
	const agentParentRefProjectID = "11111111-2222-3333-4444-555555555555"
	const agentParentID = "66666666-7777-8888-9999-aaaaaaaaaaaa"

	var gotLineageRootID, gotProjectID string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/agents/"+refID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: refID, Slug: "ref-agent", ProjectID: refProjectID, Ancestry: []string{"user-id", "parent-id"}})
		case r.URL.Path == "/api/v1/agents/"+rootlessRefID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: rootlessRefID, Slug: "rootless-ref-agent"})
		case r.URL.Path == "/api/v1/agents/"+topLevelRefID:
			// A top-level, user-created agent: Ancestry has exactly one
			// entry (the user that created it), so its direct parent is a
			// user, not an agent.
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: topLevelRefID, Slug: "top-level-ref-agent", ProjectID: topLevelRefProjectID, Ancestry: []string{"user-id"}})
		case r.URL.Path == "/api/v1/agents/"+agentParentRefID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: agentParentRefID, Slug: "agent-parent-ref", ProjectID: agentParentRefProjectID, Ancestry: []string{agentParentID}})
		case r.URL.Path == "/api/v1/agents" && r.URL.Query().Get("id") == agentParentID:
			// The isAncestryEntryAnAgent resolution call for the length-1
			// entry above — distinct from the final listing call below,
			// which never sets `id`.
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"agents": []hubclient.Agent{{ID: agentParentID, Slug: "agent-parent"}},
			})
		case r.URL.Path == "/api/v1/agents":
			gotLineageRootID = r.URL.Query().Get("lineageRootId")
			gotProjectID = r.URL.Query().Get("projectId")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL}

	oldListAll, oldLineage, oldOutputFormat := listAll, filterLineage, outputFormat
	listAll = true
	outputFormat = "json"
	// See TestListAgentsViaHub_DescendantsFlag: explicit, not ambient.
	t.Setenv("SCION_CLI_MODE", "human")
	defer func() {
		listAll, filterLineage, outputFormat = oldListAll, oldLineage, oldOutputFormat
	}()

	run := func() {
		t.Helper()
		var err error
		_ = captureStdout(t, func() {
			err = listAgentsViaHub(hubCtx)
		})
		require.NoError(t, err)
	}

	t.Run("root is the direct parent (last ancestry entry), not the topmost ancestor", func(t *testing.T) {
		gotLineageRootID, gotProjectID = "", ""
		filterLineage = refID
		run()
		assert.Equal(t, "parent-id", gotLineageRootID)
		// Project-bounding matters most in exactly this agent-parent case
		// (the top-level-agent subtest below is not the only path that must
		// bound to the reference's project).
		assert.Equal(t, refProjectID, gotProjectID)
	})

	t.Run("ancestry-less reference is its own root", func(t *testing.T) {
		gotLineageRootID = ""
		filterLineage = rootlessRefID
		run()
		assert.Equal(t, rootlessRefID, gotLineageRootID)
	})

	// --lineage explicitly roots at the reference itself when its direct
	// parent is a user (a top-level agent) rather than another agent — this
	// is the CLI-level case (through the full listAgentsViaHub path, not
	// just the resolveLineageRootID unit test above) that exercises exactly
	// that, and also confirms the query is bounded to the reference's own
	// project.
	t.Run("top-level agent (direct parent is a user) is its own root, project-bounded", func(t *testing.T) {
		gotLineageRootID, gotProjectID = "", ""
		filterLineage = topLevelRefID
		run()
		assert.Equal(t, topLevelRefID, gotLineageRootID)
		assert.Equal(t, topLevelRefProjectID, gotProjectID)
	})

	// A length-1 ancestry whose entry resolves to a visible agent, driven
	// through the full listAgentsViaHub path, not just the
	// resolveLineageRootID unit test.
	t.Run("length-1 ancestry entry resolving to a visible agent roots there, project-bounded", func(t *testing.T) {
		gotLineageRootID, gotProjectID = "", ""
		filterLineage = agentParentRefID
		run()
		assert.Equal(t, agentParentID, gotLineageRootID)
		assert.Equal(t, agentParentRefProjectID, gotProjectID)
	})
}

// TestListAgentsViaHub_AllMode_AgentIdentityWithRelationshipFlag_Errors: an
// agent TOKEN plus --all plus any relationship flag must fail loudly, not
// silently print an empty list. An agent identity has no hub-wide list
// authority at all — the real Hub proves this directly
// (TestListAgents_ListEndpointResolvesPeerWhenGetIsForbidden,
// pkg/hub/rs2_r1_fixes_test.go: the global endpoint returns nothing for a
// bare agent token, even for id=<self>) — so the final --all listing could
// never succeed for an agent-token caller regardless of how the reference
// itself is resolved. The guard fires before any HTTP call at all (there is
// nothing to fake here: the test server would fail the test if it received
// any request), which is the point — no reference resolution, no listing,
// no silent wrong answer.
//
// The guard keys on hubCtx.CredentialKind == CredentialKindAgentToken, not
// on CLI mode — SCION_CLI_MODE is still set to "agent" here because that's
// the realistic pairing (an actual agent container normally does
// authenticate with its agent token), but it is CredentialKind, set
// explicitly below, that the guard actually reads. See
// TestListAgentsViaHub_AllMode_AgentModeWithOAuthCredential_NotBlocked for
// the complementary case: the same agent-mode setup, but a non-agent-token
// credential, which must NOT be blocked.
func TestListAgentsViaHub_AllMode_AgentIdentityWithRelationshipFlag_Errors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request to %s — the --all/agent-token/relationship-flag guard must fire before any network call", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: "some-project-id", CredentialKind: hubsync.CredentialKindAgentToken}

	oldListAll := listAll
	oldDescendants, oldAncestors, oldLineage := filterDescendants, filterAncestors, filterLineage
	listAll = true
	t.Setenv("SCION_CLI_MODE", "agent")
	t.Setenv("SCION_AGENT_ID", "some-agent-id")
	defer func() {
		listAll = oldListAll
		filterDescendants, filterAncestors, filterLineage = oldDescendants, oldAncestors, oldLineage
	}()

	for _, tt := range []struct {
		name string
		set  func()
	}{
		{"descendants (bare)", func() { filterDescendants = scopeInferSentinel }},
		{"ancestors (bare)", func() { filterAncestors = scopeInferSentinel }},
		{"lineage (bare)", func() { filterLineage = scopeInferSentinel }},
		// The guard must also fire for an explicit reference value, not only
		// the bare (self-inferring) form — the final --all listing is what
		// fails regardless of how the reference was named.
		{"descendants (explicit value)", func() { filterDescendants = "some-other-agent" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			filterDescendants, filterAncestors, filterLineage = "", "", ""
			tt.set()

			err := listAgentsViaHub(hubCtx)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--all")
			assert.Contains(t, err.Error(), "agent")
		})
	}
}

// TestListAgentsViaHub_AllMode_AgentModeWithOAuthCredential_NotBlocked
// proves: the SAME SCION_CLI_MODE=agent setup as
// TestListAgentsViaHub_AllMode_AgentIdentityWithRelationshipFlag_Errors, but
// a HubContext whose CredentialKind is OAuth (a human authenticated via
// `scion hub auth login`, running inside an agent container) rather than an
// agent token, is not blocked. The guard keys on the credential, not the CLI
// mode. Dev auth is covered by the sibling test right below — both are
// real, named CredentialKind values a caller might have in agent mode, not
// just "not an agent token" in the abstract.
func TestListAgentsViaHub_AllMode_AgentModeWithOAuthCredential_NotBlocked(t *testing.T) {
	const refID = "88888888-9999-aaaa-bbbb-cccccccccccc"
	var listCalled bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + refID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: refID, Slug: "ref-agent"})
		case "/api/v1/agents":
			listCalled = true
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, CredentialKind: hubsync.CredentialKindOAuth}

	oldListAll, oldDescendants, oldOutputFormat := listAll, filterDescendants, outputFormat
	listAll = true
	filterDescendants = refID
	outputFormat = "json"
	t.Setenv("SCION_CLI_MODE", "agent")
	t.Setenv("SCION_AGENT_ID", "some-agent-id")
	defer func() {
		listAll, filterDescendants, outputFormat = oldListAll, oldDescendants, oldOutputFormat
	}()

	_ = captureStdout(t, func() {
		err = listAgentsViaHub(hubCtx)
	})

	require.NoError(t, err, "an OAuth credential in agent mode must not trip the agent-token --all guard")
	assert.True(t, listCalled)
}

// TestListAgentsViaHub_AllMode_AgentModeWithDevAuthCredential_NotBlocked is
// TestListAgentsViaHub_AllMode_AgentModeWithOAuthCredential_NotBlocked's
// sibling for the other non-agent-token credential: dev auth on a localhost
// Hub for a non-hub-managed agent.
func TestListAgentsViaHub_AllMode_AgentModeWithDevAuthCredential_NotBlocked(t *testing.T) {
	const refID = "99999999-aaaa-bbbb-cccc-dddddddddddd"
	var listCalled bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + refID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: refID, Slug: "ref-agent"})
		case "/api/v1/agents":
			listCalled = true
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, CredentialKind: hubsync.CredentialKindDevAuto}

	oldListAll, oldDescendants, oldOutputFormat := listAll, filterDescendants, outputFormat
	listAll = true
	filterDescendants = refID
	outputFormat = "json"
	t.Setenv("SCION_CLI_MODE", "agent")
	t.Setenv("SCION_AGENT_ID", "some-agent-id")
	defer func() {
		listAll, filterDescendants, outputFormat = oldListAll, oldDescendants, oldOutputFormat
	}()

	_ = captureStdout(t, func() {
		err = listAgentsViaHub(hubCtx)
	})

	require.NoError(t, err, "a dev-auth credential in agent mode must not trip the agent-token --all guard")
	assert.True(t, listCalled)
}

// TestListAgentsViaHub_AllMode_NoAgentTokenWithRelationshipFlag_NotBlocked
// covers: the --all guard must NOT fire for a HubContext with no agent-token
// CredentialKind set (this test's HubContext leaves it at its zero value,
// hubsync.CredentialKindUnknown). SCION_CLI_MODE is left unset (human
// mode); the guard does not read it. A human cross-project reference is
// covered by TestListAgentsViaHub_AllMode_HumanCrossProjectReference;
// agent mode with a non-agent-token credential is covered by
// TestListAgentsViaHub_AllMode_AgentModeWithOAuthCredential_NotBlocked and
// its dev-auth sibling, immediately above.
func TestListAgentsViaHub_AllMode_NoAgentTokenWithRelationshipFlag_NotBlocked(t *testing.T) {
	const refID = "77777777-8888-9999-aaaa-bbbbbbbbbbbb"
	var listCalled bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/" + refID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: refID, Slug: "ref-agent"})
		case "/api/v1/agents":
			listCalled = true
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL}

	oldListAll, oldDescendants, oldOutputFormat := listAll, filterDescendants, outputFormat
	listAll = true
	filterDescendants = refID
	outputFormat = "json"
	t.Setenv("SCION_CLI_MODE", "")
	defer func() {
		listAll, filterDescendants, outputFormat = oldListAll, oldDescendants, oldOutputFormat
	}()

	_ = captureStdout(t, func() {
		err = listAgentsViaHub(hubCtx)
	})

	require.NoError(t, err, "a caller without an agent token must not trip the agent-mode --all guard")
	assert.True(t, listCalled)
}

// TestListAgentsViaHub_AllMode_HumanCrossProjectReference covers: under
// --all, a HUMAN caller must still be able to name a reference agent in a
// *different* project than the one linked in the current directory.
// Reference resolution for a human caller under --all goes
// through the same global endpoint the final listing uses, never the
// current directory's project.
func TestListAgentsViaHub_AllMode_HumanCrossProjectReference(t *testing.T) {
	const currentProjectID = "11111111-2222-3333-4444-555555555555"
	const crossProjectRefID = "66666666-7777-8888-9999-000000000000"

	var gotAncestorID string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/agents/"+crossProjectRefID:
			// The reference agent lives in a different project than
			// currentProjectID, but the global endpoint can still resolve
			// it directly by ID for a human caller.
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: crossProjectRefID, Slug: "cross-project-agent"})
		case r.URL.Path == "/api/v1/agents":
			gotAncestorID = r.URL.Query().Get("ancestorId")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/projects/"):
			t.Errorf("human caller under --all must not be routed through the project-scoped endpoint: %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	// ProjectID set to a DIFFERENT project than the reference agent lives
	// in, so a test that incorrectly scopes resolution to "the current
	// project" would fail to resolve crossProjectRefID at all.
	hubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: currentProjectID}

	oldListAll, oldDescendants, oldOutputFormat := listAll, filterDescendants, outputFormat
	listAll = true
	filterDescendants = crossProjectRefID
	outputFormat = "json"
	t.Setenv("SCION_CLI_MODE", "human")
	defer func() {
		listAll, filterDescendants, outputFormat = oldListAll, oldDescendants, oldOutputFormat
	}()

	_ = captureStdout(t, func() {
		err = listAgentsViaHub(hubCtx)
	})

	require.NoError(t, err)
	assert.Equal(t, crossProjectRefID, gotAncestorID,
		"a human caller under --all must resolve a cross-project reference via the global endpoint")
}

// TestListAgentsViaHub_BareRelationshipFlag_ModeDefaults covers
// ptone/scion#2146 Q2: a bare relationship flag is never an error. In agent
// mode it resolves to the calling agent (unchanged); in human mode it
// resolves to the calling user, with --ancestors correctly reporting the
// user-has-no-ancestry case as an empty list rather than an error.
func TestListAgentsViaHub_BareRelationshipFlag_ModeDefaults(t *testing.T) {
	const callingUserID = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	const callingAgentID = "dddddddd-dddd-dddd-dddd-dddddddddddd"
	const agentProjectID = "22222222-3333-4444-5555-666666666666"

	var gotAncestorID, gotLineageRootID string
	var agentsCalled bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_ = json.NewEncoder(w).Encode(hubclient.User{ID: callingUserID, Email: "me@example.com"})
		case "/api/v1/agents/" + callingAgentID:
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: callingAgentID, Slug: "self", Ancestry: []string{"user-id", "parent-id"}})
		case "/api/v1/projects/" + agentProjectID + "/agents/" + callingAgentID:
			// Agent mode's default (non-`--all`) path goes through the
			// project-scoped endpoint.
			_ = json.NewEncoder(w).Encode(hubclient.Agent{ID: callingAgentID, Slug: "self", Ancestry: []string{"user-id", "parent-id"}})
		case "/api/v1/projects/" + agentProjectID + "/agents":
			agentsCalled = true
			gotAncestorID = r.URL.Query().Get("ancestorId")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		case "/api/v1/agents":
			agentsCalled = true
			gotAncestorID = r.URL.Query().Get("ancestorId")
			gotLineageRootID = r.URL.Query().Get("lineageRootId")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"agents": []hubclient.Agent{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL}
	agentHubCtx := &HubContext{Client: client, Endpoint: server.URL, ProjectID: agentProjectID}

	oldListAll, oldOutputFormat := listAll, outputFormat
	oldDescendants, oldAncestors, oldLineage := filterDescendants, filterAncestors, filterLineage
	listAll = true
	outputFormat = "json"
	defer func() {
		listAll, outputFormat = oldListAll, oldOutputFormat
		filterDescendants, filterAncestors, filterLineage = oldDescendants, oldAncestors, oldLineage
	}()

	run := func(ctx *HubContext) error {
		t.Helper()
		var err error
		_ = captureStdout(t, func() {
			err = listAgentsViaHub(ctx)
		})
		return err
	}

	reset := func() {
		filterDescendants, filterAncestors, filterLineage = "", "", ""
		gotAncestorID, gotLineageRootID, agentsCalled = "", "", false
	}

	t.Run("agent mode: bare --descendants resolves to the calling agent (unchanged)", func(t *testing.T) {
		reset()
		// Agent mode + a relationship flag is only ever exercised without
		// --all: agent identities have no hub-wide list authority, so --all
		// combined with a relationship flag is a hard error — see
		// TestListAgentsViaHub_AllMode_AgentIdentityWithRelationshipFlag_Errors.
		oldListAllLocal := listAll
		listAll = false
		defer func() { listAll = oldListAllLocal }()
		t.Setenv("SCION_CLI_MODE", "agent")
		t.Setenv("SCION_AGENT_ID", callingAgentID)
		filterDescendants = scopeInferSentinel

		require.NoError(t, run(agentHubCtx))
		assert.Equal(t, callingAgentID, gotAncestorID)
	})

	t.Run("human mode: bare --descendants resolves to the calling user, not an error", func(t *testing.T) {
		reset()
		t.Setenv("SCION_CLI_MODE", "human")
		filterDescendants = scopeInferSentinel

		require.NoError(t, run(hubCtx))
		assert.Equal(t, callingUserID, gotAncestorID,
			"Ancestry records the creator user directly, so ancestorId=<user> works unchanged")
	})

	t.Run("human mode: bare --ancestors returns an empty list (a user has no ancestry), not an error", func(t *testing.T) {
		reset()
		t.Setenv("SCION_CLI_MODE", "human")
		filterAncestors = scopeInferSentinel

		require.NoError(t, run(hubCtx))
		assert.False(t, agentsCalled, "a user has no Ancestry chain — nothing to query")
	})

	t.Run("human mode: bare --lineage roots at the calling user (no parent to walk to)", func(t *testing.T) {
		reset()
		t.Setenv("SCION_CLI_MODE", "human")
		filterLineage = scopeInferSentinel

		require.NoError(t, run(hubCtx))
		assert.Equal(t, callingUserID, gotLineageRootID)
	})
}

func TestFormatAgentLastActivity(t *testing.T) {
	ago := time.Now().Add(-2*time.Minute - 5*time.Second)
	tests := []struct {
		name     string
		agent    api.AgentInfo
		expected string
	}{
		{
			name:     "harness_error shows its reason",
			agent:    api.AgentInfo{Activity: "harness_error", Detail: &api.AgentDetail{Message: "model API: APIError (status 400)"}},
			expected: "harness error: model API: APIError (status 400), 2m ago",
		},
		{
			name:     "harness_error reason is capped at 40 runes",
			agent:    api.AgentInfo{Activity: "harness_error", Detail: &api.AgentDetail{Message: "model API: " + strings.Repeat("é", 60)}},
			expected: "harness error: model API: " + strings.Repeat("é", 26) + "..., 2m ago",
		},
		{
			name:     "harness_error reason with terminal control characters is made safe",
			agent:    api.AgentInfo{Activity: "harness_error", Detail: &api.AgentDetail{Message: "model API: \x1b[31mbad\nrequest"}},
			expected: "harness error: model API: \ufffd[31mbad request, 2m ago",
		},
		{
			name:     "harness_error without a reason",
			agent:    api.AgentInfo{Activity: "harness_error"},
			expected: "harness error, 2m ago",
		},
		{
			name:     "quota_exhausted shows its reason and retry-after",
			agent:    api.AgentInfo{Activity: "quota_exhausted", Detail: &api.AgentDetail{Message: "model API: 429 TPM (retry after 5m)"}},
			expected: "quota exhausted: model API: 429 TPM (retry after 5m), 2m ago",
		},
		{
			name:     "quota_exhausted without a reason",
			agent:    api.AgentInfo{Activity: "quota_exhausted"},
			expected: "quota exhausted, 2m ago",
		},
		{
			name:     "stalled shows the activity it stalled from",
			agent:    api.AgentInfo{Activity: "stalled", StalledFromActivity: "executing"},
			expected: "stalled (was executing), 2m ago",
		},
		{
			name:     "stalled ignores stale pre-stall detail message",
			agent:    api.AgentInfo{Activity: "stalled", StalledFromActivity: "working", Detail: &api.AgentDetail{Message: "Ready"}},
			expected: "stalled (was working), 2m ago",
		},
		{
			name:     "stalled shows no-hook-since-start hint",
			agent:    api.AgentInfo{Activity: "stalled", StalledFromActivity: "working", Detail: &api.AgentDetail{Message: state.StalledNoHookActivityHint}},
			expected: "stalled (was working): " + state.StalledNoHookActivityHint + ", 2m ago",
		},
		{
			name:     "stalled with session_start_timeout shows clearer subtitle",
			agent:    api.AgentInfo{Activity: "stalled", StalledFromActivity: "initializing", StallReason: "session_start_timeout"},
			expected: "stalled (harness did not start session — check auth/logs), 2m ago",
		},
		{
			name:     "other activities are unchanged",
			agent:    api.AgentInfo{Activity: "thinking", Detail: &api.AgentDetail{Message: "Processing"}},
			expected: "thinking, 2m ago",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, formatAgentLastActivity(tt.agent, ago))
		})
	}
}

// TestHubAgentToAgentInfo_HarnessErrorFields checks that list JSON carries
// the Hub message (as detail.message), the launch and stalledFromActivity.
func TestHubAgentToAgentInfo_HarnessErrorFields(t *testing.T) {
	stallReason := "session_start_timeout"
	info := hubAgentToAgentInfo(hubclient.Agent{
		Slug:                "a",
		Phase:               "running",
		Activity:            "stalled",
		StalledFromActivity: "executing",
		StallReason:         &stallReason,
		Message:             "model API: APIError (status 400)",
		Launch:              &hubclient.AgentLaunch{ID: "l1", State: "ended", Kind: "start", EndReason: "running"},
	})
	require.NotNil(t, info.Detail)
	assert.Equal(t, "model API: APIError (status 400)", info.Detail.Message)
	assert.Equal(t, "executing", info.StalledFromActivity)
	assert.Equal(t, "session_start_timeout", info.StallReason)
	require.NotNil(t, info.Launch)
	assert.Equal(t, "l1", info.Launch.ID)

	data, err := json.Marshal(info)
	require.NoError(t, err)
	var decoded map[string]interface{}
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, "executing", decoded["stalledFromActivity"])
	assert.Equal(t, "session_start_timeout", decoded["stallReason"])
	assert.Equal(t, map[string]interface{}{"message": "model API: APIError (status 400)"}, decoded["detail"])
	assert.Equal(t, "l1", decoded["launch"].(map[string]interface{})["id"])

	// No message, no detail.
	assert.Nil(t, hubAgentToAgentInfo(hubclient.Agent{Slug: "b"}).Detail)
}

// TestHubclientAgent_DecodesStalledFromActivity pins that the REST field the
// Hub sends is no longer dropped by hubclient.Agent.
func TestHubclientAgent_DecodesStalledFromActivity(t *testing.T) {
	var a hubclient.Agent
	require.NoError(t, json.Unmarshal([]byte(`{"slug":"a","activity":"stalled","stalledFromActivity":"working"}`), &a))
	assert.Equal(t, "working", a.StalledFromActivity)
}

func TestHubAgentToAgentInfo_LastReincarnatedAt(t *testing.T) {
	ts := time.Date(2026, 11, 28, 11, 15, 0, 0, time.UTC)

	var decoded hubclient.Agent
	require.NoError(t, json.Unmarshal([]byte(`{"slug":"a","lastReincarnatedAt":"2026-11-28T11:15:00Z"}`), &decoded))
	require.NotNil(t, decoded.LastReincarnatedAt)
	assert.True(t, decoded.LastReincarnatedAt.Equal(ts))

	info := hubAgentToAgentInfo(decoded)
	require.NotNil(t, info.LastReincarnatedAt)
	assert.True(t, info.LastReincarnatedAt.Equal(ts))

	raw, err := json.Marshal(info)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	assert.Equal(t, ts.Format(time.RFC3339), m["lastReincarnatedAt"])

	// Never-reincarnated agent omits lastReincarnatedAt from JSON.
	rawNever, err := json.Marshal(hubAgentToAgentInfo(hubclient.Agent{Slug: "b"}))
	require.NoError(t, err)
	var mNever map[string]any
	require.NoError(t, json.Unmarshal(rawNever, &mNever))
	_, has := mNever["lastReincarnatedAt"]
	assert.False(t, has)
}

func TestDisplayAgents_SuspendedRetainedActivity(t *testing.T) {
	oldFormat, oldPhase, oldAct, oldTmpl, oldRunning := outputFormat, filterPhase, filterActivity, filterTemplate, listRunning
	defer func() {
		outputFormat, filterPhase, filterActivity, filterTemplate, listRunning = oldFormat, oldPhase, oldAct, oldTmpl, oldRunning
	}()
	outputFormat, filterPhase, filterActivity, filterTemplate = "", "", "", ""
	listRunning = false

	now := time.Now().Add(-5 * time.Minute)
	agents := []api.AgentInfo{
		{
			ID:                "id-1",
			Name:              "susp-completed",
			Template:          "developer",
			Runtime:           "docker",
			Project:           "proj",
			RuntimeBrokerName: "broker",
			Phase:             "suspended",
			Activity:          "completed",
			ContainerStatus:   "stopped",
			LastActivityEvent: now,
		},
		{
			ID:                "id-2",
			Name:              "susp-idle",
			Template:          "developer",
			Runtime:           "docker",
			Project:           "proj",
			RuntimeBrokerName: "broker",
			Phase:             "suspended",
			Activity:          "idle",
			ContainerStatus:   "stopped",
			LastActivityEvent: now,
		},
		{
			ID:                "id-2b",
			Name:              "susp-harness-error",
			Template:          "developer",
			Runtime:           "docker",
			Project:           "proj",
			RuntimeBrokerName: "broker",
			Phase:             "suspended",
			Activity:          "harness_error",
			Detail:            &api.AgentDetail{Message: "model API: APIError (status 400)"},
			ContainerStatus:   "stopped",
			LastActivityEvent: now,
		},
		{
			ID:                "id-3",
			Name:              "susp-plain",
			Template:          "developer",
			Runtime:           "docker",
			Project:           "proj",
			RuntimeBrokerName: "broker",
			Phase:             "suspended",
			Activity:          "",
			ContainerStatus:   "stopped",
			LastActivityEvent: now,
		},
		{
			ID:                "id-4",
			Name:              "susp-stale-blocked",
			Template:          "developer",
			Runtime:           "docker",
			Project:           "proj",
			RuntimeBrokerName: "broker",
			Phase:             "suspended",
			Activity:          "blocked",
			SuspendReason:     "user",
			ContainerStatus:   "stopped",
			LastActivityEvent: now,
		},
		{
			ID:                "id-5",
			Name:              "susp-completed-idle-reason",
			Template:          "developer",
			Runtime:           "docker",
			Project:           "proj",
			RuntimeBrokerName: "broker",
			Phase:             "suspended",
			Activity:          "completed",
			SuspendReason:     "idle",
			ContainerStatus:   "stopped",
			LastActivityEvent: now,
		},
		{
			ID:                "id-6",
			Name:              "susp-idle-stalled-reason",
			Template:          "developer",
			Runtime:           "docker",
			Project:           "proj",
			RuntimeBrokerName: "broker",
			Phase:             "suspended",
			Activity:          "idle",
			SuspendReason:     "stalled",
			ContainerStatus:   "stopped",
			LastActivityEvent: now,
		},
		{
			ID:                "id-7",
			Name:              "susp-idle-idle-reason",
			Template:          "developer",
			Runtime:           "docker",
			Project:           "proj",
			RuntimeBrokerName: "broker",
			Phase:             "suspended",
			Activity:          "idle",
			SuspendReason:     "idle",
			ContainerStatus:   "stopped",
			LastActivityEvent: now,
		},
		{
			ID:                "id-8",
			Name:              "susp-harness-error-idle-reason",
			Template:          "developer",
			Runtime:           "docker",
			Project:           "proj",
			RuntimeBrokerName: "broker",
			Phase:             "suspended",
			Activity:          "harness_error",
			SuspendReason:     "idle",
			ContainerStatus:   "stopped",
			LastActivityEvent: now,
		},
	}

	var err error
	out := captureStdout(t, func() { err = displayAgents(agents, false) })
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 10)
	assert.Contains(t, lines[1], "suspended · completed")
	assert.Contains(t, lines[2], "suspended · idle")
	assert.Contains(t, lines[3], "suspended · harness error")
	assert.Contains(t, lines[3], "harness error: model API: APIError (status 400)")
	assert.Contains(t, lines[4], "suspended")
	assert.NotContains(t, lines[4], "suspended ·")
	assert.Contains(t, lines[5], "suspended (user)")
	assert.NotContains(t, lines[5], "suspended ·")
	assert.Contains(t, lines[6], "suspended · completed (idle)")
	assert.Contains(t, lines[7], "suspended · idle (stalled)")
	assert.Contains(t, lines[8], "suspended · idle (idle)")
	assert.Contains(t, lines[9], "suspended · harness error (idle)")
	assert.NotContains(t, lines[5], "waiting on others", "non-retained activity on suspended row must not surface in table")

	outputFormat = "json"
	jsonOut := captureStdout(t, func() { err = displayAgents(agents[:2], false) })
	require.NoError(t, err)
	var decoded []api.AgentInfo
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &decoded))
	require.Len(t, decoded, 2)
	assert.Equal(t, "suspended", decoded[0].Phase)
	assert.Equal(t, "completed", decoded[0].Activity)
	assert.Equal(t, "suspended", decoded[1].Phase)
	assert.Equal(t, "idle", decoded[1].Activity)
}

func TestFilterAgentsByFlags_ActivityExcludesSuspendedUnlessPhaseGiven(t *testing.T) {
	oldPhase, oldAct, oldTmpl := filterPhase, filterActivity, filterTemplate
	defer func() {
		filterPhase, filterActivity, filterTemplate = oldPhase, oldAct, oldTmpl
	}()

	agents := []api.AgentInfo{
		{Name: "run-done", Phase: "running", Activity: "completed"},
		{Name: "susp-done", Phase: "suspended", Activity: "completed"},
		{Name: "run-idle", Phase: "running", Activity: "idle"},
		{Name: "susp-idle", Phase: "suspended", Activity: "idle"},
		{Name: "stop-crash", Phase: "stopped", Activity: "crashed"},
	}

	filterPhase, filterActivity, filterTemplate = "", "completed", ""
	got := filterAgentsByFlags(agents)
	require.Len(t, got, 1)
	assert.Equal(t, "run-done", got[0].Name)

	filterPhase, filterActivity, filterTemplate = "", "idle", ""
	got = filterAgentsByFlags(agents)
	require.Len(t, got, 1)
	assert.Equal(t, "run-idle", got[0].Name)

	filterPhase, filterActivity, filterTemplate = "suspended", "completed", ""
	got = filterAgentsByFlags(agents)
	require.Len(t, got, 1)
	assert.Equal(t, "susp-done", got[0].Name)

	filterPhase, filterActivity, filterTemplate = "", "crashed", ""
	got = filterAgentsByFlags(agents)
	require.Len(t, got, 1)
	assert.Equal(t, "stop-crash", got[0].Name)
}

func TestHubStatusToPhaseActivity_SuspendedAndRetainedActivities(t *testing.T) {
	phase, act := hubStatusToPhaseActivity("suspended")
	assert.Equal(t, "suspended", phase)
	assert.Empty(t, act)

	phase, act = hubStatusToPhaseActivity("completed")
	assert.Equal(t, "running", phase)
	assert.Equal(t, "completed", act)

	phase, act = hubStatusToPhaseActivity("idle")
	assert.Equal(t, "running", phase)
	assert.Equal(t, "idle", act)

	phase, act = hubAgentPhaseActivity("suspended", "completed", "suspended")
	assert.Equal(t, "suspended", phase)
	assert.Equal(t, "completed", act)
}

func TestListAgentsViaHub_JSONIncludesHarnessCapabilities(t *testing.T) {
	var gotIncludes []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/agents"):
			gotIncludes = append(gotIncludes, r.URL.Query().Get("include"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents": []map[string]any{
					{
						"id":              "a1",
						"slug":            "claude-dev",
						"projectId":       "p1",
						"phase":           "running",
						"harnessConfig":   "claude",
						"resolvedHarness": "claude",
						"harnessCapabilities": map[string]any{
							"harness": "claude",
							"resume":  map[string]any{"support": "yes"},
						},
					},
					{
						"id":              "a2",
						"slug":            "shell-runner",
						"projectId":       "p1",
						"phase":           "running",
						"harnessConfig":   "generic",
						"resolvedHarness": "generic",
						"harnessCapabilities": map[string]any{
							"harness": "generic",
							"resume": map[string]any{
								"support": "no",
								"reason":  "Generic harness does not support session resume",
							},
						},
					},
					{
						"id":        "a3",
						"slug":      "older-hub-agent",
						"projectId": "p1",
						"phase":     "stopped",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL}

	oldListAll, oldOutputFormat := listAll, outputFormat
	listAll, outputFormat = true, "json"
	defer func() { listAll, outputFormat = oldListAll, oldOutputFormat }()

	stdout, _ := captureStdoutStderr(t, func() {
		require.NoError(t, listAgentsViaHub(hubCtx))
	})

	var rawItems []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(stdout), &rawItems), stdout)
	require.Len(t, rawItems, 3)

	var got []api.AgentInfo
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)
	byName := map[string]api.AgentInfo{}
	rawByName := map[string]map[string]json.RawMessage{}
	for i, a := range got {
		byName[a.Name] = a
		rawByName[a.Name] = rawItems[i]
	}

	res := byName["claude-dev"]
	assert.Equal(t, "claude", res.ResolvedHarness)
	require.NotNil(t, res.HarnessCapabilities)
	assert.Equal(t, api.SupportYes, res.HarnessCapabilities.Resume.Support)
	assert.Empty(t, res.HarnessCapabilities.Resume.Reason)

	nonRes := byName["shell-runner"]
	assert.Equal(t, "generic", nonRes.ResolvedHarness)
	require.NotNil(t, nonRes.HarnessCapabilities)
	assert.Equal(t, api.SupportNo, nonRes.HarnessCapabilities.Resume.Support)
	assert.Equal(t, "Generic harness does not support session resume", nonRes.HarnessCapabilities.Resume.Reason)

	olderRaw := rawByName["older-hub-agent"]
	_, hasResolved := olderRaw["resolvedHarness"]
	_, hasCaps := olderRaw["harnessCapabilities"]
	assert.False(t, hasResolved, "omitted when Hub omits resolvedHarness")
	assert.False(t, hasCaps, "omitted when Hub omits harnessCapabilities")
	assert.Equal(t, []string{"authority,capabilities,decisions"}, gotIncludes, "JSON output requests include=capabilities alongside authority and decisions")

	gotIncludes = nil
	outputFormat = ""
	_, _ = captureStdoutStderr(t, func() {
		require.NoError(t, listAgentsViaHub(hubCtx))
	})
	assert.Equal(t, []string{"authority,decisions"}, gotIncludes, "text table output does not request include=capabilities")
}

// TestListAgentsViaHub_ProvenanceJSONAndTable verifies that scion list JSON
// exposes generation, harness, model, and image (with appliedConfig fallbacks
// and full digest preserved), while table output stays well-formed
// (ptone/scion#8835).
func TestListAgentsViaHub_ProvenanceJSONAndTable(t *testing.T) {
	const digestImage = "us-docker.pkg.dev/my-proj/scion/claude:v3@sha256:fedcba9876543210fedcba9876543210"
	const fallbackImage = "ghcr.io/example/scion-gemini:latest"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"agents": [
				{
					"id": "a1",
					"slug": "reincarnated-dev",
					"name": "reincarnated-dev",
					"template": "developer",
					"harnessConfig": "claude-prod",
					"runtime": "docker",
					"project": "demo",
					"phase": "running",
					"image": %q,
					"generation": 3,
					"appliedConfig": {
						"harness": "claude",
						"model": "claude-sonnet-4-6",
						"harnessConfig": "claude-prod"
					}
				},
				{
					"id": "a2",
					"slug": "legacy-agent",
					"name": "legacy-agent",
					"template": "default",
					"runtime": "docker",
					"project": "demo",
					"phase": "running",
					"generation": 1,
					"resolvedHarness": "gemini",
					"appliedConfig": {
						"image": %q,
						"model": "gemini-2.5-pro"
					}
				},
				{
					"id": "a3",
					"slug": "older-hub-agent",
					"name": "older-hub-agent",
					"template": "default",
					"runtime": "docker",
					"project": "demo",
					"phase": "stopped"
				}
			],
			"totalCount": 3
		}`, digestImage, fallbackImage)
	}))
	t.Cleanup(srv.Close)

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL}

	savedAll := listAll
	savedFormat := outputFormat
	listAll = true
	outputFormat = "json"
	t.Cleanup(func() {
		listAll = savedAll
		outputFormat = savedFormat
	})

	stdout, _ := captureStdoutStderr(t, func() {
		require.NoError(t, listAgentsViaHub(hubCtx))
	})

	var rawItems []map[string]any
	require.NoError(t, json.Unmarshal([]byte(stdout), &rawItems), stdout)
	require.Len(t, rawItems, 3)

	rawByName := map[string]map[string]any{}
	for _, item := range rawItems {
		name, _ := item["name"].(string)
		rawByName[name] = item
	}

	// Running agent with top-level image, generation, and appliedConfig harness/model.
	a1 := rawByName["reincarnated-dev"]
	assert.Equal(t, digestImage, a1["image"])
	assert.Equal(t, float64(3), a1["generation"])
	assert.Equal(t, "claude", a1["harness"])
	assert.Equal(t, "claude-sonnet-4-6", a1["model"])

	// Agent falling back to resolvedHarness and appliedConfig.image.
	a2 := rawByName["legacy-agent"]
	assert.Equal(t, fallbackImage, a2["image"])
	assert.Equal(t, float64(1), a2["generation"])
	assert.Equal(t, "gemini", a2["harness"])
	assert.Equal(t, "gemini-2.5-pro", a2["model"])

	// Older Hub agent without provenance fields omits them cleanly.
	a3 := rawByName["older-hub-agent"]
	assert.NotContains(t, a3, "generation")
	assert.NotContains(t, a3, "harness")
	assert.NotContains(t, a3, "model")
	assert.NotContains(t, a3, "image")

	// Table output remains well-formed and unaffected by long image digests.
	outputFormat = ""
	tableOut, _ := captureStdoutStderr(t, func() {
		require.NoError(t, listAgentsViaHub(hubCtx))
	})
	lines := strings.Split(strings.TrimSpace(tableOut), "\n")
	require.Len(t, lines, 4, tableOut)
	assert.Contains(t, lines[0], "NAME")
	assert.Contains(t, lines[0], "PHASE")
	assert.Contains(t, lines[1], "reincarnated-dev")
	assert.NotContains(t, tableOut, "@sha256:", "table should not be broken by full digest strings")

	prevWide := listWide
	listWide = true
	t.Cleanup(func() { listWide = prevWide })
	wideOut, _ := captureStdoutStderr(t, func() {
		require.NoError(t, listAgentsViaHub(hubCtx))
	})
	wideLines := strings.Split(strings.TrimSpace(wideOut), "\n")
	require.Len(t, wideLines, 4, wideOut)
	assert.Contains(t, wideLines[0], "HARNESS-CFG")
	assert.NotContains(t, wideOut, "@sha256:", "wide table should not be broken by full digest strings")
}

func TestFormatAgentDecisions(t *testing.T) {
	tests := []struct {
		name string
		in   *api.AgentDecisionSummary
		want string
	}{
		{"nil", nil, "-"},
		{"empty zero counts", &api.AgentDecisionSummary{}, "-"},
		{"open only", &api.AgentDecisionSummary{State: api.AgentDecisionStateOpen, OpenCount: 1}, "1 open"},
		{"multiple open", &api.AgentDecisionSummary{State: api.AgentDecisionStateOpen, OpenCount: 3}, "3 open"},
		{"answered only", &api.AgentDecisionSummary{State: api.AgentDecisionStateAnswered, AnsweredCount: 2}, "2 answered"},
		{"open and answered", &api.AgentDecisionSummary{State: api.AgentDecisionStateOpen, OpenCount: 1, AnsweredCount: 2}, "1 open, 2 answered"},
		{"state fallback sanitized", &api.AgentDecisionSummary{State: "open\x1b[31m\nfoo"}, "open\ufffd[31m\ufffdfoo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, formatAgentDecisions(tt.in))
		})
	}
}

func TestListAgentsViaHub_DecisionStateTableAndJSON(t *testing.T) {
	var seenInclude string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/agents" {
			seenInclude = r.URL.Query().Get("include")
			_, _ = w.Write([]byte(`{"agents":[
				{"id":"a1","slug":"asker-open","template":"dev","harnessConfig":"claude","runtime":"docker","project":"proj","runtimeBrokerName":"b1","phase":"running","activity":"waiting_for_input","containerStatus":"Up","decisions":{"state":"open","openCount":2,"answeredCount":1}},
				{"id":"a2","slug":"asker-answered","template":"dev","harnessConfig":"claude","runtime":"docker","project":"proj","runtimeBrokerName":"b1","phase":"running","activity":"waiting_for_input","containerStatus":"Up","decisions":{"state":"answered","openCount":0,"answeredCount":1}},
				{"id":"a3","slug":"no-decisions","template":"dev","harnessConfig":"claude","runtime":"docker","project":"proj","runtimeBrokerName":"b1","phase":"running","activity":"thinking","containerStatus":"Up"}
			]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := hubclient.New(server.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: server.URL}

	oldListAll, oldOutputFormat := listAll, outputFormat
	listAll = true
	defer func() {
		listAll = oldListAll
		outputFormat = oldOutputFormat
	}()

	// Table output shows DECISIONS column distinguishing open vs answered vs none.
	outputFormat = ""
	tableOut, _ := captureStdoutStderr(t, func() {
		require.NoError(t, listAgentsViaHub(hubCtx))
	})
	assert.Contains(t, seenInclude, "decisions")
	lines := strings.Split(strings.TrimSpace(tableOut), "\n")
	require.Len(t, lines, 4, tableOut)
	assert.Contains(t, lines[0], "DECISIONS")
	assert.Contains(t, lines[1], "asker-open")
	assert.Contains(t, lines[1], "2 open, 1 answered")
	assert.Contains(t, lines[2], "asker-answered")
	assert.Contains(t, lines[2], "1 answered")
	assert.Contains(t, lines[3], "no-decisions")
	assert.NotContains(t, lines[3], "open")
	assert.NotContains(t, lines[3], "answered")

	// JSON output includes decisions object when present and omits it when absent.
	outputFormat = "json"
	jsonOut, _ := captureStdoutStderr(t, func() {
		require.NoError(t, listAgentsViaHub(hubCtx))
	})
	var items []map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &items), jsonOut)
	require.Len(t, items, 3)

	byName := map[string]map[string]any{}
	for _, item := range items {
		name, _ := item["name"].(string)
		byName[name] = item
	}
	assert.Equal(t, map[string]any{
		"state":         "open",
		"openCount":     float64(2),
		"answeredCount": float64(1),
	}, byName["asker-open"]["decisions"])
	assert.Equal(t, map[string]any{
		"state":         "answered",
		"openCount":     float64(0),
		"answeredCount": float64(1),
	}, byName["asker-answered"]["decisions"])
	assert.NotContains(t, byName["no-decisions"], "decisions")
}

func TestDisplayAgents_CompactDefaultAndWide(t *testing.T) {
	prevFormat, prevWide, prevTermWidth := outputFormat, listWide, listTerminalWidth
	outputFormat = ""
	listWide = false
	listTerminalWidth = func() int { return 0 }
	t.Cleanup(func() {
		outputFormat = prevFormat
		listWide = prevWide
		listTerminalWidth = prevTermWidth
	})

	agents := []api.AgentInfo{
		{
			Name:              "coordinator",
			Template:          "coordinator",
			HarnessConfig:     "claude",
			Runtime:           "docker",
			Project:           "acme-api",
			RuntimeBrokerName: "broker-01",
			Phase:             "running",
			Activity:          "executing",
			ContainerStatus:   "Up 2 hours",
			LastSeen:          time.Now(),
			Labels:            map[string]string{"role": "lead"},
		},
		{
			Name:              "docs-sync",
			Template:          "doc-writer",
			HarnessConfig:     "gemini",
			Runtime:           "docker",
			Project:           "acme-api",
			RuntimeBrokerName: "broker-01",
			Phase:             "error",
			ExitReason:        "crashed",
			ContainerStatus:   "Exited (1) 12m ago",
			LastSeen:          time.Now().Add(-12 * time.Minute),
		},
	}

	// Default compact view: 5 columns (NAME, TEMPLATE, PHASE, LAST ACTIVITY, LABELS).
	var err error
	compactOut := captureStdout(t, func() { err = displayAgents(agents, false) })
	require.NoError(t, err)
	compactLines := strings.Split(strings.TrimSpace(compactOut), "\n")
	require.Len(t, compactLines, 3, compactOut)
	assert.Equal(t, []string{"NAME", "TEMPLATE", "PHASE", "LAST", "ACTIVITY", "LABELS"}, strings.Fields(compactLines[0]))
	for _, omitted := range []string{"HARNESS-CFG", "RUNTIME", "PROJECT", "BROKER", "CONTAINER", "DECISIONS"} {
		assert.NotContains(t, compactLines[0], omitted)
	}
	assert.Contains(t, compactLines[1], "role=lead")

	// --wide restores all 11 columns in canonical order.
	listWide = true
	wideOut := captureStdout(t, func() { err = displayAgents(agents, false) })
	require.NoError(t, err)
	wideLines := strings.Split(strings.TrimSpace(wideOut), "\n")
	require.Len(t, wideLines, 3, wideOut)
	assert.Equal(t,
		[]string{"NAME", "TEMPLATE", "HARNESS-CFG", "RUNTIME", "PROJECT", "BROKER", "PHASE", "CONTAINER", "LAST", "ACTIVITY", "DECISIONS", "LABELS"},
		strings.Fields(wideLines[0]),
	)
	assert.Contains(t, wideLines[1], "broker-01")
	assert.Contains(t, wideLines[1], "Up 2 hours")
}

func TestDisplayAgents_ConditionalColumns(t *testing.T) {
	prevFormat, prevWide, prevTermWidth := outputFormat, listWide, listTerminalWidth
	outputFormat = ""
	listWide = false
	listTerminalWidth = func() int { return 0 }
	t.Cleanup(func() {
		outputFormat = prevFormat
		listWide = prevWide
		listTerminalWidth = prevTermWidth
	})

	base := api.AgentInfo{
		Name:     "worker-1",
		Template: "developer",
		Project:  "proj-a",
		Phase:    "running",
	}

	t.Run("all flag adds PROJECT even for single project", func(t *testing.T) {
		var err error
		out := captureStdout(t, func() { err = displayAgents([]api.AgentInfo{base}, true) })
		require.NoError(t, err)
		header := strings.Split(strings.TrimSpace(out), "\n")[0]
		assert.Equal(t, []string{"NAME", "TEMPLATE", "PROJECT", "PHASE", "LAST", "ACTIVITY", "LABELS"}, strings.Fields(header))
		assert.Contains(t, out, "proj-a")
	})

	t.Run("multiple distinct projects add PROJECT without --all", func(t *testing.T) {
		second := base
		second.Name = "worker-2"
		second.Project = "proj-b"
		var err error
		out := captureStdout(t, func() { err = displayAgents([]api.AgentInfo{base, second}, false) })
		require.NoError(t, err)
		header := strings.Split(strings.TrimSpace(out), "\n")[0]
		assert.Equal(t, []string{"NAME", "TEMPLATE", "PROJECT", "PHASE", "LAST", "ACTIVITY", "LABELS"}, strings.Fields(header))
	})

	t.Run("active decision adds DECISIONS column", func(t *testing.T) {
		withDecision := base
		withDecision.Decisions = &api.AgentDecisionSummary{
			State:     api.AgentDecisionStateOpen,
			OpenCount: 1,
		}
		var err error
		out := captureStdout(t, func() { err = displayAgents([]api.AgentInfo{withDecision, base}, false) })
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		assert.Equal(t, []string{"NAME", "TEMPLATE", "PHASE", "LAST", "ACTIVITY", "DECISIONS", "LABELS"}, strings.Fields(lines[0]))
		assert.Contains(t, lines[1], "1 open")
	})

	t.Run("answered decision also adds DECISIONS column", func(t *testing.T) {
		withAnswered := base
		withAnswered.Decisions = &api.AgentDecisionSummary{
			State:         api.AgentDecisionStateAnswered,
			AnsweredCount: 2,
		}
		var err error
		out := captureStdout(t, func() { err = displayAgents([]api.AgentInfo{withAnswered}, false) })
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		assert.Contains(t, lines[0], "DECISIONS")
		assert.Contains(t, lines[1], "2 answered")
	})
}

func TestDisplayAgents_TTYWidthDropAndNonTTYUnchanged(t *testing.T) {
	prevFormat, prevWide, prevTermWidth := outputFormat, listWide, listTerminalWidth
	outputFormat = ""
	listWide = false
	t.Cleanup(func() {
		outputFormat = prevFormat
		listWide = prevWide
		listTerminalWidth = prevTermWidth
	})

	now := time.Now()
	agents := []api.AgentInfo{
		{
			Name:            "feat-auth-oauth-dev",
			Template:        "developer",
			Project:         "acme-api",
			Phase:           "running",
			Activity:        "waiting_for_input",
			ContainerStatus: "Up 18 minutes",
			LastSeen:        now.Add(-4 * time.Minute),
			Decisions:       &api.AgentDecisionSummary{State: api.AgentDecisionStateOpen, OpenCount: 1},
			Labels:          map[string]string{"issue": "org/repo#412"},
		},
		{
			Name:          "feat-auth-oauth-rev",
			Template:      "code-reviewer",
			Project:       "acme-api",
			Phase:         "suspended",
			Activity:      "completed",
			SuspendReason: "idle",
			LastSeen:      now.Add(-2 * time.Hour),
			Labels:        map[string]string{"issue": "org/repo#412"},
		},
	}

	t.Run("120-col TTY drops LABELS first when DECISIONS pushes over width", func(t *testing.T) {
		listTerminalWidth = func() int { return 120 }
		var err error
		out := captureStdout(t, func() { err = displayAgents(agents, false) })
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		assert.Equal(t, []string{"NAME", "TEMPLATE", "PHASE", "LAST", "ACTIVITY", "DECISIONS"}, strings.Fields(lines[0]))
		for _, line := range lines {
			assert.LessOrEqual(t, len([]rune(line)), 120, line)
		}
	})

	t.Run("80-col TTY drops LABELS and TEMPLATE without truncating NAME", func(t *testing.T) {
		noDecisions := []api.AgentInfo{
			{
				Name:     "feat-auth-oauth-dev",
				Template: "developer",
				Project:  "acme-api",
				Phase:    "running",
				Activity: "waiting_for_input",
				LastSeen: now.Add(-4 * time.Minute),
				Labels:   map[string]string{"issue": "org/repo#412"},
			},
			{
				Name:          "feat-auth-oauth-rev",
				Template:      "code-reviewer",
				Project:       "acme-api",
				Phase:         "suspended",
				Activity:      "completed",
				SuspendReason: "idle",
				LastSeen:      now.Add(-2 * time.Hour),
				Labels:        map[string]string{"issue": "org/repo#412"},
			},
		}
		listTerminalWidth = func() int { return 80 }
		var err error
		out := captureStdout(t, func() { err = displayAgents(noDecisions, false) })
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		assert.Equal(t, []string{"NAME", "PHASE", "LAST", "ACTIVITY"}, strings.Fields(lines[0]))
		assert.Contains(t, lines[1], "feat-auth-oauth-dev")
		assert.Contains(t, lines[2], "feat-auth-oauth-rev")
		for _, line := range lines {
			assert.LessOrEqual(t, len([]rune(line)), 80, line)
		}
	})

	t.Run("long NAME is never truncated even on narrow TTY", func(t *testing.T) {
		longName := "very-long-agent-name-that-must-stay-copy-pasteable-for-scion-look"
		listTerminalWidth = func() int { return 50 }
		var err error
		out := captureStdout(t, func() {
			err = displayAgents([]api.AgentInfo{{Name: longName, Template: "dev", Phase: "running"}}, false)
		})
		require.NoError(t, err)
		assert.Contains(t, out, longName)
		header := strings.Split(strings.TrimSpace(out), "\n")[0]
		assert.Equal(t, []string{"NAME", "PHASE", "LAST", "ACTIVITY"}, strings.Fields(header))
	})

	t.Run("--wide ignores TTY width and keeps all 11 columns", func(t *testing.T) {
		listTerminalWidth = func() int { return 80 }
		listWide = true
		t.Cleanup(func() { listWide = false })
		var err error
		out := captureStdout(t, func() { err = displayAgents(agents, false) })
		require.NoError(t, err)
		header := strings.Split(strings.TrimSpace(out), "\n")[0]
		assert.Contains(t, header, "HARNESS-CFG")
		assert.Contains(t, header, "LABELS")
	})

	t.Run("non-TTY piped output is unchanged by row width", func(t *testing.T) {
		// Restore the production listTerminalWidth, which sees os.Pipe() as non-TTY.
		listTerminalWidth = prevTermWidth
		var err error
		out := captureStdout(t, func() { err = displayAgents(agents, false) })
		require.NoError(t, err)
		header := strings.Split(strings.TrimSpace(out), "\n")[0]
		assert.Equal(t, []string{"NAME", "TEMPLATE", "PHASE", "LAST", "ACTIVITY", "DECISIONS", "LABELS"}, strings.Fields(header))
	})
}
