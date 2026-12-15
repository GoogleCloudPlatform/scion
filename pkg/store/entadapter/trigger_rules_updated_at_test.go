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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestTriggerRulesUpdatedAt_WriterInvariant verifies that rules_updated_at is
// stamped on CreateTrigger and every AddRevision(1) writer (UpdateTrigger,
// UpdateTriggerStatus, DeleteWebhookEndpoint, DeleteWebhookEndpointForBoundAgent),
// and left strictly untouched by fire-counter writers (RecordTriggerFire,
// FlushTriggerEventCounters, FinishScheduledExecRun).
func TestTriggerRulesUpdatedAt_WriterInvariant(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{
		ID:   projID,
		Name: "rules-updated-proj",
		Slug: "rules-upd-" + projID[:8],
	}))
	userID := uuid.NewString()
	past := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)

	newPastTrigger := func(t *testing.T, sourceID, name string) *store.Trigger {
		t.Helper()
		tr := newRevisionTestTrigger(projID, sourceID, name, userID)
		tr.CreatedAt = past
		tr.UpdatedAt = past
		require.NoError(t, cs.CreateTrigger(ctx, tr))
		require.NotNil(t, tr.RulesUpdatedAt, "CreateTrigger must set in-memory RulesUpdatedAt")
		assert.True(t, tr.RulesUpdatedAt.UTC().Equal(past), "CreateTrigger must default RulesUpdatedAt to CreatedAt")
		got, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.NotNil(t, got.RulesUpdatedAt, "GetTrigger must return persisted RulesUpdatedAt")
		assert.True(t, got.RulesUpdatedAt.UTC().Equal(past))
		return tr
	}

	t.Run("CreateTrigger_honours_caller_supplied_RulesUpdatedAt", func(t *testing.T) {
		custom := past.Add(2 * time.Minute)
		tr := newRevisionTestTrigger(projID, uuid.NewString(), "create-custom-rules-ts", userID)
		tr.CreatedAt = past
		tr.UpdatedAt = past
		tr.RulesUpdatedAt = &custom
		require.NoError(t, cs.CreateTrigger(ctx, tr))
		require.NotNil(t, tr.RulesUpdatedAt)
		assert.True(t, tr.RulesUpdatedAt.UTC().Equal(custom))

		got, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.NotNil(t, got.RulesUpdatedAt)
		assert.True(t, got.RulesUpdatedAt.UTC().Equal(custom))
	})

	t.Run("UpdateTrigger_rule_edit_advances_and_ignores_caller_value", func(t *testing.T) {
		tr := newPastTrigger(t, uuid.NewString(), "upd-rule-edit")
		stale := past.Add(-time.Hour)
		tr.RulesUpdatedAt = &stale
		tr.MatchRule = `event.payload.env == "prod"`
		require.NoError(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{MatchRule: true}, tr.Revision, nil))
		require.NotNil(t, tr.RulesUpdatedAt)
		assert.True(t, tr.RulesUpdatedAt.UTC().After(past), "UpdateTrigger must stamp now and ignore caller RulesUpdatedAt")

		got, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.NotNil(t, got.RulesUpdatedAt)
		assert.True(t, got.RulesUpdatedAt.UTC().Equal(tr.RulesUpdatedAt.UTC()))
	})

	t.Run("UpdateTrigger_status_only_advances", func(t *testing.T) {
		tr := newPastTrigger(t, uuid.NewString(), "upd-status-only")
		tr.Status = store.TriggerStatusPaused
		tr.StatusReason = store.TriggerStatusReasonNone
		require.NoError(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Status: true}, tr.Revision, nil))
		require.NotNil(t, tr.RulesUpdatedAt)
		assert.True(t, tr.RulesUpdatedAt.UTC().After(past), "UpdateTrigger{Status:true} must advance RulesUpdatedAt")

		got, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.NotNil(t, got.RulesUpdatedAt)
		assert.True(t, got.RulesUpdatedAt.UTC().After(past))
	})

	t.Run("UpdateTriggerStatus_advances", func(t *testing.T) {
		tr := newPastTrigger(t, uuid.NewString(), "upd-trigger-status")
		_, err := cs.UpdateTriggerStatus(ctx, tr.ID, store.TriggerStatusPaused, store.TriggerStatusReasonNone, tr.Revision)
		require.NoError(t, err)

		got, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.NotNil(t, got.RulesUpdatedAt)
		assert.True(t, got.RulesUpdatedAt.UTC().After(past), "UpdateTriggerStatus must advance RulesUpdatedAt")
	})

	t.Run("DeleteWebhookEndpoint_bulk_pause_advances", func(t *testing.T) {
		ep := &store.WebhookEndpoint{
			ID:                  uuid.NewString(),
			ProjectID:           projID,
			Name:                "rules-ep-bulk-" + uuid.NewString()[:8],
			OwnerPrincipalKind:  store.DelegationPrincipalUser,
			OwnerPrincipalID:    userID,
			OwnerCredentialKind: store.InitiatorCredentialKindSession,
			CreatedBy:           userID,
		}
		require.NoError(t, cs.CreateWebhookEndpoint(ctx, ep))
		tr := newPastTrigger(t, ep.ID, "rules-ep-bulk-tr")

		pausedIDs, _, err := cs.DeleteWebhookEndpoint(ctx, projID, ep.ID)
		require.NoError(t, err)
		require.Contains(t, pausedIDs, tr.ID)

		got, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		require.NotNil(t, got.RulesUpdatedAt)
		assert.True(t, got.RulesUpdatedAt.UTC().After(past), "DeleteWebhookEndpoint bulk pause must advance RulesUpdatedAt")
	})

	t.Run("DeleteWebhookEndpointForBoundAgent_bulk_pause_advances", func(t *testing.T) {
		boundAgentID := uuid.NewString()
		ep := &store.WebhookEndpoint{
			ID:                  uuid.NewString(),
			ProjectID:           projID,
			Name:                "rules-ep-bound-" + uuid.NewString()[:8],
			OwnerPrincipalKind:  store.DelegationPrincipalAgent,
			OwnerPrincipalID:    boundAgentID,
			OwnerCredentialKind: store.InitiatorCredentialKindAgent,
			BoundAgentID:        boundAgentID,
			BoundLifetime:       store.WebhookBoundLifetimeAgent,
			CreatedBy:           boundAgentID,
		}
		require.NoError(t, cs.CreateWebhookEndpoint(ctx, ep))
		trOther := newPastTrigger(t, ep.ID, "rules-ep-bound-other")

		_, pausedIDs, _, err := cs.DeleteWebhookEndpointForBoundAgent(ctx, projID, ep.ID, boundAgentID)
		require.NoError(t, err)
		require.Contains(t, pausedIDs, trOther.ID)

		got, err := cs.GetTrigger(ctx, trOther.ID)
		require.NoError(t, err)
		require.NotNil(t, got.RulesUpdatedAt)
		assert.True(t, got.RulesUpdatedAt.UTC().After(past), "DeleteWebhookEndpointForBoundAgent bulk pause must advance RulesUpdatedAt")
	})

	t.Run("RecordTriggerFire_does_not_change_RulesUpdatedAt", func(t *testing.T) {
		tr := newPastTrigger(t, uuid.NewString(), "fire-record-unchanged")
		firedAt := time.Now().UTC().Truncate(time.Microsecond)
		require.NoError(t, cs.RecordTriggerFire(ctx, tr.ID, firedAt, store.TriggerFireStatusFired, ""))

		got, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, got.FireCount)
		assert.True(t, got.UpdatedAt.UTC().After(past), "RecordTriggerFire should advance UpdatedAt")
		require.NotNil(t, got.RulesUpdatedAt)
		assert.True(t, got.RulesUpdatedAt.UTC().Equal(past), "RecordTriggerFire must not touch RulesUpdatedAt")
	})

	t.Run("FlushTriggerEventCounters_does_not_change_RulesUpdatedAt", func(t *testing.T) {
		srcID := uuid.NewString()
		tr := newPastTrigger(t, srcID, "fire-flush-unchanged")
		now := time.Now().UTC().Truncate(time.Microsecond)

		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   srcID,
			Type:       "webhook.received",
			Subject:    "sub-flush-rules",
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
		assert.True(t, got.UpdatedAt.UTC().After(past), "FlushTriggerEventCounters should advance UpdatedAt")
		require.NotNil(t, got.RulesUpdatedAt)
		assert.True(t, got.RulesUpdatedAt.UTC().Equal(past), "FlushTriggerEventCounters must not touch RulesUpdatedAt")
	})

	t.Run("FinishScheduledExecRun_does_not_change_RulesUpdatedAt", func(t *testing.T) {
		srcID := uuid.NewString()
		targetAgentID := uuid.NewString()
		tr := newRevisionTestTrigger(projID, srcID, "fire-exec-unchanged", userID)
		tr.ActionType = store.TriggerActionExec
		tr.ActionPayload = `{"agentId":"` + targetAgentID + `","command":["echo","hi"]}`
		tr.CreatedAt = past
		tr.UpdatedAt = past
		require.NoError(t, cs.CreateTrigger(ctx, tr))

		now := time.Now().UTC().Truncate(time.Microsecond)
		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   srcID,
			Type:       "webhook.received",
			Subject:    "sub-exec-rules",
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
			LaunchID:       "launch-rules-inv",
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
		assert.True(t, got.UpdatedAt.UTC().After(past), "FinishScheduledExecRun should advance UpdatedAt")
		require.NotNil(t, got.RulesUpdatedAt)
		assert.True(t, got.RulesUpdatedAt.UTC().Equal(past), "FinishScheduledExecRun must not touch RulesUpdatedAt")
	})

	t.Run("pre_migration_null_stays_nil_on_fire_and_populates_on_update", func(t *testing.T) {
		tr := newPastTrigger(t, uuid.NewString(), "pre-migration-null")
		require.NoError(t, cs.client.Trigger.UpdateOneID(uuid.MustParse(tr.ID)).
			ClearRulesUpdatedAt().
			Exec(ctx))

		got, err := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Nil(t, got.RulesUpdatedAt)

		require.NoError(t, cs.RecordTriggerFire(ctx, tr.ID, time.Now().UTC(), store.TriggerFireStatusFired, ""))
		got, err = cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, err)
		assert.Nil(t, got.RulesUpdatedAt, "RecordTriggerFire must leave NULL RulesUpdatedAt as nil")
		assert.True(t, got.UpdatedAt.UTC().After(past))

		got.Description = "edited after migration"
		require.NoError(t, cs.UpdateTrigger(ctx, got, store.TriggerFieldMask{Description: true}, got.Revision, nil))
		require.NotNil(t, got.RulesUpdatedAt, "UpdateTrigger must populate RulesUpdatedAt on pre-migration row")
		assert.True(t, got.RulesUpdatedAt.UTC().After(past))
	})
}
