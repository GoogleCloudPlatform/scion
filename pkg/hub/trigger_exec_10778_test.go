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
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestExecAction_ClosedBeforeAdmissionReturnsLeaseLost pins t1 (ptone/scion#10778):
// when CreateScheduledExecRun returns ErrScheduledExecEventClosed (including
// N10's 0-row rollback), execAction.Fire returns FireStatusLeaseLost with
// Detached: true, content-free (Error == ""), zero exec-start sends, and
// preserves ResultRef and TargetAgentID.
func TestExecAction_ClosedBeforeAdmissionReturnsLeaseLost(t *testing.T) {
	ctx := context.Background()
	f := newExecRouteFixture(t)
	f.startAgent(t)

	p := scheduledExecPayload{AgentID: f.launched.ID, AgentName: f.launched.Slug, Command: []string{"echo", "hi"}, TimeoutSeconds: 10}
	raw, err := p.Encode()
	require.NoError(t, err)

	now := time.Now().UTC()
	trID := uuid.NewString()
	evID := uuid.NewString()
	require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      f.launched.ProjectID,
		Name:           "t1-closed-" + trID[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionExec,
		ActionPayload:  raw,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      now,
		UpdatedAt:      now,
	}))

	// Seed a trigger_fires row and close it (status=failed) so
	// CreateScheduledExecRun returns ErrScheduledExecEventClosed.
	fire := &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    f.launched.ProjectID,
		TriggerID:    trID,
		EventID:      evID,
		Subject:      "s-t1",
		ActionType:   store.TriggerActionExec,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   now.Add(10 * time.Minute),
		StartedAt:    now,
		CreatedAt:    now,
	}
	claimed, _, err := f.store.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)
	finished, err := f.store.FinishTriggerFire(ctx, fire.ID, store.TriggerFireStatusFailed, "hub restarted during fire", "", "", now)
	require.NoError(t, err)
	require.True(t, finished)

	evt := withSessionRevision(store.ScheduledEvent{
		ID:        fire.ID,
		ProjectID: f.launched.ProjectID,
		EventType: scheduledEventTypeExec,
		Payload:   raw,
		CreatedBy: f.launched.OwnerID,
		FireAt:    now,
	}, f.launched.OwnerID)

	req := hubfire.FireRequest{
		ProjectID:  f.launched.ProjectID,
		ActionType: store.TriggerActionExec,
		Payload:    raw,
		Event: &hubfire.FireEvent{
			ID:         evID,
			SourceKind: store.TriggerSourceKindGitHub,
			SourceID:   "github",
			Type:       "push",
			Subject:    "s-t1",
		},
		Authority: hubfire.RecordedAuthority{
			Attribution:    evt.InitiatorAttribution,
			Ceiling:        evt.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   trID,
			FireID:         fire.ID,
		},
		FireAt: now,
	}

	act := &execAction{srv: f.srv}
	out, fireErr := f.srv.fireActionWithRawError(ctx, req, act)
	require.NoError(t, fireErr)
	assert.Equal(t, hubfire.FireStatusLeaseLost, out.Status, "closed before admission must return FireStatusLeaseLost, not FireStatusFired")
	assert.True(t, out.Detached, "Detached must remain true")
	assert.Empty(t, out.Error, "FireStatusLeaseLost must be content-free")
	assert.Equal(t, fire.ID, out.ResultRef)
	assert.Equal(t, f.launched.ID, out.TargetAgentID)
	assert.Zero(t, f.capture.count(execRoutePath(agentcontrol.RouteExecStart)), "zero exec-start sends")
}

// TestExecAction_FinishedBeforeDispatchMirrorsRecordedOutcome pins t2
// (ptone/scion#10778): when recovery finishes the ScheduledExecRun between
// admission and dispatch (current.FinishedAt != nil), execAction.Fire returns
// the status mirroring the recorded outcome (abandoned -> failed, skipped ->
// skipped, and ok -> failed with exec_finished_before_dispatch), Detached: true,
// and sends zero exec-start requests.
func TestExecAction_FinishedBeforeDispatchMirrorsRecordedOutcome(t *testing.T) {
	cases := []struct {
		name           string
		recordedOut    string
		recordedStatus string
		recordedErr    string
		wantStatus     hubfire.FireStatus
		wantErr        string
	}{
		{
			name:           "abandoned mirrors failed",
			recordedOut:    store.ScheduledExecOutcomeAbandoned,
			recordedStatus: store.TriggerFireStatusFailed,
			recordedErr:    execReasonOutcomeUnknown,
			wantStatus:     hubfire.FireStatusFailed,
			wantErr:        execReasonOutcomeUnknown,
		},
		{
			name:           "skipped mirrors skipped",
			recordedOut:    store.ScheduledExecOutcomeSkipped,
			recordedStatus: store.TriggerFireStatusSkipped,
			recordedErr:    "overlap",
			wantStatus:     hubfire.FireStatusSkipped,
			wantErr:        "overlap",
		},
		{
			name:           "ok before dispatch becomes failed exec_finished_before_dispatch",
			recordedOut:    store.ScheduledExecOutcomeOK,
			recordedStatus: store.TriggerFireStatusFired,
			recordedErr:    "",
			wantStatus:     hubfire.FireStatusFailed,
			wantErr:        "exec_finished_before_dispatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newExecRouteFixture(t)
			f.startAgent(t)

			p := scheduledExecPayload{AgentID: f.launched.ID, AgentName: f.launched.Slug, Command: []string{"echo", "hi"}, TimeoutSeconds: 10}
			raw, err := p.Encode()
			require.NoError(t, err)

			now := time.Now().UTC()
			trID := uuid.NewString()
			evID := uuid.NewString()
			require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
				ID:             trID,
				ProjectID:      f.launched.ProjectID,
				Name:           "t2-fin-" + trID[:8],
				SourceKind:     store.TriggerSourceKindWebhook,
				SourceID:       uuid.NewString(),
				MatchTypes:     []string{"webhook.received"},
				ActionType:     store.TriggerActionExec,
				ActionPayload:  raw,
				SubjectDialect: store.TriggerDialectCEL,
				SubjectMode:    store.TriggerSubjectModeNew,
				Status:         store.TriggerStatusActive,
				CreatedAt:      now,
				UpdatedAt:      now,
			}))

			fire := &store.TriggerFire{
				ID:           uuid.NewString(),
				ProjectID:    f.launched.ProjectID,
				TriggerID:    trID,
				EventID:      evID,
				Subject:      "s-t2",
				ActionType:   store.TriggerActionExec,
				Status:       store.TriggerFireStatusFiring,
				ExecutorKind: "trigger_drainer",
				LeaseUntil:   now.Add(10 * time.Minute),
				StartedAt:    now,
				CreatedAt:    now,
			}
			claimed, _, err := f.store.ClaimTriggerFire(ctx, fire)
			require.NoError(t, err)
			require.True(t, claimed)

			setExecFireHook(t, func(stage, id string) {
				if stage != scheduledExecStageAdmitted || id != fire.ID {
					return
				}
				won, fErr := f.store.FinishScheduledExecRun(context.Background(), store.ScheduledExecRunFinish{
					FireID:     id,
					Outcome:    tc.recordedOut,
					FireStatus: tc.recordedStatus,
					FireError:  tc.recordedErr,
				})
				require.NoError(t, fErr)
				require.True(t, won)
			})

			evt := withSessionRevision(store.ScheduledEvent{
				ID:        fire.ID,
				ProjectID: f.launched.ProjectID,
				EventType: scheduledEventTypeExec,
				Payload:   raw,
				CreatedBy: f.launched.OwnerID,
				FireAt:    now,
			}, f.launched.OwnerID)

			req := hubfire.FireRequest{
				ProjectID:  f.launched.ProjectID,
				ActionType: store.TriggerActionExec,
				Payload:    raw,
				Event: &hubfire.FireEvent{
					ID:         evID,
					SourceKind: store.TriggerSourceKindGitHub,
					SourceID:   "github",
					Type:       "push",
					Subject:    "s-t2",
				},
				Authority: hubfire.RecordedAuthority{
					Attribution:    evt.InitiatorAttribution,
					Ceiling:        evt.AuthorityCeiling,
					DefinitionKind: hubfire.DefinitionKindTrigger,
					DefinitionID:   trID,
					FireID:         fire.ID,
				},
				FireAt: now,
			}

			act := &execAction{srv: f.srv}
			out, fireErr := f.srv.fireActionWithRawError(ctx, req, act)
			require.NoError(t, fireErr)
			assert.Equal(t, tc.wantStatus, out.Status, "finished before dispatch must mirror recorded outcome")
			assert.Equal(t, tc.wantErr, out.Error)
			assert.True(t, out.Detached, "Detached must remain true")
			assert.Zero(t, f.capture.count(execRoutePath(agentcontrol.RouteExecStart)), "zero exec-start sends")
		})
	}
}

// TestExecAction_StaleFireAttemptsRollsBackAndReturnsLeaseLost pins O1 (N10
// wiring in action_exec.go): when req.FireAttempts does not match the
// trigger_fires row's current attempts value, CreateScheduledExecRun rolls back
// with ErrScheduledExecEventClosed and execAction.Fire returns content-free
// FireStatusLeaseLost with Detached: true, no persisted scheduled_exec_runs
// row, and zero exec-start sends.
func TestExecAction_StaleFireAttemptsRollsBackAndReturnsLeaseLost(t *testing.T) {
	ctx := context.Background()
	f := newExecRouteFixture(t)
	f.startAgent(t)

	p := scheduledExecPayload{AgentID: f.launched.ID, AgentName: f.launched.Slug, Command: []string{"echo", "hi"}, TimeoutSeconds: 10}
	raw, err := p.Encode()
	require.NoError(t, err)

	now := time.Now().UTC()
	trID := uuid.NewString()
	evID := uuid.NewString()
	require.NoError(t, f.store.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      f.launched.ProjectID,
		Name:           "o1-n10-" + trID[:8],
		SourceKind:     store.TriggerSourceKindGitHub,
		SourceID:       "github",
		MatchTypes:     []string{"push"},
		ActionType:     store.TriggerActionExec,
		ActionPayload:  raw,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      now,
		UpdatedAt:      now,
	}))

	// Seed a firing trigger_fires row and advance its attempts to 2 (park + claim).
	fire := &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    f.launched.ProjectID,
		TriggerID:    trID,
		EventID:      evID,
		Subject:      "s-o1",
		ActionType:   store.TriggerActionExec,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   now.Add(10 * time.Minute),
		StartedAt:    now,
		CreatedAt:    now,
	}
	claimed, _, err := f.store.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)
	parked, capHit, err := f.store.ParkTriggerFireWaiting(ctx, fire.ID, f.launched.ProjectID, f.launched.ID, "target not running", now.Add(time.Hour), 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capHit)
	claimed2, err := f.store.ClaimWaitingTriggerFire(ctx, fire.ID, 2, now.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed2)

	evt := withSessionRevision(store.ScheduledEvent{
		ID:        fire.ID,
		ProjectID: f.launched.ProjectID,
		EventType: scheduledEventTypeExec,
		Payload:   raw,
		CreatedBy: f.launched.OwnerID,
		FireAt:    now,
	}, f.launched.OwnerID)

	staleAttempts := 1 // row is at attempts=2
	req := hubfire.FireRequest{
		ProjectID:  f.launched.ProjectID,
		ActionType: store.TriggerActionExec,
		Payload:    raw,
		Event: &hubfire.FireEvent{
			ID:         evID,
			SourceKind: store.TriggerSourceKindGitHub,
			SourceID:   "github",
			Type:       "push",
			Subject:    "s-o1",
		},
		Authority: hubfire.RecordedAuthority{
			Attribution:    evt.InitiatorAttribution,
			Ceiling:        evt.AuthorityCeiling,
			DefinitionKind: hubfire.DefinitionKindTrigger,
			DefinitionID:   trID,
			FireID:         fire.ID,
		},
		FireAt:       now,
		FireAttempts: &staleAttempts,
	}

	act := &execAction{srv: f.srv}
	out, fireErr := f.srv.fireActionWithRawError(ctx, req, act)
	require.NoError(t, fireErr)
	assert.Equal(t, hubfire.FireStatusLeaseLost, out.Status, "stale FireAttempts must return FireStatusLeaseLost")
	assert.True(t, out.Detached, "Detached must remain true")
	assert.Empty(t, out.Error, "FireStatusLeaseLost must be content-free")
	assert.Zero(t, f.capture.count(execRoutePath(agentcontrol.RouteExecStart)), "zero exec-start sends")

	_, runErr := f.store.GetScheduledExecRun(ctx, fire.ID)
	assert.ErrorIs(t, runErr, store.ErrNotFound, "rolled-back N10 admission must not persist a scheduled_exec_runs row")

	gotFire, err := f.store.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, gotFire.Status, "newer attempt's firing row must remain untouched")
	assert.Equal(t, 2, gotFire.Attempts)
}
