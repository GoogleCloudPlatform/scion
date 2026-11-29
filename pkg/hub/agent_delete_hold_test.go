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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type holdTestDispatcher struct {
	mu               sync.Mutex
	deleteCalls      int
	lastCaptureHold  bool
	captureHoldCalls []bool
	deleteErr        error
}

func (d *holdTestDispatcher) DispatchAgentCreate(context.Context, *store.Agent) error { return nil }
func (d *holdTestDispatcher) DispatchAgentProvision(context.Context, *store.Agent) error {
	return nil
}
func (d *holdTestDispatcher) DispatchAgentStart(context.Context, *store.Agent, string) error {
	return nil
}
func (d *holdTestDispatcher) DispatchAgentStop(context.Context, *store.Agent) error    { return nil }
func (d *holdTestDispatcher) DispatchAgentRestart(context.Context, *store.Agent) error { return nil }
func (d *holdTestDispatcher) DispatchAgentDelete(ctx context.Context, _ *store.Agent, _, _, _ bool, _ time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	ch := captureHoldFrom(ctx)
	d.deleteCalls++
	d.lastCaptureHold = ch
	d.captureHoldCalls = append(d.captureHoldCalls, ch)
	return d.deleteErr
}
func (d *holdTestDispatcher) DispatchAgentMessage(context.Context, *store.Agent, string, bool, bool) error {
	return nil
}
func (d *holdTestDispatcher) DispatchCheckAgentPrompt(context.Context, *store.Agent) (bool, error) {
	return false, nil
}
func (d *holdTestDispatcher) DispatchAgentCreateWithGather(context.Context, *store.Agent) (*RemoteEnvRequirementsResponse, error) {
	return nil, nil
}
func (d *holdTestDispatcher) DispatchFinalizeEnv(context.Context, *store.Agent, map[string]string) error {
	return nil
}

func newCaptureHoldTestServer(t *testing.T, trajectoryExpOn bool) (*Server, store.Store, *holdTestDispatcher) {
	t.Helper()
	srv, st := testServerWithStore(t)
	if trajectoryExpOn {
		cur := experiments.Default()
		var active []experiments.Experiment
		for _, e := range cur.All() {
			if e.Name == experiments.TokenomicsTrajectoryCapture {
				e.Default = true
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, cur.Retired())
		require.NoError(t, err)
		srv.config.Experiments = reg
	}
	disp := &holdTestDispatcher{}
	srv.SetDispatcher(disp)
	return srv, st, disp
}

func seedCaptureHoldAgent(t *testing.T, st store.Store, policy string, brokerOnline bool) (*store.Project, *store.Agent) {
	t.Helper()
	ctx := context.Background()
	brokerID := api.NewUUID()
	status := store.BrokerStatusOffline
	if brokerOnline {
		status = store.BrokerStatusOnline
	}
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:            brokerID,
		Name:          "hold-broker-" + brokerID[:8],
		Slug:          "hold-broker-" + brokerID[:8],
		Status:        status,
		LastHeartbeat: time.Now().UTC(),
	}))
	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "hold-proj-" + api.NewUUID()[:8],
		Slug: "hold-proj-" + api.NewUUID()[:8],
	}
	if policy != "" {
		proj.Annotations = map[string]string{
			projectSettingTrajectoryCapture: policy,
		}
	}
	require.NoError(t, st.CreateProject(ctx, proj))
	ag := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "hold-agent-" + api.NewUUID()[:8],
		Name:            "hold-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: brokerID,
		RunID:           "run-" + api.NewUUID()[:8],
		Phase:           string(state.PhaseRunning),
		OwnerID:         DevUserID,
		CreatedBy:       DevUserID,
		Template:        "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, ag))
	return proj, ag
}

func capturePendingBrokerErr(pendingBytes int64, usagePending int, errCode string) error {
	oldest := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	body, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    api.BrokerErrCodeCapturePending,
			"message": "Agent files retained: trajectory capture harvest pending",
			"details": map[string]interface{}{
				"pending_bytes":        pendingBytes,
				"oldest_pending_at":    oldest,
				"usage_events_pending": usagePending,
				"error_code":           errCode,
			},
		},
	})
	return &brokerStatusError{
		StatusCode: http.StatusConflict,
		Body:       string(body),
	}
}

func TestDeletionHoldBackoff_Schedule(t *testing.T) {
	assert.Equal(t, 1*time.Minute, deletionHoldBackoff(0))
	assert.Equal(t, 2*time.Minute, deletionHoldBackoff(1))
	assert.Equal(t, 4*time.Minute, deletionHoldBackoff(2))
	assert.Equal(t, 8*time.Minute, deletionHoldBackoff(3))
	assert.Equal(t, 16*time.Minute, deletionHoldBackoff(4))
	assert.Equal(t, 32*time.Minute, deletionHoldBackoff(5))
	assert.Equal(t, 1*time.Hour, deletionHoldBackoff(6))
	assert.Equal(t, 1*time.Hour, deletionHoldBackoff(20))
}

func TestAgentDeleteHold_H1_ExperimentAndPolicyGating(t *testing.T) {
	t.Run("experiment off sends no captureHold", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, false)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		require.Equal(t, 1, disp.deleteCalls)
		assert.False(t, disp.lastCaptureHold)
	})

	t.Run("policy metadata_only sends no captureHold", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyMetadataOnly, true)

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		require.Equal(t, 1, disp.deleteCalls)
		assert.False(t, disp.lastCaptureHold)
	})

	t.Run("experiment on and policy full sends captureHold=true", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		require.Equal(t, 1, disp.deleteCalls)
		assert.True(t, disp.lastCaptureHold)
	})
}

func TestAgentDeleteHold_H3_HeldRetryBackoffAndGuards(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

	origClock := deleteClock
	t.Cleanup(func() { deleteClock = origClock })
	now := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	deleteClock = func() time.Time { return now }

	// 1. Broker answers 409 capture_pending -> Hub holds the delete (202).
	disp.deleteErr = capturePendingBrokerErr(2048, 2, "hub_unavailable")

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var acc agentDeleteAcceptedResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &acc))
	require.NotNil(t, acc.Deletion)
	assert.Equal(t, store.DeletionStateHeld, acc.Deletion.State)
	assert.Equal(t, store.DeletionCodeCapturePending, acc.Deletion.Code)
	assert.Contains(t, acc.Deletion.Error, "2048 B trajectory pending")
	assert.Contains(t, acc.Deletion.Error, "hub_unavailable")

	ctx := context.Background()
	heldRow, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, heldRow.DeletionState)
	assert.Equal(t, store.DeletionCodeCapturePending, heldRow.DeletionCode)
	assert.Equal(t, 1, heldRow.DeletionRetryCount)
	require.NotNil(t, heldRow.DeletionNextRetryAt)
	assert.Equal(t, now.Add(1*time.Minute), heldRow.DeletionNextRetryAt.UTC())
	assert.True(t, heldRow.DeletionHoldsRow(now))
	assert.NotEmpty(t, heldRow.DeletionRequest)

	// 2. Guards refuse start, restart, wake (startGate), and PATCH update while held.
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"start", http.MethodPost, "/api/v1/agents/" + ag.ID + "/start", ""},
		{"restart", http.MethodPost, "/api/v1/agents/" + ag.ID + "/restart", ""},
		{"update", http.MethodPatch, "/api/v1/agents/" + ag.ID, `{"name":"renamed"}`},
	} {
		r := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		r.Header.Set("Authorization", "Bearer "+testDevToken)
		if tc.body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		assert.Equal(t, http.StatusConflict, w.Code, "%s should be refused with 409 while held: %s", tc.name, w.Body.String())
		assert.Contains(t, w.Body.String(), ErrCodeDeleteInProgress, tc.name)
	}
	wakeRefusal := srv.startGate(ctx, heldRow, startEntryWake)
	require.NotNil(t, wakeRefusal)
	assert.Equal(t, http.StatusConflict, wakeRefusal.HTTPStatus)
	assert.Equal(t, ErrCodeDeleteInProgress, wakeRefusal.Code)

	// 3. Retry singleton before backoff elapses does nothing.
	srv.runDeletionHoldRetryTick(ctx)
	assert.Equal(t, 1, disp.deleteCalls, "should not retry before DeletionNextRetryAt")

	// 4. Advance clock by 1m -> retry runs, gets 409 capture_pending again -> backoff bumps to 2m.
	now = now.Add(1*time.Minute + time.Second)
	srv.runDeletionHoldRetryTick(ctx)
	assert.Equal(t, 2, disp.deleteCalls)
	heldRow2, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, heldRow2.DeletionState)
	assert.Equal(t, 2, heldRow2.DeletionRetryCount)
	require.NotNil(t, heldRow2.DeletionNextRetryAt)
	assert.Equal(t, now.Add(2*time.Minute), heldRow2.DeletionNextRetryAt.UTC())

	// 5. Clear broker error and advance clock by 2m -> retry finishes the delete!
	disp.deleteErr = nil
	now = now.Add(2*time.Minute + time.Second)
	srv.runDeletionHoldRetryTick(ctx)
	assert.Equal(t, 3, disp.deleteCalls)
	_, err = st.GetAgent(ctx, ag.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "agent should be deleted once harvest succeeds")
}

func TestAgentDeleteHold_H4_ForceDeletePermissionAuditAndGap(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	ctx := context.Background()

	// Seed a prior pre_delete harvest row so force_delete copies its pending figures.
	oldest := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Microsecond)
	_, err := st.CreateTrajectoryHarvest(ctx, &store.TrajectoryHarvest{
		HarvestID:          api.NewUUID(),
		HubID:              srv.usageLedgerHubID(),
		ProjectID:          proj.ID,
		AgentID:            ag.ID,
		BrokerID:           ag.RuntimeBrokerID,
		RunID:              ag.RunID,
		Trigger:            telemetrycontract.TrajectoryHarvestTriggerPreDelete,
		Outcome:            telemetrycontract.TrajectoryHarvestOutcomeFailed,
		Trajectory:         telemetrycontract.TrajectoryHarvestTrajectoryError,
		Usage:              telemetrycontract.TrajectoryHarvestUsageError,
		PendingBytes:       4096,
		OldestPendingAt:    &oldest,
		UsageEventsPending: 7,
		ErrorCode:          "hub_unavailable",
		StartedAt:          oldest,
		FinishedAt:         oldest.Add(time.Second),
		CreatedAt:          oldest.Add(time.Second),
	})
	require.NoError(t, err)

	// Create a project-member user (has agent.delete on own agent, lacks project.trajectory.force_delete).
	memberID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          memberID,
		Email:       "member-hold@example.com",
		DisplayName: "Member Hold",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))
	memberRole, err := st.GetRoleByName(ctx, store.ProjectRoleMember)
	require.NoError(t, err)
	require.NoError(t, st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:            api.NewUUID(),
		RoleID:        memberRole.ID,
		PrincipalType: store.PrincipalTypeUser,
		PrincipalID:   memberID,
		ScopeType:     store.RoleScopeProject,
		ScopeID:       proj.ID,
	}))
	// Make member the owner of ag so agent.delete passes.
	ag.OwnerID = memberID
	require.NoError(t, st.UpdateAgent(ctx, ag))

	// 1. Member without project.trajectory.force_delete is refused with 403 capture_force_delete_forbidden.
	memberIdent := NewAuthenticatedUser(memberID, "member-hold@example.com", "Member Hold", store.UserRoleMember, "web")
	reqMember := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true", nil)
	reqMember = reqMember.WithContext(contextWithIdentity(reqMember.Context(), memberIdent))
	recMember := httptest.NewRecorder()
	srv.performAgentDelete(recMember, reqMember, ag)

	require.Equal(t, http.StatusForbidden, recMember.Code, recMember.Body.String())
	assert.Contains(t, recMember.Body.String(), ErrCodeCaptureForceDeleteForbidden)
	assert.Equal(t, 0, disp.deleteCalls, "no broker dispatch should occur when force is forbidden")

	// 2. Privileged caller (admin / project owner) succeeds with captureHold=false,
	//    writes MutationAudit and terminal trajectory_harvests gap row before dispatch.
	reqAdmin := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true&reason=incident-cleanup", nil)
	reqAdmin.Header.Set("Authorization", "Bearer "+testDevToken)
	recAdmin := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recAdmin, reqAdmin)

	require.Equal(t, http.StatusNoContent, recAdmin.Code, recAdmin.Body.String())
	require.Equal(t, 1, disp.deleteCalls)
	assert.False(t, disp.lastCaptureHold, "force delete must dispatch with captureHold=false")

	// Verify terminal trajectory_harvests gap row.
	gap, err := st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
	require.NoError(t, err)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestTriggerForceDelete, gap.Trigger)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeForced, gap.Outcome)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestTrajectorySkipped, gap.Trajectory)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestUsageSkipped, gap.Usage)
	assert.Equal(t, int64(4096), gap.PendingBytes)
	assert.Equal(t, 7, gap.UsageEventsPending)
	require.NotNil(t, gap.OldestPendingAt)
	assert.Equal(t, oldest.UTC(), gap.OldestPendingAt.UTC())

	// Verify MutationAudit row.
	audits, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeTrajForceDelete,
		TargetID:     ag.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, audits.Items, 1)
	assert.Contains(t, audits.Items[0].AfterSummary, `"trajectory_harvest":"forced"`)
	assert.Contains(t, audits.Items[0].AfterSummary, `"reason":"incident-cleanup"`)
}
