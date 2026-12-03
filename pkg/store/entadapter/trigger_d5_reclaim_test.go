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

func seedD5ReclaimFixture(t *testing.T, cs *CompositeStore, base, waitUntil time.Time) (projID, trID, evID, targetID string, fire *store.TriggerFire) {
	t.Helper()
	ctx := context.Background()
	projID = uuid.NewString()
	trID = uuid.NewString()
	evID = uuid.NewString()
	targetID = uuid.NewString()

	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:             trID,
		ProjectID:      projID,
		Name:           "d5-reclaim-trig-" + trID[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       uuid.NewString(),
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"wait"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      base,
		UpdatedAt:      base,
	}))

	fire = &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    projID,
		TriggerID:    trID,
		EventID:      evID,
		Subject:      "s1",
		ActionType:   store.TriggerActionMessage,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   base.Add(10 * time.Minute),
		StartedAt:    base,
		CreatedAt:    base,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", waitUntil, 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capHit)
	return projID, trID, evID, targetID, fire
}

// TestClaimWaitingTriggerFire_SetsExecutorKind verifies N1: ClaimWaitingTriggerFire
// sets executor_kind="trigger_retry_drainer" on the claimed row.
func TestClaimWaitingTriggerFire_SetsExecutorKind(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, _, _, fire := seedD5ReclaimFixture(t, cs, base, base.Add(time.Hour))

	claimed, err := cs.ClaimWaitingTriggerFire(ctx, fire.ID, 2, base.Add(10*time.Minute))
	require.NoError(t, err)
	require.True(t, claimed)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status)
	assert.Equal(t, 2, got.Attempts)
	assert.Equal(t, "trigger_retry_drainer", got.ExecutorKind, "ClaimWaitingTriggerFire must set executor_kind=trigger_retry_drainer")
}
