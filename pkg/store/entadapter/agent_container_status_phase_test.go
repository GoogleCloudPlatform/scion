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
	"strconv"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The store clears a container status that a phase change outlives: a
// write that moves the phase between live and at rest without a container
// status of its own (ptone/scion#3607). A write that carries one sets it,
// a phase change within live or within at rest keeps it, and stop_queued
// is never cleared here.
func TestUpdateAgentStatus_PhaseChangeClearsOutlivedContainerStatus(t *testing.T) {
	cases := []struct {
		name       string
		fromPhase  string
		fromStatus string
		update     store.AgentStatusUpdate
		wantPhase  string
		wantStatus string
	}{
		{"live to at rest clears", string(state.PhaseRunning), "Up 5 minutes",
			store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}, string(state.PhaseStopped), ""},
		{"at rest to live clears", string(state.PhaseStopped), "exited (0)",
			store.AgentStatusUpdate{Phase: string(state.PhaseStarting)}, string(state.PhaseStarting), ""},
		{"an explicit status is stored", string(state.PhaseRunning), "Up 5 minutes",
			store.AgentStatusUpdate{Phase: string(state.PhaseStopped), ContainerStatus: "stopped"}, string(state.PhaseStopped), "stopped"},
		{"within live keeps it", string(state.PhaseStarting), "Up 1 second",
			store.AgentStatusUpdate{Phase: string(state.PhaseRunning)}, string(state.PhaseRunning), "Up 1 second"},
		{"within at rest keeps it", string(state.PhaseStopped), "exited (1)",
			store.AgentStatusUpdate{Phase: string(state.PhaseError)}, string(state.PhaseError), "exited (1)"},
		{"stop_queued is kept", string(state.PhaseStopped), store.ContainerStatusStopQueued,
			store.AgentStatusUpdate{Phase: string(state.PhaseStarting)}, string(state.PhaseStarting), store.ContainerStatusStopQueued},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, projectID := newTestAgentStore(t)
			a := makeAgent(projectID, "cs-clear")
			a.Phase, a.Activity, a.ContainerStatus = tc.fromPhase, "", tc.fromStatus
			require.NoError(t, s.CreateAgent(ctx, a))

			require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, tc.update))

			got, err := s.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPhase, got.Phase)
			assert.Equal(t, tc.wantStatus, got.ContainerStatus)
		})
	}
}

func TestContainerStatusOutlived(t *testing.T) {
	cases := []struct {
		name                       string
		current, next, currentStat string
		want                       bool
	}{
		{"live to at rest", "running", "stopped", "Up 5 minutes", true},
		{"at rest to live", "stopped", "starting", "exited (0)", true},
		{"live to suspended", "running", "suspended", "running", true},
		{"halted to provisioning", "halted", "provisioning", "exited (137)", true},
		{"within live", "starting", "running", "Up 1 second", false},
		{"within at rest", "stopped", "error", "exited (1)", false},
		{"no phase in the write", "running", "", "Up 5 minutes", false},
		{"same phase", "running", "running", "Up 5 minutes", false},
		{"no stored status", "running", "stopped", "", false},
		{"stop_queued", "stopped", "starting", store.ContainerStatusStopQueued, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, containerStatusOutlived(tc.current, tc.next, tc.currentStat))
		})
	}
}

func TestUpdateAgentStatus_TerminalAgentReportGuard(t *testing.T) {
	for _, tc := range []struct{ from, to string }{{"stopped", "error"}, {"stopped", "running"}, {"error", "running"}} {
		t.Run(tc.from+"_to_"+tc.to, func(t *testing.T) {
			ctx := context.Background()
			s, projectID := newTestAgentStore(t)
			a := makeAgent(projectID, "terminal-report")
			a.Phase = tc.from
			a.Message = "original"
			require.NoError(t, s.CreateAgent(ctx, a))
			require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: tc.to, ReportSource: store.StatusReportSourceAgent, Message: "late report"}))
			got, err := s.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.from, got.Phase)
			assert.Equal(t, "original", got.Message)
		})
	}
}

func TestUpdateAgentStatus_AmbiguousRestartRunningReport(t *testing.T) {
	zero := 0
	for _, tc := range []struct {
		name       string
		phase      string
		claim      store.StartClaimKind
		liveClaim  bool
		preMint    bool
		reportRun  string
		agentToken bool
		stopIntent bool
		report     string
		exitCode   *int
		exitReason string
		want       string
	}{
		{name: "new run", claim: store.StartClaimRestart, reportRun: "run-new", agentToken: true, want: "running"},
		{name: "no claim", reportRun: "run-new", agentToken: true, want: "stopped"},
		{name: "other claim", claim: store.StartClaimUser, reportRun: "run-new", agentToken: true, want: "stopped"},
		{name: "live claim", claim: store.StartClaimRestart, liveClaim: true, reportRun: "run-new", agentToken: true, want: "stopped"},
		{name: "pre-mint run", claim: store.StartClaimRestart, preMint: true, reportRun: "run-old", agentToken: true, want: "stopped"},
		{name: "old run", claim: store.StartClaimRestart, reportRun: "run-old", agentToken: true, want: "stopped"},
		{name: "runless token", claim: store.StartClaimRestart, agentToken: true, want: "stopped"},
		{name: "no agent token", claim: store.StartClaimRestart, reportRun: "run-new", want: "stopped"},
		{name: "stop intent", claim: store.StartClaimRestart, reportRun: "run-new", agentToken: true, stopIntent: true, want: "stopped"},
		{name: "exit code", claim: store.StartClaimRestart, reportRun: "run-new", agentToken: true, exitCode: &zero, want: "stopped"},
		{name: "exit reason", claim: store.StartClaimRestart, reportRun: "run-new", agentToken: true, exitReason: "signaled", want: "stopped"},
		{name: "runtime-only exit reason", claim: store.StartClaimRestart, reportRun: "run-new", agentToken: true, exitReason: "preempted", want: "stopped"},
		{name: "error report", claim: store.StartClaimRestart, reportRun: "run-new", agentToken: true, report: "error", want: "stopped"},
		{name: "error phase", phase: "error", claim: store.StartClaimRestart, reportRun: "run-new", agentToken: true, want: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, projectID := newTestAgentStore(t)
			a := newClaimAgent(t, ctx, s, projectID, "ambiguous-restart")
			// A provisional restart can retain the previous run's exit fields
			// until the new container first reports running.
			require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
				ExitCode: &zero, ExitReason: "signaled", Message: "Previous run stopped",
			}))
			_, err := s.SetAgentRunID(ctx, a.ID, "run-old", nil)
			require.NoError(t, err)
			_, err = s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
			require.NoError(t, err)
			if tc.claim != "" {
				c, err := s.ClaimAgentStart(ctx, a.ID, "hub-1", tc.claim, "", time.Minute)
				require.NoError(t, err)
				if !tc.liveClaim {
					held, err := s.MarkStartUnconfirmed(ctx, a.ID, c.ID, "hub-1", time.Minute)
					require.NoError(t, err)
					require.True(t, held)
				}
			}
			if !tc.preMint {
				_, err := s.SetAgentRunID(ctx, a.ID, "run-new", nil)
				require.NoError(t, err)
			}
			if tc.stopIntent {
				_, err := s.SetRunIntent(ctx, a.ID, store.RunIntentStopped)
				require.NoError(t, err)
			}
			if tc.phase != "" {
				require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: tc.phase}))
			}
			report := tc.report
			if report == "" {
				report = "running"
			}
			require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
				Phase: report, Message: "New run started", ExitCode: tc.exitCode, ExitReason: tc.exitReason,
				ReportSource: store.StatusReportSourceAgent, ReportAgentToken: tc.agentToken, ReportRunID: tc.reportRun,
			}))
			got, err := s.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Phase)
			if tc.want == "running" {
				assert.Nil(t, got.ExitCode)
				assert.Empty(t, got.ExitReason)
				assert.Equal(t, "New run started", got.Message)
			} else {
				assert.Equal(t, "Previous run stopped", got.Message)
			}
		})
	}
}

func TestUpdateAgentStatus_RequestedSignalStopLockedRow(t *testing.T) {
	for _, code := range []int{129, 130, 143} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			ctx := context.Background()
			s, projectID := newTestAgentStore(t)
			a := makeAgent(projectID, "signal-stop")
			a.Phase = "stopped"
			require.NoError(t, s.CreateAgent(ctx, a))
			_, err := s.SetRunIntent(ctx, a.ID, store.RunIntentStopped)
			require.NoError(t, err)
			// A heartbeat classified from a stale running snapshot arrives
			// after the requested stop is committed.
			require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
				Phase: "error", Activity: "crashed", ExitCode: &code, ExitReason: "crashed",
				Message: "Agent crashed", ReportSource: store.StatusReportSourceRuntime,
			}))
			got, err := s.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, "stopped", got.Phase)
			assert.Equal(t, "signaled", got.ExitReason)
			assert.Equal(t, "Agent stopped", got.Message)
			assert.NotEqual(t, "crashed", got.Activity)
		})
	}
}

func TestUpdateAgentStatus_GracefulHeartbeatPreservesConcurrentError(t *testing.T) {
	ctx := context.Background()
	s, projectID := newTestAgentStore(t)
	a := makeAgent(projectID, "concurrent-error")
	a.Phase = "error"
	a.Message = "Agent crashed with exit code 42"
	require.NoError(t, s.CreateAgent(ctx, a))
	_, err := s.SetRunIntent(ctx, a.ID, store.RunIntentStopped)
	require.NoError(t, err)
	code := 143
	// The heartbeat was classified as graceful on an earlier running
	// snapshot. A genuine error settled the run before its update landed.
	require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
		Phase: "stopped", ExitCode: &code, ExitReason: "signaled", Message: "Agent stopped", ReportSource: store.StatusReportSourceRuntime,
	}))
	got, err := s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "error", got.Phase)
	assert.Equal(t, "Agent crashed with exit code 42", got.Message)
}
