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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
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
	AgentDispatcher
	mu               sync.Mutex
	deleteCalls      int
	lastCaptureHold  bool
	captureHoldCalls []bool
	lastForceDelete  bool
	forceDeleteCalls []bool
	deleteErr        error
}

func (d *holdTestDispatcher) DispatchAgentDelete(ctx context.Context, _ *store.Agent, _, _, _ bool, _ time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	ch := captureHoldFrom(ctx)
	fd := api.IsForceDeleteFromContext(ctx)
	d.deleteCalls++
	d.lastCaptureHold = ch
	d.captureHoldCalls = append(d.captureHoldCalls, ch)
	d.lastForceDelete = fd
	d.forceDeleteCalls = append(d.forceDeleteCalls, fd)
	return d.deleteErr
}

func newCaptureHoldTestServer(t *testing.T, trajectoryExpOn bool) (*Server, store.Store, *holdTestDispatcher) {
	t.Helper()
	st, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	cfg := testServerConfig()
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
		cfg.Experiments = reg
	}
	srv, st := testServerWithStoreConfig(t, st, cfg)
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
		Capabilities:  &store.BrokerCapabilities{CaptureHold: true},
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
	_, err := st.SetAgentRunID(ctx, ag.ID, ag.RunID, nil)
	require.NoError(t, err)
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
	memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: memberRole.ID,
		PrincipalType:    "user",
		PrincipalID:      memberID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)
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
	audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeTrajForceDelete,
		TargetID:     ag.ID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Contains(t, audits[0].AfterSummary, `"trajectory_harvest":"forced"`)
	assert.Contains(t, audits[0].AfterSummary, `"reason":"incident-cleanup"`)
}

func TestAgentDeleteHold_R4_ProjectAdminSeesHeldCodeAndSummary(t *testing.T) {
	srv, st, _ := newCaptureHoldTestServer(t, true)
	proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	ctx := context.Background()

	// Transition agent to held with code=capture_pending and a summary.
	now := time.Now().UTC().Truncate(time.Microsecond)
	held := store.DeletionStateHeld
	code := store.DeletionCodeCapturePending
	summary := "awaiting trajectory capture harvest (2048 B trajectory pending, hub_unavailable)"
	_, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		State:     &held,
		Code:      &code,
		Error:     &summary,
		StartedAt: &now,
		BumpClaim: true,
	})
	require.NoError(t, err)

	// Create a non-platform-admin project-admin user and a plain project-member user.
	projAdminID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          projAdminID,
		Email:       "proj-admin-hold@example.com",
		DisplayName: "Project Admin",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))
	projAdminRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: projAdminRole.ID,
		PrincipalType:    "user",
		PrincipalID:      projAdminID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)

	memberID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID:          memberID,
		Email:       "plain-member-hold@example.com",
		DisplayName: "Plain Member",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}))
	memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: memberRole.ID,
		PrincipalType:    "user",
		PrincipalID:      memberID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)

	// Project admin (not a platform admin) sees state=held, code=capture_pending, and summary (claim still redacted).
	projAdminIdent := NewAuthenticatedUser(projAdminID, "proj-admin-hold@example.com", "Project Admin", store.UserRoleMember, "web")
	reqAdmin := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+ag.ID, nil)
	reqAdmin = reqAdmin.WithContext(contextWithIdentity(reqAdmin.Context(), projAdminIdent))
	recAdmin := httptest.NewRecorder()
	srv.getAgent(recAdmin, reqAdmin, ag.ID)
	require.Equal(t, http.StatusOK, recAdmin.Code, recAdmin.Body.String())

	var gotAdmin store.Agent
	require.NoError(t, json.Unmarshal(recAdmin.Body.Bytes(), &gotAdmin))
	require.NotNil(t, gotAdmin.Deletion)
	assert.Equal(t, store.DeletionStateHeld, gotAdmin.Deletion.State)
	assert.Equal(t, store.DeletionCodeCapturePending, gotAdmin.Deletion.Code)
	assert.Equal(t, summary, gotAdmin.Deletion.Error)
	assert.Equal(t, int64(0), gotAdmin.Deletion.Claim, "claim remains redacted for non-platform-admins")

	// Plain project member without project.trajectory.force_delete sees state=held, but code and error remain redacted.
	memberIdent := NewAuthenticatedUser(memberID, "plain-member-hold@example.com", "Plain Member", store.UserRoleMember, "web")
	reqMember := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+ag.ID, nil)
	reqMember = reqMember.WithContext(contextWithIdentity(reqMember.Context(), memberIdent))
	recMember := httptest.NewRecorder()
	srv.getAgent(recMember, reqMember, ag.ID)
	require.Equal(t, http.StatusOK, recMember.Code, recMember.Body.String())

	var gotMember store.Agent
	require.NoError(t, json.Unmarshal(recMember.Body.Bytes(), &gotMember))
	require.NotNil(t, gotMember.Deletion)
	assert.Equal(t, store.DeletionStateHeld, gotMember.Deletion.State)
	assert.Empty(t, gotMember.Deletion.Code)
	assert.Empty(t, gotMember.Deletion.Error)
}

func TestAgentDeleteHold_O1_ProjectDeleteWritesAuditAndGap(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	ctx := context.Background()

	// Seed a prior pre_delete harvest row so project deletion copies pending figures.
	oldest := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Microsecond)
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
		Usage:              telemetrycontract.TrajectoryHarvestUsageNoOutbox,
		PendingBytes:       8192,
		OldestPendingAt:    &oldest,
		UsageEventsPending: 2,
		ErrorCode:          "hub_unavailable",
		StartedAt:          oldest,
		FinishedAt:         oldest.Add(time.Second),
		CreatedAt:          oldest.Add(time.Second),
	})
	require.NoError(t, err)

	// Invoke executePostDeletionEffects as project deletion does.
	adminIdent := NewAuthenticatedUser("admin-proj-del", "admin@example.com", "Admin", store.UserRoleAdmin, "web")
	delCtx := contextWithIdentity(ctx, adminIdent)
	srv.executePostDeletionEffects(delCtx, proj.ID, proj, deletionEffectInputs{
		project: proj,
		agents:  []store.Agent{*ag},
	})

	require.Equal(t, 1, disp.deleteCalls)

	// Verify terminal capture_gap row was written.
	gap, err := st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
	require.NoError(t, err)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeForced, gap.Outcome)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestTrajectorySkipped, gap.Trajectory)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestUsageSkipped, gap.Usage)
	assert.Equal(t, int64(8192), gap.PendingBytes)
	assert.Equal(t, 2, gap.UsageEventsPending)
	assert.Equal(t, "project_delete", gap.Error)

	// Verify MutationAudit row was written.
	audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeTrajForceDelete,
		TargetID:     ag.ID,
		Limit:        10,
	})
	require.NoError(t, err)
	require.Len(t, audits, 1)
	assert.Contains(t, audits[0].AfterSummary, `"reason":"project_delete"`)
	assert.Contains(t, audits[0].AfterSummary, `"trajectory_harvest":"forced"`)
}

func TestAgentDeleteHold_O2_RetainedPurgeCapturePendingNeverGivesUp(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	ctx := context.Background()

	// Soft-delete the agent 60 days ago (well past retainedPurgeGiveUp = 30d).
	now := time.Now().UTC().Truncate(time.Microsecond)
	oldDeletedAt := now.Add(-60 * 24 * time.Hour)
	n, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		DeletedAt: &oldDeletedAt,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	ag, err = st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)

	disp.deleteErr = capturePendingBrokerErr(1024, 1, "hub_unavailable")

	cutoff := now.Add(-24 * time.Hour)
	outcome := srv.settleRetainedFiles(ctx, ag, cutoff)
	assert.Equal(t, retainedPurgeKeep, outcome, "capture_pending purge must never silently give up after 30 days")
	assert.True(t, disp.lastCaptureHold, "retained purge on full-capture project must pass captureHold=true")

	// Row must be marked held and visibly compute a held view.
	updated, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, updated.DeletionState)
	assert.Equal(t, store.DeletionCodeCapturePending, updated.DeletionCode)
	assert.Contains(t, updated.DeletionError, "1024 B trajectory pending")

	view := store.ComputeAgentDeletion(updated, now)
	require.NotNil(t, view, "soft-deleted purge-held row must stay visibly held")
	assert.Equal(t, store.DeletionStateHeld, view.State)
	assert.Equal(t, store.DeletionCodeCapturePending, view.Code)
	assert.True(t, view.Soft)

	// Even if broker is later unreachable, retainedPurgeKeepOrGiveUp never gives up on a capture-held row.
	assert.Equal(t, retainedPurgeKeep, srv.retainedPurgeKeepOrGiveUp(srv.agentLifecycleLog, updated, cutoff, "broker not reachable"))
}

func TestAgentDeleteHold_O5_BrokerHarvestRouteRejectsForceEnums(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339)

	// Broker route must reject trigger=force_delete.
	_, _, _, err := validateTrajectoryHarvestReport(&telemetrycontract.TrajectoryHarvestReportRequest{
		HarvestID:  api.NewUUID(),
		Trigger:    telemetrycontract.TrajectoryHarvestTriggerForceDelete,
		Outcome:    telemetrycontract.TrajectoryHarvestOutcomeFailed,
		Trajectory: telemetrycontract.TrajectoryHarvestTrajectorySkipped,
		Usage:      telemetrycontract.TrajectoryHarvestUsageSkipped,
		StartedAt:  now,
		FinishedAt: now,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid trigger")

	// Broker route must reject outcome=forced.
	_, _, _, err = validateTrajectoryHarvestReport(&telemetrycontract.TrajectoryHarvestReportRequest{
		HarvestID:  api.NewUUID(),
		Trigger:    telemetrycontract.TrajectoryHarvestTriggerPreDelete,
		Outcome:    telemetrycontract.TrajectoryHarvestOutcomeForced,
		Trajectory: telemetrycontract.TrajectoryHarvestTrajectorySkipped,
		Usage:      telemetrycontract.TrajectoryHarvestUsageSkipped,
		StartedAt:  now,
		FinishedAt: now,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid outcome")
}

func TestAgentDeleteHold_R3_ForceDeleteOnlyWritesGapOnActualDispatch(t *testing.T) {
	ctx := context.Background()

	t.Run("soft-deleted non-held agent returns 204 with zero dispatches, audits, or gap rows", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

		// Even a plain project member (without project.trajectory.force_delete)
		// gets idempotent 204 and writes no audit/gap row.
		memberID := api.NewUUID()
		require.NoError(t, st.CreateUser(ctx, &store.User{
			ID: memberID, Email: "soft-member@example.com", DisplayName: "Soft Member",
			Role: store.UserRoleMember, Status: store.UserStatusActive,
		}))
		memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID: api.NewUUID(), RoleDefinitionID: memberRole.ID,
			PrincipalType: "user", PrincipalID: memberID,
			ScopeType: store.RoleScopeProject, ScopeID: proj.ID,
		})
		require.NoError(t, err)
		ag.OwnerID = memberID
		require.NoError(t, st.UpdateAgent(ctx, ag))

		// Soft-delete the agent (not purge-held).
		deletedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
		n, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
			DeletedAt: &deletedAt,
		})
		require.NoError(t, err)
		require.Equal(t, 1, n)
		ag, err = st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)

		memberIdent := NewAuthenticatedUser(memberID, "soft-member@example.com", "Soft Member", store.UserRoleMember, "web")
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), memberIdent))
		rec := httptest.NewRecorder()
		srv.performAgentDelete(rec, req, ag)

		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assert.Equal(t, 0, disp.deleteCalls)

		_, err = st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
		assert.ErrorIs(t, err, store.ErrNotFound, "soft-deleted 204 must not write a capture_gap row")

		audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeTrajForceDelete,
			TargetID:     ag.ID,
			Limit:        10,
		})
		require.NoError(t, err)
		assert.Empty(t, audits, "soft-deleted 204 must not write a force_delete audit row")
	})

	t.Run("force on a live deleting agent joins without writing audit or gap rows", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

		// Put the agent into an active deleting state (live lease).
		now := time.Now().UTC().Truncate(time.Microsecond)
		lease := now.Add(60 * time.Second)
		deleting := store.DeletionStateDeleting
		_, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
			State:     &deleting,
			StartedAt: &now,
			LeaseAt:   &lease,
			BumpClaim: true,
		})
		require.NoError(t, err)

		// Finish the live delete asynchronously shortly after join starts so
		// joinAgentDeletion returns 204 quickly.
		go func() {
			time.Sleep(50 * time.Millisecond)
			_ = st.DeleteAgent(context.Background(), ag.ID)
			srv.events.PublishAgentDeleted(context.Background(), ag.ID, ag.ProjectID)
		}()

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true", nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assert.Equal(t, 0, disp.deleteCalls, "joining a live delete must not dispatch again")

		_, err = st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
		assert.ErrorIs(t, err, store.ErrNotFound, "joining a live delete must not write a capture_gap row")

		audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeTrajForceDelete,
			TargetID:     ag.ID,
			Limit:        10,
		})
		require.NoError(t, err)
		assert.Empty(t, audits, "joining a live delete must not write a force_delete audit row")
	})

	t.Run("purge-held soft-deleted agent requires force_delete permission and resolves cleanly", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

		// Unprivileged member gets 403 capture_force_delete_forbidden.
		memberID := api.NewUUID()
		require.NoError(t, st.CreateUser(ctx, &store.User{
			ID: memberID, Email: "purge-member@example.com", DisplayName: "Purge Member",
			Role: store.UserRoleMember, Status: store.UserStatusActive,
		}))
		memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID: api.NewUUID(), RoleDefinitionID: memberRole.ID,
			PrincipalType: "user", PrincipalID: memberID,
			ScopeType: store.RoleScopeProject, ScopeID: proj.ID,
		})
		require.NoError(t, err)
		ag.OwnerID = memberID
		require.NoError(t, st.UpdateAgent(ctx, ag))

		// Soft-delete and mark purge-held.
		now := time.Now().UTC().Truncate(time.Microsecond)
		oldDeletedAt := now.Add(-45 * 24 * time.Hour)
		held := store.DeletionStateHeld
		code := store.DeletionCodeCapturePending
		summary := "awaiting trajectory capture harvest (512 B trajectory pending, hub_unavailable)"
		n, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
			DeletedAt: &oldDeletedAt,
			State:     &held,
			Code:      &code,
			Error:     &summary,
		})
		require.NoError(t, err)
		require.Equal(t, 1, n)
		heldRow, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)

		memberIdent := NewAuthenticatedUser(memberID, "purge-member@example.com", "Purge Member", store.UserRoleMember, "web")
		reqDeny := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true", nil)
		reqDeny = reqDeny.WithContext(contextWithIdentity(reqDeny.Context(), memberIdent))
		recDeny := httptest.NewRecorder()
		srv.performAgentDelete(recDeny, reqDeny, heldRow)
		require.Equal(t, http.StatusForbidden, recDeny.Code, recDeny.Body.String())
		assert.Contains(t, recDeny.Body.String(), ErrCodeCaptureForceDeleteForbidden)
		assert.Equal(t, 0, disp.deleteCalls)

		// Privileged caller resolves purge-held agent: writes audit+gap, dispatches with captureHold=false, purges row.
		reqForce := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true&reason=broker-decommissioned", nil)
		reqForce.Header.Set("Authorization", "Bearer "+testDevToken)
		recForce := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recForce, reqForce)

		require.Equal(t, http.StatusNoContent, recForce.Code, recForce.Body.String())
		require.Equal(t, 1, disp.deleteCalls)
		assert.False(t, disp.lastCaptureHold, "forced purge-held dispatch must send captureHold=false")
		assert.True(t, disp.lastForceDelete, "forced purge-held dispatch must carry api.ContextWithForceDelete (O6.1)")

		_, err = st.GetAgent(ctx, ag.ID)
		assert.ErrorIs(t, err, store.ErrNotFound, "purge-held soft-deleted record must be purged")

		gap, err := st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
		require.NoError(t, err)
		assert.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeForced, gap.Outcome)
		assert.Equal(t, "broker-decommissioned", gap.Error)

		audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
			MutationType: mutationTypeTrajForceDelete,
			TargetID:     ag.ID,
			Limit:        10,
		})
		require.NoError(t, err)
		require.Len(t, audits, 1)
	})
}

func TestAgentDeleteHold_O3_HeldRetryGenericBrokerErrorStaysHeld(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	ctx := context.Background()

	origClock := deleteClock
	t.Cleanup(func() { deleteClock = origClock })
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	deleteClock = func() time.Time { return now }

	// 1. Initial delete is held by broker 409 capture_pending.
	disp.deleteErr = capturePendingBrokerErr(2048, 1, "hub_unavailable")
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	held1, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	require.Equal(t, store.DeletionStateHeld, held1.DeletionState)
	require.Equal(t, 1, held1.DeletionRetryCount)
	origSummary := held1.DeletionError

	// 2. On retry, broker returns a generic 502 error.
	disp.deleteErr = &brokerStatusError{StatusCode: http.StatusBadGateway, Body: `{"error":{"code":"runtime_error","message":"broker crashed"}}`}
	now = now.Add(1*time.Minute + time.Second)
	srv.runDeletionHoldRetryTick(ctx)

	// Row must STAY held (never rolled back to failed or running) with bumped
	// backoff and a refreshed summary naming the latest retry error (P6.2 O1/O3).
	held2, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, held2.DeletionState, "generic retry error must keep row held")
	assert.Equal(t, store.DeletionCodeCapturePending, held2.DeletionCode)
	assert.Equal(t, string(state.PhaseStopped), held2.Phase, "held row must stay stopped, never roll back to running")
	assert.NotEqual(t, origSummary, held2.DeletionError, "retry error must refresh stale capture summary (O1)")
	assert.Contains(t, held2.DeletionError, "runtime_error")
	assert.NotContains(t, held2.DeletionError, "hub_unavailable")
	assert.Equal(t, 2, held2.DeletionRetryCount)
	require.NotNil(t, held2.DeletionNextRetryAt)
	assert.Equal(t, now.Add(2*time.Minute), held2.DeletionNextRetryAt.UTC())
}

func TestAgentDeleteHold_O2_ContainerStopFailedDoesNotMarkStopped(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	ctx := context.Background()

	// Broker answers 409 capture_pending with container_stop_failed=true.
	body, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    api.BrokerErrCodeCapturePending,
			"message": "Agent files retained: trajectory capture harvest pending",
			"details": map[string]interface{}{
				"pending_bytes":         0,
				"usage_events_pending":  0,
				"error_code":            "harvest_not_run",
				"container_stop_failed": true,
			},
		},
	})
	disp.deleteErr = &brokerStatusError{StatusCode: http.StatusConflict, Body: string(body)}

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	heldRow, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, heldRow.DeletionState)
	assert.Equal(t, store.DeletionCodeCapturePending, heldRow.DeletionCode)
	assert.Contains(t, heldRow.DeletionError, "harvest_not_run")
	assert.Contains(t, heldRow.DeletionError, "container_stop_failed")
	assert.NotEqual(t, string(state.PhaseStopped), heldRow.Phase,
		"Hub must not record phase=stopped when broker reported container_stop_failed (O2)")
}

func TestAgentDeleteHold_R1_SoftDeleteFileRemovalMatrix(t *testing.T) {
	t.Run("soft_delete_retention>0 with retain_files=false sends captureHold=true and holds on 409", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		srv.config.SoftDeleteRetention = 7 * 24 * time.Hour
		srv.config.SoftDeleteRetainFiles = false
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
		ctx := context.Background()

		disp.deleteErr = capturePendingBrokerErr(1024, 1, "hub_unavailable")
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		require.Equal(t, 1, disp.deleteCalls)
		assert.True(t, disp.lastCaptureHold, "soft delete with retain_files=false removes files and must send captureHold=true")

		heldRow, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateHeld, heldRow.DeletionState)
		assert.Equal(t, store.DeletionCodeCapturePending, heldRow.DeletionCode)
		assert.True(t, heldRow.DeletedAt.IsZero(), "held soft delete must not mark DeletedAt yet")

		// Retry succeeds: stored request replays as soft delete and sets DeletedAt.
		disp.deleteErr = nil
		origClock := deleteClock
		t.Cleanup(func() { deleteClock = origClock })
		deleteClock = func() time.Time { return time.Now().UTC().Add(5 * time.Minute) }
		srv.runDeletionHoldRetryTick(ctx)

		softDeleted, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.False(t, softDeleted.DeletedAt.IsZero(), "held soft delete must replay as soft delete on retry")
		assert.Equal(t, store.DeletionStateNone, softDeleted.DeletionState)
	})

	t.Run("soft_delete_retention>0 with retain_files=true sends captureHold=false and does not hold", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		srv.config.SoftDeleteRetention = 7 * 24 * time.Hour
		srv.config.SoftDeleteRetainFiles = true
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		require.Equal(t, 1, disp.deleteCalls)
		assert.False(t, disp.lastCaptureHold, "soft delete with retain_files=true keeps files and must not send captureHold=true")
	})
}

func TestAgentDeleteHold_O5_ForceWithDeleteFilesFalseSkipsGateAndGap(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	ctx := context.Background()

	// Create a regular member who owns the agent (can delete, lacks project.trajectory.force_delete).
	memberID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: memberID, Email: "o5-member@example.com", DisplayName: "O5 Member",
		Role: store.UserRoleMember, Status: "active",
	}))
	memberRole, err := st.GetRoleDefinitionByName(ctx, "project-member", store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID: api.NewUUID(), RoleDefinitionID: memberRole.ID,
		PrincipalType: "user", PrincipalID: memberID,
		ScopeType: store.RoleScopeProject, ScopeID: proj.ID,
	})
	require.NoError(t, err)
	ag.OwnerID = memberID
	require.NoError(t, st.UpdateAgent(ctx, ag))

	memberIdent := NewAuthenticatedUser(memberID, "o5-member@example.com", "O5 Member", store.UserRoleMember, "web")
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true&deleteFiles=false", nil)
	req = req.WithContext(contextWithIdentity(req.Context(), memberIdent))
	rec := httptest.NewRecorder()
	srv.performAgentDelete(rec, req, ag)

	require.Equal(t, http.StatusNoContent, rec.Code, "force=true&deleteFiles=false removes no files and must not return 403 (body=%s)", rec.Body.String())
	require.Equal(t, 1, disp.deleteCalls)
	assert.False(t, disp.lastCaptureHold)

	// No force_delete audit or capture_gap harvest row should be written.
	_, err = st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
	assert.ErrorIs(t, err, store.ErrNotFound, "no capture_gap row when deleteFiles=false")
	audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{
		MutationType: mutationTypeTrajForceDelete,
		TargetID:     ag.ID,
		Limit:        10,
	})
	require.NoError(t, err)
	assert.Empty(t, audits, "no force_delete MutationAudit when deleteFiles=false")
}

func TestAgentDeleteHold_O6_ProjectOwnerAndAdminForceDeleteAuthorized(t *testing.T) {
	for _, tc := range []struct {
		roleName   string
		wantStatus int
		wantGap    bool
	}{
		{roleName: "project-owner", wantStatus: http.StatusNoContent, wantGap: true},
		{roleName: "project-admin", wantStatus: http.StatusNoContent, wantGap: true},
		{roleName: "project-member", wantStatus: http.StatusForbidden, wantGap: false},
	} {
		t.Run(tc.roleName, func(t *testing.T) {
			srv, st, disp := newCaptureHoldTestServer(t, true)
			proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
			ctx := context.Background()

			userID := api.NewUUID()
			email := tc.roleName + "@example.com"
			require.NoError(t, st.CreateUser(ctx, &store.User{
				ID: userID, Email: email, DisplayName: tc.roleName,
				Role: store.UserRoleMember, Status: "active",
			}))
			roleDef, err := st.GetRoleDefinitionByName(ctx, tc.roleName, store.RoleScopeProject)
			require.NoError(t, err)
			_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
				ID: api.NewUUID(), RoleDefinitionID: roleDef.ID,
				PrincipalType: "user", PrincipalID: userID,
				ScopeType: store.RoleScopeProject, ScopeID: proj.ID,
			})
			require.NoError(t, err)
			ag.OwnerID = userID
			require.NoError(t, st.UpdateAgent(ctx, ag))

			// Hold the agent first.
			held := store.DeletionStateHeld
			code := store.DeletionCodeCapturePending
			summary := "awaiting trajectory capture harvest (512 B trajectory pending, hub_unavailable)"
			n, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
				State: &held, Code: &code, Error: &summary, ClearLeaseAt: true, BumpClaim: true,
			})
			require.NoError(t, err)
			require.Equal(t, 1, n)
			heldRow, err := st.GetAgent(ctx, ag.ID)
			require.NoError(t, err)

			ident := NewAuthenticatedUser(userID, email, tc.roleName, store.UserRoleMember, "web")
			assert.Equal(t, tc.wantGap, srv.authorizeTrajectoryForceDelete(ctx, ident, heldRow),
				"authorizeTrajectoryForceDelete(%s) mismatch", tc.roleName)

			req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true&reason=role-test", nil)
			req = req.WithContext(contextWithIdentity(req.Context(), ident))
			rec := httptest.NewRecorder()
			srv.performAgentDelete(rec, req, heldRow)

			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			if tc.wantGap {
				require.Equal(t, 1, disp.deleteCalls)
				assert.False(t, disp.lastCaptureHold)
				assert.True(t, disp.lastForceDelete)
				gap, err := st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
				require.NoError(t, err)
				assert.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeForced, gap.Outcome)
			} else {
				assert.Contains(t, rec.Body.String(), ErrCodeCaptureForceDeleteForbidden)
				assert.Equal(t, 0, disp.deleteCalls)
			}
		})
	}
}

// TestAgentDeleteHold_R1_PurgeHeldGenericErrorKeepsHold reproduces Pass 5 R1:
// a purge-held soft-deleted agent whose subsequent purge retry hits a generic
// non-capture broker error (503, 400, run mismatch) MUST remain visibly held
// (deletion_state=held, deletion_code=capture_pending) and MUST NOT be purged
// even after the 30-day retainedPurgeGiveUp window.
func TestAgentDeleteHold_R1_PurgeHeldGenericErrorKeepsHold(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	ctx := context.Background()
	_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

	// Soft-delete the agent 60 days ago (past retainedPurgeGiveUp = 30d).
	oldDeletedAt := time.Now().UTC().Add(-60 * 24 * time.Hour)
	n, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		DeletedAt: &oldDeletedAt,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	cutoff := time.Now().UTC()

	// Tick 1: broker refuses with 409 capture_pending -> row enters held.
	disp.deleteErr = capturePendingBrokerErr(4096, 2, "hub_unavailable")
	purged, err := srv.purgeExpiredAgents(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 0, purged)

	row, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, row.DeletionState)
	assert.Equal(t, store.DeletionCodeCapturePending, row.DeletionCode)

	// Tick 2: broker returns a generic 503 error. Hold MUST survive!
	disp.deleteErr = &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: `{"error":{"code":"unavailable","message":"broker restarting"}}`}
	purged, err = srv.purgeExpiredAgents(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 0, purged)

	row, err = st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, row.DeletionState, "generic 503 must not clear purge hold")
	assert.Equal(t, store.DeletionCodeCapturePending, row.DeletionCode)

	// Tick 3: broker returns 400 or run_mismatch -> hold STILL survives and record is NOT purged.
	disp.deleteErr = &DeleteRunMismatchError{RequestedRunID: ag.RunID, CurrentRunID: "other-run"}
	purged, err = srv.purgeExpiredAgents(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 0, purged)

	row, err = st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, row.DeletionState, "run_mismatch must not drop purge hold")
	assert.Equal(t, store.DeletionCodeCapturePending, row.DeletionCode)

	// Explicit loss path (H3a exit 3): if the broker record is permanently
	// removed, purge writes a MutationAudit (trajectory_harvest=lost) +
	// terminal capture_gap row before purging the soft-deleted agent.
	require.NoError(t, st.DeleteRuntimeBroker(ctx, ag.RuntimeBrokerID))
	purged, err = srv.purgeExpiredAgents(ctx, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 1, purged)

	gap, err := st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
	require.NoError(t, err)
	require.NotNil(t, gap)
	assert.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeForced, gap.Outcome)
	assert.Equal(t, "capture_gap", gap.ErrorCode)
	assert.Equal(t, "broker_not_found", gap.Error)
}

// TestAgentDeleteHold_R2_HeldRetryRunMismatchAndPlacementStayHeld reproduces
// Pass 5 R2: a held retry that hits DeleteRunMismatchError or a placement
// refusal MUST stay in deletion_state=held with phase=stopped and bumped
// backoff instead of rolling back to failed/conflict with phase=running.
func TestAgentDeleteHold_R2_HeldRetryRunMismatchAndPlacementStayHeld(t *testing.T) {
	t.Run("run mismatch on held retry keeps hold and phase=stopped", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		ctx := context.Background()
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

		// First delete: broker responds 409 capture_pending -> held, phase=stopped.
		disp.deleteErr = capturePendingBrokerErr(1024, 1, "hub_unavailable")
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		heldRow, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		require.Equal(t, store.DeletionStateHeld, heldRow.DeletionState)
		require.Equal(t, string(state.PhaseStopped), heldRow.Phase)
		retryBefore := heldRow.DeletionRetryCount

		// Make backoff due and retry with broker returning DeleteRunMismatchError.
		past := time.Now().UTC().Add(-1 * time.Minute)
		_, err = st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{}, store.DeletionFields{NextRetryAt: &past})
		require.NoError(t, err)

		disp.deleteErr = &DeleteRunMismatchError{RequestedRunID: ag.RunID, CurrentRunID: "different-run"}
		srv.runDeletionHoldRetryTick(ctx)

		after, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateHeld, after.DeletionState, "run_mismatch must not drop hold")
		assert.Equal(t, store.DeletionCodeCapturePending, after.DeletionCode)
		assert.Equal(t, string(state.PhaseStopped), after.Phase, "run_mismatch must not revive phase=running")
		assert.Greater(t, after.DeletionRetryCount, retryBefore)
		require.NotNil(t, after.DeletionNextRetryAt)
		assert.True(t, after.DeletionNextRetryAt.After(time.Now().UTC()))
	})

	t.Run("placement refusal on held retry keeps hold and phase=stopped", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		ctx := context.Background()
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

		// First delete: broker responds 409 capture_pending -> held, phase=stopped.
		disp.deleteErr = capturePendingBrokerErr(2048, 1, "hub_unavailable")
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		heldRow, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		require.Equal(t, store.DeletionStateHeld, heldRow.DeletionState)
		require.Equal(t, string(state.PhaseStopped), heldRow.Phase)
		retryBefore := heldRow.DeletionRetryCount

		// Make backoff due and retry with dispatcher returning a placement refusal.
		past := time.Now().UTC().Add(-1 * time.Minute)
		_, err = st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{}, store.DeletionFields{NextRetryAt: &past})
		require.NoError(t, err)

		disp.deleteErr = &PlacementConflictError{Refusal: &RuntimeTargetRefusal{
			Code:    ErrCodeRuntimeTargetPinStale,
			Message: "pinned broker no longer matches saved placement",
		}}
		srv.runDeletionHoldRetryTick(ctx)

		after, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateHeld, after.DeletionState, "placement refusal must not drop hold")
		assert.Equal(t, store.DeletionCodeCapturePending, after.DeletionCode)
		assert.Equal(t, string(state.PhaseStopped), after.Phase, "placement refusal must not revive phase=running")
		assert.Greater(t, after.DeletionRetryCount, retryBefore)
	})
}

// TestAgentDeleteHold_R3_ProjectDeleteWritesGapForSoftDeletedAndPurgeHeldAgents
// reproduces Pass 5 R3: deleting a full-capture project MUST record a
// MutationAudit + terminal capture_gap row for soft-deleted purge-held agents
// and soft-deleted retained-file agents, not just live agents.
func TestAgentDeleteHold_R3_ProjectDeleteWritesGapForSoftDeletedAndPurgeHeldAgents(t *testing.T) {
	srv, st, _ := newCaptureHoldTestServer(t, true)
	ctx := context.Background()
	proj, agHeld := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

	// Agent 1: soft-deleted and purge-held.
	deletedAt := time.Now().UTC().Add(-2 * time.Hour)
	held := store.DeletionStateHeld
	code := store.DeletionCodeCapturePending
	summary := "awaiting trajectory capture harvest (512 B pending)"
	n, err := st.UpdateAgentDeletion(ctx, agHeld.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		DeletedAt: &deletedAt,
		State:     &held,
		Code:      &code,
		Error:     &summary,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// Agent 2: soft-deleted with retained files (RuntimeBrokerID + RunID set, not yet held).
	agSoft := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "soft-retained-" + api.NewUUID()[:8],
		Name:            "soft-retained",
		ProjectID:       proj.ID,
		RuntimeBrokerID: agHeld.RuntimeBrokerID,
		RunID:           "run-soft-" + api.NewUUID()[:8],
		Phase:           string(state.PhaseStopped),
		OwnerID:         DevUserID,
		CreatedBy:       DevUserID,
		Template:        "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, agSoft))
	_, err = st.SetAgentRunID(ctx, agSoft.ID, agSoft.RunID, nil)
	require.NoError(t, err)
	n, err = st.UpdateAgentDeletion(ctx, agSoft.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		DeletedAt: &deletedAt,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// Delete the project via HTTP (force=true).
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/projects/"+proj.ID+"?force=true", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	// Both soft-deleted agents must have terminal capture_gap rows.
	for _, id := range []string{agHeld.ID, agSoft.ID} {
		gap, err := st.LatestTrajectoryHarvest(ctx, id, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
		require.NoError(t, err, "expected capture_gap row for soft-deleted agent %s", id)
		require.NotNil(t, gap)
		assert.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeForced, gap.Outcome)
		assert.Equal(t, "capture_gap", gap.ErrorCode)
		assert.Equal(t, "project_delete", gap.Error)
	}
}

// TestAgentDeleteHold_Pass6R1_HeldForceWithDeleteFilesFalseRequiresPermissionAndAudit
// reproduces Pass 6 R1: an already-held agent cannot exit hold via
// DELETE ?force=true&deleteFiles=false without project.trajectory.force_delete
// and synchronous MutationAudit + terminal capture_gap rows. Also verifies the
// defense-in-depth invariant that an unaudited force plan cannot exit hold.
func TestAgentDeleteHold_Pass6R1_HeldForceWithDeleteFilesFalseRequiresPermissionAndAudit(t *testing.T) {
	setupUserWithRole := func(t *testing.T, st store.Store, projID, roleName string) (string, Identity) {
		t.Helper()
		ctx := context.Background()
		userID := api.NewUUID()
		email := roleName + "-" + userID[:8] + "@example.com"
		require.NoError(t, st.CreateUser(ctx, &store.User{
			ID: userID, Email: email, DisplayName: roleName,
			Role: store.UserRoleMember, Status: "active",
		}))
		roleDef, err := st.GetRoleDefinitionByName(ctx, roleName, store.RoleScopeProject)
		require.NoError(t, err)
		_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
			ID: api.NewUUID(), RoleDefinitionID: roleDef.ID,
			PrincipalType: "user", PrincipalID: userID,
			ScopeType: store.RoleScopeProject, ScopeID: projID,
		})
		require.NoError(t, err)
		return userID, NewAuthenticatedUser(userID, email, roleName, store.UserRoleMember, "web")
	}

	t.Run("member without force_delete on held agent with deleteFiles=false -> 403 and stays held", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		ctx := context.Background()
		proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
		memberID, memberIdent := setupUserWithRole(t, st, proj.ID, "project-member")
		ag.OwnerID = memberID
		require.NoError(t, st.UpdateAgent(ctx, ag))

		// Put the agent into held via the real DELETE handler.
		disp.deleteErr = capturePendingBrokerErr(2048, 1, "hub_unavailable")
		req1 := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req1.Header.Set("Authorization", "Bearer "+testDevToken)
		rec1 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec1, req1)
		require.Equal(t, http.StatusAccepted, rec1.Code, rec1.Body.String())

		heldRow, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		require.Equal(t, store.DeletionStateHeld, heldRow.DeletionState)
		require.False(t, srv.authorizeTrajectoryForceDelete(ctx, memberIdent, heldRow))

		// Member tries DELETE ?force=true&deleteFiles=false -> MUST be 403 and remain held.
		disp.deleteErr = nil
		req2 := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true&deleteFiles=false", nil)
		req2 = req2.WithContext(contextWithIdentity(req2.Context(), memberIdent))
		rec2 := httptest.NewRecorder()
		srv.performAgentDelete(rec2, req2, heldRow)

		require.Equal(t, http.StatusForbidden, rec2.Code, rec2.Body.String())
		assert.Contains(t, rec2.Body.String(), ErrCodeCaptureForceDeleteForbidden)
		assert.Equal(t, 1, disp.deleteCalls, "no second broker dispatch should occur")

		after, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateHeld, after.DeletionState)
		assert.Equal(t, store.DeletionCodeCapturePending, after.DeletionCode)

		_, err = st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
		assert.ErrorIs(t, err, store.ErrNotFound)
	})

	t.Run("holder of force_delete on held agent with deleteFiles=false -> 204 with audit and gap", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		ctx := context.Background()
		proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
		adminID, adminIdent := setupUserWithRole(t, st, proj.ID, "project-admin")
		ag.OwnerID = adminID
		require.NoError(t, st.UpdateAgent(ctx, ag))

		// Put the agent into held via the real DELETE handler.
		disp.deleteErr = capturePendingBrokerErr(2048, 1, "hub_unavailable")
		req1 := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req1.Header.Set("Authorization", "Bearer "+testDevToken)
		rec1 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec1, req1)
		require.Equal(t, http.StatusAccepted, rec1.Code, rec1.Body.String())

		heldRow, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		require.Equal(t, store.DeletionStateHeld, heldRow.DeletionState)
		require.True(t, srv.authorizeTrajectoryForceDelete(ctx, adminIdent, heldRow))

		// Project admin calls DELETE ?force=true&deleteFiles=false -> 204 + audit + gap.
		disp.deleteErr = nil
		req2 := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true&deleteFiles=false&reason=pass6-r1", nil)
		req2 = req2.WithContext(contextWithIdentity(req2.Context(), adminIdent))
		rec2 := httptest.NewRecorder()
		srv.performAgentDelete(rec2, req2, heldRow)

		require.Equal(t, http.StatusNoContent, rec2.Code, rec2.Body.String())
		_, err = st.GetAgent(ctx, ag.ID)
		assert.ErrorIs(t, err, store.ErrNotFound)

		gap, err := st.LatestTrajectoryHarvest(ctx, ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
		require.NoError(t, err)
		require.NotNil(t, gap)
		assert.Equal(t, telemetrycontract.TrajectoryHarvestOutcomeForced, gap.Outcome)
		assert.Equal(t, "capture_gap", gap.ErrorCode)
		assert.Equal(t, "pass6-r1", gap.Error)

		audits, _, err := st.ListMutationAudits(ctx, store.MutationAuditFilter{TargetID: ag.ID, Limit: 10})
		require.NoError(t, err)
		foundAudit := false
		for _, a := range audits {
			if a.MutationType == mutationTypeTrajForceDelete {
				foundAudit = true
				break
			}
		}
		assert.True(t, foundAudit, "expected MutationAudit record for force delete")
	})

	t.Run("defense in depth: engine force without forceAuditWritten cannot exit hold", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		ctx := context.Background()
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

		// Put agent into held.
		disp.deleteErr = capturePendingBrokerErr(1024, 1, "hub_unavailable")
		req1 := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req1.Header.Set("Authorization", "Bearer "+testDevToken)
		rec1 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec1, req1)
		require.Equal(t, http.StatusAccepted, rec1.Code, rec1.Body.String())

		// Claim with force=true directly without setting plan.forceAuditWritten.
		disp.deleteErr = nil
		plan, err := srv.claimAgentDeletion(ctx, ag.ID, agentDeleteParams{
			deleteFiles: false,
			force:       true,
			requestedBy: "bypass-test",
		})
		require.NoError(t, err)
		require.NotNil(t, plan)
		require.True(t, plan.wasHeld)
		require.False(t, plan.forceAuditWritten)

		done := srv.runAgentDeletion(ctx, plan)
		<-done

		// Choke point kept the row held and prevented finalize.
		after, err := st.GetAgent(ctx, ag.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateHeld, after.DeletionState)
		assert.Equal(t, store.DeletionCodeCapturePending, after.DeletionCode)
	})
}

// TestAgentDeleteHold_Pass6O2_ProjectDeletePaginatesBeyond1000SoftDeletedAgents
// verifies Pass 6 O2: when a project has >1000 soft-deleted agents created
// after a live agent, preEnumerateDeletionEffects paginates through all pages
// so the live agent is still enumerated, dispatched, and given a capture_gap row.
func TestAgentDeleteHold_Pass6O2_ProjectDeletePaginatesBeyond1000SoftDeletedAgents(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	ctx := context.Background()
	proj, liveAg := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

	// Seed 1,005 soft-deleted agents created AFTER liveAg so that under
	// ORDER BY created DESC they completely fill the first page of 1,000.
	baseCreated := time.Now().UTC().Add(time.Second)
	deletedAt := baseCreated.Add(time.Minute)
	for i := 0; i < 1005; i++ {
		id := api.NewUUID()
		created := baseCreated.Add(time.Duration(i) * time.Millisecond)
		require.NoError(t, st.CreateAgent(ctx, &store.Agent{
			ID:        id,
			Slug:      "sd-" + id[:8],
			Name:      "sd",
			ProjectID: proj.ID,
			Phase:     string(state.PhaseStopped),
			OwnerID:   DevUserID,
			CreatedBy: DevUserID,
			Template:  "developer",
			Created:   created,
			Updated:   created,
		}))
		n, err := st.UpdateAgentDeletion(ctx, id, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
			DeletedAt: &deletedAt,
		})
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}

	// preEnumerateDeletionEffects must paginate and include liveAg + all 1,005 soft-deleted rows.
	inputs := srv.preEnumerateDeletionEffects(ctx, proj.ID)
	assert.Len(t, inputs.agents, 1006)
	foundLive := false
	for _, a := range inputs.agents {
		if a.ID == liveAg.ID {
			foundLive = true
			break
		}
	}
	require.True(t, foundLive, "live agent must not be crowded out by >1000 soft-deleted rows")

	// Delete the project via HTTP and verify the live agent was dispatched and got a capture_gap row.
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/projects/"+proj.ID+"?force=true", nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	assert.Equal(t, 1, disp.deleteCalls, "live agent must receive broker delete dispatch")
	gap, err := st.LatestTrajectoryHarvest(ctx, liveAg.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
	require.NoError(t, err)
	require.NotNil(t, gap)
	assert.Equal(t, "project_delete", gap.Error)
}

func capturePendingContainerStopFailedErr() error {
	oldest := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	body, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    api.BrokerErrCodeCapturePending,
			"message": "Agent files retained: trajectory capture harvest pending",
			"details": map[string]interface{}{
				"pending_bytes":         1024,
				"oldest_pending_at":     oldest,
				"usage_events_pending":  2,
				"error_code":            "harvest_unavailable",
				"container_stop_failed": true,
			},
		},
	})
	return &brokerStatusError{
		StatusCode: http.StatusConflict,
		Body:       string(body),
	}
}

// TestAgentDeleteHold_HeartbeatReconcileLeavesHeldAgentAlone verifies
// ptone/scion#10610 item 2(1): an agent with deletion_state=held — including
// the ContainerStopFailed case where phase remains "stopping" (not stopped) —
// is never moved to error or halted by heartbeat reconcile or exec
// agent_not_found reconcile, while non-held agents on the same broker/target
// are reconciled as usual.
func TestAgentDeleteHold_HeartbeatReconcileLeavesHeldAgentAlone(t *testing.T) {
	for _, tc := range []struct {
		name             string
		runtime          string
		wantNonHeldPhase string
	}{
		{name: "non-halt runtime (error)", runtime: "", wantNonHeldPhase: string(state.PhaseError)},
		{name: "halt-eligible runtime (halted)", runtime: "kubernetes", wantNonHeldPhase: string(state.PhaseHalted)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, disp := newCaptureHoldTestServer(t, true)
			ctx := context.Background()
			proj, heldAg := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
			_, err := st.SetRunIntent(ctx, heldAg.ID, store.RunIntentRunning)
			require.NoError(t, err)

			// Put heldAg into deletion_state=held with container_stop_failed=true so
			// phase stays "stopping" (the exact scenario from ptone/scion#10610).
			disp.deleteErr = capturePendingContainerStopFailedErr()
			req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+heldAg.ID, nil)
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

			heldRow, err := st.GetAgent(ctx, heldAg.ID)
			require.NoError(t, err)
			require.Equal(t, store.DeletionStateHeld, heldRow.DeletionState)
			require.Equal(t, store.DeletionCodeCapturePending, heldRow.DeletionCode)
			require.Equal(t, string(state.PhaseStopping), heldRow.Phase, "ContainerStopFailed keeps phase=stopping (not stopped)")
			require.NotNil(t, heldRow.DeletionNextRetryAt)
			origNextRetry := *heldRow.DeletionNextRetryAt

			// Create a non-held running agent on the same broker & target to prove
			// normal reconcile behavior is unchanged.
			normalAg := &store.Agent{
				ID:              api.NewUUID(),
				Slug:            "normal-agent-" + api.NewUUID()[:8],
				Name:            "normal-agent",
				ProjectID:       proj.ID,
				RuntimeBrokerID: heldAg.RuntimeBrokerID,
				RunID:           "run-" + api.NewUUID()[:8],
				Phase:           string(state.PhaseRunning),
				OwnerID:         DevUserID,
				CreatedBy:       DevUserID,
				Template:        "developer",
			}
			require.NoError(t, st.CreateAgent(ctx, normalAg))
			_, err = st.SetRunIntent(ctx, normalAg.ID, store.RunIntentRunning)
			require.NoError(t, err)

			// Record runtime target and stale LastSeen on both agents.
			oldSeen := time.Now().UTC().Add(-10 * time.Minute)
			for _, ag := range []*store.Agent{heldRow, normalAg} {
				fresh, err := st.GetAgent(ctx, ag.ID)
				require.NoError(t, err)
				_, err = st.SetAgentRuntimeTarget(ctx, fresh.ID, fresh.StateVersion, "target-1", "")
				require.NoError(t, err)
				fresh, err = st.GetAgent(ctx, fresh.ID)
				require.NoError(t, err)
				fresh.LastSeen = oldSeen
				require.NoError(t, st.UpdateAgent(ctx, fresh))
			}

			// Drive reconcileMissingAgents with a fake clock advancing past grace.
			now := time.Now().UTC()
			srv.missingAgents.nowFor = func() time.Time { return now }
			prevBroker, err := st.GetRuntimeBroker(ctx, heldAg.RuntimeBrokerID)
			require.NoError(t, err)
			prevBroker.Status = store.BrokerStatusOnline
			prevBroker.LastHeartbeat = now.Add(-30 * time.Second)

			hb := &brokerHeartbeatRequest{
				Status: store.BrokerStatusOnline,
				Inventory: &brokerInventory{
					Targets: []brokerInventoryTarget{{ID: "target-1", Runtime: tc.runtime, Complete: true}},
				},
			}
			// First heartbeat starts the missing clock.
			srv.reconcileMissingAgents(ctx, heldAg.RuntimeBrokerID, prevBroker, hb, newHeartbeatReport())
			// Advance past grace and send a second complete heartbeat omitting both.
			now = now.Add(DefaultMissingAgentGrace + time.Minute)
			prevBroker.LastHeartbeat = now.Add(-30 * time.Second)
			srv.reconcileMissingAgents(ctx, heldAg.RuntimeBrokerID, prevBroker, hb, newHeartbeatReport())

			// Held agent must be completely untouched (not error, not halted, hold/timer intact).
			afterHeld, err := st.GetAgent(ctx, heldAg.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseStopping), afterHeld.Phase, "held agent must not be moved to error or halted")
			assert.Equal(t, store.DeletionStateHeld, afterHeld.DeletionState)
			assert.Equal(t, store.DeletionCodeCapturePending, afterHeld.DeletionCode)
			require.NotNil(t, afterHeld.DeletionNextRetryAt)
			assert.True(t, afterHeld.DeletionNextRetryAt.Equal(origNextRetry), "hold retry timer must be unchanged")

			// Non-held agent must be reconciled normally.
			afterNormal, err := st.GetAgent(ctx, normalAg.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.wantNonHeldPhase, afterNormal.Phase, "non-held agent must still be reconciled")

			// Exec agent_not_found reconcile must also leave the held agent alone,
			// including when the observed snapshot carries phase="running" (reaches
			// the DeletionStateHeld guard rather than short-circuiting on phase).
			runningObserved := *afterHeld
			runningObserved.Phase = string(state.PhaseRunning)
			srv.reconcileExecAgentNotFound(ctx, &runningObserved, time.Now().UTC())
			afterExec, err := st.GetAgent(ctx, heldAg.ID)
			require.NoError(t, err)
			assert.Equal(t, string(state.PhaseStopping), afterExec.Phase)
			assert.Equal(t, store.DeletionStateHeld, afterExec.DeletionState)
		})
	}
}

// TestAgentDeleteHold_ReleasesActiveQuotasAndAllowsNewAgentAtLimit verifies
// ptone/scion#10610 item 2(2): entering a custody hold releases active-agent
// quota (max_agents_per_broker and max_agents_per_project), even when
// ContainerStopFailed leaves phase="stopping" (a counted phase), so a new agent
// can start at the limit; quota backfill does not re-reserve held agents; and
// quota reconcile sweeps release any legacy reservations left on held agents
// while keeping non-held running agents' reservations intact.
func TestAgentDeleteHold_ReleasesActiveQuotasAndAllowsNewAgentAtLimit(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	ctx := context.Background()
	proj, ag1 := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

	// Enable quota enforcement and set both max_agents_per_broker and
	// max_agents_per_project to 1.
	srv.quotaService.enforced = func(string) bool { return true }

	brokerDef, err := st.GetLimitDefinitionByName(ctx, store.LimitMaxAgentsPerBroker)
	require.NoError(t, err)
	brokerDef.DefaultValue = 1
	_, err = st.UpdateLimitDefinition(ctx, brokerDef)
	require.NoError(t, err)

	projDef, err := st.GetLimitDefinitionByName(ctx, store.LimitMaxAgentsPerProject)
	require.NoError(t, err)

	now := time.Now().UTC()
	_, err = st.CreateEntitlementBinding(ctx, &store.EntitlementBinding{
		ID:                api.NewUUID(),
		LimitDefinitionID: projDef.ID,
		SubjectType:       store.EntitlementSubjectUser,
		SubjectID:         DevUserID,
		ScopeType:         store.QuotaScopeSystem,
		Value:             1,
		CreatedAt:         now,
		UpdatedAt:         now,
	})
	require.NoError(t, err)

	// Reserve both broker and project quota for ag1 (at limit = 1).
	created, err := srv.checkAndReserveBrokerQuota(ctx, ag1)
	require.NoError(t, err)
	require.True(t, created)
	created, err = srv.checkAndReserveProjectQuota(ctx, ag1)
	require.NoError(t, err)
	require.True(t, created)

	// A second agent cannot reserve at the limit while ag1 is active.
	ag2 := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "second-agent-" + api.NewUUID()[:8],
		Name:            "second-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: ag1.RuntimeBrokerID,
		RunID:           "run-" + api.NewUUID()[:8],
		Phase:           string(state.PhaseRunning),
		OwnerID:         DevUserID,
		CreatedBy:       DevUserID,
		Template:        "developer",
	}
	require.NoError(t, st.CreateAgent(ctx, ag2))

	_, err = srv.checkAndReserveBrokerQuota(ctx, ag2)
	require.ErrorIs(t, err, store.ErrQuotaExceeded, "broker quota must block ag2 before ag1 is held")
	_, err = srv.checkAndReserveProjectQuota(ctx, ag2)
	require.ErrorIs(t, err, store.ErrQuotaExceeded, "project quota must block ag2 before ag1 is held")

	// Delete ag1 -> broker returns 409 capture_pending with container_stop_failed=true.
	disp.deleteErr = capturePendingContainerStopFailedErr()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag1.ID, nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	// ag1 is held with phase=stopping (ContainerStopFailed), retry timer intact, and quotas released.
	heldAg1, err := st.GetAgent(ctx, ag1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, heldAg1.DeletionState)
	assert.Equal(t, store.DeletionCodeCapturePending, heldAg1.DeletionCode)
	assert.Equal(t, string(state.PhaseStopping), heldAg1.Phase)
	require.NotNil(t, heldAg1.DeletionNextRetryAt)

	_, err = st.GetActiveReservation(ctx, brokerDef.ID, ag1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "held agent broker reservation must be released")
	_, err = st.GetActiveReservation(ctx, projDef.ID, ag1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "held agent project reservation must be released")

	// ag2 can now reserve both broker and project quota at the limit of 1.
	created, err = srv.checkAndReserveBrokerQuota(ctx, ag2)
	require.NoError(t, err, "new agent must be able to reserve broker quota once ag1 is held")
	assert.True(t, created)
	created, err = srv.checkAndReserveProjectQuota(ctx, ag2)
	require.NoError(t, err, "new agent must be able to reserve project quota once ag1 is held")
	assert.True(t, created)

	// Registration backfill must NOT backfill a broker reservation for held ag1
	// (assert before reconcileQuotaReservations so brokerBackfillHolds is
	// verified independently and not masked by the reconcile sweep).
	srv.BackfillBrokerOnRegistration(ctx, ag1.RuntimeBrokerID)
	_, err = st.GetActiveReservation(ctx, brokerDef.ID, ag1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "BackfillBrokerOnRegistration must not re-reserve held agent broker quota")

	// Reconcile sweeps must also not backfill held ag1 and must keep non-held
	// running ag2's reservations intact.
	srv.reconcileQuotaReservations(ctx)

	_, err = st.GetActiveReservation(ctx, brokerDef.ID, ag1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "reconcile must not re-reserve held agent broker quota")
	_, err = st.GetActiveReservation(ctx, projDef.ID, ag1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "reconcile must not re-reserve held agent project quota")

	_, err = st.GetActiveReservation(ctx, brokerDef.ID, ag2.ID)
	assert.NoError(t, err, "non-held running agent must keep its broker reservation")
	_, err = st.GetActiveReservation(ctx, projDef.ID, ag2.ID)
	assert.NoError(t, err, "non-held running agent must keep its project reservation")

	// Legacy held agent case: even if a held agent somehow still holds fresh
	// reservations (e.g. from before this fix), reconcileQuotaReservations releases
	// them immediately without waiting reconcileMinReservationAge.
	_, err = st.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: brokerDef.ID,
		SubjectID:         ag1.RuntimeBrokerID,
		ScopeType:         store.QuotaScopeBroker,
		ScopeID:           ag1.RuntimeBrokerID,
		ResourceID:        ag1.ID,
		Reserved:          1,
	})
	require.NoError(t, err)
	_, err = st.CreateUsageReservation(ctx, &store.UsageReservation{
		LimitDefinitionID: projDef.ID,
		SubjectID:         DevUserID,
		ScopeType:         store.QuotaScopeProject,
		ScopeID:           proj.ID,
		ResourceID:        ag1.ID,
		Reserved:          1,
	})
	require.NoError(t, err)

	srv.reconcileQuotaReservations(ctx)

	_, err = st.GetActiveReservation(ctx, brokerDef.ID, ag1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "reconcile must release stale broker reservation on held agent")
	_, err = st.GetActiveReservation(ctx, projDef.ID, ag1.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "reconcile must release stale project reservation on held agent")
	_, err = st.GetActiveReservation(ctx, brokerDef.ID, ag2.ID)
	assert.NoError(t, err, "non-held running agent broker reservation unchanged")
	_, err = st.GetActiveReservation(ctx, projDef.ID, ag2.ID)
	assert.NoError(t, err, "non-held running agent project reservation unchanged")
}

// TestCaptureHold_BrokerCapabilityGate verifies rollout-skew protection
// (ptone/scion#10610 item 1):
//   - A capable broker (Capabilities.CaptureHold=true) receives captureHold deletes normally.
//   - An incapable broker (Capabilities nil or CaptureHold=false) is refused with 412
//     unsupported_capability without dispatching to the broker, preventing silent hold loss.
//   - Non-captureHold deletes (experiment off, policy metadata_only, deleteFiles=false,
//     or authorized force=true) are unaffected.
//   - Held-delete retries and retained-files purge also refuse to dispatch to an incapable
//     broker and preserve the hold / soft-deleted record.
//   - HTTPAgentDispatcher.DispatchAgentDelete enforces the same backstop directly.
//   - Registration capability string parsing accepts captureHold / capture_hold.
func TestCaptureHold_BrokerCapabilityGate(t *testing.T) {
	setBrokerCaptureHold := func(t *testing.T, st store.Store, brokerID string, caps *store.BrokerCapabilities) {
		t.Helper()
		b, err := st.GetRuntimeBroker(context.Background(), brokerID)
		require.NoError(t, err)
		b.Capabilities = caps
		require.NoError(t, st.UpdateRuntimeBroker(context.Background(), b))
	}

	t.Run("incapable broker (nil and false capabilities) refused with 412 and no dispatch", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			caps *store.BrokerCapabilities
		}{
			{"nil capabilities", nil},
			{"captureHold false", &store.BrokerCapabilities{Sync: true, CaptureHold: false}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, st, disp := newCaptureHoldTestServer(t, true)
				_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
				setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, tc.caps)

				req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
				req.Header.Set("Authorization", "Bearer "+testDevToken)
				rec := httptest.NewRecorder()
				srv.Handler().ServeHTTP(rec, req)

				require.Equal(t, http.StatusPreconditionFailed, rec.Code, rec.Body.String())
				var errResp ErrorResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
				assert.Equal(t, ErrCodeUnsupportedCapability, errResp.Error.Code)
				assert.Equal(t, "captureHold", errResp.Error.Details["capability"])
				assert.Equal(t, ag.RuntimeBrokerID, errResp.Error.Details["brokerId"])
				assert.Equal(t, 0, disp.deleteCalls, "incapable broker must never receive a captureHold delete dispatch")

				after, err := st.GetAgent(context.Background(), ag.ID)
				require.NoError(t, err)
				assert.Equal(t, string(state.PhaseRunning), after.Phase)
				assert.Equal(t, store.DeletionStateNone, after.DeletionState)
			})
		}
	})

	t.Run("capable broker receives captureHold delete normally", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
		disp.deleteErr = capturePendingBrokerErr(512, 1, "upload_failed")

		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		assert.Equal(t, 1, disp.deleteCalls)
		assert.True(t, disp.lastCaptureHold)
	})

	t.Run("non-captureHold deletes on incapable broker are unaffected", func(t *testing.T) {
		t.Run("experiment off", func(t *testing.T) {
			srv, st, disp := newCaptureHoldTestServer(t, false)
			_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
			setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, nil)

			req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
			assert.Equal(t, 1, disp.deleteCalls)
			assert.False(t, disp.lastCaptureHold)
		})

		t.Run("policy metadata_only", func(t *testing.T) {
			srv, st, disp := newCaptureHoldTestServer(t, true)
			_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyMetadataOnly, true)
			setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, nil)

			req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
			assert.Equal(t, 1, disp.deleteCalls)
			assert.False(t, disp.lastCaptureHold)
		})

		t.Run("deleteFiles false", func(t *testing.T) {
			srv, st, disp := newCaptureHoldTestServer(t, true)
			_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
			setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, nil)

			req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?deleteFiles=false", nil)
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
			assert.Equal(t, 1, disp.deleteCalls)
			assert.False(t, disp.lastCaptureHold)
		})

		t.Run("authorized force delete records gap and dispatches without captureHold", func(t *testing.T) {
			srv, st, disp := newCaptureHoldTestServer(t, true)
			_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
			setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, nil)

			req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID+"?force=true&reason=old_broker", nil)
			req.Header.Set("Authorization", "Bearer "+testDevToken)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)

			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
			assert.Equal(t, 1, disp.deleteCalls)
			assert.False(t, disp.lastCaptureHold)
			assert.True(t, disp.lastForceDelete)

			gap, err := st.LatestTrajectoryHarvest(context.Background(), ag.ID, telemetrycontract.TrajectoryHarvestTriggerForceDelete)
			require.NoError(t, err)
			require.NotNil(t, gap)
			assert.Equal(t, "capture_gap", gap.ErrorCode)
			assert.Equal(t, "old_broker", gap.Error)
		})
	})

	t.Run("held-delete retry keeps hold when broker loses captureHold capability", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
		disp.deleteErr = capturePendingBrokerErr(256, 1, "transient")

		// First delete puts the agent under hold while broker is capable.
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/agents/"+ag.ID, nil)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		require.Equal(t, 1, disp.deleteCalls)

		// Broker downgrades (loses captureHold), and retry timer becomes due.
		setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, &store.BrokerCapabilities{CaptureHold: false})
		past := time.Now().UTC().Add(-time.Minute)
		n, err := st.UpdateAgentDeletion(context.Background(), ag.ID,
			store.DeletionPredicate{States: []string{store.DeletionStateHeld}, DeletedAtNull: true},
			store.DeletionFields{NextRetryAt: &past},
		)
		require.NoError(t, err)
		require.Equal(t, 1, n)

		disp.deleteErr = nil
		srv.runDeletionHoldRetryTick(context.Background())

		assert.Equal(t, 1, disp.deleteCalls, "downgraded broker must not be dispatched during hold retry")
		after, err := st.GetAgent(context.Background(), ag.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateHeld, after.DeletionState)
		assert.Equal(t, store.DeletionCodeCapturePending, after.DeletionCode)
		assert.Contains(t, after.DeletionError, ErrCodeUnsupportedCapability)
		assert.Equal(t, 2, after.DeletionRetryCount)
	})

	t.Run("retained-files purge refuses incapable broker when captureHold applies", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
		setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, nil)

		deletedAt := time.Now().UTC().Add(-48 * time.Hour)
		n, err := st.UpdateAgentDeletion(context.Background(), ag.ID,
			store.DeletionPredicate{DeletedAtNull: true},
			store.DeletionFields{DeletedAt: &deletedAt},
		)
		require.NoError(t, err)
		require.Equal(t, 1, n)

		purged, err := srv.purgeExpiredAgents(context.Background(), time.Now().UTC())
		require.NoError(t, err)
		assert.Equal(t, 0, purged)
		assert.Equal(t, 0, disp.deleteCalls, "retained-files purge must not dispatch captureHold to incapable broker")

		// Still present in store.
		still, err := st.GetAgent(context.Background(), ag.ID)
		require.NoError(t, err)
		assert.False(t, still.DeletedAt.IsZero())

		// Upgrading the broker allows the purge to dispatch with captureHold=true.
		setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, &store.BrokerCapabilities{CaptureHold: true})
		purged, err = srv.purgeExpiredAgents(context.Background(), time.Now().UTC())
		require.NoError(t, err)
		assert.Equal(t, 1, purged)
		assert.Equal(t, 1, disp.deleteCalls)
		assert.True(t, disp.lastCaptureHold)
	})

	t.Run("HTTPAgentDispatcher backstop refuses captureHold to incapable broker", func(t *testing.T) {
		_, st, _ := newCaptureHoldTestServer(t, true)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
		setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, nil)

		httpDisp := NewHTTPAgentDispatcher(st, false, nil)
		err := httpDisp.DispatchAgentDelete(withCaptureHold(context.Background()), ag, true, false, false, time.Time{})
		var refusal *RuntimeTargetRefusal
		require.ErrorAs(t, err, &refusal, "expected RuntimeTargetRefusal, got %v", err)
		assert.Equal(t, http.StatusPreconditionFailed, refusal.Status)
		assert.Equal(t, ErrCodeUnsupportedCapability, refusal.Code)
		assert.Equal(t, "captureHold", refusal.Details["capability"])
	})

	t.Run("missing broker propagates store.ErrNotFound instead of 412 upgrade refusal", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
		require.NoError(t, st.DeleteRuntimeBroker(context.Background(), ag.RuntimeBrokerID))

		err := srv.checkBrokerCaptureHoldCapability(context.Background(), ag)
		require.ErrorIs(t, err, store.ErrNotFound)
		var refusal *RuntimeTargetRefusal
		assert.False(t, errors.As(err, &refusal), "missing broker must not be reported as 412 unsupported_capability")

		httpDisp := NewHTTPAgentDispatcher(st, false, nil)
		dispErr := httpDisp.DispatchAgentDelete(withCaptureHold(context.Background()), ag, true, false, false, time.Time{})
		require.ErrorIs(t, dispErr, store.ErrNotFound)
		assert.False(t, errors.As(dispErr, &refusal))
		assert.Equal(t, 0, disp.deleteCalls)
	})

	t.Run("execDispatchDelete refuses CaptureHold=true against incapable broker", func(t *testing.T) {
		srv, st, disp := newCaptureHoldTestServer(t, true)
		_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
		setBrokerCaptureHold(t, st, ag.RuntimeBrokerID, nil)

		rawArgsBytes, err := json.Marshal(&DeleteDispatchArgs{
			DeleteFiles: true,
			CaptureHold: true,
			RunID:       ag.RunID,
		})
		require.NoError(t, err)

		_, err = srv.execDispatchDelete(context.Background(), store.BrokerDispatch{
			ID:       api.NewUUID(),
			AgentID:  ag.ID,
			BrokerID: ag.RuntimeBrokerID,
			Op:       "delete",
			Args:     string(rawArgsBytes),
		})
		var refusal *RuntimeTargetRefusal
		require.ErrorAs(t, err, &refusal, "expected RuntimeTargetRefusal, got %v", err)
		assert.Equal(t, http.StatusPreconditionFailed, refusal.Status)
		assert.Equal(t, ErrCodeUnsupportedCapability, refusal.Code)
		assert.Equal(t, "captureHold", refusal.Details["capability"])
		assert.Equal(t, 0, disp.deleteCalls, "incapable broker must not receive cross-node deferred delete dispatch")
	})

	t.Run("capabilitiesFromStrings parses captureHold and capture_hold", func(t *testing.T) {
		assert.True(t, capabilitiesFromStrings([]string{"captureHold"}).CaptureHold)
		assert.True(t, capabilitiesFromStrings([]string{"capture_hold"}).CaptureHold)
		assert.False(t, capabilitiesFromStrings([]string{"sync", "attach"}).CaptureHold)
	})
}

type boundedPoolTestDispatcher struct {
	AgentDispatcher
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	calls       atomic.Int32
	gate        chan struct{}
	entered     chan struct{}
}

func (d *boundedPoolTestDispatcher) DispatchAgentDelete(_ context.Context, _ *store.Agent, _, _, _ bool, _ time.Time) error {
	cur := d.inFlight.Add(1)
	for {
		prev := d.maxInFlight.Load()
		if cur <= prev || d.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	d.calls.Add(1)
	d.entered <- struct{}{}
	<-d.gate
	d.inFlight.Add(-1)
	return nil
}

// TestAgentDeleteHold_10611_RetryTickUsesBoundedWorkerPool verifies that
// runDeletionHoldRetryTick processes held deletes concurrently up to
// deletionHoldRetryWorkers rather than serially.
func TestAgentDeleteHold_10611_RetryTickUsesBoundedWorkerPool(t *testing.T) {
	srv, st, _ := newCaptureHoldTestServer(t, true)
	ctx := context.Background()

	origWorkers := deletionHoldRetryWorkers
	deletionHoldRetryWorkers = 3
	t.Cleanup(func() { deletionHoldRetryWorkers = origWorkers })

	const totalAgents = 8
	disp := &boundedPoolTestDispatcher{
		gate:    make(chan struct{}),
		entered: make(chan struct{}, totalAgents),
	}
	srv.SetDispatcher(disp)

	now := time.Now().UTC().Truncate(time.Microsecond)
	origClock := deleteClock
	deleteClock = func() time.Time { return now }
	t.Cleanup(func() { deleteClock = origClock })

	proj, _ := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	brokerID := api.NewUUID()
	require.NoError(t, st.CreateRuntimeBroker(ctx, &store.RuntimeBroker{
		ID:           brokerID,
		Name:         "pool-broker-" + brokerID[:8],
		Slug:         "pool-broker-" + brokerID[:8],
		Status:       store.BrokerStatusOnline,
		Capabilities: &store.BrokerCapabilities{CaptureHold: true},
	}))

	ids := make([]string, 0, totalAgents)
	for i := 0; i < totalAgents; i++ {
		id := api.NewUUID()
		ids = append(ids, id)
		require.NoError(t, st.CreateAgent(ctx, &store.Agent{
			ID:              id,
			Slug:            "held-pool-" + id[:8],
			Name:            "held-pool",
			ProjectID:       proj.ID,
			RuntimeBrokerID: brokerID,
			RunID:           "run-" + id[:8],
			Phase:           string(state.PhaseStopped),
			OwnerID:         DevUserID,
			CreatedBy:       DevUserID,
			Template:        "developer",
		}))
		held := store.DeletionStateHeld
		code := store.DeletionCodeCapturePending
		due := now.Add(-time.Minute)
		n, err := st.UpdateAgentDeletion(ctx, id, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
			State:       &held,
			Code:        &code,
			NextRetryAt: &due,
		})
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}

	done := make(chan struct{})
	go func() {
		srv.runDeletionHoldRetryTick(ctx)
		close(done)
	}()

	// Wait until all 3 workers are concurrently inside DispatchAgentDelete.
	for i := 0; i < 3; i++ {
		select {
		case <-disp.entered:
		case <-time.After(10 * time.Second):
			close(disp.gate)
			t.Fatalf("timed out waiting for worker %d to enter dispatcher", i+1)
		}
	}
	assert.Equal(t, int32(3), disp.inFlight.Load(), "worker pool should saturate all 3 workers concurrently")

	close(disp.gate)
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for runDeletionHoldRetryTick to finish")
	}

	assert.Equal(t, int32(totalAgents), disp.calls.Load(), "all held agents must be retried")
	assert.Equal(t, int32(3), disp.maxInFlight.Load(), "concurrency must be bounded to deletionHoldRetryWorkers")
	for _, id := range ids {
		_, err := st.GetAgent(ctx, id)
		assert.ErrorIs(t, err, store.ErrNotFound, "agent %s should be deleted after successful retry", id)
	}
}

// TestAgentDeleteHold_10611_PurgeHeldUsesBackoffRetrySingleton verifies that
// soft-deleted rows held for retained-files purge receive deletion_next_retry_at
// and are retried by runDeletionHoldRetryTick on the same exponential backoff
// cadence as live held deletes.
func TestAgentDeleteHold_10611_PurgeHeldUsesBackoffRetrySingleton(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	srv.config.SoftDeleteRetention = time.Hour
	ctx := context.Background()
	_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	curNow := t0
	origClock := deleteClock
	deleteClock = func() time.Time { return curNow }
	t.Cleanup(func() { deleteClock = origClock })

	// Soft-delete the agent 2 hours ago (past the 1h retention window).
	oldDeletedAt := t0.Add(-2 * time.Hour)
	n, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		DeletedAt: &oldDeletedAt,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// 1. Retention purge sweeper hits 409 capture_pending -> row enters held with
	// DeletionRetryCount=1 and DeletionNextRetryAt = t0 + 1m.
	disp.deleteErr = capturePendingBrokerErr(2048, 1, "hub_unavailable")
	purged, err := srv.purgeExpiredAgents(ctx, t0.Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 0, purged)
	assert.Equal(t, 1, disp.deleteCalls)

	row, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, row.DeletionState)
	assert.Equal(t, store.DeletionCodeCapturePending, row.DeletionCode)
	assert.Equal(t, 1, row.DeletionRetryCount)
	require.NotNil(t, row.DeletionNextRetryAt)
	assert.Equal(t, t0.Add(deletionHoldBackoffBase), *row.DeletionNextRetryAt)

	// 2. Before DeletionNextRetryAt elapses, runDeletionHoldRetryTick skips it.
	curNow = t0.Add(30 * time.Second)
	srv.runDeletionHoldRetryTick(ctx)
	assert.Equal(t, 1, disp.deleteCalls, "purge-held row must not be retried before deletion_next_retry_at")

	// 3. Once DeletionNextRetryAt elapses, runDeletionHoldRetryTick retries it;
	// a 503 error keeps the hold intact, refreshes DeletionError, and bumps backoff to 2m.
	curNow = t0.Add(1*time.Minute + time.Second)
	disp.deleteErr = &brokerStatusError{StatusCode: http.StatusServiceUnavailable, Body: `{"error":{"code":"unavailable","message":"busy"}}`}
	srv.runDeletionHoldRetryTick(ctx)
	assert.Equal(t, 2, disp.deleteCalls, "purge-held row must be retried by backoff singleton when due")

	row, err = st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, row.DeletionState)
	assert.Equal(t, 2, row.DeletionRetryCount)
	assert.Contains(t, row.DeletionError, "unavailable")
	require.NotNil(t, row.DeletionNextRetryAt)
	assert.Equal(t, curNow.Add(2*deletionHoldBackoffBase), *row.DeletionNextRetryAt)

	// 4. Once the second backoff elapses and the broker succeeds, the backoff
	// singleton purges the soft-deleted row without waiting for the 60m sweeper.
	curNow = curNow.Add(2*time.Minute + time.Second)
	disp.deleteErr = nil
	srv.runDeletionHoldRetryTick(ctx)
	assert.Equal(t, 3, disp.deleteCalls)

	_, err = st.GetAgent(ctx, ag.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "purge-held row must be purged once retry succeeds")
}

// TestAgentDeleteHold_10611_CanForceDeleteViewGating verifies that
// DeletionInfo.CanForceDelete is true on held rows only for callers holding
// project.trajectory.force_delete (admin / project owner), and false/omitted
// for plain project members.
func TestAgentDeleteHold_10611_CanForceDeleteViewGating(t *testing.T) {
	srv, st, _ := newCaptureHoldTestServer(t, true)
	ctx := context.Background()
	proj, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

	held := store.DeletionStateHeld
	code := store.DeletionCodeCapturePending
	summary := "awaiting trajectory capture harvest (512 B trajectory pending)"
	n, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		State: &held,
		Code:  &code,
		Error: &summary,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// Admin (holds project.trajectory.force_delete) sees CanForceDelete=true on
	// both single-agent GET and cross-project GET /api/v1/agents.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+ag.ID, nil)
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var gotAdmin store.Agent
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotAdmin))
	require.NotNil(t, gotAdmin.Deletion)
	assert.Equal(t, store.DeletionStateHeld, gotAdmin.Deletion.State)
	assert.True(t, gotAdmin.Deletion.CanForceDelete, "admin must see canForceDelete=true on held agent")

	reqAdminList := httptest.NewRequest(http.MethodGet, "/api/v1/agents", nil)
	reqAdminList.Header.Set("Authorization", "Bearer "+testDevToken)
	recAdminList := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recAdminList, reqAdminList)
	require.Equal(t, http.StatusOK, recAdminList.Code, recAdminList.Body.String())
	var adminListResp struct {
		Agents []store.Agent `json:"agents"`
	}
	require.NoError(t, json.Unmarshal(recAdminList.Body.Bytes(), &adminListResp))
	var foundAdmin *store.Agent
	for i := range adminListResp.Agents {
		if adminListResp.Agents[i].ID == ag.ID {
			foundAdmin = &adminListResp.Agents[i]
			break
		}
	}
	require.NotNil(t, foundAdmin, "held agent must appear in GET /api/v1/agents")
	require.NotNil(t, foundAdmin.Deletion)
	assert.Equal(t, store.DeletionStateHeld, foundAdmin.Deletion.State)
	assert.True(t, foundAdmin.Deletion.CanForceDelete, "admin must see canForceDelete=true on GET /api/v1/agents")

	// Plain project member (lacks project.trajectory.force_delete) sees
	// CanForceDelete=false (omitted) on both single-agent and list GET.
	memberID := api.NewUUID()
	require.NoError(t, st.CreateUser(ctx, &store.User{
		ID: memberID, Email: "member-10611@example.com", DisplayName: "Member", Role: store.UserRoleMember, Status: store.UserStatusActive,
	}))
	memberRole, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: memberRole.ID,
		PrincipalType:    "user",
		PrincipalID:      memberID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)
	memberToken, _, _, err := srv.userTokenService.GenerateTokenPair(memberID, "member-10611@example.com", "Member", store.UserRoleMember, ClientTypeCLI)
	require.NoError(t, err)

	reqMember := httptest.NewRequest(http.MethodGet, "/api/v1/agents/"+ag.ID, nil)
	reqMember.Header.Set("Authorization", "Bearer "+memberToken)
	recMember := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMember, reqMember)
	require.Equal(t, http.StatusOK, recMember.Code, recMember.Body.String())
	var gotMember store.Agent
	require.NoError(t, json.Unmarshal(recMember.Body.Bytes(), &gotMember))
	require.NotNil(t, gotMember.Deletion)
	assert.Equal(t, store.DeletionStateHeld, gotMember.Deletion.State)
	assert.False(t, gotMember.Deletion.CanForceDelete, "member without force_delete must see canForceDelete=false")
	assert.NotContains(t, recMember.Body.String(), `"canForceDelete"`)

	reqMemberList := httptest.NewRequest(http.MethodGet, "/api/v1/agents", nil)
	reqMemberList.Header.Set("Authorization", "Bearer "+memberToken)
	recMemberList := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recMemberList, reqMemberList)
	require.Equal(t, http.StatusOK, recMemberList.Code, recMemberList.Body.String())
	var memberListResp struct {
		Agents []store.Agent `json:"agents"`
	}
	require.NoError(t, json.Unmarshal(recMemberList.Body.Bytes(), &memberListResp))
	var foundMember *store.Agent
	for i := range memberListResp.Agents {
		if memberListResp.Agents[i].ID == ag.ID {
			foundMember = &memberListResp.Agents[i]
			break
		}
	}
	require.NotNil(t, foundMember, "held agent must appear in member GET /api/v1/agents")
	require.NotNil(t, foundMember.Deletion)
	assert.Equal(t, store.DeletionStateHeld, foundMember.Deletion.State)
	assert.False(t, foundMember.Deletion.CanForceDelete, "member without force_delete must see canForceDelete=false on GET /api/v1/agents")
	assert.NotContains(t, recMemberList.Body.String(), `"canForceDelete"`)
}

// TestAgentDeleteHold_10611_PurgeHeldRetentionZeroSkipsRetry verifies that
// when SoftDeleteRetention <= 0, runDeletionHoldRetryTick leaves purge-held
// soft-deleted rows untouched (matching purgeHandler's documented contract).
func TestAgentDeleteHold_10611_PurgeHeldRetentionZeroSkipsRetry(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	srv.config.SoftDeleteRetention = 0
	ctx := context.Background()
	_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	origClock := deleteClock
	deleteClock = func() time.Time { return t0 }
	t.Cleanup(func() { deleteClock = origClock })

	oldDeletedAt := t0.Add(-2 * time.Hour)
	held := store.DeletionStateHeld
	code := store.DeletionCodeCapturePending
	due := t0.Add(-time.Minute)
	n, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		DeletedAt:   &oldDeletedAt,
		State:       &held,
		Code:        &code,
		NextRetryAt: &due,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// Broker would succeed if called, but retention=0 must skip purging.
	disp.deleteErr = nil
	srv.runDeletionHoldRetryTick(ctx)
	assert.Equal(t, 0, disp.deleteCalls, "retention=0 must not dispatch purge-held retries")

	row, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateHeld, row.DeletionState)
	assert.False(t, row.DeletedAt.IsZero())
}

// TestAgentDeleteHold_10611_SweeperUnreachableDoesNotDowngradeLivePurgeClaim
// verifies that when a stale sweeper snapshot sees an in-flight (deleting,
// capture_pending) purge claim whose lease is still live and the broker is
// unreachable, settleRetainedFiles does not downgrade the live claim back to
// held or clear its lease.
func TestAgentDeleteHold_10611_SweeperUnreachableDoesNotDowngradeLivePurgeClaim(t *testing.T) {
	srv, st, _ := newCaptureHoldTestServer(t, true)
	srv.config.SoftDeleteRetention = time.Hour
	ctx := context.Background()
	_, ag := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	origClock := deleteClock
	deleteClock = func() time.Time { return t0 }
	t.Cleanup(func() { deleteClock = origClock })

	// Put the soft-deleted row into a live (deleting, capture_pending) claim.
	oldDeletedAt := t0.Add(-2 * time.Hour)
	deleting := store.DeletionStateDeleting
	code := store.DeletionCodeCapturePending
	liveLease := t0.Add(retainedPurgeLease)
	var claim int64 = 2
	n, err := st.UpdateAgentDeletion(ctx, ag.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		DeletedAt: &oldDeletedAt,
		State:     &deleting,
		Code:      &code,
		Claim:     &claim,
		LeaseAt:   &liveLease,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	snapshot, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)

	// Mark the broker offline so settleRetainedFiles takes the unreachable path.
	broker, err := st.GetRuntimeBroker(ctx, ag.RuntimeBrokerID)
	require.NoError(t, err)
	broker.Status = store.BrokerStatusOffline
	require.NoError(t, st.UpdateRuntimeBroker(ctx, broker))

	outcome := srv.settleRetainedFiles(ctx, snapshot, t0.Add(-time.Hour))
	assert.Equal(t, retainedPurgeKeep, outcome)

	after, err := st.GetAgent(ctx, ag.ID)
	require.NoError(t, err)
	assert.Equal(t, store.DeletionStateDeleting, after.DeletionState, "live purge claim must stay deleting")
	assert.Equal(t, claim, after.DeletionClaim)
	require.NotNil(t, after.DeletionLeaseAt, "live purge claim lease must remain set")
	assert.Equal(t, liveLease, after.DeletionLeaseAt.UTC())
}

// TestAgentDeleteHold_10611_PurgeHeldRetentionZeroDoesNotStarveLiveHeld verifies
// that when SoftDeleteRetention <= 0, a full batch of due purge-held soft-deleted
// rows sorted ahead of a live held row does not starve the live row: after a
// single runDeletionHoldRetryTick, the live held row's delete is dispatched and
// completed while the purge-held rows remain untouched.
func TestAgentDeleteHold_10611_PurgeHeldRetentionZeroDoesNotStarveLiveHeld(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	srv.config.SoftDeleteRetention = 0
	ctx := context.Background()

	origBatchLimit := deletionHoldRetryBatchLimit
	deletionHoldRetryBatchLimit = 5
	t.Cleanup(func() { deletionHoldRetryBatchLimit = origBatchLimit })

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	origClock := deleteClock
	deleteClock = func() time.Time { return t0 }
	t.Cleanup(func() { deleteClock = origClock })

	proj, liveAg := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	held := store.DeletionStateHeld
	code := store.DeletionCodeCapturePending

	// Seed deletionHoldRetryBatchLimit purge-held soft-deleted rows due at t0-1h
	// (earlier than the live row's t0-1m so they would fill the entire batch if
	// included by ListHeldDeletionAgents).
	purgeDeletedAt := t0.Add(-2 * time.Hour)
	purgeDue := t0.Add(-time.Hour)
	purgeIDs := make([]string, 0, deletionHoldRetryBatchLimit)
	for i := 0; i < deletionHoldRetryBatchLimit; i++ {
		id := api.NewUUID()
		purgeIDs = append(purgeIDs, id)
		require.NoError(t, st.CreateAgent(ctx, &store.Agent{
			ID:              id,
			Slug:            "purge-held-" + id[:8],
			Name:            "purge-held",
			ProjectID:       proj.ID,
			RuntimeBrokerID: liveAg.RuntimeBrokerID,
			RunID:           "run-" + id[:8],
			Phase:           string(state.PhaseStopped),
			OwnerID:         DevUserID,
			CreatedBy:       DevUserID,
			Template:        "developer",
		}))
		_, err := st.SetAgentRunID(ctx, id, "run-"+id[:8], nil)
		require.NoError(t, err)
		n, err := st.UpdateAgentDeletion(ctx, id, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
			DeletedAt:   &purgeDeletedAt,
			State:       &held,
			Code:        &code,
			NextRetryAt: &purgeDue,
		})
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}

	// Put the live agent into held state due at t0-1m.
	liveDue := t0.Add(-time.Minute)
	n, err := st.UpdateAgentDeletion(ctx, liveAg.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		State:       &held,
		Code:        &code,
		NextRetryAt: &liveDue,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	disp.deleteErr = nil
	srv.runDeletionHoldRetryTick(ctx)

	assert.Equal(t, 1, disp.deleteCalls, "exactly the live held row must be dispatched on a single tick")
	_, err = st.GetAgent(ctx, liveAg.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "live held row must be deleted after one retry tick")

	for _, id := range purgeIDs {
		row, err := st.GetAgent(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateHeld, row.DeletionState)
		assert.False(t, row.DeletedAt.IsZero())
	}
}

// TestAgentDeleteHold_10611_PurgeHeldWithinRaisedRetentionDoesNotStarveLiveHeld
// verifies that when SoftDeleteRetention is raised so existing purge-held
// soft-deleted rows fall back inside the retention window, a full batch of those
// rows does not starve live held deletes on runDeletionHoldRetryTick, and once
// the raised retention window elapses, the purge-held rows are retried and purged.
func TestAgentDeleteHold_10611_PurgeHeldWithinRaisedRetentionDoesNotStarveLiveHeld(t *testing.T) {
	srv, st, disp := newCaptureHoldTestServer(t, true)
	srv.config.SoftDeleteRetention = 4 * time.Hour
	ctx := context.Background()

	origBatchLimit := deletionHoldRetryBatchLimit
	deletionHoldRetryBatchLimit = 5
	t.Cleanup(func() { deletionHoldRetryBatchLimit = origBatchLimit })

	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	curNow := t0
	origClock := deleteClock
	deleteClock = func() time.Time { return curNow }
	t.Cleanup(func() { deleteClock = origClock })

	proj, liveAg := seedCaptureHoldAgent(t, st, telemetrycontract.TrajectoryCapturePolicyFull, true)
	held := store.DeletionStateHeld
	code := store.DeletionCodeCapturePending

	// Seed deletionHoldRetryBatchLimit purge-held soft-deleted rows whose
	// deleted_at (t0-2h) is within the raised 4h retention window and whose
	// next_retry_at (t0-1h) sorts ahead of the live row's t0-1m.
	purgeDeletedAt := t0.Add(-2 * time.Hour)
	purgeDue := t0.Add(-time.Hour)
	purgeIDs := make([]string, 0, deletionHoldRetryBatchLimit)
	for i := 0; i < deletionHoldRetryBatchLimit; i++ {
		id := api.NewUUID()
		purgeIDs = append(purgeIDs, id)
		require.NoError(t, st.CreateAgent(ctx, &store.Agent{
			ID:              id,
			Slug:            "purge-window-" + id[:8],
			Name:            "purge-window",
			ProjectID:       proj.ID,
			RuntimeBrokerID: liveAg.RuntimeBrokerID,
			RunID:           "run-" + id[:8],
			Phase:           string(state.PhaseStopped),
			OwnerID:         DevUserID,
			CreatedBy:       DevUserID,
			Template:        "developer",
		}))
		_, err := st.SetAgentRunID(ctx, id, "run-"+id[:8], nil)
		require.NoError(t, err)
		n, err := st.UpdateAgentDeletion(ctx, id, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
			DeletedAt:   &purgeDeletedAt,
			State:       &held,
			Code:        &code,
			NextRetryAt: &purgeDue,
		})
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}

	// Put the live agent into held state due at t0-1m.
	liveDue := t0.Add(-time.Minute)
	n, err := st.UpdateAgentDeletion(ctx, liveAg.ID, store.DeletionPredicate{DeletedAtNull: true}, store.DeletionFields{
		State:       &held,
		Code:        &code,
		NextRetryAt: &liveDue,
	})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	disp.deleteErr = nil
	srv.runDeletionHoldRetryTick(ctx)

	assert.Equal(t, 1, disp.deleteCalls, "only the live held row must be dispatched while purge-held rows are inside raised retention")
	_, err = st.GetAgent(ctx, liveAg.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "live held row must be deleted after one retry tick")

	for _, id := range purgeIDs {
		row, err := st.GetAgent(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateHeld, row.DeletionState)
		assert.False(t, row.DeletedAt.IsZero())
	}

	// Once the raised 4h retention window elapses (t0 + 3h -> deleted 5h ago),
	// the purge-held rows become eligible again and are purged on the next tick.
	curNow = t0.Add(3 * time.Hour)
	srv.runDeletionHoldRetryTick(ctx)
	assert.Equal(t, 1+deletionHoldRetryBatchLimit, disp.deleteCalls, "purge-held rows must dispatch once past the raised retention window")
	for _, id := range purgeIDs {
		_, err := st.GetAgent(ctx, id)
		assert.ErrorIs(t, err, store.ErrNotFound, "purge-held row %s must be purged after retention window elapses", id)
	}
}
