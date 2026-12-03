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

package trigger_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
)

type ambiguousReturnConcurrentClaimStoreMain struct {
	store.TriggerStore
	onFirstReturn func(ctx context.Context) error
	triggered     atomic.Bool
}

func (s *ambiguousReturnConcurrentClaimStoreMain) ReturnFiringTriggerFireToWaiting(ctx context.Context, id, errMsg string) (bool, error) {
	if s.triggered.CompareAndSwap(false, true) {
		if _, err := s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, errMsg); err != nil {
			return false, err
		}
		if s.onFirstReturn != nil {
			if err := s.onFirstReturn(ctx); err != nil {
				return false, err
			}
		}
		return false, errors.New("simulated post-commit transport error")
	}
	return s.TriggerStore.ReturnFiringTriggerFireToWaiting(ctx, id, errMsg)
}

func seedWaitingRetryFire(t *testing.T, cs *entadapter.CompositeStore, projID, epID string, t0, waitUntil time.Time) (tr *store.Trigger, ev *store.TriggerEvent, fire *store.TriggerFire, targetID string) {
	t.Helper()
	ctx := context.Background()
	targetID = uuid.NewString()
	tr = &store.Trigger{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		Name:           "d5-retry-trig-" + uuid.NewString()[:8],
		SourceKind:     store.TriggerSourceKindWebhook,
		SourceID:       epID,
		MatchTypes:     []string{"webhook.received"},
		ActionType:     store.TriggerActionMessage,
		ActionPayload:  `{"agentId":"` + targetID + `","message":"hello","offline":"wait"}`,
		SubjectDialect: store.TriggerDialectCEL,
		SubjectMode:    store.TriggerSubjectModeNew,
		Status:         store.TriggerStatusActive,
		CreatedAt:      t0,
		UpdatedAt:      t0,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev = &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "d5-dedup-" + uuid.NewString()[:8],
		Status:     store.TriggerEventStatusPending,
		OccurredAt: t0,
		ReceivedAt: t0,
		CreatedAt:  t0,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	fire = &store.TriggerFire{
		ID:           uuid.NewString(),
		ProjectID:    projID,
		TriggerID:    tr.ID,
		EventID:      ev.ID,
		Subject:      "s1",
		ActionType:   store.TriggerActionMessage,
		ExecutorKind: "trigger_drainer",
		LeaseUntil:   t0.Add(10 * time.Minute),
		StartedAt:    t0,
		CreatedAt:    t0,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	parked, capHit, err := cs.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", waitUntil, 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capHit)
	return tr, ev, fire, targetID
}

// TestHandleFireRetryItem_AmbiguousReturnCommitNoDoubleDelivery reproduces F2a
// failing-first on main: without an attempts fence on ReturnFiringTriggerFireToWaiting,
// worker 1's retry after an ambiguous commit overwrites worker 2's firing row back to waiting.
func TestHandleFireRetryItem_AmbiguousReturnCommitNoDoubleDelivery(t *testing.T) {
	ctx := context.Background()
	cs, projID, epID := setupRealFireRetryStore(t)
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	_, _, fire, targetID := seedWaitingRetryFire(t, cs, projID, epID, t0, t0.Add(time.Hour))

	faultStore := &ambiguousReturnConcurrentClaimStoreMain{
		TriggerStore: cs,
		onFirstReturn: func(fctx context.Context) error {
			ok, err := cs.ClaimWaitingTriggerFire(fctx, fire.ID, 3, t0.Add(20*time.Minute))
			if err != nil || !ok {
				return errors.New("expected worker 2 to claim attempt 3")
			}
			return nil
		},
	}

	core := &fakeRetryCore{
		fireFn: func(_ context.Context, _ hubfire.FireRequest) hubfire.FireOutcome {
			return hubfire.FireOutcome{Status: hubfire.FireStatusWaiting, TargetAgentID: targetID, Error: "target not running"}
		},
	}

	disp, err := trigger.NewDispatcher(trigger.DispatcherConfig{
		Core:  core,
		Store: faultStore,
		Now:   func() time.Time { return t0 },
	})
	require.NoError(t, err)

	payloadBytes, _ := json.Marshal(trigger.FireRetryQueuePayload{Version: trigger.FireRetryQueuePayloadVersion, FireID: fire.ID})
	item := durablequeue.Item{Seq: 1, Kind: trigger.FireRetryQueueKind, DedupKey: trigger.FireRetryDedupPrefix + fire.ID, Payload: payloadBytes, Attempts: 1}

	res := disp.HandleFireRetryItem(ctx, item, nil)
	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFiring, got.Status, "fenced retry must not overwrite worker 2's firing row back to waiting")
	assert.Equal(t, 3, got.Attempts, "worker 2's attempt number must be preserved")
	assert.False(t, res.Done, "fenced return on a non-terminal row must return retry, not Done")
}
