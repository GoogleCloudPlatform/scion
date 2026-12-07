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
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/triggerfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestTriggerStore_WebhookEndpointCRUDAndTransactionalDelete(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	otherProjID := uuid.NewString()
	userID := uuid.NewString()
	hubID := uuid.NewString()

	ep1 := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projID,
		Name:                "github-builds",
		Description:         "CI webhook",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    userID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
		CreatedBy:           userID,
	}
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, ep1))
	assert.Equal(t, 1, ep1.SecretVersion)
	assert.Equal(t, store.WebhookSignatureModeScionV1, ep1.SignatureMode)
	assert.Equal(t, store.WebhookEndpointStatusActive, ep1.Status)

	// Duplicate name in same project fails with ErrAlreadyExists; same name in other project succeeds.
	dup := *ep1
	dup.ID = uuid.NewString()
	require.ErrorIs(t, cs.CreateWebhookEndpoint(ctx, &dup), store.ErrAlreadyExists)

	otherEP := *ep1
	otherEP.ID = uuid.NewString()
	otherEP.ProjectID = otherProjID
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, &otherEP))

	gotByName, err := cs.GetWebhookEndpointByName(ctx, projID, "github-builds")
	require.NoError(t, err)
	assert.Equal(t, ep1.ID, gotByName.ID)

	count, err := cs.CountWebhookEndpoints(ctx, projID)
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	// Flush counters and last_received_at.
	recvAt := time.Date(2026, 11, 15, 22, 0, 0, 0, time.UTC)
	require.NoError(t, cs.FlushWebhookEndpointCounters(ctx, ep1.ID, 3, 2, &recvAt))
	gotAfterFlush, err := cs.GetWebhookEndpoint(ctx, ep1.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, gotAfterFlush.ReceiveCount)
	assert.Equal(t, 2, gotAfterFlush.RejectCount)
	require.NotNil(t, gotAfterFlush.LastReceivedAt)
	assert.True(t, gotAfterFlush.LastReceivedAt.Equal(recvAt))

	// Store internal secrets for ep1 and otherEP.
	secKey1 := store.WebhookEndpointSecretKey(projID, ep1.ID, 1)
	otherSecKey := store.WebhookEndpointSecretKey(otherProjID, otherEP.ID, 1)
	require.NoError(t, cs.CreateSecret(ctx, &store.Secret{
		ID:             uuid.NewString(),
		Key:            secKey1,
		EncryptedValue: "sealed-v1",
		SecretType:     store.SecretTypeInternal,
		Scope:          store.ScopeHub,
		ScopeID:        hubID,
	}))
	require.NoError(t, cs.CreateSecret(ctx, &store.Secret{
		ID:             uuid.NewString(),
		Key:            otherSecKey,
		EncryptedValue: "sealed-other",
		SecretType:     store.SecretTypeInternal,
		Scope:          store.ScopeHub,
		ScopeID:        hubID,
	}))

	// Attach a trigger to ep1 and another trigger to a different endpoint.
	ep2 := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projID,
		Name:                "second-ep",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    userID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
	}
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, ep2))

	trDep := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		Name:          "dep-trigger",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      ep1.ID,
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"a1","message":"hi"}`,
	}
	require.NoError(t, cs.CreateTrigger(ctx, trDep))

	trUnrelated := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		Name:          "other-trigger",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      ep2.ID,
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"a1","message":"hi"}`,
	}
	require.NoError(t, cs.CreateTrigger(ctx, trUnrelated))

	// Wrong project ID on DeleteWebhookEndpoint returns ErrNotFound without mutating anything.
	_, _, err = cs.DeleteWebhookEndpoint(ctx, otherProjID, ep1.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	// Deleting ep1 pauses trDep (source_deleted), removes secKey1, and leaves trUnrelated and otherSecKey untouched.
	pausedIDs, deletedKeys, err := cs.DeleteWebhookEndpoint(ctx, projID, ep1.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{trDep.ID}, pausedIDs)
	assert.Equal(t, []string{secKey1}, deletedKeys)

	_, err = cs.GetWebhookEndpoint(ctx, ep1.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	_, err = cs.GetSecret(ctx, secKey1, store.ScopeHub, hubID)
	require.ErrorIs(t, err, store.ErrNotFound)

	_, err = cs.GetSecret(ctx, otherSecKey, store.ScopeHub, hubID)
	require.NoError(t, err)

	gotDep, err := cs.GetTrigger(ctx, trDep.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusPaused, gotDep.Status)
	assert.Equal(t, store.TriggerStatusReasonSourceDeleted, gotDep.StatusReason)

	gotUnrelated, err := cs.GetTrigger(ctx, trUnrelated.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerStatusActive, gotUnrelated.Status)
}

func TestTriggerStore_TriggerAttributionCASAndCounters(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	agentID := uuid.NewString()
	stamp := store.FixtureProvenance{RootID: uuid.NewString(), IssuerID: uuid.NewString()}

	tr := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		Name:          "on-push",
		Description:   "initial",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      uuid.NewString(),
		MatchTypes:    []string{"webhook.push", "webhook.tag.*"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"target-1","message":"pushed"}`,
		CreatedBy:     agentID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    agentID,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{
			Kind:              store.EffectCeilingBounded,
			Version:           permissions.CeilingVersionV1,
			PermissionIDs:     []string{"agent.message"},
			BoundaryKind:      string(permissions.BoundaryKindProject),
			BoundaryProjectID: projID,
		},
		Fixture: stamp,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	got, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"webhook.push", "webhook.tag.*"}, got.MatchTypes)
	assert.Equal(t, 1, got.AuthorizationRevision)
	assert.Equal(t, stamp, got.Fixture)
	assert.Equal(t, []string{"agent.message"}, got.AuthorityCeiling.PermissionIDs)

	// Agent-scoped list filter matches recorded authority.
	listed, err := cs.ListTriggers(ctx, store.TriggerFilter{ProjectID: projID, InitiatorAgentID: agentID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, listed.TotalCount)

	// Stale revision fails with ErrRevisionConflict.
	tr.Description = "updated"
	err = cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Description: true}, 99, true, nil)
	require.ErrorIs(t, err, store.ErrRevisionConflict)

	// Matching revision succeeds; re-attribution updates revision atomically.
	userID := uuid.NewString()
	newAttr := store.InitiatorAttribution{
		InitiatorPrincipalKind:  store.DelegationPrincipalUser,
		InitiatorPrincipalID:    userID,
		InitiatorCredentialKind: store.InitiatorCredentialKindSession,
		AttributionVersion:      1,
		AuthorizationRevision:   2,
	}
	tr.AuthorityCeiling = store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
	tr.MatchTypes = []string{"webhook.received"}
	require.NoError(t, cs.UpdateTrigger(ctx, tr, store.TriggerFieldMask{Description: true, MatchTypes: true}, 1, true, &newAttr))

	got2, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, "updated", got2.Description)
	assert.Equal(t, []string{"webhook.received"}, got2.MatchTypes)
	assert.Equal(t, 2, got2.AuthorizationRevision)
	assert.Equal(t, userID, got2.InitiatorPrincipalID)

	// RecordTriggerFire increments error_count on failed and refused, not on fired or skipped.
	t0 := time.Date(2026, 11, 15, 22, 10, 0, 0, time.UTC)
	require.NoError(t, cs.RecordTriggerFire(ctx, tr.ID, t0, store.TriggerFireStatusFired, ""))
	require.NoError(t, cs.RecordTriggerFire(ctx, tr.ID, t0.Add(time.Second), store.TriggerFireStatusSkipped, "target not running"))
	require.NoError(t, cs.RecordTriggerFire(ctx, tr.ID, t0.Add(2*time.Second), store.TriggerFireStatusRefused, "message refused"))
	require.NoError(t, cs.RecordTriggerFire(ctx, tr.ID, t0.Add(3*time.Second), store.TriggerFireStatusFailed, "dispatch failed"))

	got3, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, 4, got3.FireCount)
	assert.Equal(t, 2, got3.ErrorCount)
	assert.Equal(t, store.TriggerFireStatusFailed, got3.LastFireStatus)
	assert.Equal(t, "dispatch failed", got3.LastFireError)
}

func TestTriggerStore_EventsFiresVisibilityAndReaper(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	agentA := uuid.NewString()
	agentB := uuid.NewString()
	userID := uuid.NewString()

	// Endpoint owned by user; trigger owned by agentA.
	userEP := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projID,
		Name:                "user-ep",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    userID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
	}
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, userEP))

	agentAEP := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projID,
		Name:                "agent-a-ep",
		OwnerPrincipalKind:  store.DelegationPrincipalAgent,
		OwnerPrincipalID:    agentA,
		OwnerCredentialKind: store.InitiatorCredentialKindAgent,
	}
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, agentAEP))

	trAgentA := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		Name:          "agent-a-tr",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      userEP.ID,
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"x","message":"m"}`,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
			InitiatorPrincipalID:    agentA,
			InitiatorCredentialKind: store.InitiatorCredentialKindAgent,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
	}
	require.NoError(t, cs.CreateTrigger(ctx, trAgentA))

	now := time.Date(2026, 11, 15, 22, 30, 0, 0, time.UTC)
	evtUserFired := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   userEP.ID,
		Type:       "webhook.received",
		Subject:    "webhook:" + userEP.ID,
		DedupKey:   "deliv-1",
		ReceivedAt: now,
		Payload:    `{"n":1}`,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, evtUserFired))

	// Duplicate dedup key on same source is rejected.
	dupEvt := *evtUserFired
	dupEvt.ID = uuid.NewString()
	require.ErrorIs(t, cs.CreateTriggerEvent(ctx, &dupEvt), store.ErrAlreadyExists)

	evtUserUnfired := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   userEP.ID,
		Type:       "webhook.received",
		Subject:    "webhook:" + userEP.ID,
		DedupKey:   "deliv-2",
		ReceivedAt: now.Add(time.Second),
		Payload:    `{"n":2}`,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, evtUserUnfired))

	evtAgentAEP := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   agentAEP.ID,
		Type:       "webhook.received",
		Subject:    "webhook:" + agentAEP.ID,
		DedupKey:   "deliv-3",
		ReceivedAt: now.Add(2 * time.Second),
		Payload:    `{"n":3}`,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, evtAgentAEP))

	// Claim fire for (evtUserFired, trAgentA); second claim returns claimed=false + existing.
	fire := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  trAgentA.ID,
		EventID:    evtUserFired.ID,
		Subject:    evtUserFired.Subject,
		ActionType: store.TriggerActionMessage,
		LeaseUntil: now.Add(10 * time.Minute),
		StartedAt:  now,
	}
	claimed, existing, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.Nil(t, existing)

	fireDup := *fire
	fireDup.ID = uuid.NewString()
	claimed2, existing2, err := cs.ClaimTriggerFire(ctx, &fireDup)
	require.NoError(t, err)
	assert.False(t, claimed2)
	require.NotNil(t, existing2)
	assert.Equal(t, fire.ID, existing2.ID)

	live, err := cs.HasLiveTriggerFireForSubject(ctx, trAgentA.ID, 0, evtUserFired.Subject, now.Add(time.Minute))
	require.NoError(t, err)
	assert.True(t, live)

	// Agent A sees evtAgentAEP (owned endpoint) and evtUserFired (fired by trAgentA), NOT evtUserUnfired.
	visA, err := cs.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projID, VisibleToAgentID: agentA}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 2, visA.TotalCount)

	visB, err := cs.ListTriggerEvents(ctx, store.TriggerEventFilter{ProjectID: projID, VisibleToAgentID: agentB}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 0, visB.TotalCount)

	hasFiredA, err := cs.AgentHasFiredTriggerForEvent(ctx, evtUserFired.ID, agentA)
	require.NoError(t, err)
	assert.True(t, hasFiredA)
	hasFiredB, err := cs.AgentHasFiredTriggerForEvent(ctx, evtUserFired.ID, agentB)
	require.NoError(t, err)
	assert.False(t, hasFiredB)

	// Reap expired fire after lease_until passes; subsequent FinishTriggerFire CAS returns false.
	reaped, err := cs.ReapExpiredTriggerFires(ctx, now.Add(11*time.Minute), 10)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	finished, err := cs.FinishTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "", "", "", now.Add(12*time.Minute))
	require.NoError(t, err)
	assert.False(t, finished)
}

func TestLockTriggerQuota_RequiresWithTx(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()

	require.ErrorIs(t, cs.LockTriggerQuota(ctx, projID), store.ErrInvalidInput)

	require.NoError(t, cs.WithTx(ctx, func(tx store.Store) error {
		require.ErrorIs(t, tx.LockTriggerQuota(ctx, "not-a-uuid"), store.ErrInvalidInput)
		return tx.LockTriggerQuota(ctx, projID)
	}))
}

// TestLockTriggerQuota_ConcurrentLastSlot verifies that concurrent transactions
// racing for the last webhook-endpoint or trigger quota slot insert/activate at
// most one row and refuse the rest. On PostgreSQL (run in CI via
// test-store-postgres-entadapter with -tags integration and
// SCION_TEST_POSTGRES_URL) pg_advisory_xact_lock(LockTriggerQuota,
// StableProjectHash(projectID)) is what prevents write skew under READ
// COMMITTED; SQLite serializes writers natively.
func TestLockTriggerQuota_ConcurrentLastSlot(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	userID := uuid.NewString()
	errFull := errors.New("quota full")

	t.Run("webhook_endpoints", func(t *testing.T) {
		projID := uuid.NewString()
		const limit = 4
		for i := 0; i < limit-1; i++ {
			require.NoError(t, cs.CreateWebhookEndpoint(ctx, &store.WebhookEndpoint{
				ID:                  uuid.NewString(),
				ProjectID:           projID,
				Name:                fmt.Sprintf("seed-ep-%d", i),
				OwnerPrincipalKind:  store.DelegationPrincipalUser,
				OwnerPrincipalID:    userID,
				OwnerCredentialKind: store.InitiatorCredentialKindSession,
			}))
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var inserted, refused atomic.Int32
		for i := 0; i < 8; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for {
					ep := &store.WebhookEndpoint{
						ID:                  uuid.NewString(),
						ProjectID:           projID,
						Name:                fmt.Sprintf("race-ep-%d", i),
						OwnerPrincipalKind:  store.DelegationPrincipalUser,
						OwnerPrincipalID:    userID,
						OwnerCredentialKind: store.InitiatorCredentialKindSession,
					}
					err := cs.WithTx(ctx, func(tx store.Store) error {
						if lErr := tx.LockTriggerQuota(ctx, projID); lErr != nil {
							return lErr
						}
						cnt, cErr := tx.CountWebhookEndpoints(ctx, projID)
						if cErr != nil {
							return cErr
						}
						if cnt >= limit {
							return errFull
						}
						return tx.CreateWebhookEndpoint(ctx, ep)
					})
					switch {
					case err == nil:
						inserted.Add(1)
						return
					case errors.Is(err, errFull):
						refused.Add(1)
						return
					case errors.Is(err, store.ErrTransient):
						time.Sleep(time.Millisecond)
					default:
						assert.NoError(t, err)
						return
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		assert.Equal(t, int32(1), inserted.Load())
		assert.Equal(t, int32(7), refused.Load())
		cnt, err := cs.CountWebhookEndpoints(ctx, projID)
		require.NoError(t, err)
		assert.Equal(t, limit, cnt)
	})

	t.Run("active_triggers_per_source", func(t *testing.T) {
		projID := uuid.NewString()
		sourceID := uuid.NewString()
		const limit = 4
		for i := 0; i < limit-1; i++ {
			require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
				ID:            uuid.NewString(),
				ProjectID:     projID,
				Name:          fmt.Sprintf("seed-tr-%d", i),
				SourceKind:    store.TriggerSourceKindWebhook,
				SourceID:      sourceID,
				MatchTypes:    []string{"webhook.received"},
				ActionType:    store.TriggerActionMessage,
				ActionPayload: `{"agentId":"a1","message":"hi"}`,
				Status:        store.TriggerStatusActive,
			}))
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		var inserted, refused atomic.Int32
		for i := 0; i < 8; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for {
					tr := &store.Trigger{
						ID:            uuid.NewString(),
						ProjectID:     projID,
						Name:          fmt.Sprintf("race-tr-%d", i),
						SourceKind:    store.TriggerSourceKindWebhook,
						SourceID:      sourceID,
						MatchTypes:    []string{"webhook.received"},
						ActionType:    store.TriggerActionMessage,
						ActionPayload: `{"agentId":"a1","message":"hi"}`,
						Status:        store.TriggerStatusActive,
					}
					err := cs.WithTx(ctx, func(tx store.Store) error {
						if lErr := tx.LockTriggerQuota(ctx, projID); lErr != nil {
							return lErr
						}
						cnt, cErr := tx.CountTriggers(ctx, store.TriggerFilter{
							ProjectID:  projID,
							SourceKind: store.TriggerSourceKindWebhook,
							SourceID:   sourceID,
							Status:     store.TriggerStatusActive,
						})
						if cErr != nil {
							return cErr
						}
						if cnt >= limit {
							return errFull
						}
						return tx.CreateTrigger(ctx, tr)
					})
					switch {
					case err == nil:
						inserted.Add(1)
						return
					case errors.Is(err, errFull):
						refused.Add(1)
						return
					case errors.Is(err, store.ErrTransient):
						time.Sleep(time.Millisecond)
					default:
						assert.NoError(t, err)
						return
					}
				}
			}()
		}
		close(start)
		wg.Wait()
		assert.Equal(t, int32(1), inserted.Load())
		assert.Equal(t, int32(7), refused.Load())
		cnt, err := cs.CountTriggers(ctx, store.TriggerFilter{
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   sourceID,
			Status:     store.TriggerStatusActive,
		})
		require.NoError(t, err)
		assert.Equal(t, limit, cnt)
	})
}

func TestTriggerEvents_SinceTerminalCASAndOrphanReconcile(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	epID := uuid.NewString()
	base := time.Now().UTC().Truncate(time.Second).Add(-96 * time.Hour)

	mkEvt := func(name string, receivedAt time.Time) *store.TriggerEvent {
		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "webhook:" + epID,
			DedupKey:   name,
			ReceivedAt: receivedAt,
			Payload:    `{"ok":true}`,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
		return ev
	}

	evOrphanOld := mkEvt("orphan-old", base)
	evQueuedOld := mkEvt("queued-old", base.Add(time.Hour))
	evOrphanRecent := mkEvt("orphan-recent", base.Add(80*time.Hour))
	evProcessed := mkEvt("processed-evt", base.Add(82*time.Hour))

	// Queue only evQueuedOld in durable_queue_items.
	require.NoError(t, cs.WithTx(ctx, func(tx store.Store) error {
		_, qErr := cs.EnqueueDurableItem(ctx, tx, store.DurableQueueRow{
			Kind:      "trigger.event",
			DedupKey:  evQueuedOld.ID,
			ProjectID: projID,
			Payload:   []byte(`{"v":1,"event_id":"` + evQueuedOld.ID + `"}`),
			CreatedAt: base.Add(time.Hour),
		})
		return qErr
	}))

	// Since filter returns only events received at or after cutoff.
	sinceCutoff := base.Add(80 * time.Hour)
	sinceRes, err := cs.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID: projID,
		Since:     &sinceCutoff,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 2, sinceRes.TotalCount)

	// Mark evProcessed processed; subsequent MarkTriggerEventFailed must not clobber terminal status.
	require.NoError(t, cs.MarkTriggerEventProcessed(ctx, evProcessed.ID, base.Add(83*time.Hour), 2, 1))
	require.NoError(t, cs.MarkTriggerEventFailed(ctx, evProcessed.ID, base.Add(84*time.Hour), "dropped by queue limits"))
	gotProc, err := cs.GetTriggerEvent(ctx, evProcessed.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerEventStatusProcessed, gotProc.Status)
	assert.Equal(t, 2, gotProc.MatchCount)
	assert.Equal(t, 1, gotProc.FireCount)
	assert.Empty(t, gotProc.Error)

	// Missing event returns ErrNotFound.
	require.ErrorIs(t, cs.MarkTriggerEventFailed(ctx, uuid.NewString(), base.Add(84*time.Hour), "x"), store.ErrNotFound)

	// Reconcile orphaned pending events older than 72h: only evOrphanOld transitions to failed.
	now := base.Add(96 * time.Hour)
	reconciled, err := cs.ReconcileOrphanedPendingTriggerEvents(
		ctx, "trigger.event", now.Add(-72*time.Hour), now, "dropped by queue limits", 100,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, reconciled)

	gotOrphanOld, err := cs.GetTriggerEvent(ctx, evOrphanOld.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerEventStatusFailed, gotOrphanOld.Status)
	assert.Equal(t, "dropped by queue limits", gotOrphanOld.Error)

	gotQueuedOld, err := cs.GetTriggerEvent(ctx, evQueuedOld.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerEventStatusPending, gotQueuedOld.Status)

	gotOrphanRecent, err := cs.GetTriggerEvent(ctx, evOrphanRecent.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerEventStatusPending, gotOrphanRecent.Status)
}

func TestListTriggerEvents_AgentVisibility_ManyFiresSubquery(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	pid := uuid.MustParse(projID)
	agentA := uuid.NewString()
	agentB := uuid.NewString()
	userID := uuid.NewString()
	base := time.Date(2026, 11, 17, 1, 0, 0, 0, time.UTC)

	userEP := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projID,
		Name:                "user-ep",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    userID,
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
	}
	agentEP := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projID,
		Name:                "agent-a-ep",
		OwnerPrincipalKind:  store.DelegationPrincipalAgent,
		OwnerPrincipalID:    agentA,
		OwnerCredentialKind: store.InitiatorCredentialKindAgent,
	}
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, userEP))
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, agentEP))

	mkAgentTrigger := func(name, principalID, credKind string, attrVer int) *store.Trigger {
		tr := &store.Trigger{
			ID:           uuid.NewString(),
			ProjectID:    projID,
			Name:         name,
			SourceKind:   store.TriggerSourceKindWebhook,
			SourceID:     userEP.ID,
			MatchTypes:   []string{"webhook.received"},
			MatchDialect: store.TriggerDialectCEL,
			ActionType:   store.TriggerActionMessage,
			SubjectMode:  store.TriggerSubjectModeNew,
			Status:       store.TriggerStatusActive,
			InitiatorAttribution: store.InitiatorAttribution{
				InitiatorPrincipalKind:  store.DelegationPrincipalAgent,
				InitiatorPrincipalID:    principalID,
				InitiatorCredentialKind: credKind,
				AttributionVersion:      attrVer,
				AuthorizationRevision:   1,
			},
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))
		return tr
	}

	trA1 := mkAgentTrigger("tr-a1", agentA, store.InitiatorCredentialKindAgent, 1)
	trA2 := mkAgentTrigger("tr-a2", agentA, store.InitiatorCredentialKindAgent, 1)
	trOther := mkAgentTrigger("tr-b", agentB, store.InitiatorCredentialKindAgent, 1)
	trLegacy := mkAgentTrigger("tr-a-legacy", agentA, store.InitiatorCredentialKindLegacyUnknown, 1)

	mkEvent := func(id, epID, dedup string, receivedAt time.Time) *store.TriggerEvent {
		ev := &store.TriggerEvent{
			ID:         id,
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   epID,
			Type:       "webhook.received",
			Subject:    "webhook:" + epID,
			DedupKey:   dedup,
			OccurredAt: receivedAt,
			ReceivedAt: receivedAt,
			Payload:    `{"ok":true}`,
			Status:     store.TriggerEventStatusProcessed,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
		return ev
	}

	ev1 := mkEvent(uuid.NewString(), userEP.ID, "d-ev1", base.Add(time.Second))
	// Tie-break pair sharing identical ReceivedAt (ordered DESC by ID).
	ev2Low := mkEvent("00000000-0000-4000-8000-000000000001", userEP.ID, "d-ev2-low", base.Add(2*time.Second))
	ev2High := mkEvent("ffffffff-ffff-4fff-bfff-ffffffffffff", agentEP.ID, "d-ev2-high", base.Add(2*time.Second))
	ev3 := mkEvent(uuid.NewString(), userEP.ID, "d-ev3", base.Add(3*time.Second))
	evHidden := mkEvent(uuid.NewString(), userEP.ID, "d-ev-hidden", base.Add(4*time.Second))

	claimFire := func(tr *store.Trigger, ev *store.TriggerEvent) {
		claimed, _, err := cs.ClaimTriggerFire(ctx, &store.TriggerFire{
			ID:                   uuid.NewString(),
			ProjectID:            projID,
			TriggerID:            tr.ID,
			EventID:              ev.ID,
			Subject:              ev.Subject,
			ActionType:           store.TriggerActionMessage,
			Status:               store.TriggerFireStatusFired,
			LeaseUntil:           base.Add(10 * time.Minute),
			StartedAt:            base,
			InitiatorAttribution: tr.InitiatorAttribution,
		})
		require.NoError(t, err)
		require.True(t, claimed)
	}

	// ev1 is fired by BOTH trA1 and trA2 (must still appear and count once).
	claimFire(trA1, ev1)
	claimFire(trA2, ev1)
	claimFire(trA1, ev2Low)
	claimFire(trA1, ev3)
	// evHidden is fired only by another agent's trigger and a legacy-attributed trigger.
	claimFire(trOther, evHidden)
	claimFire(trLegacy, evHidden)

	// Seed 66,000 additional fire rows for trA1 (exceeds both SQLite's ~32,766
	// variable limit and PostgreSQL's 65,535 bind-parameter limit).
	const bulkFires = 66_000
	const batchSize = 500
	trA1UUID := uuid.MustParse(trA1.ID)
	leaseUntil := base.Add(10 * time.Minute)
	tx, err := cs.client.Tx(ctx)
	require.NoError(t, err)
	for offset := 0; offset < bulkFires; offset += batchSize {
		builders := make([]*ent.TriggerFireCreate, 0, batchSize)
		for i := 0; i < batchSize; i++ {
			builders = append(builders, tx.TriggerFire.Create().
				SetID(uuid.New()).
				SetProjectID(pid).
				SetTriggerID(trA1UUID).
				SetEventID(uuid.New()).
				SetSubject("webhook:bulk").
				SetActionType(store.TriggerActionMessage).
				SetStatus(store.TriggerFireStatusFired).
				SetLeaseUntil(leaseUntil).
				SetStartedAt(base).
				SetCreated(base),
			)
		}
		require.NoError(t, tx.TriggerFire.CreateBulk(builders...).Exec(ctx))
	}
	require.NoError(t, tx.Commit())

	var (
		gotIDs []string
		cursor string
	)
	for {
		page, lErr := cs.ListTriggerEvents(ctx, store.TriggerEventFilter{
			ProjectID:        projID,
			VisibleToAgentID: agentA,
		}, store.ListOptions{
			Limit:  2,
			Cursor: cursor,
		})
		require.NoError(t, lErr)
		assert.Equal(t, 4, page.TotalCount)
		for _, item := range page.Items {
			gotIDs = append(gotIDs, item.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	assert.Equal(t, []string{ev3.ID, ev2High.ID, ev2Low.ID, ev1.ID}, gotIDs)

	hasA, err := cs.AgentHasFiredTriggerForEvent(ctx, ev1.ID, agentA)
	require.NoError(t, err)
	assert.True(t, hasA)
	hasHidden, err := cs.AgentHasFiredTriggerForEvent(ctx, evHidden.ID, agentA)
	require.NoError(t, err)
	assert.False(t, hasHidden)
}

func TestTriggerFire_TargetAgentIDAndResultRefVisibility(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	ep := &store.WebhookEndpoint{
		ID:                  uuid.NewString(),
		ProjectID:           projID,
		Name:                "resref-ep",
		OwnerPrincipalKind:  store.DelegationPrincipalUser,
		OwnerPrincipalID:    uuid.NewString(),
		OwnerCredentialKind: store.InitiatorCredentialKindSession,
		SecretVersion:       1,
		SignatureMode:       store.WebhookSignatureModeScionV1,
		Status:              store.WebhookEndpointStatusActive,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	require.NoError(t, cs.CreateWebhookEndpoint(ctx, ep))

	tr := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		Name:          "resref-trig",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      ep.ID,
		MatchTypes:    []string{"webhook.received"},
		MatchDialect:  store.TriggerDialectCEL,
		ActionType:    store.TriggerActionDispatchAgent,
		ActionPayload: `{"task":"hello"}`,
		SubjectMode:   store.TriggerSubjectModeNew,
		Status:        store.TriggerStatusActive,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	ev := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   ep.ID,
		Type:       "webhook.received",
		Subject:    "s1",
		DedupKey:   "d1",
		OccurredAt: now,
		ReceivedAt: now,
		CreatedAt:  now,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev))

	fire := &store.TriggerFire{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		TriggerID:  tr.ID,
		EventID:    ev.ID,
		Subject:    "s1",
		ActionType: store.TriggerActionDispatchAgent,
		Status:     store.TriggerFireStatusFiring,
		LeaseUntil: now.Add(10 * time.Minute),
		StartedAt:  now,
		CreatedAt:  now,
	}
	claimed, _, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)

	createdAgentID := uuid.NewString()
	otherAgentID := uuid.NewString()
	finished, err := cs.FinishTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, createdAgentID, createdAgentID, "", now.Add(time.Second))
	require.NoError(t, err)
	require.True(t, finished)

	gotFire, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, createdAgentID, gotFire.ResultRef)
	assert.Equal(t, createdAgentID, gotFire.TargetAgentID)

	hasRes, err := cs.EventHasTriggerFireForResultRef(ctx, ev.ID, createdAgentID)
	require.NoError(t, err)
	assert.True(t, hasRes)

	hasOther, err := cs.EventHasTriggerFireForResultRef(ctx, ev.ID, otherAgentID)
	require.NoError(t, err)
	assert.False(t, hasOther)

	listed, err := cs.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:        projID,
		VisibleToAgentID: createdAgentID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, listed.Items, 1)
	assert.Equal(t, ev.ID, listed.Items[0].ID)

	listedOther, err := cs.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:        projID,
		VisibleToAgentID: otherAgentID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, listedOther.Items)
}

func TestTriggerEvent_ListsPersistenceAndCeiling(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	now := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)

	evWithLists := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "424242",
		Type:       "github.pull_request.opened",
		Subject:    "github:acme/widgets#42",
		DedupKey:   "72d3162e-cc78-11e3-81ab-4c9367dc0958/" + projID,
		OccurredAt: now,
		ReceivedAt: now,
		Attributes: map[string]string{"provider": "github", "repo": "acme/widgets"},
		Lists: map[string][]string{
			"labels":              {"bug", "p1"},
			"assignees":           {"octocat"},
			"requested_reviewers": {},
		},
		Payload:      `{"action":"opened"}`,
		PayloadBytes: len(`{"action":"opened"}`),
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, evWithLists))
	assert.Equal(t, []string{"bug", "p1"}, evWithLists.Lists["labels"])
	assert.Equal(t, []string{"octocat"}, evWithLists.Lists["assignees"])
	assert.Equal(t, []string{}, evWithLists.Lists["requested_reviewers"])

	byID, err := cs.GetTriggerEvent(ctx, evWithLists.ID)
	require.NoError(t, err)
	assert.Equal(t, evWithLists.Lists, byID.Lists)

	byDedup, err := cs.GetTriggerEventByDedupKey(ctx, store.TriggerSourceKindGitHub, "424242", evWithLists.DedupKey)
	require.NoError(t, err)
	assert.Equal(t, evWithLists.Lists, byDedup.Lists)

	listed, err := cs.ListTriggerEvents(ctx, store.TriggerEventFilter{
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindGitHub,
	}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, listed.Items, 1)
	assert.Equal(t, evWithLists.Lists, listed.Items[0].Lists)

	// Omitted Lists defaults to empty map.
	evEmpty := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "424242",
		Type:       "github.issue_comment.created",
		Subject:    "github:acme/widgets#43",
		DedupKey:   "82d3162e-cc78-11e3-81ab-4c9367dc0958/" + projID,
		OccurredAt: now,
		ReceivedAt: now,
		Payload:    `{"action":"created"}`,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, evEmpty))
	gotEmpty, err := cs.GetTriggerEvent(ctx, evEmpty.ID)
	require.NoError(t, err)
	assert.Empty(t, gotEmpty.Lists)

	// Regression (R2): 40 50-char '&'-heavy labels fit comfortably within 8 KiB
	// under SetEscapeHTML(false) (~2.1 KiB) even though standard json.Marshal
	// expands each '&' to '\u0026' (> 11 KiB). The store must measure the unescaped
	// JSON bytes matching githubtrigger.Normalize.
	ampLabels := make([]string, 40)
	for i := range ampLabels {
		prefix := fmt.Sprintf("L%02d", i)
		ampLabels[i] = prefix + strings.Repeat("&", 50-len(prefix))
	}
	ampLists := map[string][]string{"labels": ampLabels}
	escapedRaw, err := json.Marshal(ampLists)
	require.NoError(t, err)
	require.Greater(t, len(escapedRaw), store.MaxTriggerEventListsBytes)

	evAmp := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "424242",
		Type:       "github.issue_comment.created",
		Subject:    "github:acme/widgets#45",
		DedupKey:   "a2d3162e-cc78-11e3-81ab-4c9367dc0958/" + projID,
		OccurredAt: now,
		ReceivedAt: now,
		Lists:      ampLists,
		Payload:    `{"action":"created"}`,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, evAmp))
	gotAmp, err := cs.GetTriggerEvent(ctx, evAmp.ID)
	require.NoError(t, err)
	assert.Equal(t, ampLabels, gotAmp.Lists["labels"])

	// Lists genuinely exceeding 8 KiB under SetEscapeHTML(false) are rejected with ErrInvalidInput.
	oversized := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		oversized = append(oversized, strings.Repeat("x", 60))
	}
	evOversized := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "424242",
		Type:       "github.pull_request.opened",
		Subject:    "github:acme/widgets#44",
		DedupKey:   "92d3162e-cc78-11e3-81ab-4c9367dc0958/" + projID,
		OccurredAt: now,
		ReceivedAt: now,
		Lists:      map[string][]string{"labels": oversized},
		Payload:    `{"action":"opened"}`,
	}
	require.ErrorIs(t, cs.CreateTriggerEvent(ctx, evOversized), store.ErrInvalidInput)
}

func TestTriggerEvent_BodySHA256UniquePerProjectAndSourceKind(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projA := uuid.NewString()
	projB := uuid.NewString()
	now := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	hash1 := strings.Repeat("a", 64)
	hash2 := strings.Repeat("b", 64)

	ev1 := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projA,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "424242",
		Type:       "github.issue_comment.created",
		Subject:    "github:acme/widgets#1",
		DedupKey:   "11111111-1111-1111-1111-111111111111/" + projA,
		BodySHA256: hash1,
		OccurredAt: now,
		ReceivedAt: now,
		Payload:    `{"action":"created"}`,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, ev1))

	byHash, err := cs.GetTriggerEventByBodySHA256(ctx, projA, store.TriggerSourceKindGitHub, hash1)
	require.NoError(t, err)
	assert.Equal(t, ev1.ID, byHash.ID)
	assert.Equal(t, hash1, byHash.BodySHA256)

	// Replay with a brand-new DedupKey on the same (project_id, source_kind, body_sha256)
	// violates the partial unique index and returns store.ErrAlreadyExists.
	replaySameProject := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projA,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "424242",
		Type:       "github.issue_comment.created",
		Subject:    "github:acme/widgets#1",
		DedupKey:   "22222222-2222-2222-2222-222222222222/" + projA,
		BodySHA256: hash1,
		OccurredAt: now,
		ReceivedAt: now,
		Payload:    `{"action":"created"}`,
	}
	require.ErrorIs(t, cs.CreateTriggerEvent(ctx, replaySameProject), store.ErrAlreadyExists)

	// Same body_sha256 in a DIFFERENT project succeeds (multi-project fan-out).
	sameHashOtherProject := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projB,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "424242",
		Type:       "github.issue_comment.created",
		Subject:    "github:acme/widgets#1",
		DedupKey:   "11111111-1111-1111-1111-111111111111/" + projB,
		BodySHA256: hash1,
		OccurredAt: now,
		ReceivedAt: now,
		Payload:    `{"action":"created"}`,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, sameHashOtherProject))

	// Different body_sha256 in the same project succeeds.
	diffHashSameProject := &store.TriggerEvent{
		ID:         uuid.NewString(),
		ProjectID:  projA,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceID:   "424242",
		Type:       "github.issue_comment.created",
		Subject:    "github:acme/widgets#1",
		DedupKey:   "33333333-3333-3333-3333-333333333333/" + projA,
		BodySHA256: hash2,
		OccurredAt: now,
		ReceivedAt: now,
		Payload:    `{"action":"created","n":2}`,
	}
	require.NoError(t, cs.CreateTriggerEvent(ctx, diffHashSameProject))

	// Multiple generic webhook events with empty body_sha256 in the same project
	// do NOT collide under the partial unique index (WHERE body_sha256 <> '').
	for i := 0; i < 2; i++ {
		wh := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projA,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   "ep-1",
			Type:       "webhook.received",
			Subject:    "webhook:ep-1",
			DedupKey:   fmt.Sprintf("wh-deliv-%d", i),
			OccurredAt: now,
			ReceivedAt: now,
			Payload:    `{}`,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, wh))
	}
}

func TestTriggerStore_OrderedMatchRulesRoundTripAndEmptyScalars(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	userID := uuid.NewString()

	initialRules := []store.TriggerMatchRule{
		{Dialect: "cel", Expr: "event.attributes.branch == 'main'"},
		{Dialect: "cel", Expr: "has(event.payload.pr)"},
		{Dialect: "system_one", Expr: "classify urgent"},
	}

	tr := &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projID,
		Name:          "ordered-rules",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      uuid.NewString(),
		MatchTypes:    []string{"webhook.received"},
		MatchRules:    initialRules,
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"target-1","message":"pushed"}`,
		CreatedBy:     userID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    userID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	got, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, initialRules, got.MatchRules)
	assert.Empty(t, got.MatchDialect, "scalar match_dialect column must stay empty when not explicitly set")
	assert.Empty(t, got.MatchRule, "scalar match_rule column must stay empty when not explicitly set")

	// Reorder and update MatchRules via TriggerFieldMask.
	reordered := []store.TriggerMatchRule{
		{Dialect: "cel", Expr: "has(event.payload.pr)"},
		{Dialect: "cel", Expr: "event.attributes.branch == 'main'"},
	}
	got.MatchRules = reordered
	newAttr := got.InitiatorAttribution
	newAttr.AuthorizationRevision = 2
	require.NoError(t, cs.UpdateTrigger(ctx, got, store.TriggerFieldMask{MatchRules: true}, 1, true, &newAttr))

	got2, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Equal(t, reordered, got2.MatchRules)
	assert.Equal(t, 2, got2.AuthorizationRevision)
	assert.Empty(t, got2.MatchDialect)
	assert.Empty(t, got2.MatchRule)

	// Clear MatchRules back to empty (Types-only).
	got2.MatchRules = nil
	newAttr.AuthorizationRevision = 3
	require.NoError(t, cs.UpdateTrigger(ctx, got2, store.TriggerFieldMask{MatchRules: true}, 2, true, &newAttr))

	got3, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.Empty(t, got3.MatchRules)
	assert.False(t, got3.MatchRulesCorrupt)
	assert.Empty(t, got3.MatchDialect)
	assert.Empty(t, got3.MatchRule)

	// Corrupt stored match_rules payloads must mark MatchRulesCorrupt=true (fail-closed)
	// rather than silently degrading to a Types-only trigger.
	trUUID := uuid.MustParse(tr.ID)
	for _, corruptRaw := range []string{
		"{not-json",
		"null",
		"{}",
		"[null]",
		"[123]",
		`[{"dialect":123}]`,
		`[{}]`,
		`[{"dialect":"cel","expr":""}]`,
		`[{"dialect":"cel","expr":"   \t\n"}]`,
		`[{"dialect":"cel","expression":"x"}]`,
		`[{"dialect":"cel","expr":"true","extra":1}]`,
		`[{"dialect":"cel","expr":"true"},{}]`,
	} {
		require.NoError(t, cs.client.Trigger.UpdateOneID(trUUID).SetMatchRules(corruptRaw).Exec(ctx))
		corruptGot, gErr := cs.GetTrigger(ctx, tr.ID)
		require.NoError(t, gErr)
		assert.Nil(t, corruptGot.MatchRules, "corrupt payload %q must not yield partial rules", corruptRaw)
		assert.True(t, corruptGot.MatchRulesCorrupt, "corrupt payload %q must set MatchRulesCorrupt", corruptRaw)
	}

	// Replacing MatchRules on a corrupt in-memory Trigger clears MatchRulesCorrupt both in-place and on reload.
	corruptToRepair, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	require.True(t, corruptToRepair.MatchRulesCorrupt)
	corruptToRepair.MatchRules = []store.TriggerMatchRule{{Dialect: "cel", Expr: "true"}}
	newAttr.AuthorizationRevision = 4
	require.NoError(t, cs.UpdateTrigger(ctx, corruptToRepair, store.TriggerFieldMask{MatchRules: true}, 3, true, &newAttr))
	assert.False(t, corruptToRepair.MatchRulesCorrupt)
	repaired, err := cs.GetTrigger(ctx, tr.ID)
	require.NoError(t, err)
	assert.False(t, repaired.MatchRulesCorrupt)
	assert.Equal(t, []store.TriggerMatchRule{{Dialect: "cel", Expr: "true"}}, repaired.MatchRules)
}

func TestTriggerFire_RuleEvalMetadataRoundTrip(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	trID := uuid.NewString()
	evID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)

	const traceJSON = `{"elements":[{"i":1,"dialect":"cel","class":"matched","duration_ms":2},{"i":2,"dialect":"cel","class":"matched","duration_ms":1}]}`

	fire := &store.TriggerFire{
		ID:             uuid.NewString(),
		ProjectID:      projID,
		TriggerID:      trID,
		EventID:        evID,
		Subject:        "webhook:ep-1/prod",
		ActionType:     store.TriggerActionMessage,
		Status:         store.TriggerFireStatusFiring,
		MatchedThrough: "2/2",
		DecidedDialect: "cel",
		RuleTrace:      traceJSON,
		ExecutorKind:   "trigger_drainer",
		ExecutorID:     "trigger_event:" + evID,
		LeaseUntil:     now.Add(10 * time.Minute),
		StartedAt:      now,
		CreatedAt:      now,
	}
	claimed, existing, err := cs.ClaimTriggerFire(ctx, fire)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.Nil(t, existing)
	assert.Equal(t, "2/2", fire.MatchedThrough)
	assert.Equal(t, "cel", fire.DecidedDialect)
	assert.Equal(t, traceJSON, fire.RuleTrace)

	// Duplicate claim returns existing with all rule evaluation metadata intact.
	dupFire := *fire
	dupFire.ID = uuid.NewString()
	dupClaimed, dupExisting, err := cs.ClaimTriggerFire(ctx, &dupFire)
	require.NoError(t, err)
	assert.False(t, dupClaimed)
	require.NotNil(t, dupExisting)
	assert.Equal(t, "2/2", dupExisting.MatchedThrough)
	assert.Equal(t, "cel", dupExisting.DecidedDialect)
	assert.Equal(t, traceJSON, dupExisting.RuleTrace)

	// FinishTriggerFire preserves rule evaluation metadata written at claim time.
	finished, err := cs.FinishTriggerFire(ctx, fire.ID, store.TriggerFireStatusFired, "msg-99", "", "", now.Add(time.Second))
	require.NoError(t, err)
	assert.True(t, finished)

	got, err := cs.GetTriggerFire(ctx, fire.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFired, got.Status)
	assert.Equal(t, "2/2", got.MatchedThrough)
	assert.Equal(t, "cel", got.DecidedDialect)
	assert.Equal(t, traceJSON, got.RuleTrace)

	listed, err := cs.ListTriggerFires(ctx, store.TriggerFireFilter{TriggerID: trID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, listed.Items, 1)
	assert.Equal(t, "2/2", listed.Items[0].MatchedThrough)
	assert.Equal(t, "cel", listed.Items[0].DecidedDialect)
	assert.Equal(t, traceJSON, listed.Items[0].RuleTrace)
}

func TestTriggerStore_DeliveredViaClosedSet(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	trID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	claimNew := func(tag string) *store.TriggerFire {
		evID := uuid.NewString()
		f := &store.TriggerFire{
			ID:           uuid.NewString(),
			ProjectID:    projID,
			TriggerID:    trID,
			EventID:      evID,
			Subject:      "subj:" + tag,
			ActionType:   store.TriggerActionMessage,
			Status:       store.TriggerFireStatusFiring,
			ExecutorKind: "trigger_drainer",
			ExecutorID:   "trigger_event:" + evID,
			LeaseUntil:   now.Add(10 * time.Minute),
			StartedAt:    now,
			CreatedAt:    now,
		}
		ok, _, err := cs.ClaimTriggerFire(ctx, f)
		require.NoError(t, err)
		require.True(t, ok)
		return f
	}

	// Reject unknown delivered_via at FinishClaimedTriggerFire boundary.
	fBad := claimNew("bad-claimed")
	ok, err := cs.FinishClaimedTriggerFire(ctx, fBad.ID, store.TriggerFireStatusFired, "ref-1", "", "", now.Add(time.Second), 0, "bogus")
	assert.ErrorIs(t, err, store.ErrInvalidInput)
	assert.False(t, ok)

	// Accept closed-set values: "message", "dispatch_agent", and "".
	for _, dv := range []string{store.TriggerFireDeliveredViaMessage, store.TriggerFireDeliveredViaDispatchAgent, ""} {
		f := claimNew("ok-" + dv)
		ok, err := cs.FinishClaimedTriggerFire(ctx, f.ID, store.TriggerFireStatusFired, "ref-ok", "", "", now.Add(time.Second), 0, dv)
		require.NoError(t, err)
		require.True(t, ok)
		got, err := cs.GetTriggerFire(ctx, f.ID)
		require.NoError(t, err)
		assert.Equal(t, dv, got.DeliveredVia)
	}

	// Reject unknown delivered_via at FinishWaitingTriggerFire boundary.
	fWait := claimNew("bad-waiting")
	targetID := uuid.NewString()
	parked, capExc, err := cs.ParkTriggerFireWaiting(ctx, fWait.ID, projID, targetID, "target not running", now.Add(time.Hour), 100, 1000)
	require.NoError(t, err)
	require.True(t, parked)
	require.False(t, capExc)

	ok, err = cs.FinishWaitingTriggerFire(ctx, fWait.ID, store.TriggerFireStatusFired, "ref-w", targetID, "", now.Add(2*time.Second), 1, "unknown_via")
	assert.ErrorIs(t, err, store.ErrInvalidInput)
	assert.False(t, ok)

	ok, err = cs.FinishWaitingTriggerFire(ctx, fWait.ID, store.TriggerFireStatusFired, "ref-w", targetID, "", now.Add(2*time.Second), 1, store.TriggerFireDeliveredViaMessage)
	require.NoError(t, err)
	require.True(t, ok)
	gotWait, err := cs.GetTriggerFire(ctx, fWait.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireDeliveredViaMessage, gotWait.DeliveredVia)
}

func TestListTriggers_SourceIDsFilterForGitHubAndWebhookIsolation(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	userID := uuid.NewString()

	epA := uuid.NewString()
	epB := uuid.NewString()

	mkTrigger := func(name, sourceKind, sourceID string) string {
		id := uuid.NewString()
		matchType := "webhook.received"
		if sourceKind == store.TriggerSourceKindGitHub {
			matchType = "github.issue_comment.created"
		}
		tr := &store.Trigger{
			ID:            id,
			ProjectID:     projID,
			Name:          name,
			SourceKind:    sourceKind,
			SourceID:      sourceID,
			MatchTypes:    []string{matchType},
			ActionType:    store.TriggerActionMessage,
			ActionPayload: `{"agentId":"a1","message":"hi"}`,
			CreatedBy:     userID,
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))
		return id
	}

	ghWildcard := mkTrigger("gh-wildcard", store.TriggerSourceKindGitHub, "")
	ghExact := mkTrigger("gh-exact", store.TriggerSourceKindGitHub, "424242")
	_ = mkTrigger("gh-other", store.TriggerSourceKindGitHub, "999999")
	whWildcard := mkTrigger("wh-empty", store.TriggerSourceKindWebhook, "")
	whExactA := mkTrigger("wh-ep-a", store.TriggerSourceKindWebhook, epA)
	_ = mkTrigger("wh-ep-b", store.TriggerSourceKindWebhook, epB)

	// GitHub candidate query: source_kind == github AND source_id IN ('', inst).
	ghRes, err := cs.ListTriggers(ctx, store.TriggerFilter{
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceIDs:  []string{"", "424242"},
		Status:     store.TriggerStatusActive,
	}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	gotGH := make([]string, 0, len(ghRes.Items))
	for _, it := range ghRes.Items {
		gotGH = append(gotGH, it.ID)
	}
	assert.ElementsMatch(t, []string{ghWildcard, ghExact}, gotGH)

	ghCount, err := cs.CountTriggers(ctx, store.TriggerFilter{
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindGitHub,
		SourceIDs:  []string{"", "424242"},
		Status:     store.TriggerStatusActive,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, ghCount)

	// Webhook candidate query remains exact equality: SourceID == epA never matches "" or epB.
	whRes, err := cs.ListTriggers(ctx, store.TriggerFilter{
		ProjectID:  projID,
		SourceKind: store.TriggerSourceKindWebhook,
		SourceID:   epA,
		Status:     store.TriggerStatusActive,
	}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	require.Len(t, whRes.Items, 1)
	assert.Equal(t, whExactA, whRes.Items[0].ID)
	assert.NotEqual(t, whWildcard, whRes.Items[0].ID)

	// Batch lookup returns only projects that have >= 1 trigger of the requested source kind.
	projOnlyWebhook := uuid.NewString()
	require.NoError(t, cs.CreateTrigger(ctx, &store.Trigger{
		ID:            uuid.NewString(),
		ProjectID:     projOnlyWebhook,
		Name:          "only-webhook",
		SourceKind:    store.TriggerSourceKindWebhook,
		SourceID:      epA,
		MatchTypes:    []string{"webhook.received"},
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"a1","message":"hi"}`,
		CreatedBy:     userID,
	}))
	projEmpty := uuid.NewString()

	hasGH, err := cs.ProjectsWithTriggersBySourceKind(ctx, []string{projID, projOnlyWebhook, projEmpty, projID, "not-a-uuid"}, store.TriggerSourceKindGitHub)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{projID: true}, hasGH)
}

func TestClaimTriggerFireSubjectSkip(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	trID := uuid.NewString()
	otherTrID := uuid.NewString()
	base := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)

	_, _, _, err := cs.ClaimTriggerFireSubjectSkip(ctx, nil, "subject busy", base)
	require.ErrorIs(t, err, store.ErrInvalidInput)

	newFire := func(triggerID, eventID, subject string, startedAt time.Time) *store.TriggerFire {
		return &store.TriggerFire{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			TriggerID:  triggerID,
			EventID:    eventID,
			Subject:    subject,
			ActionType: store.TriggerActionMessage,
			LeaseUntil: startedAt.Add(10 * time.Minute),
			StartedAt:  startedAt,
		}
	}

	// 1. Idle (trigger, subject) claims in status=firing with skippedBusy=false.
	ev1 := uuid.NewString()
	f1 := newFire(trID, ev1, "webhook:ep-1/pr/42", base)
	claimed, skippedBusy, existing, err := cs.ClaimTriggerFireSubjectSkip(ctx, f1, "subject busy", base)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.False(t, skippedBusy)
	assert.Nil(t, existing)
	assert.Equal(t, store.TriggerFireStatusFiring, f1.Status)
	assert.Nil(t, f1.FinishedAt)

	// 2. Duplicate (event_id, trigger_id) returns claimed=false, skippedBusy=false, existing=f1.
	f1Dup := newFire(trID, ev1, "webhook:ep-1/pr/42", base.Add(time.Second))
	claimedDup, skippedDup, existingDup, err := cs.ClaimTriggerFireSubjectSkip(ctx, f1Dup, "subject busy", base.Add(time.Second))
	require.NoError(t, err)
	assert.False(t, claimedDup)
	assert.False(t, skippedDup)
	require.NotNil(t, existingDup)
	assert.Equal(t, f1.ID, existingDup.ID)

	// 3. New event on same (trigger, subject) while f1 is live (status=firing, lease_until > now)
	// inserts a terminal skipped row ("subject busy") and returns claimed=true, skippedBusy=true.
	ev2 := uuid.NewString()
	f2 := newFire(trID, ev2, "webhook:ep-1/pr/42", base.Add(2*time.Second))
	claimed2, skippedBusy2, existing2, err := cs.ClaimTriggerFireSubjectSkip(ctx, f2, "subject busy", base.Add(2*time.Second))
	require.NoError(t, err)
	require.True(t, claimed2)
	assert.True(t, skippedBusy2)
	assert.Nil(t, existing2)
	assert.Equal(t, store.TriggerFireStatusSkipped, f2.Status)
	assert.Equal(t, "subject busy", f2.Error)
	require.NotNil(t, f2.FinishedAt)

	persisted2, err := cs.GetTriggerFire(ctx, f2.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusSkipped, persisted2.Status)
	assert.Equal(t, "subject busy", persisted2.Error)
	require.NotNil(t, persisted2.FinishedAt)

	// 4. Different subject on the same trigger is independent and claims in status=firing.
	evOtherSubj := uuid.NewString()
	fOtherSubj := newFire(trID, evOtherSubj, "webhook:ep-1/pr/99", base.Add(3*time.Second))
	claimedOS, skippedOS, _, err := cs.ClaimTriggerFireSubjectSkip(ctx, fOtherSubj, "subject busy", base.Add(3*time.Second))
	require.NoError(t, err)
	require.True(t, claimedOS)
	assert.False(t, skippedOS)
	assert.Equal(t, store.TriggerFireStatusFiring, fOtherSubj.Status)
	_, err = cs.FinishTriggerFire(ctx, fOtherSubj.ID, store.TriggerFireStatusFired, "msg-os", "", "", base.Add(4*time.Second))
	require.NoError(t, err)

	// 5. Different trigger on the same subject is independent and claims in status=firing.
	fOtherTr := newFire(otherTrID, ev2, "webhook:ep-1/pr/42", base.Add(3*time.Second))
	claimedOT, skippedOT, _, err := cs.ClaimTriggerFireSubjectSkip(ctx, fOtherTr, "subject busy", base.Add(3*time.Second))
	require.NoError(t, err)
	require.True(t, claimedOT)
	assert.False(t, skippedOT)
	assert.Equal(t, store.TriggerFireStatusFiring, fOtherTr.Status)

	// 6. Expired lease (lease_until <= now) no longer blocks a fresh claim.
	afterExpiry := f1.LeaseUntil
	evAfterExpiry := uuid.NewString()
	fAfterExpiry := newFire(trID, evAfterExpiry, "webhook:ep-1/pr/42", afterExpiry)
	claimedExp, skippedExp, _, err := cs.ClaimTriggerFireSubjectSkip(ctx, fAfterExpiry, "subject busy", afterExpiry)
	require.NoError(t, err)
	require.True(t, claimedExp)
	assert.False(t, skippedExp)
	assert.Equal(t, store.TriggerFireStatusFiring, fAfterExpiry.Status)

	// 7. Finishing fAfterExpiry allows the next event on the same (trigger, subject) to fire immediately.
	finished, err := cs.FinishTriggerFire(ctx, fAfterExpiry.ID, store.TriggerFireStatusFired, "msg-1", "", "", afterExpiry.Add(time.Second))
	require.NoError(t, err)
	require.True(t, finished)

	evAfterFinish := uuid.NewString()
	fAfterFinish := newFire(trID, evAfterFinish, "webhook:ep-1/pr/42", afterExpiry.Add(2*time.Second))
	claimedFin, skippedFin, _, err := cs.ClaimTriggerFireSubjectSkip(ctx, fAfterFinish, "subject busy", afterExpiry.Add(2*time.Second))
	require.NoError(t, err)
	require.True(t, claimedFin)
	assert.False(t, skippedFin)
	assert.Equal(t, store.TriggerFireStatusFiring, fAfterFinish.Status)
}

func TestClaimTriggerFireSubjectSkip_ConcurrentContention(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)
	projID := uuid.NewString()
	trID := uuid.NewString()
	subject := "webhook:ep-conc/deploy/prod"
	now := time.Date(2026, 11, 19, 13, 0, 0, 0, time.UTC)

	const workers = 8
	start := make(chan struct{})
	var (
		wg          sync.WaitGroup
		firingCount atomic.Int32
		skipCount   atomic.Int32
	)
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f := &store.TriggerFire{
				ID:         uuid.NewString(),
				ProjectID:  projID,
				TriggerID:  trID,
				EventID:    uuid.NewString(),
				Subject:    subject,
				ActionType: store.TriggerActionMessage,
				LeaseUntil: now.Add(10 * time.Minute),
				StartedAt:  now,
			}
			<-start
			claimed, skippedBusy, _, err := cs.ClaimTriggerFireSubjectSkip(ctx, f, "subject busy", now)
			if err != nil {
				errs <- err
				return
			}
			if !claimed {
				errs <- errors.New("expected distinct event_id to claim a row")
				return
			}
			if skippedBusy {
				skipCount.Add(1)
			} else {
				firingCount.Add(1)
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	assert.Equal(t, int32(1), firingCount.Load(), "exactly one concurrent claimant must win firing status")
	assert.Equal(t, int32(workers-1), skipCount.Load(), "remaining concurrent claimants must skip without mutual skip or double fire")
}

func TestTriggerStore_MatchFormRoundTripAndClear(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)

	projID := uuid.NewString()
	userID := uuid.NewString()
	trID := uuid.NewString()
	formJSON := `{"preset":"github.command","version":1,"fields":{"command":"review"}}`

	tr := &store.Trigger{
		ID:            trID,
		ProjectID:     projID,
		Name:          "preset-roundtrip",
		SourceKind:    store.TriggerSourceKindGitHub,
		SourceID:      "",
		MatchTypes:    []string{"github.issue_comment.created"},
		MatchRules:    []store.TriggerMatchRule{{Dialect: "cel", Expr: "event.attributes.command == 'review'"}},
		MatchForm:     formJSON,
		ActionType:    store.TriggerActionMessage,
		ActionPayload: `{"agentId":"a1","message":"hi"}`,
		CreatedBy:     userID,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  "user",
			InitiatorPrincipalID:    userID,
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{
			Kind:          store.EffectCeilingBounded,
			Version:       1,
			PermissionIDs: []string{"trigger.create"},
		},
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	got, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.JSONEq(t, formJSON, got.MatchForm)

	listed, err := cs.ListTriggers(ctx, store.TriggerFilter{ProjectID: projID}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, listed.Items, 1)
	assert.JSONEq(t, formJSON, listed.Items[0].MatchForm)

	// Updating name without MatchForm mask preserves MatchForm.
	got.Name = "preset-renamed"
	require.NoError(t, cs.UpdateTrigger(ctx, got, store.TriggerFieldMask{Name: true}, 1, true, nil))
	afterRename, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, "preset-renamed", afterRename.Name)
	assert.JSONEq(t, formJSON, afterRename.MatchForm)

	// Clearing MatchForm with MatchForm: true removes it.
	afterRename.MatchForm = ""
	require.NoError(t, cs.UpdateTrigger(ctx, afterRename, store.TriggerFieldMask{MatchForm: true}, 1, true, nil))
	assert.Empty(t, afterRename.MatchForm)
	afterClear, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Empty(t, afterClear.MatchForm)
}

func TestTriggerStore_ListTriggers_SkipTotalCountAndTargetFilter(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)

	p1ID := uuid.NewString()
	p2ID := uuid.NewString()

	targetID := uuid.NewString()
	otherID := uuid.NewString()

	mkTrigger := func(projectID, name, actionType, payload string) *store.Trigger {
		t.Helper()
		tr := &store.Trigger{
			ID:             uuid.NewString(),
			ProjectID:      projectID,
			Name:           name,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       uuid.NewString(),
			MatchTypes:     []string{"webhook.received"},
			ActionType:     actionType,
			ActionPayload:  payload,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			InitiatorAttribution: store.InitiatorAttribution{
				AttributionVersion:      1,
				InitiatorPrincipalKind:  store.DelegationPrincipalUser,
				InitiatorPrincipalID:    uuid.NewString(),
				InitiatorCredentialKind: store.InitiatorCredentialKindSession,
				AuthorizationRevision:   1,
			},
			AuthorityCeiling: store.EffectCeiling{Version: 1, Kind: store.EffectCeilingPrincipal},
		}
		require.NoError(t, cs.CreateTrigger(ctx, tr))
		return tr
	}

	trSameProj := mkTrigger(p1ID, "msg-same", store.TriggerActionMessage, `{"agentId":"`+targetID+`","message":"hi"}`)
	trCrossProj := mkTrigger(p2ID, "msg-cross", store.TriggerActionMessage, `{"agentId":"`+targetID+`","message":"hi"}`)
	trOtherAgent := mkTrigger(p1ID, "msg-other", store.TriggerActionMessage, `{"agentId":"`+otherID+`","message":"hi"}`)
	trDispatch := mkTrigger(p1ID, "dispatch-same", store.TriggerActionDispatchAgent, `{"agentId":"`+targetID+`"}`)

	// SkipTotalCount skips the COUNT query (TotalCount == 0) while keeping items and NextCursor intact.
	skipped, err := cs.ListTriggers(ctx, store.TriggerFilter{Status: store.TriggerStatusActive}, store.ListOptions{
		Limit:          2,
		SkipTotalCount: true,
	})
	require.NoError(t, err)
	assert.Zero(t, skipped.TotalCount, "SkipTotalCount must skip COUNT")
	assert.Len(t, skipped.Items, 2)
	assert.NotEmpty(t, skipped.NextCursor)

	counted, err := cs.ListTriggers(ctx, store.TriggerFilter{Status: store.TriggerStatusActive}, store.ListOptions{
		Limit: 2,
	})
	require.NoError(t, err)
	assert.Equal(t, 4, counted.TotalCount)

	// ActionTypes + TargetAgentID filters in SQL across projects and excludes unrelated triggers and action types.
	filtered, err := cs.ListTriggers(ctx, store.TriggerFilter{
		Status:        store.TriggerStatusActive,
		ActionTypes:   []string{store.TriggerActionMessage, store.TriggerActionExec},
		TargetAgentID: targetID,
	}, store.ListOptions{SkipTotalCount: true})
	require.NoError(t, err)
	assert.Zero(t, filtered.TotalCount)
	gotIDs := make([]string, 0, len(filtered.Items))
	for _, item := range filtered.Items {
		gotIDs = append(gotIDs, item.ID)
	}
	assert.ElementsMatch(t, []string{trSameProj.ID, trCrossProj.ID}, gotIDs)
	assert.NotContains(t, gotIDs, trOtherAgent.ID)
	assert.NotContains(t, gotIDs, trDispatch.ID)
}

func TestTriggerStore_CoalesceWindowAndCoalescingLifecycle(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)

	projID := uuid.NewString()
	trID := uuid.NewString()
	base := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

	tr := &store.Trigger{
		ID:                    trID,
		ProjectID:             projID,
		Name:                  "pr-sync-coalesce",
		SourceKind:            store.TriggerSourceKindGitHub,
		SourceID:              "",
		MatchTypes:            []string{"github.pull_request.synchronize"},
		ActionType:            store.TriggerActionDispatchAgent,
		ActionPayload:         `{"template":"default","task":"sync"}`,
		SubjectMode:           store.TriggerSubjectModeReuse,
		CoalesceWindowSeconds: 30,
		Status:                store.TriggerStatusActive,
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    uuid.NewString(),
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal, Version: 1},
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	got, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerSubjectModeReuse, got.SubjectMode)
	assert.Equal(t, 30, got.CoalesceWindowSeconds)

	// Update CoalesceWindowSeconds via UpdateTrigger.
	got.CoalesceWindowSeconds = 45
	require.NoError(t, cs.UpdateTrigger(ctx, got, store.TriggerFieldMask{CoalesceWindowSeconds: true}, 1, true, nil))
	got2, err := cs.GetTrigger(ctx, trID)
	require.NoError(t, err)
	assert.Equal(t, 45, got2.CoalesceWindowSeconds)

	const subject = "github:octo/repo#42"
	newFire := func(evID string, at time.Time) *store.TriggerFire {
		return &store.TriggerFire{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			TriggerID:  trID,
			EventID:    evID,
			Subject:    subject,
			ActionType: store.TriggerActionDispatchAgent,
			LeaseUntil: at.Add(10 * time.Minute),
			StartedAt:  at,
		}
	}

	// 1. E1 claims coalescing with not_before = base + 30s.
	ev1 := uuid.NewString()
	f1 := newFire(ev1, base)
	nb1 := base.Add(30 * time.Second)
	claimed, promoted, superseded, existing, err := cs.ClaimTriggerFireCoalescing(ctx, f1, "coalesced", base, nb1)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.False(t, promoted)
	assert.Empty(t, superseded)
	assert.Nil(t, existing)
	assert.Equal(t, store.TriggerFireStatusCoalescing, f1.Status)
	require.NotNil(t, f1.NotBefore)
	assert.Equal(t, nb1, f1.NotBefore.UTC())

	// Coalescing row counts as live for subjectLive / HasLiveTriggerFireForSubjectExcluding.
	liveAll, err := cs.HasLiveTriggerFireForSubject(ctx, trID, 0, subject, base.Add(5*time.Second))
	require.NoError(t, err)
	assert.True(t, liveAll)
	liveExclSelf, err := cs.HasLiveTriggerFireForSubjectExcluding(ctx, trID, 0, subject, f1.ID, true, base.Add(5*time.Second))
	require.NoError(t, err)
	assert.False(t, liveExclSelf)

	// 2. E2 arrives at base+10s -> supersedes E1 (skipped "coalesced"), inserts E2 as coalescing.
	ev2 := uuid.NewString()
	t2 := base.Add(10 * time.Second)
	nb2 := t2.Add(30 * time.Second)
	f2 := newFire(ev2, t2)
	claimed2, promoted2, superseded2, existing2, err := cs.ClaimTriggerFireCoalescing(ctx, f2, "coalesced", t2, nb2)
	require.NoError(t, err)
	require.True(t, claimed2)
	assert.False(t, promoted2)
	require.Len(t, superseded2, 1)
	assert.Equal(t, f1.ID, superseded2[0].ID)
	assert.Equal(t, store.TriggerFireStatusSkipped, superseded2[0].Status)
	assert.Equal(t, "coalesced", superseded2[0].Error)
	assert.Nil(t, existing2)

	gotF1, err := cs.GetTriggerFire(ctx, f1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusSkipped, gotF1.Status)
	assert.Equal(t, "coalesced", gotF1.Error)

	// 3. Re-handling E2 before not_before returns claimed=false with existing coalescing row.
	f2Early := newFire(ev2, t2.Add(5*time.Second))
	claimedEarly, promotedEarly, _, exEarly, err := cs.ClaimTriggerFireCoalescing(ctx, f2Early, "coalesced", t2.Add(5*time.Second), nb2)
	require.NoError(t, err)
	assert.False(t, claimedEarly)
	assert.False(t, promotedEarly)
	require.NotNil(t, exEarly)
	assert.Equal(t, store.TriggerFireStatusCoalescing, exEarly.Status)

	// 4. Re-handling E2 at/after not_before promotes coalescing -> firing in place (same fire ID).
	f2Due := newFire(ev2, nb2)
	claimedDue, promotedDue, _, exDue, err := cs.ClaimTriggerFireCoalescing(ctx, f2Due, "coalesced", nb2, nb2.Add(30*time.Second))
	require.NoError(t, err)
	require.True(t, claimedDue)
	assert.True(t, promotedDue)
	assert.Nil(t, exDue)
	assert.Equal(t, f2.ID, f2Due.ID)
	assert.Equal(t, store.TriggerFireStatusFiring, f2Due.Status)

	finished, err := cs.FinishTriggerFire(ctx, f2Due.ID, store.TriggerFireStatusFired, "agent-1", "", "", nb2.Add(time.Second))
	require.NoError(t, err)
	assert.True(t, finished)

	// 5. Reap expired coalescing row -> failed "hub restarted during coalesce", then retry promotes SAME row.
	ev3 := uuid.NewString()
	t3 := nb2.Add(5 * time.Second)
	nb3 := t3.Add(30 * time.Second)
	f3 := newFire(ev3, t3)
	claimed3, promoted3, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, f3, "coalesced", t3, nb3)
	require.NoError(t, err)
	require.True(t, claimed3)
	assert.False(t, promoted3)

	// PurgeOldTriggerHistory must NOT purge active coalescing rows even if Created < cutoff.
	_, firesPurged, err := cs.PurgeOldTriggerHistory(ctx, t3.Add(24*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 2, firesPurged, "terminal f1 and f2 purged, active coalescing f3 preserved")
	stillThere, err := cs.GetTriggerFire(ctx, f3.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusCoalescing, stillThere.Status)

	// Reap after lease_until (one lease past not_before).
	reapAt := nb3.Add(11 * time.Minute)
	reaped, err := cs.ReapExpiredTriggerFires(ctx, reapAt, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	reapedF3, err := cs.GetTriggerFire(ctx, f3.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, reapedF3.Status)
	assert.Equal(t, "hub restarted during coalesce", reapedF3.Error)

	// Queue retry re-promotes the SAME row (never duplicated).
	retryAt := reapAt.Add(time.Minute)
	f3Retry := newFire(ev3, retryAt)
	claimedRetry, promotedRetry, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, f3Retry, "coalesced", retryAt, retryAt.Add(30*time.Second))
	require.NoError(t, err)
	require.True(t, claimedRetry)
	assert.True(t, promotedRetry)
	assert.Equal(t, f3.ID, f3Retry.ID)
	assert.Equal(t, store.TriggerFireStatusFiring, f3Retry.Status)
	assert.Empty(t, f3Retry.Error)
}

func TestTriggerStore_CoalesceWindow_ReapedRowSupersededAndPromoteRaceRevives(t *testing.T) {
	ctx := context.Background()
	cs := newTestCompositeStore(t)

	proj := &store.Project{
		ID:      uuid.NewString(),
		Slug:    "coalesce-reaped-sup",
		Name:    "Coalesce Reaped Supersede",
		Created: time.Now().UTC(),
	}
	require.NoError(t, cs.CreateProject(ctx, proj))

	tr := &store.Trigger{
		ID:                    uuid.NewString(),
		ProjectID:             proj.ID,
		Name:                  "coalesce-reaped-trig",
		SourceKind:            store.TriggerSourceKindWebhook,
		SourceID:              uuid.NewString(),
		MatchTypes:            []string{"webhook.received"},
		SubjectMode:           store.TriggerSubjectModeNew,
		CoalesceWindowSeconds: 30,
		ActionType:            store.TriggerActionMessage,
		ActionPayload:         `{"message":"hi"}`,
		Status:                store.TriggerStatusActive,
		CreatedBy:             "user-1",
		InitiatorAttribution: store.InitiatorAttribution{
			InitiatorPrincipalKind:  store.DelegationPrincipalUser,
			InitiatorPrincipalID:    uuid.NewString(),
			InitiatorCredentialKind: store.InitiatorCredentialKindSession,
			AttributionVersion:      1,
			AuthorizationRevision:   1,
		},
		AuthorityCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal, Version: 1},
	}
	require.NoError(t, cs.CreateTrigger(ctx, tr))

	base := time.Date(2026, 11, 22, 16, 0, 0, 0, time.UTC)
	newFire := func(evID string, now time.Time) *store.TriggerFire {
		return &store.TriggerFire{
			ID:         uuid.NewString(),
			ProjectID:  proj.ID,
			TriggerID:  tr.ID,
			EventID:    evID,
			Subject:    "github:octo/repo#99",
			ActionType: store.TriggerActionMessage,
			Status:     store.TriggerFireStatusFiring,
			LeaseUntil: now.Add(10 * time.Minute),
			StartedAt:  now,
			CreatedAt:  now,
		}
	}

	// Part A: E1 creates R1 (coalescing), downtime past lease causes reaper to mark R1
	// failed "hub restarted during coalesce". E2 arrives and inserts R2 -> must supersede
	// R1 to skipped "coalesced", so E1's subsequent retry CANNOT revive R1 (no duplicate).
	ev1 := uuid.NewString()
	nb1 := base.Add(30 * time.Second)
	r1 := newFire(ev1, base)
	claimed1, promoted1, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, r1, "coalesced", base, nb1)
	require.NoError(t, err)
	require.True(t, claimed1)
	assert.False(t, promoted1)

	reapAt := nb1.Add(11 * time.Minute)
	reaped, err := cs.ReapExpiredTriggerFires(ctx, reapAt, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, reaped)

	gotR1Reaped, err := cs.GetTriggerFire(ctx, r1.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotR1Reaped.Status)
	assert.Equal(t, errReapedDuringCoalesce, gotR1Reaped.Error)

	// E2 arrives after restart and claims coalescing -> supersedes reaped R1.
	ev2 := uuid.NewString()
	t2 := reapAt.Add(5 * time.Second)
	nb2 := t2.Add(30 * time.Second)
	r2 := newFire(ev2, t2)
	claimed2, promoted2, superseded2, _, err := cs.ClaimTriggerFireCoalescing(ctx, r2, "coalesced", t2, nb2)
	require.NoError(t, err)
	require.True(t, claimed2)
	assert.False(t, promoted2)
	require.Len(t, superseded2, 1, "reaped-coalesce R1 must be superseded by newer E2")
	assert.Equal(t, r1.ID, superseded2[0].ID)
	assert.Equal(t, store.TriggerFireStatusSkipped, superseded2[0].Status)
	assert.Equal(t, "coalesced", superseded2[0].Error)

	// E1's delayed retry must NOT revive R1.
	r1Retry := newFire(ev1, t2.Add(time.Second))
	claimedR1Retry, promotedR1Retry, _, existingR1, err := cs.ClaimTriggerFireCoalescing(ctx, r1Retry, "coalesced", t2.Add(time.Second), t2.Add(31*time.Second))
	require.NoError(t, err)
	assert.False(t, claimedR1Retry, "superseded R1 must not be revived on E1 retry")
	assert.False(t, promotedR1Retry)
	require.NotNil(t, existingR1)
	assert.Equal(t, store.TriggerFireStatusSkipped, existingR1.Status)
	assert.Equal(t, "coalesced", existingR1.Error)

	// R2 promotes cleanly when its window elapses.
	r2Due := newFire(ev2, nb2)
	claimedR2Due, promotedR2Due, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, r2Due, "coalesced", nb2, nb2.Add(30*time.Second))
	require.NoError(t, err)
	assert.True(t, claimedR2Due)
	assert.True(t, promotedR2Due)
	assert.Equal(t, r2.ID, r2Due.ID)
	_, err = cs.FinishTriggerFire(ctx, r2Due.ID, store.TriggerFireStatusFired, "ok", "", "", nb2.Add(time.Second))
	require.NoError(t, err)

	// Part B: Concurrent reaper race between reading ex (coalescing) and running the
	// coalescing->firing CAS (affected==0, fresh is failed "hub restarted during coalesce").
	// Promote must fall through to the revive CAS instead of returning existing.
	ev3 := uuid.NewString()
	t3 := nb2.Add(10 * time.Second)
	nb3 := t3.Add(30 * time.Second)
	r3 := newFire(ev3, t3)
	claimed3, promoted3, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, r3, "coalesced", t3, nb3)
	require.NoError(t, err)
	require.True(t, claimed3)
	assert.False(t, promoted3)

	ts := cs.TriggerStore
	hookFired := false
	ts.beforeCoalescePromoteHook = func(hctx context.Context, client *ent.Client, fireID uuid.UUID) {
		hookFired = true
		_, uErr := client.TriggerFire.Update().
			Where(triggerfire.IDEQ(fireID), triggerfire.StatusEQ(store.TriggerFireStatusCoalescing)).
			SetStatus(store.TriggerFireStatusFailed).
			SetError(errReapedDuringCoalesce).
			SetFinishedAt(nb3).
			Save(hctx)
		require.NoError(t, uErr)
	}
	defer func() { ts.beforeCoalescePromoteHook = nil }()

	r3Due := newFire(ev3, nb3)
	claimedR3Due, promotedR3Due, _, _, err := cs.ClaimTriggerFireCoalescing(ctx, r3Due, "coalesced", nb3, nb3.Add(30*time.Second))
	require.NoError(t, err)
	assert.True(t, hookFired, "expected test hook to simulate concurrent reap before CAS")
	assert.True(t, claimedR3Due, "affected==0 with reaped-coalesce fresh row must fall through to revive CAS")
	assert.True(t, promotedR3Due)
	assert.Equal(t, r3.ID, r3Due.ID)
	assert.Equal(t, store.TriggerFireStatusFiring, r3Due.Status)
	assert.Empty(t, r3Due.Error)
}
