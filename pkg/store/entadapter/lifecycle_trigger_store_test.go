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

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestLifecycleOutbox_TriggerExtRoundTrip(t *testing.T) {
	c := enttest.NewClient(t)
	t.Logf("dialect=%s", c.Driver().Dialect())
	cs := NewCompositeStore(c)
	ctx := context.Background()

	agentID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	ltx := &lifecycleTx{client: c}

	extBytes := []byte(`{"v":1,"stage":"stopped","project_id":"` + uuid.NewString() + `"}`)
	require.NoError(t, ltx.InsertLifecycleOutbox(ctx, []store.LifecycleOutboxRow{
		{
			EventID:            uuid.NewString(),
			AgentID:            agentID,
			TransitionRevision: 1,
			Payload:            []byte(`{"event_id":"1"}`),
			TriggerExt:         nil,
			CreatedAt:          now,
			NextAttemptAt:      now,
		},
		{
			EventID:            uuid.NewString(),
			AgentID:            agentID,
			TransitionRevision: 2,
			Payload:            []byte(`{"event_id":"2"}`),
			TriggerExt:         extBytes,
			CreatedAt:          now.Add(time.Second),
			NextAttemptAt:      now.Add(time.Second),
		},
	}))

	rows, err := cs.ClaimLifecycleOutbox(ctx, "owner-1", now.Add(2*time.Second), now.Add(time.Minute), 10, 5)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Nil(t, rows[0].TriggerExt, "row without trigger_ext should round-trip as nil")
	assert.Equal(t, extBytes, rows[1].TriggerExt, "row with trigger_ext should round-trip verbatim")
}

func TestLatestTriggerFireForAgent_AttributionWindow(t *testing.T) {
	c := enttest.NewClient(t)
	t.Logf("dialect=%s", c.Driver().Dialect())
	cs := NewCompositeStore(c)
	ctx := context.Background()

	projID := uuid.NewString()
	agentID := uuid.NewString()
	otherAgentID := uuid.NewString()
	trig1 := uuid.NewString()
	trig2 := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	createEv := func(dedup string, attrs map[string]string) string {
		evID := uuid.NewString()
		require.NoError(t, cs.CreateTriggerEvent(ctx, &store.TriggerEvent{
			ID:         evID,
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindAgentLifecycle,
			SourceID:   projID,
			Type:       "agent.stopped",
			Subject:    "agent:" + agentID,
			DedupKey:   dedup,
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: attrs,
			Status:     store.TriggerEventStatusPending,
			CreatedAt:  now,
		}))
		return evID
	}

	evOld := createEv("d-old", map[string]string{"cause_depth": "1"})
	evRecent := createEv("d-recent", map[string]string{"cause_depth": "2"})
	evFailed := createEv("d-failed", map[string]string{"cause_depth": "3"})
	evOther := createEv("d-other", map[string]string{"cause_depth": "1"})

	insertFire := func(trigID, evID, targetID, status string, fin time.Time) string {
		fID := uuid.NewString()
		f := fin.UTC().Truncate(time.Microsecond)
		claimed, _, err := cs.ClaimTriggerFire(ctx, &store.TriggerFire{
			ID:            fID,
			ProjectID:     projID,
			TriggerID:     trigID,
			EventID:       evID,
			Subject:       "agent:" + targetID,
			ActionType:    store.TriggerActionMessage,
			ActionIndex:   0,
			Status:        status,
			TargetAgentID: targetID,
			LeaseUntil:    now.Add(time.Minute),
			StartedAt:     f.Add(-time.Second),
			FinishedAt:    &f,
			CreatedAt:     f.Add(-time.Second),
		})
		require.NoError(t, err)
		require.True(t, claimed)
		return fID
	}

	// Old fire outside 10m window.
	_ = insertFire(trig1, evOld, agentID, store.TriggerFireStatusFired, now.Add(-15*time.Minute))
	// Recent fired fire inside window.
	recentFireID := insertFire(trig2, evRecent, agentID, store.TriggerFireStatusFired, now.Add(-2*time.Minute))
	// Newer failed fire must be ignored (status != fired).
	_ = insertFire(trig1, evFailed, agentID, store.TriggerFireStatusFailed, now.Add(-1*time.Minute))
	// Newer fire for a different agent must be ignored.
	_ = insertFire(trig1, evOther, otherAgentID, store.TriggerFireStatusFired, now.Add(-30*time.Second))

	ltx := &lifecycleTx{client: c}
	got, err := ltx.LatestTriggerFireForAgent(ctx, agentID, now.Add(-10*time.Minute))
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, trig2, got.TriggerID)
	assert.Equal(t, recentFireID, got.FireID)
	assert.Equal(t, 2, got.ParentDepth)

	// Narrow window excluding recentFireID returns nil, nil.
	none, err := ltx.LatestTriggerFireForAgent(ctx, agentID, now.Add(-1*time.Minute))
	require.NoError(t, err)
	assert.Nil(t, none)
}

func TestMarkStalledAgents_Observed(t *testing.T) {
	c := enttest.NewClient(t)
	t.Logf("dialect=%s", c.Driver().Dialect())
	cs := NewCompositeStore(c)
	ctx := context.Background()

	proj := &store.Project{ID: uuid.NewString(), Name: "Stall Obs Proj", Slug: "stall-obs-proj"}
	require.NoError(t, cs.CreateProject(ctx, proj))
	now := time.Now().UTC().Truncate(time.Microsecond)
	oldAct := now.Add(-15 * time.Minute)
	recentSeen := now.Add(-5 * time.Second)
	ag := &store.Agent{
		ID:                uuid.NewString(),
		Slug:              "stall-worker",
		Name:              "Stall Worker",
		ProjectID:         proj.ID,
		Phase:             string(state.PhaseRunning),
		Activity:          string(state.ActivityWorking),
		LastActivityEvent: oldAct,
		LastSeen:          recentSeen,
	}
	require.NoError(t, cs.CreateAgent(ctx, ag))

	var observed []store.AgentWrite
	cs.SetAgentWriteObserver(observerFunc(func(_ context.Context, _ store.LifecycleTx, w store.AgentWrite) error {
		observed = append(observed, w)
		return nil
	}))
	t.Cleanup(func() { cs.SetAgentWriteObserver(nil) })

	stalled, err := cs.MarkStalledAgents(ctx, store.StallCutoffs{
		Activity: now.Add(-5 * time.Minute),
		Thinking: now.Add(-20 * time.Minute),
	}, now.Add(-time.Minute))
	require.NoError(t, err)
	require.Len(t, stalled, 1)
	require.Len(t, observed, 1)
	assert.Equal(t, store.AgentWriteStatus, observed[0].Op)
	require.NotNil(t, observed[0].Before)
	require.NotNil(t, observed[0].After)
	assert.Equal(t, string(state.ActivityWorking), observed[0].Before.Activity)
	assert.Equal(t, string(state.ActivityStalled), observed[0].After.Activity)
}

type observerFunc func(ctx context.Context, tx store.LifecycleTx, w store.AgentWrite) error

func (f observerFunc) ObserveAgentWrite(ctx context.Context, tx store.LifecycleTx, w store.AgentWrite) error {
	return f(ctx, tx, w)
}
