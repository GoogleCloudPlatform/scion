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
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestTriggerStore_ListTestTriggerEventIDs(t *testing.T) {
	ctx := context.Background()
	cs := NewCompositeStore(enttest.NewClient(t))
	now := time.Now().UTC().Truncate(time.Microsecond)

	projA := uuid.NewString()
	projB := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projA, Name: "proj-a", Slug: "proj-a-" + projA[:8]}))
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projB, Name: "proj-b", Slug: "proj-b-" + projB[:8]}))

	mkEv := func(projID string, attrs map[string]string) string {
		id := uuid.NewString()
		require.NoError(t, cs.CreateTriggerEvent(ctx, &store.TriggerEvent{
			ID:         id,
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   uuid.NewString(),
			Type:       "webhook.received",
			Subject:    "webhook:test",
			DedupKey:   "dedup-" + id,
			OccurredAt: now,
			ReceivedAt: now,
			Attributes: attrs,
			Payload:    `{"ok":true}`,
			Status:     store.TriggerEventStatusProcessed,
		}))
		return id
	}

	evATest := mkEv(projA, map[string]string{"test": "true", "test_by": "user:u1"})
	evAReal := mkEv(projA, map[string]string{"endpoint_name": "ep-a"})
	evBTest := mkEv(projB, map[string]string{"test": "true", "test_by": "user:u2"})

	t.Run("empty_event_ids_returns_nil_without_error", func(t *testing.T) {
		got, err := cs.ListTestTriggerEventIDs(ctx, projA, nil)
		require.NoError(t, err)
		assert.Empty(t, got)

		got, err = cs.ListTestTriggerEventIDs(ctx, projA, []string{})
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("project_scoped_returns_only_same_project_test_events", func(t *testing.T) {
		got, err := cs.ListTestTriggerEventIDs(ctx, projA, []string{evATest, evAReal, evBTest})
		require.NoError(t, err)
		assert.True(t, got[evATest], "same-project test event must be returned")
		assert.False(t, got[evAReal], "same-project non-test event must not be returned")
		assert.False(t, got[evBTest], "foreign-project test event must never be returned")
		assert.Len(t, got, 1)
	})
}
