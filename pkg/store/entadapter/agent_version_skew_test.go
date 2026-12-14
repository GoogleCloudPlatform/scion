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

//go:build !no_sqlite

package entadapter

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentStore_ReportedRuntimeAndStartupWarnings_Lifecycle(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "skew-agent")
	a.Phase = string(state.PhaseStarting)
	require.NoError(t, s.CreateAgent(ctx, a))

	_, err := s.SetAgentRunID(ctx, a.ID, "run-1", nil)
	require.NoError(t, err)

	digest1 := "sha256:" + strings.Repeat("a", 64)
	require.NoError(t, s.SetAgentReportedImageDigest(ctx, a.ID, "run-1", digest1))

	// Initial startup report writes ReportedRuntime and StartupWarnings.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:            string(state.PhaseRunning),
		Activity:         string(state.ActivityInitializing),
		ReportSource:     store.StatusReportSourceAgent,
		ReportRunID:      "run-1",
		ReportAgentToken: true,
		ReportedRuntime: &store.AgentReportedRuntime{
			ImageVersion:     "v0.12.0",
			ImageRevision:    "1e823035",
			SciontoolVersion: "v0.12.0",
			Capabilities:     []string{"netns-setup"},
		},
		StartupWarnings: []string{"Broker did not advertise git-token-remote"},
	}))

	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ReportedRuntime)
	assert.Equal(t, "v0.12.0", got.ReportedRuntime.ImageVersion)
	assert.Equal(t, "1e823035", got.ReportedRuntime.ImageRevision)
	assert.Equal(t, "v0.12.0", got.ReportedRuntime.SciontoolVersion)
	assert.Equal(t, []string{"netns-setup"}, got.ReportedRuntime.Capabilities)
	assert.Equal(t, digest1, got.ReportedImageDigest)
	assert.Equal(t, []string{"Broker did not advertise git-token-remote"}, got.StartupWarnings)

	// Periodic heartbeat omits ReportedRuntime and StartupWarnings and must not clobber them.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Heartbeat:        true,
		ReportSource:     store.StatusReportSourceAgent,
		ReportRunID:      "run-1",
		ReportAgentToken: true,
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ReportedRuntime)
	assert.Equal(t, "1e823035", got.ReportedRuntime.ImageRevision)
	assert.Equal(t, digest1, got.ReportedImageDigest)
	assert.Equal(t, []string{"Broker did not advertise git-token-remote"}, got.StartupWarnings)

	// Post-dispatch StartWrite with ClearExit/ClearTerminalRemnants must NOT clobber
	// the new run's digest/provenance/warnings that already arrived during dispatch.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:                 string(state.PhaseRunning),
		StartWrite:            true,
		ClearExit:             true,
		ClearTerminalRemnants: true,
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ReportedRuntime)
	assert.Equal(t, digest1, got.ReportedImageDigest)
	assert.Equal(t, []string{"Broker did not advertise git-token-remote"}, got.StartupWarnings)

	// UpdateAgent (generic CRUD) must never clobber these three fields.
	got.TaskSummary = "working"
	got.ReportedRuntime = nil
	got.ReportedImageDigest = ""
	got.StartupWarnings = nil
	require.NoError(t, s.UpdateAgent(ctx, got))

	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ReportedRuntime)
	assert.Equal(t, "1e823035", got.ReportedRuntime.ImageRevision)
	assert.Equal(t, digest1, got.ReportedImageDigest)
	assert.Equal(t, []string{"Broker did not advertise git-token-remote"}, got.StartupWarnings)

	// Stale run report must not overwrite ReportedRuntime or StartupWarnings.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:            string(state.PhaseRunning),
		ReportSource:     store.StatusReportSourceAgent,
		ReportRunID:      "stale-run-0",
		ReportAgentToken: true,
		ReportedRuntime:  &store.AgentReportedRuntime{ImageRevision: "stale"},
		StartupWarnings:  []string{"stale warning"},
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ReportedRuntime)
	assert.Equal(t, "1e823035", got.ReportedRuntime.ImageRevision)
	assert.Equal(t, []string{"Broker did not advertise git-token-remote"}, got.StartupWarnings)

	// Suspended stickiness: agent report while suspended must not overwrite provenance/warnings.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonUser),
	}))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:            string(state.PhaseRunning),
		ReportSource:     store.StatusReportSourceAgent,
		ReportRunID:      "run-1",
		ReportAgentToken: true,
		ReportedRuntime:  &store.AgentReportedRuntime{ImageRevision: "suspended-overwrite"},
		StartupWarnings:  []string{"suspended-overwrite"},
	}))
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.ReportedRuntime)
	assert.Equal(t, "1e823035", got.ReportedRuntime.ImageRevision)
	assert.Equal(t, []string{"Broker did not advertise git-token-remote"}, got.StartupWarnings)

	// Starting a new run (SetAgentRunID with a new RunID) atomically clears all 3 fields.
	prevRun, err := s.SetAgentRunID(ctx, a.ID, "run-2", nil)
	require.NoError(t, err)
	assert.Equal(t, "run-1", prevRun)

	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Nil(t, got.ReportedRuntime)
	assert.Empty(t, got.ReportedImageDigest)
	assert.Empty(t, got.StartupWarnings)
}

func TestAgentStore_ClearExitClearsProvenance(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "clear-exit-agent")
	a.Phase = string(state.PhaseRunning)
	require.NoError(t, s.CreateAgent(ctx, a))

	_, err := s.SetAgentRunID(ctx, a.ID, "run-a", nil)
	require.NoError(t, err)
	digest := "sha256:" + strings.Repeat("b", 64)
	require.NoError(t, s.SetAgentReportedImageDigest(ctx, a.ID, "run-a", digest))
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:           string(state.PhaseRunning),
		ReportedRuntime: &store.AgentReportedRuntime{SciontoolVersion: "v0.12.0"},
		StartupWarnings: []string{"old warning"},
	}))

	// Direct non-StartWrite ClearExit clears all 3 fields.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase:     string(state.PhaseStarting),
		ClearExit: true,
	}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Nil(t, got.ReportedRuntime)
	assert.Empty(t, got.ReportedImageDigest)
	assert.Empty(t, got.StartupWarnings)
}

func TestAgentStore_SetAgentReportedImageDigest_FencingAndSoftDelete(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)

	a := makeAgent(projectID, "digest-agent")
	require.NoError(t, s.CreateAgent(ctx, a))
	_, err := s.SetAgentRunID(ctx, a.ID, "run-1", nil)
	require.NoError(t, err)

	before, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	beforeVer := before.StateVersion

	digest1 := "sha256:" + strings.Repeat("1", 64)
	digest2 := "sha256:" + strings.Repeat("2", 64)

	// Matching runID succeeds and does not bump StateVersion.
	require.NoError(t, s.SetAgentReportedImageDigest(ctx, a.ID, "run-1", digest1))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, digest1, got.ReportedImageDigest)
	assert.Equal(t, beforeVer, got.StateVersion)

	// Mismatched runID returns ErrNotFound and does not overwrite.
	err = s.SetAgentReportedImageDigest(ctx, a.ID, "run-stale", digest2)
	assert.ErrorIs(t, err, store.ErrNotFound)
	got, err = s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, digest1, got.ReportedImageDigest)

	// Soft-deleted row returns ErrNotFound.
	softDeleteAgentAt(t, ctx, s, a.ID, time.Now())
	err = s.SetAgentReportedImageDigest(ctx, a.ID, "run-1", digest2)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Non-existent agent returns ErrNotFound.
	err = s.SetAgentReportedImageDigest(ctx, uuid.NewString(), "run-1", digest2)
	assert.ErrorIs(t, err, store.ErrNotFound)
}
