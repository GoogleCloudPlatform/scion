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
	"fmt"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListMessages_CursorPageSeeksIndexAfterAnalyze is the regression test for
// ptone/scion#6590: after ANALYZE populates sqlite_stat1, a keyset cursor page
// must seek its composite (..., created, id) index directly using a row-value
// comparison — producing SEARCH on the index with a created range seek and no
// MULTI-INDEX OR or TEMP B-TREE sort.
func TestListMessages_CursorPageSeeksIndexAfterAnalyze(t *testing.T) {
	enttest.SkipOnPostgres(t, "inspects SQLite EXPLAIN QUERY PLAN output")
	ctx := context.Background()
	base := enttest.NewClient(t)
	rec := &planRecordingDriver{Driver: base.Driver()}
	s := NewMessageStore(ent.NewClient(ent.Driver(rec)))

	projectID := uuid.NewString()
	otherProjectID := uuid.NewString()
	convID := uuid.NewString()
	busyID := uuid.NewString()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Populate enough rows across multiple projects, conversations, senders,
	// and recipients so ANALYZE produces realistic cardinality statistics.
	for i := 0; i < 300; i++ {
		pid := projectID
		if i%3 == 0 {
			pid = otherProjectID
		}
		m := newTestMessage(pid, uuid.NewString())
		m.Sender = fmt.Sprintf("user:u%d", i%10)
		m.SenderID = fmt.Sprintf("sender-%d", i%10)
		m.Recipient = fmt.Sprintf("agent:r%d", i%10)
		if pid == projectID && i%2 == 0 {
			m.ConversationID = convID
			m.Channel = "web"
		}
		if pid == projectID && i%4 == 0 {
			m.Sender = "agent:busy"
			m.SenderID = busyID
		}
		if pid == projectID && i%4 == 1 {
			m.Recipient = "agent:busy"
			m.RecipientID = busyID
		}
		m.CreatedAt = at.Add(time.Duration(i) * time.Second)
		require.NoError(t, s.CreateMessage(ctx, m))
	}

	require.NoError(t, base.Driver().Exec(ctx, "ANALYZE", []any{}, nil))

	explain := func(t *testing.T, q recordedQuery) string {
		t.Helper()
		rows := &entsql.Rows{}
		require.NoError(t, base.Driver().Query(ctx, "EXPLAIN QUERY PLAN "+q.sql, q.args, rows))
		var plan string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			plan += detail + "\n"
		}
		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
		return plan
	}

	cases := []struct {
		name        string
		filter      store.MessageFilter
		wantIndexes []string // one per ordered SELECT in issue order
	}{
		{
			name:        "project",
			filter:      store.MessageFilter{ProjectID: projectID},
			wantIndexes: []string{messageProjectCreatedIDIndex},
		},
		{
			name:        "project_sender",
			filter:      store.MessageFilter{ProjectID: projectID, Sender: "agent:busy"},
			wantIndexes: []string{messageProjectSenderCreatedIDIndex},
		},
		{
			name:        "conversation_channel",
			filter:      store.MessageFilter{ConversationID: convID, Channel: "web"},
			wantIndexes: []string{"message_conversation_id_channel_created_id"},
		},
		{
			name:        "participant",
			filter:      store.MessageFilter{ParticipantID: busyID},
			wantIndexes: []string{messageRecipientIDCreatedIDIndex, messageSenderIDCreatedIDIndex},
		},
	}

	for _, tc := range cases {
		for _, dir := range []struct {
			sortDir  string
			wantSeek string
		}{
			{"desc", "(created,id)<(?,?)"},
			{"asc", "(created,id)>(?,?)"},
		} {
			t.Run(tc.name+"_"+dir.sortDir, func(t *testing.T) {
				first, err := s.ListMessages(ctx, tc.filter, store.ListOptions{
					Limit:          10,
					SortDir:        dir.sortDir,
					SkipTotalCount: true,
				})
				require.NoError(t, err)
				require.NotEmpty(t, first.NextCursor, "seed must produce a cursor")

				rec.mu.Lock()
				rec.queries = nil
				rec.mu.Unlock()

				second, err := s.ListMessages(ctx, tc.filter, store.ListOptions{
					Limit:          10,
					Cursor:         first.NextCursor,
					SortDir:        dir.sortDir,
					SkipTotalCount: true,
				})
				require.NoError(t, err)
				require.NotEmpty(t, second.Items)

				rec.mu.Lock()
				var pages []recordedQuery
				for _, q := range rec.queries {
					if strings.Contains(q.sql, "ORDER BY") {
						pages = append(pages, q)
					}
				}
				rec.mu.Unlock()
				require.Len(t, pages, len(tc.wantIndexes), "ordered SELECT count")

				for i, q := range pages {
					plan := explain(t, q)
					assert.Contains(t, plan, "SEARCH messages", "query: %s\nplan:\n%s", q.sql, plan)
					assert.Contains(t, plan, tc.wantIndexes[i], "query: %s\nplan:\n%s", q.sql, plan)
					assert.Contains(t, plan, dir.wantSeek, "cursor must seek created on index; query: %s\nplan:\n%s", q.sql, plan)
					assert.NotContains(t, plan, "MULTI-INDEX OR", "query: %s\nplan:\n%s", q.sql, plan)
					assert.NotContains(t, plan, "TEMP B-TREE", "query: %s\nplan:\n%s", q.sql, plan)
					assert.NotContains(t, plan, "SCAN messages", "query: %s\nplan:\n%s", q.sql, plan)
				}
			})
		}
	}
}

// TestListMessages_CursorEdgeCases verifies row-value keyset cursor pagination
// across both SQLite and Postgres for boundary cursors and exact-timestamp
// ties.
func TestListMessages_CursorEdgeCases(t *testing.T) {
	ctx := context.Background()
	s := newTestMessageStore(t)
	projectID := uuid.NewString()
	base := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)

	// Insert rows with deterministic UUIDs including a 3-way timestamp tie.
	ids := []string{
		"00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000002",
		"00000000-0000-4000-8000-000000000003",
		"00000000-0000-4000-8000-000000000004",
		"00000000-0000-4000-8000-000000000005",
	}
	times := []time.Time{
		base,
		base.Add(time.Second),
		base.Add(time.Second),
		base.Add(time.Second),
		base.Add(2 * time.Second),
	}
	for i := range ids {
		m := newTestMessage(projectID, "agent-edge")
		m.ID = ids[i]
		m.CreatedAt = times[i]
		require.NoError(t, s.CreateMessage(ctx, m))
	}

	filter := store.MessageFilter{ProjectID: projectID}

	// Cursor pointing past the final item returns empty items and no NextCursor.
	lastAscCursor := encodeCursor(times[4], ids[4])
	res, err := s.ListMessages(ctx, filter, store.ListOptions{
		Limit:   10,
		Cursor:  lastAscCursor,
		SortDir: "asc",
	})
	require.NoError(t, err)
	assert.Empty(t, res.Items)
	assert.Empty(t, res.NextCursor)
	assert.Equal(t, len(ids), res.TotalCount)

	lastDescCursor := encodeCursor(times[0], ids[0])
	res, err = s.ListMessages(ctx, filter, store.ListOptions{
		Limit:   10,
		Cursor:  lastDescCursor,
		SortDir: "desc",
	})
	require.NoError(t, err)
	assert.Empty(t, res.Items)
	assert.Empty(t, res.NextCursor)
	assert.Equal(t, len(ids), res.TotalCount)

	// Cursor pointing to a non-existent (e.g. deleted) middle tie row still
	// resumes cleanly at the next row in both directions.
	deletedMidCursor := encodeCursor(base.Add(time.Second), "00000000-0000-4000-8000-000000000002")
	ascRes, err := s.ListMessages(ctx, filter, store.ListOptions{
		Limit:          10,
		Cursor:         deletedMidCursor,
		SortDir:        "asc",
		SkipTotalCount: true,
	})
	require.NoError(t, err)
	gotAsc := make([]string, len(ascRes.Items))
	for i, m := range ascRes.Items {
		gotAsc[i] = m.ID
	}
	assert.Equal(t, []string{ids[2], ids[3], ids[4]}, gotAsc)

	descRes, err := s.ListMessages(ctx, filter, store.ListOptions{
		Limit:          10,
		Cursor:         deletedMidCursor,
		SortDir:        "desc",
		SkipTotalCount: true,
	})
	require.NoError(t, err)
	gotDesc := make([]string, len(descRes.Items))
	for i, m := range descRes.Items {
		gotDesc[i] = m.ID
	}
	assert.Equal(t, []string{ids[0]}, gotDesc)
}
