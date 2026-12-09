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
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func newRevisionTestTrigger(projID, sourceID, name, userID string) *store.Trigger {
	return &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           name,
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       sourceID,
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + uuid.NewString() + `","message":"hi"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    userID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
	}
}

// TestTriggerRevision_WriterDeltaInvariant verifies the §3.2 / AC 1 store
// invariant across both SQLite and Postgres: every content/status writer to a
// trigger row (including the two webhook-endpoint bulk pauses) bumps revision
// by exactly +1, and fire-counter writers leave revision unchanged (delta 0).
func TestTriggerRevision_WriterDeltaInvariant(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	t.Logf("dialect=%s", cs.client.Driver().Dialect())

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "rev-inv-proj",
		Slug: "rev-inv-" + projID[:8],
	}))
	userID := uuid.NewString()

	type writerCase struct {
		name          string
		wantDelta     int64
		wantAuthzSame bool
		setupAndRun   func(t *testing.T) (trID string, beforeRev int64, beforeAuthz int, returnedRev int64)
	}

	cases := []writerCase{
		{
			name:          "UpdateTrigger_name_only_without_attribution",
			wantDelta:     1,
			wantAuthzSame: true,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				tr := newRevisionTestTrigger(projID, uuid.NewString(), "inv-name-only", userID)
				require.NoError(t, cs.CreateTrigger(ctx, tr))
				require.Equal(t, int64(1), tr.Revision, "CreateTrigger must set in-memory Revision=1")
				beforeRev, beforeAuthz := tr.Revision, tr.AuthorizationRevision

				tr.Name = "inv-name-only-renamed"
				require.NoError(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Name: true}, beforeRev, nil))
				return tr.ID, beforeRev, beforeAuthz, tr.Revision
			},
		},
		{
			name:          "UpdateTrigger_with_attribution",
			wantDelta:     1,
			wantAuthzSame: false,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				tr := newRevisionTestTrigger(projID, uuid.NewString(), "inv-with-attr", userID)
				require.NoError(t, cs.CreateTrigger(ctx, tr))
				beforeRev, beforeAuthz := tr.Revision, tr.AuthorizationRevision

				nextAttr := tr.InitiatorAttribution
				nextAttr.AuthorizationRevision = beforeAuthz + 1
				tr.Description = "dispatch change"
				require.NoError(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Description: true}, beforeRev, &nextAttr))
				return tr.ID, beforeRev, beforeAuthz, tr.Revision
			},
		},
		{
			name:          "UpdateTrigger_unconditional_expected_zero",
			wantDelta:     1,
			wantAuthzSame: true,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				tr := newRevisionTestTrigger(projID, uuid.NewString(), "inv-uncond", userID)
				require.NoError(t, cs.CreateTrigger(ctx, tr))
				beforeRev, beforeAuthz := tr.Revision, tr.AuthorizationRevision

				tr.Description = "unconditional update"
				require.NoError(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Description: true}, 0, nil))
				return tr.ID, beforeRev, beforeAuthz, tr.Revision
			},
		},
		{
			name:          "UpdateTriggerStatus_CAS",
			wantDelta:     1,
			wantAuthzSame: true,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				tr := newRevisionTestTrigger(projID, uuid.NewString(), "inv-status-cas", userID)
				require.NoError(t, cs.CreateTrigger(ctx, tr))
				beforeRev, beforeAuthz := tr.Revision, tr.AuthorizationRevision

				newRev, err := cs.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusPaused, store.TriggerStatusReasonNone, beforeRev)
				require.NoError(t, err)
				return tr.ID, beforeRev, beforeAuthz, newRev
			},
		},
		{
			name:          "UpdateTriggerStatus_unconditional_expected_zero",
			wantDelta:     1,
			wantAuthzSame: true,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				tr := newRevisionTestTrigger(projID, uuid.NewString(), "inv-status-uncond", userID)
				require.NoError(t, cs.CreateTrigger(ctx, tr))
				beforeRev, beforeAuthz := tr.Revision, tr.AuthorizationRevision

				newRev, err := cs.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusPaused, store.TriggerStatusReasonNone, 0)
				require.NoError(t, err)
				return tr.ID, beforeRev, beforeAuthz, newRev
			},
		},
		{
			name:          "DeleteWebhookEndpoint_bulk_pause",
			wantDelta:     1,
			wantAuthzSame: true,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				ep := &store.WebhookEndpoint{
					ID:                  uuid.NewString(),
					ProjectID:           projID,
					Name:                "inv-ep-bulk-" + uuid.NewString()[:8],
					OwnerPrincipalKind:  store.DelegationPrincipalUser,
					OwnerPrincipalID:    userID,
					OwnerCredentialKind: store.InitiatorCredentialKindSession,
					CreatedBy:           userID,
				}
				require.NoError(t, cs.CreateWebhookEndpoint(ctx, ep))
				tr := newRevisionTestTrigger(projID, ep.ID, "inv-ep-bulk-tr", userID)
				require.NoError(t, cs.CreateTrigger(ctx, tr))
				beforeRev, beforeAuthz := tr.Revision, tr.AuthorizationRevision

				pausedIDs, _, err := cs.DeleteWebhookEndpoint(ctx, projID, ep.ID)
				require.NoError(t, err)
				require.Contains(t, pausedIDs, tr.ID)

				// Pre-delete revision must now fail CAS.
				tr.Description = "stale after bulk pause"
				require.ErrorIs(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Description: true}, beforeRev, nil), store.ErrRevisionConflict)

				got, err := cs.GetTrigger(ctx, tr.ID)
				require.NoError(t, err)
				return tr.ID, beforeRev, beforeAuthz, got.Revision
			},
		},
		{
			name:          "DeleteWebhookEndpointForBoundAgent_bulk_pause",
			wantDelta:     1,
			wantAuthzSame: true,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				boundAgentID := uuid.NewString()
				ep := &store.WebhookEndpoint{
					ID:                  uuid.NewString(),
					ProjectID:           projID,
					Name:                "inv-ep-bound-" + uuid.NewString()[:8],
					OwnerPrincipalKind:  store.DelegationPrincipalAgent,
					OwnerPrincipalID:    boundAgentID,
					OwnerCredentialKind: store.InitiatorCredentialKindAgent,
					BoundAgentID:        boundAgentID,
					BoundLifetime:       store.WebhookBoundLifetimeAgent,
					CreatedBy:           boundAgentID,
				}
				require.NoError(t, cs.CreateWebhookEndpoint(ctx, ep))

				// Trigger authored by another principal (userID) gets bulk-paused.
				trOther := newRevisionTestTrigger(projID, ep.ID, "inv-ep-bound-other", userID)
				require.NoError(t, cs.CreateTrigger(ctx, trOther))
				beforeRev, beforeAuthz := trOther.Revision, trOther.AuthorizationRevision

				// Trigger authored by the bound agent itself gets deleted.
				trOwn := newRevisionTestTrigger(projID, ep.ID, "inv-ep-bound-own", boundAgentID)
				trOwn.InitiatorPrincipalKind = store.DelegationPrincipalAgent
				trOwn.InitiatorPrincipalID = boundAgentID
				trOwn.InitiatorCredentialKind = store.InitiatorCredentialKindAgent
				require.NoError(t, cs.CreateTrigger(ctx, trOwn))

				deletedIDs, pausedIDs, _, err := cs.DeleteWebhookEndpointForBoundAgent(ctx, projID, ep.ID, boundAgentID)
				require.NoError(t, err)
				require.Contains(t, deletedIDs, trOwn.ID)
				require.Contains(t, pausedIDs, trOther.ID)

				// Pre-delete revision must now fail CAS on the paused trigger.
				trOther.Description = "stale after bound bulk pause"
				require.ErrorIs(t, cs.UpdateTrigger(ctx, trOther, store.TriggerFieldMask{Description: true}, beforeRev, nil), store.ErrRevisionConflict)

				got, err := cs.GetTrigger(ctx, trOther.ID)
				require.NoError(t, err)
				return trOther.ID, beforeRev, beforeAuthz, got.Revision
			},
		},
		{
			name:          "RecordTriggerFire_no_bump",
			wantDelta:     0,
			wantAuthzSame: true,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				tr := newRevisionTestTrigger(projID, uuid.NewString(), "inv-record-fire", userID)
				require.NoError(t, cs.CreateTrigger(ctx, tr))
				beforeRev, beforeAuthz := tr.Revision, tr.AuthorizationRevision

				require.NoError(t, cs.RecordTriggerFire(ctx, tr.ID, time.Now().UTC(), store.TriggerFireStatusFired, ""))
				got, err := cs.GetTrigger(ctx, tr.ID)
				require.NoError(t, err)
				assert.Equal(t, 1, got.FireCount)
				return tr.ID, beforeRev, beforeAuthz, got.Revision
			},
		},
		{
			name:          "FlushTriggerEventCounters_no_bump",
			wantDelta:     0,
			wantAuthzSame: true,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				srcID := uuid.NewString()
				tr := newRevisionTestTrigger(projID, srcID, "inv-flush-counters", userID)
				require.NoError(t, cs.CreateTrigger(ctx, tr))
				beforeRev, beforeAuthz := tr.Revision, tr.AuthorizationRevision

				now := time.Now().UTC().Truncate(time.Microsecond)
				ev := &store.TriggerEvent{
					ID:         uuid.NewString(),
					ProjectID:  projID,
					SourceKind: store.TriggerSourceKindWebhook,
					SourceID:   srcID,
					Type:       "webhook.received",
					Subject:    "sub-flush",
					DedupKey:   "dedup-" + uuid.NewString(),
					OccurredAt: now,
					ReceivedAt: now,
					Status:     store.TriggerEventStatusPending,
				}
				require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
				fire := &store.TriggerFire{
					ID:          uuid.NewString(),
					ProjectID:   projID,
					TriggerID:   tr.ID,
					EventID:     ev.ID,
					Subject:     ev.Subject,
					ActionType:  store.TriggerActionMessage,
					ActionIndex: 0,
					Status:      store.TriggerFireStatusFiring,
					LeaseUntil:  now.Add(time.Minute),
					StartedAt:   now,
				}
				claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
				require.NoError(t, err)
				require.True(t, claimed)
				_, err = cs.FinishTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "res", "", "", now.Add(time.Second))
				require.NoError(t, err)

				require.NoError(t, cs.FlushTriggerEventCounters(ctx, tr.ID, ev.ID, now.Add(time.Second), store.TriggerFireStatusFired, ""))
				got, err := cs.GetTrigger(ctx, tr.ID)
				require.NoError(t, err)
				assert.Equal(t, 1, got.FireCount)
				return tr.ID, beforeRev, beforeAuthz, got.Revision
			},
		},
		{
			name:          "FinishScheduledExecRun_no_bump",
			wantDelta:     0,
			wantAuthzSame: true,
			setupAndRun: func(t *testing.T) (string, int64, int, int64) {
				srcID := uuid.NewString()
				targetAgentID := uuid.NewString()
				tr := newRevisionTestTrigger(projID, srcID, "inv-finish-exec", userID)
				tr.ActionType = store.TriggerActionExec
				tr.ActionPayload = `{"agentId":"` + targetAgentID + `","command":["echo","hi"]}`
				require.NoError(t, cs.CreateTrigger(ctx, tr))
				beforeRev, beforeAuthz := tr.Revision, tr.AuthorizationRevision

				now := time.Now().UTC().Truncate(time.Microsecond)
				ev := &store.TriggerEvent{
					ID:         uuid.NewString(),
					ProjectID:  projID,
					SourceKind: store.TriggerSourceKindWebhook,
					SourceID:   srcID,
					Type:       "webhook.received",
					Subject:    "sub-exec",
					DedupKey:   "dedup-" + uuid.NewString(),
					OccurredAt: now,
					ReceivedAt: now,
					Status:     store.TriggerEventStatusPending,
				}
				require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
				fire := &store.TriggerFire{
					ID:          uuid.NewString(),
					ProjectID:   projID,
					TriggerID:   tr.ID,
					EventID:     ev.ID,
					Subject:     ev.Subject,
					ActionType:  store.TriggerActionExec,
					ActionIndex: 0,
					Status:      store.TriggerFireStatusFiring,
					LeaseUntil:  now.Add(time.Minute),
					StartedAt:   now,
				}
				claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
				require.NoError(t, err)
				require.True(t, claimed)

				run := &store.ScheduledExecRun{
					FireID:         fire.ID,
					OverlapKey:     "trigger:" + tr.ID,
					ProjectID:      projID,
					TargetAgentID:  targetAgentID,
					CommandSHA256:  "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
					Argc:           2,
					TimeoutSeconds: 60,
					StartedAt:      now,
					NotAfter:       now.Add(time.Minute),
					LeaseUntil:     now.Add(3 * time.Minute),
					Runtime:        "docker",
					LaunchID:       "launch-inv",
				}
				require.NoError(t, cs.CreateScheduledExecRun(ctx, run))

				exitCode := 0
				durMS := int64(50)
				outBytes := int64(3)
				won, err := cs.FinishScheduledExecRun(ctx, store.ScheduledExecRunFinish{
					FireID:      fire.ID,
					FinishedAt:  now.Add(2 * time.Second),
					Outcome:     store.ScheduledExecOutcomeOK,
					ExitCode:    &exitCode,
					DurationMS:  &durMS,
					OutputBytes: &outBytes,
					FireStatus:  store.TriggerFireStatusFired,
				})
				require.NoError(t, err)
				require.True(t, won)

				got, err := cs.GetTrigger(ctx, tr.ID)
				require.NoError(t, err)
				assert.Equal(t, 1, got.FireCount)
				return tr.ID, beforeRev, beforeAuthz, got.Revision
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trID, beforeRev, beforeAuthz, returnedRev := tc.setupAndRun(t)
			got, err := cs.GetTrigger(ctx, trID)
			require.NoError(t, err)
			assert.Equal(t, beforeRev+tc.wantDelta, got.Revision, "persisted revision delta mismatch")
			assert.Equal(t, got.Revision, returnedRev, "returned/in-memory revision must match persisted revision")
			if tc.wantAuthzSame {
				assert.Equal(t, beforeAuthz, got.AuthorizationRevision, "authorizationRevision must remain unchanged")
			} else {
				assert.Equal(t, beforeAuthz+1, got.AuthorizationRevision, "authorizationRevision must bump on re-attribution")
			}
		})
	}
}

// TestTriggerRevision_CASConflictNotFoundAndInvalidInput verifies CAS
// discrimination (ErrRevisionConflict vs ErrNotFound) and negative
// expectedRevision rejection (ErrInvalidInput) on all three CAS methods.
func TestTriggerRevision_CASConflictNotFoundAndInvalidInput(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	t.Logf("dialect=%s", cs.client.Driver().Dialect())

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "rev-cas-proj",
		Slug: "rev-cas-" + projID[:8],
	}))
	userID := uuid.NewString()
	missingID := uuid.NewString()

	tr := newRevisionTestTrigger(projID, uuid.NewString(), "cas-target", userID)
	require.NoError(t, cs.CreateTrigger(ctx, tr))
	require.Equal(t, int64(1), tr.Revision)

	// Negative expectedRevision -> ErrInvalidInput on all three CAS methods.
	assert.ErrorIs(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Description: true}, -1, nil), store.ErrInvalidInput)
	_, err := cs.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusPaused, "", -1)
	assert.ErrorIs(t, err, store.ErrInvalidInput)
	assert.ErrorIs(t, cs.DeleteTrigger(ctx, tr.ID, -1), store.ErrInvalidInput)

	// Empty field mask with nil attribution -> ErrInvalidInput and revision unchanged.
	assert.ErrorIs(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{}, 1, nil), store.ErrInvalidInput)
	assert.ErrorIs(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{}, 0, nil), store.ErrInvalidInput)
	unchanged, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), unchanged.Revision, "empty-mask UpdateTrigger must not bump revision")

	// Missing row -> ErrNotFound (both expectedRevision == 0 and > 0).
	missingTr := *tr
	missingTr.ID = missingID
	assert.ErrorIs(t, cs.UpdateTrigger(ctx, &missingTr, store.TriggerFieldMask{Description: true}, 0, nil), store.ErrNotFound)
	assert.ErrorIs(t, cs.UpdateTrigger(ctx, &missingTr, store.TriggerFieldMask{Description: true}, 1, nil), store.ErrNotFound)
	_, err = cs.UpdateTriggerStatus(ctx, missingID, store.TriggerStatusPaused, "", 0)
	assert.ErrorIs(t, err, store.ErrNotFound)
	_, err = cs.UpdateTriggerStatus(ctx, missingID, store.TriggerStatusPaused, "", 1)
	assert.ErrorIs(t, err, store.ErrNotFound)
	assert.ErrorIs(t, cs.DeleteTrigger(ctx, missingID, 0), store.ErrNotFound)
	assert.ErrorIs(t, cs.DeleteTrigger(ctx, missingID, 1), store.ErrNotFound)

	// Stale expectedRevision -> ErrRevisionConflict, leaving row untouched.
	tr.Description = "should-not-stick"
	assert.ErrorIs(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Description: true}, 99, nil), store.ErrRevisionConflict)
	_, err = cs.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusPaused, "", 99)
	assert.ErrorIs(t, err, store.ErrRevisionConflict)
	assert.ErrorIs(t, cs.DeleteTrigger(ctx, tr.ID, 99), store.ErrRevisionConflict)

	still, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), still.Revision)
	assert.Equal(t, store.TriggerStatusActive, still.Status)
	assert.Empty(t, still.Description)

	// Matching expectedRevision on DeleteTrigger deletes the row.
	require.NoError(t, cs.DeleteTrigger(ctx, tr.ID, 1))
	_, err = cs.GetTrigger(ctx, tr.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Unconditional expectedRevision == 0 on DeleteTrigger deletes the row.
	tr2 := newRevisionTestTrigger(projID, uuid.NewString(), "cas-delete-uncond", userID)
	require.NoError(t, cs.CreateTrigger(ctx, tr2))
	require.NoError(t, cs.DeleteTrigger(ctx, tr2.ID, 0))
	_, err = cs.GetTrigger(ctx, tr2.ID)
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestTriggerRevision_OlderBinaryDefaultOne verifies AC 7: a row inserted
// without specifying the revision column (as an older binary does against the
// migrated schema) reads revision == 1 and participates normally in CAS.
func TestTriggerRevision_OlderBinaryDefaultOne(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	dialect := cs.client.Driver().Dialect()
	t.Logf("dialect=%s", dialect)

	projID := uuid.New()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID.String(),
		Name: "rev-compat-proj",
		Slug: "rev-compat-" + projID.String()[:8],
	}))

	trID := uuid.New()
	now := time.Now().UTC().Truncate(time.Microsecond)
	q, args := entsql.Dialect(dialect).
		Insert("triggers").
		Columns(
			"id", "project_id", "name", "source_kind", "source_id",
			"match_types", "match_dialect", "match_rule", "match_rules",
			"action_type", "action_payload", "actions",
			"subject_dialect", "subject_rule", "subject_mode",
			"coalesce_window_seconds", "max_fires_per_minute", "max_concurrent_dispatches",
			"include_agent_messages", "status", "fire_count", "error_count",
			"created", "updated",
		).
		Values(
			trID, projID, "older-binary-row", store.TriggerSourceKindWebhook, uuid.NewString(),
			`["webhook.received"]`, "cel", "", "[]",
			store.TriggerActionMessage, `{"agentId":"`+uuid.NewString()+`","message":"hi"}`, "[]",
			"cel", "", "new",
			0, 0, 0,
			false, store.TriggerStatusActive, 0, 0,
			now, now,
		).
		Query()

	require.NoError(t, cs.client.Driver().Exec(ctx, q, args, nil))

	got, err := cs.GetTrigger(ctx, trID.String())
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.Revision, "DB default must supply revision=1 for older-binary inserts")

	got.Name = "older-binary-row-updated"
	require.NoError(t, cs.UpdateTrigger(ctx, got, store.TriggerFieldMask{Name: true}, 1, nil))
	assert.Equal(t, int64(2), got.Revision)
}
