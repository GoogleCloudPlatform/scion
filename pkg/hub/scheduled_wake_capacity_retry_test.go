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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func enableIdleSuspendForWakeRetryTest(t *testing.T, srv *Server, on bool) {
	t.Helper()
	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		if e.Name == experiments.IdleSuspend {
			e.Default = on
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.Equal(t, on, srv.experimentEnabled(experiments.IdleSuspend))
}

func startReadyReporterForWakeRetryTest(t *testing.T, st store.Store, agentID string) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-done:
				return
			default:
			}
			a, err := st.GetAgent(context.Background(), agentID)
			if err == nil && a.Phase == string(state.PhaseStarting) {
				_ = st.UpdateAgentStatus(context.Background(), agentID, store.AgentStatusUpdate{
					Phase: string(state.PhaseRunning), Activity: "idle",
				})
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
	}()
}

func TestScheduledWakeCapacityRetry_ExplicitWake_EndToEnd(t *testing.T) {
	ctx := context.Background()
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)

	// Saturate max_agents_per_broker with sender's reservation.
	_, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, target.RuntimeBrokerID, store.QuotaScopeBroker, target.RuntimeBrokerID, sender.ID)
	require.NoError(t, err)

	u := wakeLifecycleUser(t, s, "sw-cap-explicit", target.ProjectID, "agent.message", "agent.read", "agent.lifecycle")
	payload, err := json.Marshal(MessageEventPayload{AgentID: target.ID, Message: "retry me", Wake: true})
	require.NoError(t, err)

	evt := withSessionRevision(store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: target.ProjectID,
		EventType: "message",
		Payload:   string(payload),
		Status:    store.ScheduledEventPending,
		FireAt:    time.Now().UTC(),
		CreatedBy: u.ID,
	}, u.ID)
	require.NoError(t, s.CreateScheduledEvent(ctx, &evt))

	sch := NewScheduler(s, slog.Default())
	sch.srv = srv
	sch.fireEvent(ctx, evt, false)

	// Event must transition firing -> waiting with broker_capacity reason.
	got, err := s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventWaiting, got.Status)
	assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, got.FailureReason)
	assert.Equal(t, target.RuntimeBrokerID, got.WaitingBrokerID)
	assert.Equal(t, 0, got.RetryCount)
	require.NotNil(t, got.NextRetryAt)
	require.NotNil(t, got.RetryDeadlineAt)
	assert.Empty(t, disp.getMessageCalls())

	// Abandoned-fire recovery (both immediate SQLite and Postgres cutoff sweeps)
	// must NOT clobber the waiting row.
	srv.recoverAbandonedDetachedFires(ctx, time.Now().UTC().Add(time.Hour), true)
	srv.recoverAbandonedDetachedFires(ctx, time.Now().UTC().Add(time.Hour), false)
	got, err = s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventWaiting, got.Status)

	// Free the broker slot; releaseBrokerQuota triggers the slot-freed nudge.
	startReadyReporterForWakeRetryTest(t, s, target.ID)
	srv.releaseBrokerQuota(ctx, sender)
	// Wait for the async nudge to make the queue item immediately claimable,
	// then drain once synchronously.
	drainer, err := srv.wakeRetry.NewDrainer()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		res, derr := drainer.DrainOnce(ctx)
		return derr == nil && res.Done == 1
	}, 5*time.Second, 25*time.Millisecond)

	got, err = s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
	assert.Empty(t, got.FailureReason)
	assert.Nil(t, got.NextRetryAt)
	assert.Empty(t, got.WaitingBrokerID)
	assert.Len(t, disp.getMessageCalls(), 1)
}

func TestScheduledWakeCapacityRetry_IdleSuspendAutoWake_EndToEnd(t *testing.T) {
	ctx := context.Background()
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	enableIdleSuspendForWakeRetryTest(t, srv, true)
	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)

	// Mark target as hub-idle-suspended so Wake:false triggers auto-wake.
	require.NoError(t, s.UpdateAgentStatus(ctx, target.ID, store.AgentStatusUpdate{
		Phase:         string(state.PhaseSuspended),
		SuspendReason: string(state.SuspendReasonIdle),
	}))

	// Saturate max_agents_per_broker.
	_, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, target.RuntimeBrokerID, store.QuotaScopeBroker, target.RuntimeBrokerID, sender.ID)
	require.NoError(t, err)

	u := wakeLifecycleUser(t, s, "sw-cap-autowake", target.ProjectID, "agent.message", "agent.read", "agent.lifecycle")
	payload, err := json.Marshal(MessageEventPayload{AgentID: target.ID, Message: "auto-wake retry", Wake: false})
	require.NoError(t, err)

	now := time.Now().UTC()
	nextRun := now.Add(-time.Minute)
	sched := store.Schedule{
		ID:        api.NewUUID(),
		ProjectID: target.ProjectID,
		Name:      "auto-wake-rec",
		CronExpr:  "*/5 * * * *",
		EventType: "message",
		Payload:   string(payload),
		Status:    store.ScheduleStatusActive,
		NextRunAt: &nextRun,
		CreatedBy: u.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    u.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateSchedule(ctx, &sched))

	srv.executeSchedule(ctx, sched, now)

	// Wait for the detached recurring fire to defer into status=waiting.
	var waitingEvt store.ScheduledEvent
	require.Eventually(t, func() bool {
		res, lerr := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{
			ProjectID:  target.ProjectID,
			ScheduleID: sched.ID,
		}, store.ListOptions{Limit: 10})
		if lerr != nil || len(res.Items) != 1 {
			return false
		}
		waitingEvt = res.Items[0]
		return waitingEvt.Status == store.ScheduledEventWaiting
	}, 5*time.Second, 25*time.Millisecond)

	assert.Equal(t, store.ScheduledEventFailureReasonBrokerCapacity, waitingEvt.FailureReason)
	assert.Equal(t, target.RuntimeBrokerID, waitingEvt.WaitingBrokerID)

	// Schedule counters must NOT be incremented while waiting.
	gotSched, err := s.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, gotSched.RunCount)
	assert.Equal(t, 0, gotSched.ErrorCount)

	// Shutdown abandon sweep must NOT clobber the waiting row.
	srv.recordAbandonedDetachedFires(ctx)
	rechecked, err := s.GetScheduledEvent(ctx, waitingEvt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventWaiting, rechecked.Status)

	// Free the broker slot and drain once -> wakes, delivers, updates schedule stats.
	startReadyReporterForWakeRetryTest(t, s, target.ID)
	srv.releaseBrokerQuota(ctx, sender)
	drainer, err := srv.wakeRetry.NewDrainer()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		res, derr := drainer.DrainOnce(ctx)
		return derr == nil && res.Done == 1
	}, 5*time.Second, 25*time.Millisecond)

	gotEvt, err := s.GetScheduledEvent(ctx, waitingEvt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, gotEvt.Status)
	assert.Len(t, disp.getMessageCalls(), 1)

	gotSched, err = s.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 0, gotSched.ErrorCount)
	assert.Equal(t, store.ScheduleRunSuccess, gotSched.LastRunStatus)
}

func TestScheduledWakeCapacityRetry_RecurringSupersede_EndToEnd(t *testing.T) {
	ctx := context.Background()
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)

	// Saturate broker capacity.
	_, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, target.RuntimeBrokerID, store.QuotaScopeBroker, target.RuntimeBrokerID, sender.ID)
	require.NoError(t, err)

	u := wakeLifecycleUser(t, s, "sw-cap-supersede", target.ProjectID, "agent.message", "agent.read", "agent.lifecycle")
	payload, err := json.Marshal(MessageEventPayload{AgentID: target.ID, Message: "tick", Wake: true})
	require.NoError(t, err)

	now := time.Now().UTC()
	nextRun := now.Add(-time.Minute)
	sched := store.Schedule{
		ID:        api.NewUUID(),
		ProjectID: target.ProjectID,
		Name:      "supersede-rec",
		CronExpr:  "*/5 * * * *",
		EventType: "message",
		Payload:   string(payload),
		Status:    store.ScheduleStatusActive,
		NextRunAt: &nextRun,
		CreatedBy: u.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    u.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateSchedule(ctx, &sched))

	// First tick enters waiting.
	srv.executeSchedule(ctx, sched, now)
	var firstEvt store.ScheduledEvent
	require.Eventually(t, func() bool {
		res, lerr := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{
			ProjectID:  target.ProjectID,
			ScheduleID: sched.ID,
		}, store.ListOptions{Limit: 10})
		if lerr != nil || len(res.Items) != 1 {
			return false
		}
		firstEvt = res.Items[0]
		return firstEvt.Status == store.ScheduledEventWaiting
	}, 5*time.Second, 25*time.Millisecond)

	// Second tick supersedes the first waiting occurrence and parks a new waiting row.
	srv.executeSchedule(ctx, sched, now.Add(5*time.Minute))
	require.Eventually(t, func() bool {
		res, lerr := s.ListScheduledEvents(ctx, store.ScheduledEventFilter{
			ProjectID:  target.ProjectID,
			ScheduleID: sched.ID,
		}, store.ListOptions{Limit: 10})
		if lerr != nil || len(res.Items) != 2 {
			return false
		}
		var sawSuperseded, sawWaiting bool
		for _, it := range res.Items {
			if it.ID == firstEvt.ID && it.Status == store.ScheduledEventExpired && it.FailureReason == store.ScheduledEventFailureReasonSuperseded {
				sawSuperseded = true
			}
			if it.ID != firstEvt.ID && it.Status == store.ScheduledEventWaiting {
				sawWaiting = true
			}
		}
		return sawSuperseded && sawWaiting
	}, 5*time.Second, 25*time.Millisecond)

	gotSched, err := s.GetSchedule(ctx, sched.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, gotSched.RunCount)
	assert.Equal(t, 1, gotSched.ErrorCount)
	assert.Equal(t, store.ScheduleRunError, gotSched.LastRunStatus)
}

func TestScheduledWakeCapacityRetry_ReleaseAgentQuotasNudgesWaitingEvent(t *testing.T) {
	ctx := context.Background()
	srv, s, sender, target := createWakeDMFixtures(t, string(state.PhaseSuspended))
	disp := &wakeTrackingDispatcher{}
	srv.SetDispatcher(disp)
	setBrokerAgentCeiling(t, s, 1)

	// Occupy the single broker slot with sender.
	_, err := srv.quotaService.Reserve(ctx, store.LimitMaxAgentsPerBroker, target.RuntimeBrokerID, store.QuotaScopeBroker, target.RuntimeBrokerID, sender.ID)
	require.NoError(t, err)

	u := wakeLifecycleUser(t, s, "sw-cap-delete-nudge", target.ProjectID, "agent.message", "agent.read", "agent.lifecycle")
	payload, err := json.Marshal(MessageEventPayload{AgentID: target.ID, Message: "wake-after-delete", Wake: true})
	require.NoError(t, err)

	evt := store.ScheduledEvent{
		ID:        api.NewUUID(),
		ProjectID: target.ProjectID,
		EventType: "message",
		FireAt:    time.Now().UTC().Add(-time.Second),
		Payload:   string(payload),
		Status:    store.ScheduledEventPending,
		CreatedBy: u.ID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    u.ID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
	}
	require.NoError(t, s.CreateScheduledEvent(ctx, &evt))

	// Fire while broker is saturated -> enters waiting with 30s backoff.
	sch := NewScheduler(s, slog.Default())
	sch.srv = srv
	sch.fireEvent(ctx, evt, false)
	require.Eventually(t, func() bool {
		got, gerr := s.GetScheduledEvent(ctx, evt.ID)
		return gerr == nil && got.Status == store.ScheduledEventWaiting
	}, 5*time.Second, 25*time.Millisecond)

	// Simulate the agent-delete path: delete the occupant row first, then call
	// releaseAgentQuotas with its runtimeBrokerID. This must release the broker
	// reservation AND immediately nudge the waiting queue item's not_before
	// forward without waiting for the 30s backoff.
	require.NoError(t, s.DeleteAgent(ctx, sender.ID))
	startReadyReporterForWakeRetryTest(t, s, target.ID)
	srv.releaseAgentQuotas(ctx, sender.ID, target.RuntimeBrokerID)

	drainer, err := srv.wakeRetry.NewDrainer()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		res, derr := drainer.DrainOnce(ctx)
		return derr == nil && res.Done == 1
	}, 5*time.Second, 25*time.Millisecond)

	got, err := s.GetScheduledEvent(ctx, evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventFired, got.Status)
	assert.Len(t, disp.getMessageCalls(), 1)
}
