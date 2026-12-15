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

package triggerhandlers

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type batchTestMarkerStore struct {
	store.Store
	testIDs       map[string]bool
	batchCalls    atomic.Int32
	getEventCalls atomic.Int32
}

var _ store.TriggerEventTestMarkerStore = (*batchTestMarkerStore)(nil)

func (b *batchTestMarkerStore) ListTestTriggerEventIDs(_ context.Context, _ string, eventIDs []string) (map[string]bool, error) {
	b.batchCalls.Add(1)
	out := make(map[string]bool)
	for _, id := range eventIDs {
		if b.testIDs[id] {
			out[id] = true
		}
	}
	return out, nil
}

func (b *batchTestMarkerStore) GetTriggerEvent(ctx context.Context, id string) (*store.TriggerEvent, error) {
	b.getEventCalls.Add(1)
	return b.Store.GetTriggerEvent(ctx, id)
}

type fallbackOnlyTestMarkerStore struct {
	store.Store
	events        map[string]*store.TriggerEvent
	getEventCalls atomic.Int32
}

func (f *fallbackOnlyTestMarkerStore) GetTriggerEvent(_ context.Context, id string) (*store.TriggerEvent, error) {
	f.getEventCalls.Add(1)
	if ev, ok := f.events[id]; ok {
		return ev, nil
	}
	return nil, store.ErrNotFound
}

func TestBuildTriggerFireResponses_TestMarker_BatchAndFallbackPaths(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	const projID = "00000000-0000-4000-8000-000000000001"
	const evTestID = "00000000-0000-4000-8000-000000000010"
	const evRealID = "00000000-0000-4000-8000-000000000020"

	fires := []store.TriggerFire{
		{ID: "f-test", ProjectID: projID, TriggerID: "tr-1", EventID: evTestID, ActionType: store.TriggerActionMessage, Status: store.TriggerFireStatusFired, StartedAt: now},
		{ID: "f-real", ProjectID: projID, TriggerID: "tr-1", EventID: evRealID, ActionType: store.TriggerActionMessage, Status: store.TriggerFireStatusFired, StartedAt: now},
	}

	t.Run("batch_path_hydrates_test_without_GetTriggerEvent", func(t *testing.T) {
		st := &batchTestMarkerStore{
			testIDs: map[string]bool{evTestID: true},
		}
		deps := &fakeDeps{store: st}
		svc := New(deps)

		resps := svc.buildTriggerFireResponsesWithFacts(ctx, fires, false)
		require.Len(t, resps, 2)
		assert.True(t, resps[0].Test, "batch path must set Test=true for test event")
		assert.False(t, resps[1].Test, "batch path must leave Test=false for normal event")
		assert.Equal(t, int32(1), st.batchCalls.Load(), "expected single batch lookup")
		assert.Equal(t, int32(0), st.getEventCalls.Load(), "non-chat batch path must perform zero GetTriggerEvent calls")
	})

	t.Run("fallback_path_hydrates_test_via_GetTriggerEvent", func(t *testing.T) {
		st := &fallbackOnlyTestMarkerStore{
			events: map[string]*store.TriggerEvent{
				evTestID: {
					ID:         evTestID,
					ProjectID:  projID,
					SourceKind: store.TriggerSourceKindWebhook,
					Attributes: map[string]string{trigger.WebhookAttrTest: "true"},
				},
				evRealID: {
					ID:         evRealID,
					ProjectID:  projID,
					SourceKind: store.TriggerSourceKindWebhook,
					Attributes: map[string]string{},
				},
			},
		}
		deps := &fakeDeps{store: st}
		svc := New(deps)

		resps := svc.BuildTriggerFireResponses(ctx, fires)
		require.Len(t, resps, 2)
		assert.True(t, resps[0].Test, "fallback path must set Test=true via GetTriggerEvent")
		assert.False(t, resps[1].Test, "fallback path must leave Test=false for normal event")
		assert.Equal(t, int32(2), st.getEventCalls.Load())
	})
}
