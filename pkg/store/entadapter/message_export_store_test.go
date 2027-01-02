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

package entadapter_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
)

func TestMessageAnalyticsExportStore_StateAndPaging(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)

	// Empty state returns zero value without error.
	st0, err := cs.GetMessageAnalyticsExportState(ctx)
	if err != nil {
		t.Fatalf("GetMessageAnalyticsExportState (empty): %v", err)
	}
	if st0.Cursor != nil || st0.LastExportAt != nil || st0.LastObjectKey != "" {
		t.Fatalf("unexpected non-empty initial state: %+v", st0)
	}

	// Save & reload state round-trip.
	tCur := time.Date(2027, 1, 2, 12, 0, 0, 123456000, time.UTC)
	tExp := time.Date(2027, 1, 2, 12, 5, 0, 0, time.UTC)
	curID := uuid.NewString()
	if err := cs.SaveMessageAnalyticsExportState(ctx, &store.MessageAnalyticsExportState{
		Cursor:        &store.MessageExportCursor{CreatedAt: tCur, ID: curID},
		LastExportAt:  &tExp,
		LastObjectKey: "hub/analytics/v1/message_events/dt=2027-01-02/01.jsonl.gz",
	}); err != nil {
		t.Fatalf("SaveMessageAnalyticsExportState: %v", err)
	}
	st1, err := cs.GetMessageAnalyticsExportState(ctx)
	if err != nil {
		t.Fatalf("GetMessageAnalyticsExportState (saved): %v", err)
	}
	if st1.Cursor == nil || !st1.Cursor.CreatedAt.Equal(tCur) || st1.Cursor.ID != curID {
		t.Fatalf("reloaded cursor = %+v, want (%v, %s)", st1.Cursor, tCur, curID)
	}

	// Seed 3 messages: two at the exact same timestamp (testing (created, id) tiebreaker) and one later.
	projID := uuid.New()
	idA := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	idB := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	idC := uuid.MustParse("00000000-0000-4000-8000-000000000003")
	ts1 := time.Date(2027, 1, 2, 13, 0, 0, 0, time.UTC)
	ts2 := time.Date(2027, 1, 2, 13, 1, 0, 0, time.UTC)

	for _, m := range []struct {
		id  uuid.UUID
		ts  time.Time
		msg string
	}{
		{idB, ts1, "second-at-ts1"},
		{idA, ts1, "first-at-ts1"},
		{idC, ts2, "third-at-ts2-🚀"},
	} {
		if _, err := client.Message.Create().
			SetID(m.id).
			SetProjectID(projID).
			SetSender("user:test@example.com").
			SetRecipient("agent:a1").
			SetMsg(m.msg).
			SetCreated(m.ts).
			Save(ctx); err != nil {
			t.Fatalf("create message %s: %v", m.id, err)
		}
	}

	// Page with limit=1 across all 3 rows using keyset cursor.
	after := &store.MessageExportCursor{CreatedAt: ts1.Add(-time.Second)}
	var gotIDs []string
	for {
		page, err := cs.ListMessagesForExport(ctx, after, ts2.Add(time.Minute), 1)
		if err != nil {
			t.Fatalf("ListMessagesForExport: %v", err)
		}
		if len(page) == 0 {
			break
		}
		gotIDs = append(gotIDs, page[0].ID)
		after = &store.MessageExportCursor{CreatedAt: page[0].CreatedAt, ID: page[0].ID}
	}
	wantIDs := []string{idA.String(), idB.String(), idC.String()}
	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("got %d ids %v, want %v", len(gotIDs), gotIDs, wantIDs)
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Errorf("gotIDs[%d] = %s, want %s", i, gotIDs[i], wantIDs[i])
		}
	}

	// OldestUnexportedMessageCreatedAt returns nil once caught up.
	oldest, err := cs.OldestUnexportedMessageCreatedAt(ctx, after)
	if err != nil {
		t.Fatalf("OldestUnexportedMessageCreatedAt: %v", err)
	}
	if oldest != nil {
		t.Fatalf("oldest = %v, want nil", oldest)
	}
}
