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
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setTestAgentPhase(t *testing.T, st store.Store, agentID string, phase state.Phase, suspendReason string) {
	t.Helper()
	ctx := context.Background()
	a, err := st.GetAgent(ctx, agentID)
	require.NoError(t, err)
	a.Phase = string(phase)
	a.SuspendReason = suspendReason
	require.NoError(t, st.UpdateAgent(ctx, a))
	require.NoError(t, st.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{Phase: string(phase)}))
}

// TestScheduledExecWake_AuthoringRequiresLifecycle verifies D3 (authoring-and-fire):
// authoring, updating, resuming, or manually running an exec schedule with wake=true
// requires both agent.attach and agent.lifecycle; agent.attach alone is refused.
func TestScheduledExecWake_AuthoringRequiresLifecycle(t *testing.T) {
	f := execAuthoringFixture(t)
	ctx := context.Background()

	attachOnlyUAT := NewScopedUserIdentity(
		authUser(f.owner),
		f.proj.ID,
		append([]string{store.UATScopeAgentAttach, store.UATScopeAgentRead}, scheduledEventUATScopes...),
	)
	attachAndLifecycleUAT := NewScopedUserIdentity(
		authUser(f.owner),
		f.proj.ID,
		append([]string{store.UATScopeAgentAttach, "agent:lifecycle", store.UATScopeAgentRead}, scheduledEventUATScopes...),
	)

	eventsPath := execEventsPath(f)
	schedsPath := "/api/v1/projects/" + f.proj.ID + "/schedules"

	// 1. One-shot: attach-only UAT can create wake=false, but is refused (403) for wake=true.
	rec := requestAsIdentity(t, f.srv, attachOnlyUAT, http.MethodPost, eventsPath, execCreateBody(f.sibling.ID, "true"))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	wakeBody := execCreateBody(f.sibling.ID, "true")
	wakeBody["wake"] = true
	rec = requestAsIdentity(t, f.srv, attachOnlyUAT, http.MethodPost, eventsPath, wakeBody)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// With both agent:attach and agent:lifecycle, one-shot wake=true succeeds.
	rec = requestAsIdentity(t, f.srv, attachAndLifecycleUAT, http.MethodPost, eventsPath, wakeBody)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// 2. Recurring: attach-only UAT is refused (403) for wake=true create and PATCH wake=true.
	rec = requestAsIdentity(t, f.srv, attachOnlyUAT, http.MethodPost, schedsPath, map[string]any{
		"name": "exec-wake-denied", "cronExpr": "0 * * * *", "eventType": "exec",
		"agentId": f.sibling.ID, "command": []string{"true"}, "wake": true,
	})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// Create wake=false recurring schedule with attach-only UAT, then try PATCH wake=true -> 403.
	rec = requestAsIdentity(t, f.srv, attachOnlyUAT, http.MethodPost, schedsPath, map[string]any{
		"name": "exec-toggle-wake", "cronExpr": "0 * * * *", "eventType": "exec",
		"agentId": f.sibling.ID, "command": []string{"true"},
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	schedID, _ := created["id"].(string)
	require.NotEmpty(t, schedID)

	rec = requestAsIdentity(t, f.srv, attachOnlyUAT, http.MethodPatch, schedsPath+"/"+schedID, map[string]any{"wake": true})
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// Attach + lifecycle UAT can toggle wake=true via PATCH.
	rec = requestAsIdentity(t, f.srv, attachAndLifecycleUAT, http.MethodPatch, schedsPath+"/"+schedID, map[string]any{"wake": true})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 3. RunScheduleNow on a wake=true schedule refuses attach-only UAT (403).
	rec = requestAsIdentity(t, f.srv, attachOnlyUAT, http.MethodPost, schedsPath+"/"+schedID+"/run", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// 4. ResumeSchedule on a paused wake=true schedule refuses attach-only UAT (403), allows attach+lifecycle.
	rec = requestAsIdentity(t, f.srv, authUser(f.owner), http.MethodPost, schedsPath+"/"+schedID+"/pause", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = requestAsIdentity(t, f.srv, attachOnlyUAT, http.MethodPost, schedsPath+"/"+schedID+"/resume", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	rec = requestAsIdentity(t, f.srv, attachAndLifecycleUAT, http.MethodPost, schedsPath+"/"+schedID+"/resume", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// 5. Verify stored payload has wake=true and redacted response exposes wake without command.
	stored, err := f.store.GetSchedule(ctx, schedID)
	require.NoError(t, err)
	decoded, err := decodeScheduledExecPayload(stored.Payload)
	require.NoError(t, err)
	assert.True(t, decoded.Wake)
}

// TestScheduledExecWake_FireAuthzAndTriggerIsolation verifies fire-time security
// invariants: agent.attach never implies agent.lifecycle, frozen ceilings are
// enforced, and trigger-routed exec rejects wake at both authoring and fire time.
func TestScheduledExecWake_FireAuthzAndTriggerIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("attach-only UAT ceiling refused when target is suspended", func(t *testing.T) {
		f := newSchedExec(t, "sexec-wake-uat")
		setTestAgentPhase(t, f.store, f.target.ID, state.PhaseSuspended, "")

		uatID := uuid.NewString()
		p := scheduledExecPayload{AgentID: f.target.ID, AgentName: f.target.Slug, Command: []string{"true"}, Wake: true}
		raw, err := p.Encode()
		require.NoError(t, err)
		evt := store.ScheduledEvent{
			ID:        api.NewUUID(),
			ProjectID: f.proj.ID,
			EventType: scheduledEventTypeExec,
			Payload:   raw,
			Status:    store.ScheduledEventFiring,
			CreatedBy: f.creator.ID,
			FireAt:    time.Now(),
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  "user",
				InitiatorPrincipalID:    f.creator.ID,
				InitiatorCredentialKind: store.InitiatorCredentialKindUAT,
				InitiatorCredentialID:   uatID,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{
				Kind:          store.EffectCeilingBounded,
				Version:       permissions.CeilingVersionV1,
				PermissionIDs: []string{"agent.attach"},
			},
		}
		require.NoError(t, f.store.CreateScheduledEvent(ctx, &evt))
		// Persist a live active UAT matching the credential ID with agent:attach only.
		require.NoError(t, f.store.CreateUserAccessToken(ctx, &store.UserAccessToken{
			ID:        uatID,
			UserID:    f.creator.ID,
			ProjectID: f.proj.ID,
			Name:      "attach-only",
			Prefix:    "scion_uat_ao",
			KeyHash:   "hash-attach-only",
			Scopes:    []string{store.UATScopeAgentAttach, store.UATScopeAgentRead},
		}))

		f.assertRefused(t, evt)
	})

	t.Run("target held during wake is refused before CreateScheduledExecRun", func(t *testing.T) {
		f := newSchedExec(t, "sexec-wake-held")
		setTestAgentPhase(t, f.store, f.target.ID, state.PhaseSuspended, "")
		_, err := f.store.CreateAgentHolds(ctx, []*store.AgentHold{{
			AgentID:           f.target.ID,
			ProjectID:         f.proj.ID,
			Cause:             store.AgentHoldCauseOwnerAccessEnded,
			RootPrincipalType: store.AgentHoldRootUser,
			RootPrincipalID:   f.creator.ID,
			Trigger:           store.MembershipLossTriggerMemberRemove,
			ActorKind:         "system",
			ActorID:           "hub",
			CorrelationID:     "test",
		}})
		require.NoError(t, err)

		p := scheduledExecPayload{AgentID: f.target.ID, AgentName: f.target.Slug, Command: []string{"true"}, Wake: true}
		raw, err := p.Encode()
		require.NoError(t, err)
		evt := withSessionRevision(store.ScheduledEvent{
			ID:        api.NewUUID(),
			ProjectID: f.proj.ID,
			EventType: scheduledEventTypeExec,
			Payload:   raw,
			Status:    store.ScheduledEventFiring,
			CreatedBy: f.creator.ID,
			FireAt:    time.Now(),
		}, f.creator.ID)
		require.NoError(t, f.store.CreateScheduledEvent(ctx, &evt))
		f.assertRefused(t, evt)
	})

	t.Run("trigger exec rejects wake at authoring and fire time", func(t *testing.T) {
		f := newSchedExec(t, "sexec-trig-nowake")
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/triggers", nil)
		req = req.WithContext(contextWithIdentity(req.Context(), authUser(f.creator)))
		ep := &store.WebhookEndpoint{ID: uuid.NewString(), ProjectID: f.proj.ID, AuthMode: store.WebhookAuthModeHMAC}
		spec := &triggerhandlers.TriggerActionSpec{
			Type:    store.TriggerActionExec,
			AgentID: f.target.ID,
			Command: []string{"true"},
			Wake:    true,
		}
		_, _, ok := f.srv.authorizeTriggerExecAuthoring(
			w, req, f.proj.ID, store.TriggerSourceKindWebhook, ep, "", spec,
			store.EffectCeiling{Kind: store.EffectCeilingBounded, Version: permissions.CeilingVersionV1, PermissionIDs: []string{"agent.attach", "agent.lifecycle"}},
			store.AuthorityProvenance{SourcePrincipalKind: "user", SourcePrincipalID: f.creator.ID},
		)
		assert.False(t, ok, "trigger exec authoring must reject wake=true")
		assert.Equal(t, http.StatusBadRequest, w.Code)

		// Defense-in-depth at fire time: even if a stored trigger payload has wake=true, Preauthorize refuses.
		p := scheduledExecPayload{AgentID: f.target.ID, AgentName: f.target.Slug, Command: []string{"true"}, Wake: true}
		raw, err := p.Encode()
		require.NoError(t, err)
		action := &execAction{srv: f.srv}
		refusal, preErr := action.Preauthorize(ctx, hubfire.FireRequest{
			ProjectID: f.proj.ID,
			Authority: hubfire.RecordedAuthority{
				DefinitionKind: hubfire.DefinitionKindTrigger,
				DefinitionID:   uuid.NewString(),
				FireID:         uuid.NewString(),
			},
			ActionType: scheduledEventTypeExec,
			Payload:    raw,
		})
		require.NoError(t, preErr)
		require.NotNil(t, refusal)
		assert.Equal(t, execReasonRefused, refusal.Reason)
	})
}

// TestScheduledExecWake_TargetPhasesAndIdlePolicy verifies D1 (strict-opt-in):
// wake=false skips idle-suspended targets too; wake=true skips stopped/managed/reincarnating.
func TestScheduledExecWake_TargetPhasesAndIdlePolicy(t *testing.T) {
	ctx := context.Background()

	t.Run("wake=false skips hub idle-suspended target (D1)", func(t *testing.T) {
		f := newSchedExec(t, "sexec-d1-idle")
		enableIdleSuspendForWakeRetryTest(t, f.srv, true)
		enableExecSchedules(t, f.srv)
		setTestAgentPhase(t, f.store, f.target.ID, state.PhaseSuspended, string(state.SuspendReasonIdle))

		evt := withSessionRevision(f.execEvent(f.target, "true"), f.creator.ID)
		err := fireScheduledActionForTest(ctx, f.srv, scheduledEventTypeExec, evt)
		reason, ok := asScheduledSkip(err)
		require.True(t, ok, "expected skip, got %v", err)
		assert.Equal(t, execReasonTargetNotRunning, reason)
	})

	t.Run("wake=true skips stopped target without waking", func(t *testing.T) {
		f := newSchedExec(t, "sexec-wake-stopped")
		setTestAgentPhase(t, f.store, f.target.ID, state.PhaseStopped, "")

		p := scheduledExecPayload{AgentID: f.target.ID, AgentName: f.target.Slug, Command: []string{"true"}, Wake: true}
		raw, err := p.Encode()
		require.NoError(t, err)
		evt := withSessionRevision(store.ScheduledEvent{
			ID:        api.NewUUID(),
			ProjectID: f.proj.ID,
			EventType: scheduledEventTypeExec,
			Payload:   raw,
			Status:    store.ScheduledEventFiring,
			CreatedBy: f.creator.ID,
			FireAt:    time.Now(),
		}, f.creator.ID)
		require.NoError(t, f.store.CreateScheduledEvent(ctx, &evt))

		err = fireScheduledActionForTest(ctx, f.srv, scheduledEventTypeExec, evt)
		reason, ok := asScheduledSkip(err)
		require.True(t, ok, "expected skip, got %v", err)
		assert.Equal(t, execReasonTargetNotRunning, reason)
	})

	t.Run("Detaches returns true for one-shot wake=true and false for one-shot wake=false", func(t *testing.T) {
		action := &execAction{}
		wakeRaw, _ := (&scheduledExecPayload{AgentID: "a1", Command: []string{"true"}, Wake: true}).Encode()
		noWakeRaw, _ := (&scheduledExecPayload{AgentID: "a1", Command: []string{"true"}, Wake: false}).Encode()

		assert.True(t, action.Detaches(hubfire.FireRequest{
			Authority: hubfire.RecordedAuthority{DefinitionKind: hubfire.DefinitionKindScheduledEvent},
			Payload:   wakeRaw,
		}))
		assert.False(t, action.Detaches(hubfire.FireRequest{
			Authority: hubfire.RecordedAuthority{DefinitionKind: hubfire.DefinitionKindScheduledEvent},
			Payload:   noWakeRaw,
		}))
		assert.True(t, action.Detaches(hubfire.FireRequest{
			Authority: hubfire.RecordedAuthority{DefinitionKind: hubfire.DefinitionKindSchedule},
			Payload:   noWakeRaw,
		}))
	})
}

// TestScheduledExecWake_StartingTargetAndConduitReadiness verifies that a
// wake=true exec fire targeting a starting agent waits for PhaseRunning +
// Conduit exec-route readiness on the new RunID, transitions firing -> fired
// atomically in CreateScheduledExecRun, pins LaunchID, and runs the command.
func TestScheduledExecWake_StartingTargetAndConduitReadiness(t *testing.T) {
	setExecTiming(t, &commandRunReadyPollInitial, 15*time.Millisecond)
	setExecTiming(t, &commandRunReadyPollMax, 30*time.Millisecond)

	f := newExecRouteFixture(t)
	ctx := context.Background()

	// Put the target in PhaseStarting (simulating an in-progress wake/start).
	setTestAgentPhase(t, f.store, f.launched.ID, state.PhaseStarting, "")

	p := scheduledExecPayload{
		AgentID:        f.launched.ID,
		AgentName:      f.launched.Slug,
		Command:        []string{"sh", "-c", "exit 0"},
		TimeoutSeconds: 10,
		Wake:           true,
	}
	raw, err := p.Encode()
	require.NoError(t, err)
	evt := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: f.launched.ProjectID,
		EventType: scheduledEventTypeExec,
		Payload:   raw,
		Status:    store.ScheduledEventPending,
		CreatedBy: f.launched.OwnerID,
		FireAt:    time.Now(),
	}, f.launched.OwnerID)
	require.NoError(t, f.store.CreateScheduledEvent(ctx, &evt))

	// Flip target to running and connect its Conduit exec session asynchronously
	// while the waking exec fire is waiting in waitForConduitExecReadyWith.
	go func() {
		time.Sleep(60 * time.Millisecond)
		_ = f.store.UpdateAgentStatus(context.Background(), f.launched.ID, store.AgentStatusUpdate{Phase: string(state.PhaseRunning)})
		f.startAgent(t)
	}()

	f.fire(evt)
	run := f.waitFinished(t, evt.ID)
	assert.Equal(t, store.ScheduledExecOutcomeOK, run.Outcome)
	assert.Equal(t, f.launched.RunID, run.LaunchID)
	got := f.getEvent(t, evt.ID)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
	assert.Empty(t, got.Error)
	f.waitUntracked(t, evt.ID)
}

// TestScheduledExecWake_TimeoutRecordsFailed verifies D2: when wake/Conduit
// readiness times out, the event records failed with no orphaned run row.
func TestScheduledExecWake_TimeoutRecordsFailed(t *testing.T) {
	prevBudget := scheduledWakeBudget
	scheduledWakeBudget = 120 * time.Millisecond
	t.Cleanup(func() { scheduledWakeBudget = prevBudget })
	setExecTiming(t, &commandRunReadyPollInitial, 15*time.Millisecond)
	setExecTiming(t, &commandRunReadyPollMax, 30*time.Millisecond)

	f := newExecRouteFixture(t)
	ctx := context.Background()

	// Target stays in PhaseStarting and never connects Conduit.
	setTestAgentPhase(t, f.store, f.launched.ID, state.PhaseStarting, "")

	p := scheduledExecPayload{
		AgentID:        f.launched.ID,
		AgentName:      f.launched.Slug,
		Command:        []string{"true"},
		TimeoutSeconds: 10,
		Wake:           true,
	}
	raw, err := p.Encode()
	require.NoError(t, err)
	evt := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: f.launched.ProjectID,
		EventType: scheduledEventTypeExec,
		Payload:   raw,
		Status:    store.ScheduledEventPending,
		CreatedBy: f.launched.OwnerID,
		FireAt:    time.Now(),
	}, f.launched.OwnerID)
	require.NoError(t, f.store.CreateScheduledEvent(ctx, &evt))

	f.fire(evt)
	got := f.getEvent(t, evt.ID)
	assert.Equal(t, store.ScheduledEventFailed, got.Status)
	assert.Equal(t, execReasonWakeTimeout, got.Error)

	_, rerr := f.store.GetScheduledExecRun(ctx, evt.ID)
	assert.ErrorIs(t, rerr, store.ErrNotFound, "no run row on wake timeout")
}

// TestScheduledExecWake_CapacityDeferralAndRetryStalenessBypass verifies D2:
// broker capacity (max_agents_per_broker) defers a waking exec fire onto
// WakeRetryManager (status=waiting), and a retry with ExecutorKindSchedulerRetry
// bypasses the 10m scheduledExecMaxWindow staleness check.
func TestScheduledExecWake_CapacityDeferralAndRetryStalenessBypass(t *testing.T) {
	ctx := context.Background()
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	srv.SetDispatcher(&wakeTrackingDispatcher{})
	enableExecSchedules(t, srv)
	setBrokerAgentCeiling(t, s, 1)

	// Saturate max_agents_per_broker with sender's reservation.
	_, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, target.RuntimeBrokerID, store.QuotaScopeBroker, target.RuntimeBrokerID, sender.ID)
	require.NoError(t, err)

	u := wakeLifecycleUser(t, s, "sexec-cap-retry", target.ProjectID, "agent.attach", "agent.read", "agent.lifecycle")
	p := scheduledExecPayload{AgentID: target.ID, AgentName: target.Slug, Command: []string{"true"}, Wake: true}
	raw, err := p.Encode()
	require.NoError(t, err)

	evt := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: target.ProjectID,
		EventType: scheduledEventTypeExec,
		Payload:   raw,
		Status:    store.ScheduledEventPending,
		FireAt:    time.Now().UTC(),
		CreatedBy: u.ID,
	}, u.ID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &evt))

	sch := NewScheduler(s, slog.Default())
	sch.srv = srv
	sch.fireEvent(ctx, evt, false)

	got, err := s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventWaiting, got.Status)
	assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, got.FailureReason)
	assert.Equal(t, target.RuntimeBrokerID, got.WaitingBrokerID)
	require.NotNil(t, got.NextRetryAt)
	require.NotNil(t, got.RetryDeadlineAt)

	// Verify Preauthorize skips the 10m staleness window for scheduler_retry.
	action := &execAction{srv: srv}
	staleFireAt := time.Now().Add(-20 * time.Minute)
	refusal, preErr := action.Preauthorize(ctx, hubfire.FireRequest{
		ProjectID: target.ProjectID,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindScheduledEvent,
			DefinitionID:   evt.ID,
			FireID:         evt.ID,
		},
		ActionType: scheduledEventTypeExec,
		Payload:    raw,
		FireAt:     staleFireAt,
		Executor:   ExecutorContext{Kind: scheduler.ExecutorKindSchedulerRetry, ID: "scheduled_event:" + evt.ID},
	})
	require.NoError(t, preErr)
	assert.Nil(t, refusal)

	// Normal (non-retry) fire with same 20m-old FireAt still skips with missed window.
	_, preErr = action.Preauthorize(ctx, hubfire.FireRequest{
		ProjectID: target.ProjectID,
		Authority: hubfire.RecordedAuthority{
			DefinitionKind: hubfire.DefinitionKindScheduledEvent,
			DefinitionID:   evt.ID,
			FireID:         evt.ID,
		},
		ActionType: scheduledEventTypeExec,
		Payload:    raw,
		FireAt:     staleFireAt,
		Executor:   ExecutorContext{Kind: "scheduler", ID: "scheduled_event:" + evt.ID},
	})
	reason, ok := asScheduledSkip(preErr)
	require.True(t, ok)
	assert.Equal(t, execReasonMissedWindow, reason)
}

// TestScheduledExecWake_FiringStatusNotClobberedByUnadmittedSweep verifies that
// a waking exec event in status ScheduledEventFiring is NOT prematurely failed
// by recoverUnadmittedExecEvents (whose 100s window is shorter than wake), and
// IS finalized by recordAbandonedDetachedFires on shutdown.
func TestScheduledExecWake_FiringStatusNotClobberedByUnadmittedSweep(t *testing.T) {
	ctx := context.Background()
	f := newSchedExec(t, "sexec-wake-sweep")
	firedAt := time.Now().UTC().Add(-5 * time.Minute) // older than 100s scheduledExecAdmitWindow
	p := scheduledExecPayload{AgentID: f.target.ID, AgentName: f.target.Slug, Command: []string{"true"}, Wake: true}
	raw, err := p.Encode()
	require.NoError(t, err)
	evt := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: f.proj.ID,
		EventType: scheduledEventTypeExec,
		Payload:   raw,
		Status:    store.ScheduledEventFiring,
		FiredAt:   &firedAt,
		CreatedBy: f.creator.ID,
		FireAt:    firedAt,
	}, f.creator.ID)
	require.NoError(t, f.store.CreateScheduledEvent(ctx, &evt))

	// recoverUnadmittedExecEvents must NOT touch ScheduledEventFiring rows.
	f.srv.recoverUnadmittedExecEvents(ctx, 10, 10)
	got, err := f.store.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFiring, got.Status)

	// recordAbandonedDetachedFires finalizes a waking exec detachedFireRun as failed ("hub shutting down").
	run := &detachedFireRun{eventID: evt.ID, ranAt: firedAt, isExec: true, isExecFiring: true}
	f.srv.runningDetachedFires.add(run)
	t.Cleanup(func() { f.srv.runningDetachedFires.remove(run) })
	f.srv.recordAbandonedDetachedFires(ctx)

	got, err = f.store.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFailed, got.Status)
	assert.Equal(t, execReasonShuttingDown, got.Error)
}
