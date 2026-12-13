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
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestMarkTriggerEventProcessed_NoMatchSummaryRoundTripAndCap(t *testing.T) {
	cs := newTestCompositeStore(t)
	ctx := context.Background()
	projID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	mkEvt := func(dedup string) *store.TriggerEvent {
		ev := &store.TriggerEvent{
			ID:         uuid.NewString(),
			ProjectID:  projID,
			SourceKind: store.TriggerSourceKindWebhook,
			SourceID:   uuid.NewString(),
			Type:       "webhook.received",
			Subject:    "webhook:test",
			DedupKey:   dedup,
			OccurredAt: now,
			ReceivedAt: now,
			Status:     store.TriggerEventStatusPending,
			CreatedAt:  now,
		}
		require.NoError(t, cs.CreateTriggerEvent(ctx, ev))
		return ev
	}

	// 1. Omitted option leaves no_match_summary NULL / empty.
	evPlain := mkEvt("plain-1")
	require.NoError(t, cs.MarkTriggerEventProcessed(ctx, evPlain.ID, now.Add(time.Second), 1, 1))
	gotPlain, err := cs.GetTriggerEvent(ctx, evPlain.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerEventStatusProcessed, gotPlain.Status)
	assert.Empty(t, gotPlain.NoMatchSummary)

	// 2. Round-trip with EventProcessedOption{NoMatchSummary: ...} persists exact bytes
	//    and never contains a hiddenCount key (arch C4).
	evTrace := mkEvt("trace-1")
	summary := []byte(`{"v":1,"evaluated":2,"candidates":[{"trigger_id":"00000000-0000-0000-0000-000000000001","revision":4,"outcome":"no_match","reason":"element_false","types":{"match":true},"rejected_by":{"i":1,"class":"false","reason":"false"}}]}`)
	require.NoError(t, cs.MarkTriggerEventProcessed(ctx, evTrace.ID, now.Add(time.Second), 0, 0, store.EventProcessedOption{
		NoMatchSummary: summary,
	}))
	gotTrace, err := cs.GetTriggerEvent(ctx, evTrace.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerEventStatusProcessed, gotTrace.Status)
	assert.Equal(t, string(summary), gotTrace.NoMatchSummary)
	assert.NotContains(t, gotTrace.NoMatchSummary, "hiddenCount", "persisted no_match_summary must never contain hiddenCount")

	// 3. Oversize summary (> 2 KiB) is rejected with store.ErrInvalidInput and leaves row pending.
	evOversize := mkEvt("oversize-1")
	oversize := bytes.Repeat([]byte("a"), store.MaxTriggerEventNoMatchSummaryBytes+1)
	err = cs.MarkTriggerEventProcessed(ctx, evOversize.ID, now.Add(time.Second), 0, 0, store.EventProcessedOption{
		NoMatchSummary: oversize,
	})
	require.ErrorIs(t, err, store.ErrInvalidInput)
	gotOversize, err := cs.GetTriggerEvent(ctx, evOversize.ID)
	require.NoError(t, err)
	assert.Equal(t, store.TriggerEventStatusPending, gotOversize.Status)
	assert.Empty(t, gotOversize.NoMatchSummary)
}
