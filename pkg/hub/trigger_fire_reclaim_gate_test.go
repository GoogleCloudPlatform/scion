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

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestRunTriggerMaintenance_TriggerFireReclaimExperimentGate verifies N7 on a
// real SQLite store: Server.runTriggerMaintenance evaluates
// hub.trigger_fire_reclaim per pass (default OFF -> expired unmarked retry fire
// fails "hub restarted during fire"; ON -> reclaimed to waiting; back OFF ->
// fails again without restart).
func TestRunTriggerMaintenance_TriggerFireReclaimExperimentGate(t *testing.T) {
	ctx := context.Background()
	st, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	srv, err := newTestHubServer(t, ServerConfig{}, st)
	require.NoError(t, err)

	seedExpiredRetryFire := func(t *testing.T, suffix string) string {
		t.Helper()
		now := time.Now().UTC()
		past := now.Add(-30 * time.Minute)
		projID := uuid.NewString()
		trID := uuid.NewString()
		evID := uuid.NewString()
		targetID := uuid.NewString()

		require.NoError(t, st.CreateProject(ctx, &store.Project{ID: projID, Name: "reclaim-" + suffix, Slug: "reclaim-" + suffix}))
		require.NoError(t, st.CreateTrigger(ctx, &store.Trigger{
			ID:             trID,
			ProjectID:      projID,
			Name:           "reclaim-trig-" + suffix,
			SourceKind:     store.TriggerSourceKindWebhook,
			SourceID:       uuid.NewString(),
			MatchTypes:     []string{"webhook.received"},
			ActionType:     store.TriggerActionMessage,
			ActionPayload:  `{"agentId":"` + targetID + `","message":"hi","offline":"wait"}`,
			SubjectDialect: store.TriggerDialectCEL,
			SubjectMode:    store.TriggerSubjectModeNew,
			Status:         store.TriggerStatusActive,
			CreatedAt:      past,
			UpdatedAt:      past,
		}))

		fire := &store.TriggerFire{
			ID:           uuid.NewString(),
			ProjectID:    projID,
			TriggerID:    trID,
			EventID:      evID,
			Subject:      "s-" + suffix,
			ActionType:   store.TriggerActionMessage,
			ExecutorKind: "trigger_drainer",
			LeaseUntil:   past.Add(5 * time.Minute),
			StartedAt:    past,
			CreatedAt:    past,
		}
		claimed, _, err := st.ClaimTriggerFire(ctx, fire)
		require.NoError(t, err)
		require.True(t, claimed)
		parked, capHit, err := st.ParkTriggerFireWaiting(ctx, fire.ID, projID, targetID, "target not running", now.Add(time.Hour), 100, 1000)
		require.NoError(t, err)
		require.True(t, parked)
		require.False(t, capHit)
		claimed2, err := st.ClaimWaitingTriggerFire(ctx, fire.ID, 2, past.Add(10*time.Minute))
		require.NoError(t, err)
		require.True(t, claimed2)
		return fire.ID
	}

	// Default OFF -> expired unmarked retry fire is marked failed (today's reaper).
	fireOff := seedExpiredRetryFire(t, "off1")
	srv.runTriggerMaintenance(ctx)
	gotOff, err := st.GetTriggerFire(ctx, fireOff)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotOff.Status, "default OFF must mark expired retry fire failed")
	assert.Equal(t, "hub restarted during fire", gotOff.Error)

	// Flip ON -> expired unmarked retry fire is reclaimed to waiting.
	setExperimentOverrides(t, srv, map[string]bool{experiments.TriggerFireReclaim: true})
	fireOn := seedExpiredRetryFire(t, "on")
	srv.runTriggerMaintenance(ctx)
	gotOn, err := st.GetTriggerFire(ctx, fireOn)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusWaiting, gotOn.Status, "enabled hub.trigger_fire_reclaim must reclaim to waiting")
	assert.Equal(t, "reclaimed: delivery never started", gotOn.Error)

	// Flip back OFF -> dynamic per-pass check restores fail behavior without restart.
	setExperimentOverrides(t, srv, map[string]bool{experiments.TriggerFireReclaim: false})
	fireOff2 := seedExpiredRetryFire(t, "off2")
	srv.runTriggerMaintenance(ctx)
	gotOff2, err := st.GetTriggerFire(ctx, fireOff2)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerFireStatusFailed, gotOff2.Status, "disabling hub.trigger_fire_reclaim must immediately restore fail behavior")
}
